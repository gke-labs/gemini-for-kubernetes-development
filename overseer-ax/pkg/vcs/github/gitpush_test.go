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

package github

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
)

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func setupBareAndWork(t *testing.T) (bareDir, workDir, baseSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	workDir = filepath.Join(root, "work")
	mustGit(t, root, "init", "--bare", "-b", "main", bareDir)
	mustGit(t, root, "clone", "file://"+bareDir, workDir)
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, workDir, "add", "README.md")
	mustGit(t, workDir, "commit", "-m", "initial")
	mustGit(t, workDir, "push", "-u", "origin", "main")
	baseSHA = mustGit(t, workDir, "rev-parse", "HEAD")
	return bareDir, workDir, baseSHA
}

func makeBundle(t *testing.T, workDir, revRange string) []byte {
	t.Helper()
	bundlePath := filepath.Join(t.TempDir(), "out.bundle")
	mustGit(t, workDir, "bundle", "create", bundlePath, revRange)
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPushBundleEndToEnd(t *testing.T) {
	bareDir, workDir, baseSHA := setupBareAndWork(t)
	remoteURL := "file://" + bareDir
	repo := domain.RepoRef{Host: "github.com", Owner: "acme", Name: "widgets"}

	p, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.allowFileRemote = true
	ctx := context.Background()

	// 1. Create a commit on a feature branch and push as a new branch.
	mustGit(t, workDir, "checkout", "-b", "work-1")
	if err := os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, workDir, "add", "a.txt")
	mustGit(t, workDir, "commit", "-m", "add a")
	commit1 := mustGit(t, workDir, "rev-parse", "HEAD")
	bundle1 := makeBundle(t, workDir, baseSHA+"..HEAD")

	gotSHA1, err := p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:         repo,
		RemoteURL:    remoteURL,
		BaseBranch:   "main",
		TargetBranch: "overseer/42",
		BundleBytes:  bundle1,
	})
	if err != nil {
		t.Fatalf("PushBundle new branch: %v", err)
	}
	if gotSHA1 != commit1 {
		t.Fatalf("expected SHA %s, got %s", commit1, gotSHA1)
	}
	if remoteHead := mustGit(t, bareDir, "--git-dir="+bareDir, "rev-parse", "refs/heads/overseer/42"); remoteHead != commit1 {
		t.Fatalf("remote head mismatch: %s vs %s", remoteHead, commit1)
	}

	// 2. Pushing again with empty ExpectedHeadSHA fails with ErrConflict because branch exists.
	_, err = p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:         repo,
		RemoteURL:    remoteURL,
		BaseBranch:   "main",
		TargetBranch: "overseer/42",
		BundleBytes:  bundle1,
	})
	if !errors.Is(err, vcs.ErrConflict) {
		t.Fatalf("expected ErrConflict when creating existing branch, got %v", err)
	}

	// 3. Push an update with matching ExpectedHeadSHA.
	if err := os.WriteFile(filepath.Join(workDir, "b.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, workDir, "add", "b.txt")
	mustGit(t, workDir, "commit", "-m", "add b")
	commit2 := mustGit(t, workDir, "rev-parse", "HEAD")
	bundle2 := makeBundle(t, workDir, commit1+"..HEAD")

	gotSHA2, err := p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:            repo,
		RemoteURL:       remoteURL,
		BaseBranch:      "main",
		TargetBranch:    "overseer/42",
		ExpectedHeadSHA: commit1,
		BundleBytes:     bundle2,
	})
	if err != nil {
		t.Fatalf("PushBundle update: %v", err)
	}
	if gotSHA2 != commit2 {
		t.Fatalf("expected SHA %s, got %s", commit2, gotSHA2)
	}

	// 4. Push a divergent commit with stale ExpectedHeadSHA fails with ErrConflict.
	mustGit(t, workDir, "checkout", "-b", "stale-work", commit1)
	if err := os.WriteFile(filepath.Join(workDir, "c.txt"), []byte("divergent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, workDir, "add", "c.txt")
	mustGit(t, workDir, "commit", "-m", "divergent c")
	bundleStale := makeBundle(t, workDir, commit1+"..HEAD")

	_, err = p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:            repo,
		RemoteURL:       remoteURL,
		BaseBranch:      "main",
		TargetBranch:    "overseer/42",
		ExpectedHeadSHA: commit1, // stale; remote is now at commit2
		BundleBytes:     bundleStale,
	})
	if !errors.Is(err, vcs.ErrConflict) {
		t.Fatalf("expected ErrConflict for stale ExpectedHeadSHA, got %v", err)
	}
	if remoteHead := mustGit(t, bareDir, "--git-dir="+bareDir, "rev-parse", "refs/heads/overseer/42"); remoteHead != commit2 {
		t.Fatalf("remote head should remain %s, got %s", commit2, remoteHead)
	}

	// 5. Reject invalid bundle bytes.
	_, err = p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:            repo,
		RemoteURL:       remoteURL,
		BaseBranch:      "main",
		TargetBranch:    "overseer/42",
		ExpectedHeadSHA: commit2,
		BundleBytes:     []byte("not a valid git bundle"),
	})
	if err == nil {
		t.Fatal("expected error for invalid bundle bytes")
	}

	// 6. Reject empty bundle and suspicious branch names.
	if _, err := p.PushBundle(ctx, vcs.PushBundleReq{RemoteURL: remoteURL, TargetBranch: "ok"}); err == nil {
		t.Fatal("expected error for empty bundle")
	}
	if _, err := p.PushBundle(ctx, vcs.PushBundleReq{RemoteURL: remoteURL, TargetBranch: "--delete", BundleBytes: bundle1}); err == nil {
		t.Fatal("expected error for leading-dash branch name")
	}

	// 7. Reject invalid ExpectedHeadSHA.
	if _, err := p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:            repo,
		RemoteURL:       remoteURL,
		BaseBranch:      "main",
		TargetBranch:    "overseer/42",
		ExpectedHeadSHA: "not-a-sha",
		BundleBytes:     bundle1,
	}); err == nil {
		t.Fatal("expected error for non-hex ExpectedHeadSHA")
	}

	// 8. Reject disjoint root-commit (orphan) bundle.
	orphanDir := filepath.Join(t.TempDir(), "orphan")
	mustGit(t, filepath.Dir(orphanDir), "init", "-b", "main", orphanDir)
	if err := os.WriteFile(filepath.Join(orphanDir, "evil.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, orphanDir, "add", "evil.txt")
	mustGit(t, orphanDir, "commit", "-m", "orphan")
	orphanBundle := makeBundle(t, orphanDir, "HEAD")
	if _, err := p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:         repo,
		RemoteURL:    remoteURL,
		BaseBranch:   "main",
		TargetBranch: "overseer/orphan",
		BundleBytes:  orphanBundle,
	}); err == nil {
		t.Fatal("expected error for disjoint root-commit bundle")
	}
}

