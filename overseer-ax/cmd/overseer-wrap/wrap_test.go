// Copyright 2026 The Gemini For Kubernetes Development Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

func setupGitRepos(t *testing.T) (bareDir, workDir, initSHA string) {
	t.Helper()
	tmp := t.TempDir()
	bareDir = filepath.Join(tmp, "remote.git")
	seedDir := filepath.Join(tmp, "seed")
	workDir = filepath.Join(tmp, "workspace")

	mustGit(t, tmp, "init", "--bare", "--initial-branch=main", bareDir)
	mustGit(t, tmp, "clone", bareDir, seedDir)
	mustGit(t, seedDir, "config", "user.name", "Test")
	mustGit(t, seedDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seedDir, "add", "README.md")
	mustGit(t, seedDir, "commit", "-m", "initial")
	mustGit(t, seedDir, "push", "origin", "main")
	initSHA = mustGit(t, seedDir, "rev-parse", "HEAD")

	mustGit(t, tmp, "clone", bareDir, workDir)
	mustGit(t, workDir, "config", "user.name", "Agent")
	mustGit(t, workDir, "config", "user.email", "agent@example.com")
	return bareDir, workDir, initSHA
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func startCallbackStub(t *testing.T, token string, prompt domain.PromptPayload) (url string, getHits *atomic.Int32, gotResult func() (domain.ResultPayload, bool)) {
	t.Helper()
	var (
		mu      sync.Mutex
		result  domain.ResultPayload
		hasRes  bool
		promptN atomic.Int32
	)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/turns/{id}/prompt", func(w http.ResponseWriter, r *http.Request) {
		promptN.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(prompt)
	})
	mux.HandleFunc("POST /v1/turns/{id}/result", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var res domain.ResultPayload
		if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		result = res
		hasRes = true
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts.URL, &promptN, func() (domain.ResultPayload, bool) {
		mu.Lock()
		defer mu.Unlock()
		return result, hasRes
	}
}