func TestPushBundleRemoteURLValidationAndHelpers(t *testing.T) {
	repo := domain.RepoRef{Owner: "acme", Name: "widgets"} // default host github.com
	p, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	pFork, err := New(Options{UseFork: true, ForkOwner: "botfork"})
	if err != nil {
		t.Fatalf("New fork: %v", err)
	}
	pFile, err := New(Options{})
	if err != nil {
		t.Fatalf("New file: %v", err)
	}
	pFile.allowFileRemote = true

	valid := []struct {
		prov *Provider
		url  string
	}{
		{p, "https://github.com/acme/widgets"},
		{p, "https://github.com/acme/widgets.git"},
		{p, "https://GITHUB.COM/Acme/Widgets.git"},
		{pFork, "https://github.com/botfork/widgets.git"},
		{pFork, "https://github.com/botfork/widgets"},
		{pFork, "https://github.com/acme/widgets.git"},
		{pFile, "file:///tmp/repo.git"},
	}
	for _, tc := range valid {
		if err := tc.prov.validateRemoteURL(tc.url, repo); err != nil {
			t.Errorf("expected %q to be valid, got %v", tc.url, err)
		}
	}

	invalid := []struct {
		prov *Provider
		url  string
	}{
		{p, ""},
		{p, "--upload-pack=evil"},
		{p, "http://github.com/acme/widgets.git"},
		{p, "file:///tmp/repo.git"},
		{p, "ssh://git@github.com/acme/widgets.git"},
		{p, "https://user:pass@github.com/acme/widgets.git"},
		{p, "https://token@github.com/acme/widgets.git"},
		{p, "https://evil.com/acme/widgets.git"},
		{p, "https://github.com/other/widgets.git"},
		{p, "https://github.com/acme/other.git"},
		{p, "https://github.com/botfork/widgets.git"}, // useFork=false
		{p, "https://github.com/acme/widgets.git?foo=bar"},
		{p, "https://github.com/acme/widgets.git#frag"},
		{p, "https://github.com/acme/widgets/extra"},
		{pFile, "file://evil.com/tmp/repo.git"},
		{pFile, "file://user@localhost/tmp/repo.git"},
	}
	for _, tc := range invalid {
		if err := tc.prov.validateRemoteURL(tc.url, repo); err == nil {
			t.Errorf("expected %q to be rejected", tc.url)
		}
	}

	// isHTTPRemote accepts https only.
	if !isHTTPRemote("https://github.com/acme/widgets.git") {
		t.Error("expected https to be accepted by isHTTPRemote")
	}
	if isHTTPRemote("http://github.com/acme/widgets.git") || isHTTPRemote("file:///tmp/r.git") {
		t.Error("expected http and file to be rejected by isHTTPRemote")
	}

	// baseGitEnv strips ambient GIT_*, SSH_ASKPASS, OVERSEER_GIT_TOKEN.
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.sshCommand=evil'")
	t.Setenv("GIT_ASKPASS", "/tmp/evil")
	t.Setenv("SSH_ASKPASS", "/tmp/evil")
	t.Setenv("OVERSEER_GIT_TOKEN", "secret")
	env := baseGitEnv()
	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if _, ok := envMap["GIT_CONFIG_PARAMETERS"]; ok {
		t.Error("expected GIT_CONFIG_PARAMETERS to be stripped")
	}
	if _, ok := envMap["GIT_ASKPASS"]; ok {
		t.Error("expected GIT_ASKPASS to be stripped")
	}
	if _, ok := envMap["SSH_ASKPASS"]; ok {
		t.Error("expected SSH_ASKPASS to be stripped")
	}
	if _, ok := envMap["OVERSEER_GIT_TOKEN"]; ok {
		t.Error("expected OVERSEER_GIT_TOKEN to be stripped")
	}
	if envMap["GIT_CONFIG_NOSYSTEM"] != "1" || envMap["GIT_CONFIG_GLOBAL"] != "/dev/null" || envMap["GIT_TERMINAL_PROMPT"] != "0" {
		t.Errorf("unexpected hardened git env: %v", envMap)
	}

	// runGit splits stdout and stderr.
	stdout, stderr, err := runGit(context.Background(), "", env, "rev-parse", "--verify", "refs/heads/nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent ref")
	}
	if stdout != "" {
		t.Errorf("expected empty stdout on rev-parse error, got %q", stdout)
	}
	if stderr == "" {
		t.Error("expected non-empty stderr on rev-parse error")
	}

	// parseLSRemoteSHA requires exact ref and valid 40/64-char hex SHA.
	sha40 := strings.Repeat("a", 40)
	sha64 := strings.Repeat("b", 64)
	if got := parseLSRemoteSHA(sha40+"\trefs/heads/main\n", "refs/heads/main"); got != sha40 {
		t.Errorf("expected sha40, got %q", got)
	}
	if got := parseLSRemoteSHA(sha64+"\trefs/heads/main\n", "refs/heads/main"); got != sha64 {
		t.Errorf("expected sha64, got %q", got)
	}
	if got := parseLSRemoteSHA(sha40+"\trefs/heads/other\n", "refs/heads/main"); got != "" {
		t.Errorf("expected empty for mismatched ref, got %q", got)
	}
	if got := parseLSRemoteSHA("notasha\trefs/heads/main\n", "refs/heads/main"); got != "" {
		t.Errorf("expected empty for invalid SHA, got %q", got)
	}
	if got := parseLSRemoteSHA(sha40+"\trefs/heads/main\textra\n", "refs/heads/main"); got != "" {
		t.Errorf("expected empty for extra fields, got %q", got)
	}

	// isPushConflict needles.
	for _, s := range []string{"stale info", "non-fast-forward", "fetch first", "cannot lock ref", "already exists", "atomic push failed"} {
		if !isPushConflict("error: " + s) {
			t.Errorf("expected %q to be treated as conflict", s)
		}
	}
	for _, s := range []string{"error: failed to push some refs to 'origin'", " ! [rejected] main -> main (pre-receive hook declined)"} {
		if isPushConflict(s) {
			t.Errorf("expected %q NOT to be treated as conflict", s)
		}
	}

	// Create-only push fails when file:// is disabled.
	if _, err := p.PushBundle(context.Background(), vcs.PushBundleReq{
		Repo:         repo,
		RemoteURL:    "file:///tmp/does-not-matter",
		BaseBranch:   "main",
		TargetBranch: "overseer/1",
		BundleBytes:  []byte("dummy"),
	}); err == nil {
		t.Fatal("expected file:// remote to be rejected when allowFileRemote is false")
	}
}