func TestWrap_WriteTurn_BundleOutputAndStripToken(t *testing.T) {
	bareDir, workDir, initSHA := setupGitRepos(t)

	// Put OVERSEER_TURN_TOKEN in parent env to verify the wrapper strips it from the agent.
	t.Setenv("OVERSEER_TURN_TOKEN", "super-secret-turn-token")

	scriptPath := filepath.Join(t.TempDir(), "agent.sh")
	script := `#!/bin/sh
set -eu
if [ -n "${OVERSEER_TURN_TOKEN:-}" ]; then
  echo "LEAKED TOKEN!" >&2
  exit 99
fi
cat "$OVERSEER_PROMPT_FILE" > prompt_seen.txt
echo "agent work" > feature.txt
git add feature.txt
git commit -m "add feature" >/dev/null
printf '{"summary":"added feature"}' > "$OVERSEER_OUTPUT_FILE"
echo "agent done"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	prompt := domain.PromptPayload{
		TurnID:         "turn-1",
		Access:         domain.AccessReadWrite,
		BaseBranch:     "main",
		WorkBranch:     "overseer/issue-1",
		Prompt:         "implement feature",
		TimeoutSeconds: 30,
		AgentCommand:   []string{scriptPath},
	}
	cbURL, promptHits, gotResult := startCallbackStub(t, "super-secret-turn-token", prompt)

	cfg := config{
		TurnID:         "turn-1",
		CallbackURL:    cbURL,
		TurnToken:      "super-secret-turn-token",
		Workspace:      workDir,
		RetryBaseDelay: 10 * time.Millisecond,
	}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	res, ok := gotResult()
	if !ok {
		t.Fatal("expected result callback to be called")
	}
	if res.State != domain.TurnSucceeded || res.ExitCode != 0 {
		t.Fatalf("result = %+v, want succeeded/0", res)
	}
	if !res.HasChanges || res.BundleBase64 == "" || res.BundleBaseSHA != initSHA {
		t.Fatalf("unexpected bundle fields: has=%v baseSHA=%q want=%q len=%d",
			res.HasChanges, res.BundleBaseSHA, initSHA, len(res.BundleBase64))
	}
	if !strings.Contains(string(res.OutputJSON), "added feature") {
		t.Fatalf("output_json = %s, want added feature", res.OutputJSON)
	}
	if !strings.Contains(res.LogTail, "agent done") {
		t.Fatalf("log_tail = %q, want 'agent done'", res.LogTail)
	}

	// Verify the returned bundle applies cleanly against a fresh clone of the bare repo.
	bundleBytes, err := base64.StdEncoding.DecodeString(res.BundleBase64)
	if err != nil {
		t.Fatalf("decode bundle: %v", err)
	}
	verifyDir := t.TempDir()
	verifyPath := filepath.Join(verifyDir, "verify.bundle")
	if err := os.WriteFile(verifyPath, bundleBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	verifyRepo := filepath.Join(verifyDir, "repo")
	mustGit(t, verifyDir, "clone", bareDir, verifyRepo)
	mustGit(t, verifyRepo, "bundle", "verify", verifyPath)

	// Run-once guard: a second invocation must return nil without fetching prompt again.
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if promptHits.Load() != 1 {
		t.Fatalf("promptHits = %d, want 1 (run-once guard should skip second execution)", promptHits.Load())
	}
}

func TestWrap_ReadOnlyNoBundle(t *testing.T) {
	_, workDir, _ := setupGitRepos(t)
	scriptPath := filepath.Join(t.TempDir(), "agent.sh")
	script := `#!/bin/sh
set -eu
echo "nope" > nope.txt
git add nope.txt
git commit -m "should not bundle" >/dev/null
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := domain.PromptPayload{
		TurnID:         "turn-ro",
		Access:         domain.AccessReadOnly,
		BaseBranch:     "main",
		WorkBranch:     "overseer/ro",
		Prompt:         "review",
		TimeoutSeconds: 30,
		AgentCommand:   []string{scriptPath},
	}
	cbURL, _, gotResult := startCallbackStub(t, "tok", prompt)
	if err := run(context.Background(), config{
		TurnID:         "turn-ro",
		CallbackURL:    cbURL,
		TurnToken:      "tok",
		Workspace:      workDir,
		RetryBaseDelay: 10 * time.Millisecond,
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	res, ok := gotResult()
	if !ok || res.State != domain.TurnSucceeded || res.HasChanges || res.BundleBase64 != "" {
		t.Fatalf("expected succeeded without bundle, got %+v (ok=%v)", res, ok)
	}
}

func TestWrap_Timeout(t *testing.T) {
	_, workDir, _ := setupGitRepos(t)
	scriptPath := filepath.Join(t.TempDir(), "slow.sh")
	// Spawn a background child in the same process group and ignore SIGTERM to exercise SIGKILL escalation.
	script := `#!/bin/sh
trap '' TERM
sleep 30 &
sleep 30
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := domain.PromptPayload{
		TurnID:         "turn-slow",
		Access:         domain.AccessReadOnly,
		BaseBranch:     "main",
		WorkBranch:     "overseer/slow",
		Prompt:         "hang",
		TimeoutSeconds: 1,
		AgentCommand:   []string{scriptPath},
	}
	cbURL, _, gotResult := startCallbackStub(t, "tok", prompt)
	start := time.Now()
	if err := run(context.Background(), config{
		TurnID:         "turn-slow",
		CallbackURL:    cbURL,
		TurnToken:      "tok",
		Workspace:      workDir,
		GracePeriod:    200 * time.Millisecond,
		RetryBaseDelay: 10 * time.Millisecond,
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
	res, ok := gotResult()
	if !ok || res.State != domain.TurnTimedOut {
		t.Fatalf("expected TurnTimedOut, got %+v (ok=%v)", res, ok)
	}
}

func TestWrap_NonZeroExit(t *testing.T) {
	_, workDir, _ := setupGitRepos(t)
	scriptPath := filepath.Join(t.TempDir(), "fail.sh")
	script := `#!/bin/sh
echo "boom" >&2
exit 42
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := domain.PromptPayload{
		TurnID:         "turn-fail",
		Access:         domain.AccessReadWrite,
		BaseBranch:     "main",
		WorkBranch:     "overseer/fail",
		Prompt:         "fail",
		TimeoutSeconds: 30,
		AgentCommand:   []string{scriptPath},
	}
	cbURL, _, gotResult := startCallbackStub(t, "tok", prompt)
	if err := run(context.Background(), config{
		TurnID:         "turn-fail",
		CallbackURL:    cbURL,
		TurnToken:      "tok",
		Workspace:      workDir,
		RetryBaseDelay: 10 * time.Millisecond,
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	res, ok := gotResult()
	if !ok || res.State != domain.TurnFailed || res.ExitCode != 42 {
		t.Fatalf("expected TurnFailed/42, got %+v (ok=%v)", res, ok)
	}
	if !strings.Contains(res.LogTail, "boom") {
		t.Fatalf("log_tail = %q, want 'boom'", res.LogTail)
	}
}

func TestWrap_OverseerSymlinkRejected(t *testing.T) {
	_, workDir, _ := setupGitRepos(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(workDir, overseerDirName)); err != nil {
		t.Fatal(err)
	}
	err := run(context.Background(), config{
		TurnID:      "turn-sym",
		CallbackURL: "http://127.0.0.1:1",
		TurnToken:   "tok",
		Workspace:   workDir,
	})
	if err == nil {
		t.Fatal("expected error when .overseer is a symlink")
	}
	if !strings.Contains(err.Error(), "regular directory") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWrap_OutputJSONSecurity(t *testing.T) {
	t.Run("symlink rejected", func(t *testing.T) {
		dir := t.TempDir()
		secret := filepath.Join(t.TempDir(), "secret.json")
		if err := os.WriteFile(secret, []byte(`{"secret":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secret, filepath.Join(dir, outputFileName)); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if _, err := readOutputJSON(root); err == nil {
			t.Fatal("expected error reading symlinked output.json")
		}
	})

	t.Run("size limit enforced", func(t *testing.T) {
		dir := t.TempDir()
		oversized := make([]byte, maxOutputBytes+1)
		for i := range oversized {
			oversized[i] = ' '
		}
		if err := os.WriteFile(filepath.Join(dir, outputFileName), oversized, 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		_, err = readOutputJSON(root)
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
			t.Fatalf("expected size limit error, got %v", err)
		}
	})

	t.Run("fifo rejected without blocking", func(t *testing.T) {
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, outputFileName)
		if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		_, err = readOutputJSON(root)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error, got %v", err)
		}
	})
}

func TestWrap_PostedMarkerRePosts(t *testing.T) {
	_, workDir, _ := setupGitRepos(t)
	scriptPath := filepath.Join(t.TempDir(), "agent.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var (
		promptHits atomic.Int32
		postHits   atomic.Int32
		failPosts  atomic.Bool
	)
	failPosts.Store(true)
	prompt := domain.PromptPayload{
		TurnID:         "turn-repost",
		Access:         domain.AccessReadOnly,
		BaseBranch:     "main",
		WorkBranch:     "overseer/repost",
		Prompt:         "hi",
		TimeoutSeconds: 30,
		AgentCommand:   []string{scriptPath},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/turns/{id}/prompt", func(w http.ResponseWriter, _ *http.Request) {
		promptHits.Add(1)
		_ = json.NewEncoder(w).Encode(prompt)
	})
	mux.HandleFunc("POST /v1/turns/{id}/result", func(w http.ResponseWriter, _ *http.Request) {
		postHits.Add(1)
		if failPosts.Load() {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	cfg := config{
		TurnID:         "turn-repost",
		CallbackURL:    ts.URL,
		TurnToken:      "tok",
		Workspace:      workDir,
		RetryAttempts:  2,
		RetryBaseDelay: 5 * time.Millisecond,
	}

	// First run: POST fails, result.json written, .posted absent.
	if err := run(context.Background(), cfg); err == nil {
		t.Fatal("expected error when POST /result fails")
	}
	if _, err := os.Stat(filepath.Join(workDir, overseerDirName, resultFileName)); err != nil {
		t.Fatalf("expected result.json to exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, overseerDirName, postedFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected .posted not to exist after failed POST, got err=%v", err)
	}

	// Second run: POST succeeds, does NOT re-fetch prompt, writes .posted.
	failPosts.Store(false)
	postsBefore := postHits.Load()
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if promptHits.Load() != 1 {
		t.Fatalf("promptHits = %d, want 1", promptHits.Load())
	}
	if postHits.Load() != postsBefore+1 {
		t.Fatalf("postHits = %d, want %d", postHits.Load(), postsBefore+1)
	}
	if _, err := os.Stat(filepath.Join(workDir, overseerDirName, postedFileName)); err != nil {
		t.Fatalf("expected .posted to exist after successful POST: %v", err)
	}

	// Third run: skips both prompt and POST.
	postsBefore = postHits.Load()
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("third run: %v", err)
	}
	if promptHits.Load() != 1 || postHits.Load() != postsBefore {
		t.Fatalf("third run unexpectedly called callback: promptHits=%d postHits=%d", promptHits.Load(), postHits.Load())
	}
}

func TestWrap_InProgressPreventsRerun(t *testing.T) {
	_, workDir, _ := setupGitRepos(t)
	overseerDir := filepath.Join(workDir, overseerDirName)
	if err := os.MkdirAll(overseerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(overseerDir, inProgressFileName), []byte("turn_id=turn-dup\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cbURL, promptHits, gotResult := startCallbackStub(t, "tok", domain.PromptPayload{TurnID: "turn-dup"})
	if err := run(context.Background(), config{
		TurnID:         "turn-dup",
		CallbackURL:    cbURL,
		TurnToken:      "tok",
		Workspace:      workDir,
		RetryBaseDelay: 5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if promptHits.Load() != 0 {
		t.Fatalf("promptHits = %d, want 0", promptHits.Load())
	}
	res, ok := gotResult()
	if !ok || res.State != domain.TurnFailed || !strings.Contains(res.Error, "previous execution interrupted before completion") {
		t.Fatalf("unexpected result: %+v (ok=%v)", res, ok)
	}
}

func TestWrap_GitRefreshValidationAndSHAMismatch(t *testing.T) {
	_, workDir, initSHA := setupGitRepos(t)
	ctx := context.Background()

	// Invalid HeadRepoCloneURL.
	for _, badURL := range []string{"file:///tmp/repo", "ssh://git@github.com/o/r.git", "/local/path"} {
		_, err := gitRefresh(ctx, workDir, domain.PromptPayload{
			TurnID:           "t1",
			HeadBranch:       "main",
			HeadRepoCloneURL: badURL,
		})
		if err == nil {
			t.Errorf("expected error for HeadRepoCloneURL=%q", badURL)
		}
	}

	// Invalid branch names.
	for _, badBranch := range []string{"-flag", "+force", "a..b", "a@{0}", "has space", "has\nnewline"} {
		if _, err := gitRefresh(ctx, workDir, domain.PromptPayload{
			TurnID:     "t1",
			BaseBranch: badBranch,
		}); err == nil {
			t.Errorf("expected error for BaseBranch=%q", badBranch)
		}
		if _, err := gitRefresh(ctx, workDir, domain.PromptPayload{
			TurnID:     "t1",
			HeadBranch: badBranch,
		}); err == nil {
			t.Errorf("expected error for HeadBranch=%q", badBranch)
		}
	}

	// ExpectedHeadSHA mismatch.
	_, err := gitRefresh(ctx, workDir, domain.PromptPayload{
		TurnID:          "t1",
		HeadBranch:      "main",
		ExpectedHeadSHA: "0000000000000000000000000000000000000000",
	})
	if err == nil || !strings.Contains(err.Error(), "diverged") {
		t.Fatalf("expected diverged SHA error, got %v", err)
	}

	// Matching ExpectedHeadSHA succeeds.
	gotSHA, err := gitRefresh(ctx, workDir, domain.PromptPayload{
		TurnID:          "t1",
		HeadBranch:      "main",
		ExpectedHeadSHA: initSHA,
	})
	if err != nil {
		t.Fatalf("expected matching SHA to succeed, got %v", err)
	}
	if gotSHA != initSHA {
		t.Fatalf("gotSHA = %q, want %q", gotSHA, initSHA)
	}
}

func TestWrap_GitOutputAndAgentEnvStripped(t *testing.T) {
	_, workDir, _ := setupGitRepos(t)

	// Verify buildGitEnv strips token and overrides git config vars.
	gitEnv := buildGitEnv([]string{
		"PATH=/usr/bin",
		"OVERSEER_TURN_TOKEN=secret",
		"GIT_TERMINAL_PROMPT=1",
		"GIT_CONFIG_NOSYSTEM=0",
		"GIT_CONFIG_GLOBAL=/home/user/.gitconfig",
	})
	envMap := map[string]string{}
	for _, kv := range gitEnv {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k] = v
		}
	}
	if _, exists := envMap["OVERSEER_TURN_TOKEN"]; exists {
		t.Error("OVERSEER_TURN_TOKEN was not stripped from git env")
	}
	if envMap["GIT_TERMINAL_PROMPT"] != "0" || envMap["GIT_CONFIG_NOSYSTEM"] != "1" || envMap["GIT_CONFIG_GLOBAL"] != "/dev/null" {
		t.Errorf("unexpected git env overrides: %v", envMap)
	}

	// Verify gitOutput sets core.fsmonitor=false and core.hooksPath=/dev/null.
	t.Setenv("OVERSEER_TURN_TOKEN", "secret")
	fsmon, err := gitOutput(context.Background(), workDir, "config", "--get", "core.fsmonitor")
	if err != nil || fsmon != "false" {
		t.Errorf("core.fsmonitor = (%q, %v), want (false, nil)", fsmon, err)
	}
	hooks, err := gitOutput(context.Background(), workDir, "config", "--get", "core.hooksPath")
	if err != nil || hooks != "/dev/null" {
		t.Errorf("core.hooksPath = (%q, %v), want (/dev/null, nil)", hooks, err)
	}

	// Verify buildAgentEnv strips all sensitive/control-plane env vars.
	agentEnv := buildAgentEnv([]string{
		"KEEP=1",
		"OVERSEER_TURN_TOKEN=secret",
		"OVERSEER_CALLBACK_URL=http://cb",
		"OVERSEER_TURN_ID=t-1",
		"AX_METADATA_URL=http://meta",
		"AX_TASK_YAML=secret: true",
		"GIT_AUTHOR_NAME=Old",
		"GIT_COMMITTER_EMAIL=old@example.com",
	}, "/ws/.overseer/prompt.md", "/ws/.overseer/output.json", "Bot User", "bot@users.noreply.github.com")
	agentMap := map[string]string{}
	for _, kv := range agentEnv {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			agentMap[k] = v
		}
	}
	for _, stripped := range []string{"OVERSEER_TURN_TOKEN", "OVERSEER_CALLBACK_URL", "OVERSEER_TURN_ID", "AX_METADATA_URL", "AX_TASK_YAML"} {
		if _, exists := agentMap[stripped]; exists {
			t.Errorf("%s was not stripped from agent env", stripped)
		}
	}
	if agentMap["KEEP"] != "1" {
		t.Errorf("KEEP was dropped from agent env")
	}
	for k, want := range map[string]string{
		"GIT_AUTHOR_NAME":     "Bot User",
		"GIT_COMMITTER_NAME":  "Bot User",
		"GIT_AUTHOR_EMAIL":    "bot@users.noreply.github.com",
		"GIT_COMMITTER_EMAIL": "bot@users.noreply.github.com",
	} {
		if agentMap[k] != want {
			t.Errorf("%s = %q, want %q", k, agentMap[k], want)
		}
	}
}

func TestWrap_ConfigureGitIdentity(t *testing.T) {
	ctx := context.Background()

	// Non-git directory is a no-op.
	if err := configureGitIdentity(ctx, t.TempDir(), "Bot", "bot@example.com"); err != nil {
		t.Fatalf("non-git dir: %v", err)
	}

	// Rejects control characters.
	if err := configureGitIdentity(ctx, t.TempDir(), "Bot\nEvil", "bot@example.com"); err == nil {
		t.Fatal("expected error for newline in git user name")
	}

	// Sets local user.name and user.email in a git repo.
	repo := t.TempDir()
	if _, err := gitOutput(ctx, repo, "init", "-q"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if err := configureGitIdentity(ctx, repo, "Bot User", "bot@example.com"); err != nil {
		t.Fatalf("configureGitIdentity: %v", err)
	}
	gotName, err := gitOutput(ctx, repo, "config", "--local", "user.name")
	if err != nil || gotName != "Bot User" {
		t.Fatalf("user.name = %q (%v), want %q", gotName, err, "Bot User")
	}
	gotEmail, err := gitOutput(ctx, repo, "config", "--local", "user.email")
	if err != nil || gotEmail != "bot@example.com" {
		t.Fatalf("user.email = %q (%v), want %q", gotEmail, err, "bot@example.com")
	}
}

func TestWrap_FetchPromptRetries(t *testing.T) {
	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		switch n {
		case 1:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 2:
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		default:
			_ = json.NewEncoder(w).Encode(domain.PromptPayload{TurnID: "t-retry", Prompt: "ok"})
		}
	}))
	defer ts.Close()

	cfg := config{
		TurnID:         "t-retry",
		CallbackURL:    ts.URL,
		TurnToken:      "tok",
		HTTPClient:     ts.Client(),
		RetryAttempts:  4,
		RetryBaseDelay: 5 * time.Millisecond,
	}
	payload, err := fetchPrompt(context.Background(), cfg)
	if err != nil {
		t.Fatalf("fetchPrompt: %v", err)
	}
	if payload.Prompt != "ok" || attempts.Load() != 3 {
		t.Fatalf("payload=%+v attempts=%d", payload, attempts.Load())
	}
}

func TestWrap_InterruptedPostsResult(t *testing.T) {
	_, workDir, _ := setupGitRepos(t)
	scriptPath := filepath.Join(t.TempDir(), "sleep.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := domain.PromptPayload{
		TurnID:         "turn-int",
		Access:         domain.AccessReadOnly,
		BaseBranch:     "main",
		WorkBranch:     "overseer/int",
		Prompt:         "wait",
		TimeoutSeconds: 30,
		AgentCommand:   []string{scriptPath},
	}
	cbURL, _, gotResult := startCallbackStub(t, "tok", prompt)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	if err := run(ctx, config{
		TurnID:         "turn-int",
		CallbackURL:    cbURL,
		TurnToken:      "tok",
		Workspace:      workDir,
		GracePeriod:    200 * time.Millisecond,
		RetryBaseDelay: 5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	res, ok := gotResult()
	if !ok || res.State != domain.TurnInterrupted {
		t.Fatalf("expected TurnInterrupted, got %+v (ok=%v)", res, ok)
	}
}
