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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

const (
	defaultWorkspace            = "/workspace"
	overseerDirName             = ".overseer"
	promptFileName              = "prompt.md"
	outputFileName              = "output.json"
	resultFileName              = "result.json"
	postedFileName              = ".posted"
	inProgressFileName          = "in-progress"
	runLogFileName              = "run.log"
	bundleFileName              = "changes.bundle"
	maxLogTailBytes             = 64 << 10
	maxOutputBytes              = 2 << 20 // 2 MiB
	defaultMaxBundleBytes       = 20 << 20
	defaultRetryAttempts        = 5
	defaultRetryBaseDelay       = 500 * time.Millisecond
	defaultGracePeriod          = 10 * time.Second
	defaultInterruptGracePeriod = 5 * time.Second
	defaultKillWaitTimeout      = 5 * time.Second
	defaultPostTimeout          = 2 * time.Minute
	interruptPostTimeout        = 5 * time.Second
)

type config struct {
	TurnID         string
	CallbackURL    string
	TurnToken      string
	Workspace      string
	HTTPClient     *http.Client
	RetryAttempts  int
	RetryBaseDelay time.Duration
	GracePeriod    time.Duration
	MaxBundleBytes int64
}

func configFromEnv() config {
	ws := os.Getenv("OVERSEER_WORKSPACE")
	if ws == "" {
		ws = defaultWorkspace
	}
	return config{
		TurnID:         os.Getenv("OVERSEER_TURN_ID"),
		CallbackURL:    os.Getenv("OVERSEER_CALLBACK_URL"),
		TurnToken:      os.Getenv("OVERSEER_TURN_TOKEN"),
		Workspace:      ws,
		HTTPClient:     &http.Client{Timeout: 60 * time.Second},
		RetryAttempts:  defaultRetryAttempts,
		RetryBaseDelay: defaultRetryBaseDelay,
		GracePeriod:    defaultGracePeriod,
		MaxBundleBytes: defaultMaxBundleBytes,
	}
}

func (c *config) applyDefaults() {
	if c.Workspace == "" {
		c.Workspace = defaultWorkspace
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	if c.RetryAttempts <= 0 {
		c.RetryAttempts = defaultRetryAttempts
	}
	if c.RetryBaseDelay <= 0 {
		c.RetryBaseDelay = defaultRetryBaseDelay
	}
	if c.GracePeriod <= 0 {
		c.GracePeriod = defaultGracePeriod
	}
	if c.MaxBundleBytes <= 0 {
		c.MaxBundleBytes = defaultMaxBundleBytes
	}
}

func run(ctx context.Context, cfg config) error {
	cfg.applyDefaults()
	if cfg.TurnID == "" {
		return errors.New("OVERSEER_TURN_ID is required")
	}
	if cfg.CallbackURL == "" {
		return errors.New("OVERSEER_CALLBACK_URL is required")
	}

	overseerDir := filepath.Join(cfg.Workspace, overseerDirName)
	promptPath := filepath.Join(overseerDir, promptFileName)
	outputPath := filepath.Join(overseerDir, outputFileName)

	// Open .overseer before launching the agent using os.OpenRoot so subsequent
	// reads/writes stay confined to the original directory without escaping via symlinks.
	root, err := openOverseerRoot(overseerDir)
	if err != nil {
		return err
	}
	defer root.Close()

	postAndMark := func(data []byte) error {
		timeout := defaultPostTimeout
		if ctx.Err() != nil {
			timeout = interruptPostTimeout
		}
		postCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		if err := postResult(postCtx, cfg, data); err != nil {
			return fmt.Errorf("post result: %w", err)
		}
		if err := atomicWriteFileInRoot(root, postedFileName, []byte("ok\n"), 0o644); err != nil {
			return fmt.Errorf("write %s marker: %w", postedFileName, err)
		}
		return nil
	}

	writeAndFinish := func(res domain.ResultPayload) error {
		data, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal result: %w", err)
		}
		if err := atomicWriteFileInRoot(root, resultFileName, data, 0o644); err != nil {
			return fmt.Errorf("write result.json: %w", err)
		}
		_ = root.Remove(inProgressFileName)
		return postAndMark(data)
	}

	// 2. Run-once guard: if result.json already holds a terminal state for this turn,
	// exit 0 when .posted exists, or re-POST the existing result if it was not yet posted.
	if rawResult, ok := readTerminalResult(root, cfg.TurnID); ok {
		if hasPostedMarker(root) {
			return nil
		}
		return postAndMark(rawResult)
	}

	// 3. Exclusively create in-progress marker; if it already exists without a terminal
	// result.json, do not re-run the agent.
	inProgFile, err := root.OpenFile(inProgressFileName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return writeAndFinish(domain.ResultPayload{
				TurnID:   cfg.TurnID,
				State:    domain.TurnFailed,
				ExitCode: 1,
				Error:    "previous execution interrupted before completion",
			})
		}
		return fmt.Errorf("create in-progress marker: %w", err)
	}
	marker := fmt.Sprintf("turn_id=%s\nstarted_at=%s\n", cfg.TurnID, time.Now().UTC().Format(time.RFC3339Nano))
	_, writeErr := inProgFile.WriteString(marker)
	syncErr := inProgFile.Sync()
	closeErr := inProgFile.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("write in-progress marker: %w", err)
	}
	// Clear any stale .posted marker from an earlier turn in a reused workspace.
	_ = root.Remove(postedFileName)

	// 4. Fetch PromptPayload and write prompt.md.
	payload, err := fetchPrompt(ctx, cfg)
	if err != nil {
		return fmt.Errorf("fetch prompt: %w", err)
	}
	if err := atomicWriteFileInRoot(root, promptFileName, []byte(payload.Prompt), 0o644); err != nil {
		return fmt.Errorf("write prompt.md: %w", err)
	}

	result := domain.ResultPayload{
		TurnID: cfg.TurnID,
		State:  domain.TurnFailed,
	}

	finish := func() error {
		return writeAndFinish(result)
	}

	// 5. Git refresh & checkout, plus optional commit identity.
	bundleBaseSHA, err := gitRefresh(ctx, cfg.Workspace, payload)
	if err != nil {
		result.ExitCode = 1
		result.Error = fmt.Sprintf("git refresh: %v", err)
		return finish()
	}
	if err := configureGitIdentity(ctx, cfg.Workspace, payload.GitUserName, payload.GitUserEmail); err != nil {
		result.ExitCode = 1
		result.Error = fmt.Sprintf("configure git identity: %v", err)
		return finish()
	}

	// 6. Run agent with wall-clock timeout in its own process group.
	if len(payload.AgentCommand) == 0 {
		result.ExitCode = 1
		result.Error = "agent_command is empty"
		return finish()
	}
	if err := runAgent(ctx, cfg, root, payload, promptPath, outputPath, &result); err != nil {
		result.ExitCode = 1
		result.Error = err.Error()
		return finish()
	}

	// Record current HEAD SHA if we're in a git repo.
	if curHead, err := gitOutput(ctx, cfg.Workspace, "rev-parse", "HEAD"); err == nil {
		result.HeadSHA = curHead
		// 7. Export git bundle on clean read_write turns when HEAD moved.
		if payload.Access == domain.AccessReadWrite &&
			result.State == domain.TurnSucceeded &&
			bundleBaseSHA != "" &&
			curHead != bundleBaseSHA {
			if err := exportBundle(ctx, cfg.Workspace, bundleBaseSHA, cfg.MaxBundleBytes, &result); err != nil {
				result.State = domain.TurnFailed
				result.Error = err.Error()
			}
		}
	}

	// 8. Read output.json if present (regular file only, bounded size, no symlink/FIFO escape).
	if rawOut, err := readOutputJSON(root); err == nil {
		trimmed := bytes.TrimSpace(rawOut)
		if len(trimmed) > 0 {
			if json.Valid(trimmed) {
				result.OutputJSON = json.RawMessage(trimmed)
			} else {
				result.Error = appendErr(result.Error, "output.json is not valid JSON")
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		result.Error = appendErr(result.Error, fmt.Sprintf("read output.json: %v", err))
	}

	// 9 & 10. Atomically write result.json and POST with retries.
	return finish()
}

func openOverseerRoot(overseerDir string) (*os.Root, error) {
	fi, err := os.Lstat(overseerDir)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, fmt.Errorf("%s must be a regular directory", overseerDir)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(overseerDir, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", overseerDir, err)
		}
	} else {
		return nil, fmt.Errorf("stat %s: %w", overseerDir, err)
	}
	root, err := os.OpenRoot(overseerDir)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", overseerDir, err)
	}
	return root, nil
}

func readTerminalResult(root *os.Root, turnID string) ([]byte, bool) {
	f, err := root.OpenFile(resultFileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, false
	}
	var res domain.ResultPayload
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, false
	}
	if res.TurnID != turnID || !res.State.IsTerminal() {
		return nil, false
	}
	return data, true
}

func hasPostedMarker(root *os.Root) bool {
	f, err := root.OpenFile(postedFileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	return err == nil && fi.Mode().IsRegular()
}

func readOutputJSON(root *os.Root) ([]byte, error) {
	f, err := root.OpenFile(outputFileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file (mode %s)", fi.Mode())
	}
	if fi.Size() > maxOutputBytes {
		return nil, fmt.Errorf("size %d exceeds limit %d bytes", fi.Size(), maxOutputBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxOutputBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxOutputBytes {
		return nil, fmt.Errorf("exceeds limit %d bytes", maxOutputBytes)
	}
	return data, nil
}

func fetchPrompt(ctx context.Context, cfg config) (domain.PromptPayload, error) {
	endpoint := strings.TrimRight(cfg.CallbackURL, "/") + "/v1/turns/" + url.PathEscape(cfg.TurnID) + "/prompt"
	var payload domain.PromptPayload
	err := doWithRetry(ctx, cfg, http.MethodGet, endpoint, func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	}, func(resp *http.Response) error {
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			return fmt.Errorf("decode prompt payload: %w", err)
		}
		return nil
	})
	if err != nil {
		return domain.PromptPayload{}, err
	}
	return payload, nil
}

func postResult(ctx context.Context, cfg config, body []byte) error {
	endpoint := strings.TrimRight(cfg.CallbackURL, "/") + "/v1/turns/" + url.PathEscape(cfg.TurnID) + "/result"
	return doWithRetry(ctx, cfg, http.MethodPost, endpoint, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}, nil)
}

func doWithRetry(
	ctx context.Context,
	cfg config,
	method, endpoint string,
	makeReq func(context.Context) (*http.Request, error),
	onOK func(*http.Response) error,
) error {
	var lastErr error
	delay := cfg.RetryBaseDelay
	for attempt := 0; attempt < cfg.RetryAttempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			delay *= 2
		}

		req, err := makeReq(ctx)
		if err != nil {
			return err
		}
		if cfg.TurnToken != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.TurnToken)
		}

		resp, err := cfg.HTTPClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var okErr error
			if onOK != nil {
				okErr = onOK(resp)
			} else {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			}
			resp.Body.Close()
			return okErr
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()

		lastErr = fmt.Errorf("%s %s returned %d: %s", method, endpoint, resp.StatusCode, strings.TrimSpace(string(respBody)))
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return lastErr
		}
	}
	return lastErr
}

func validateBranchName(name string) error {
	if name == "" {
		return errors.New("branch name is empty")
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, "+") {
		return fmt.Errorf("invalid branch name %q: must not start with '-' or '+'", name)
	}
	if strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return fmt.Errorf("invalid branch name %q: contains forbidden sequence", name)
	}
	for _, r := range name {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("invalid branch name %q: contains whitespace or control character", name)
		}
	}
	return nil
}

func gitRefresh(ctx context.Context, workspace string, payload domain.PromptPayload) (string, error) {
	if payload.BaseBranch == "" && payload.HeadBranch == "" {
		return "", nil
	}
	workBranch := payload.WorkBranch
	if workBranch == "" {
		workBranch = "overseer/" + payload.TurnID
	}
	if err := validateBranchName(workBranch); err != nil {
		return "", fmt.Errorf("work branch: %w", err)
	}

	if payload.BaseBranch != "" {
		if err := validateBranchName(payload.BaseBranch); err != nil {
			return "", fmt.Errorf("base branch: %w", err)
		}
		if _, err := gitOutput(ctx, workspace, "fetch", "--no-tags", "--", "origin", "refs/heads/"+payload.BaseBranch); err != nil {
			return "", fmt.Errorf("fetch base %q: %w", payload.BaseBranch, err)
		}
	}

	if payload.HeadBranch != "" {
		if err := validateBranchName(payload.HeadBranch); err != nil {
			return "", fmt.Errorf("head branch: %w", err)
		}
		remote := "origin"
		if payload.HeadRepoCloneURL != "" {
			if !strings.HasPrefix(payload.HeadRepoCloneURL, "https://") && !strings.HasPrefix(payload.HeadRepoCloneURL, "http://") {
				return "", fmt.Errorf("invalid head_repo_clone_url %q: must start with https:// or http://", payload.HeadRepoCloneURL)
			}
			remote = payload.HeadRepoCloneURL
		}
		if _, err := gitOutput(ctx, workspace, "fetch", "--no-tags", "--", remote, "refs/heads/"+payload.HeadBranch); err != nil {
			return "", fmt.Errorf("fetch head %q from %q: %w", payload.HeadBranch, remote, err)
		}
		fetchedSHA, err := gitOutput(ctx, workspace, "rev-parse", "FETCH_HEAD")
		if err != nil {
			return "", fmt.Errorf("rev-parse FETCH_HEAD: %w", err)
		}
		if payload.ExpectedHeadSHA != "" && fetchedSHA != payload.ExpectedHeadSHA {
			return "", fmt.Errorf("head branch %q diverged: fetched %s, expected %s", payload.HeadBranch, fetchedSHA, payload.ExpectedHeadSHA)
		}
		if _, err := gitOutput(ctx, workspace, "checkout", "-B", workBranch, "FETCH_HEAD"); err != nil {
			return "", fmt.Errorf("checkout %q: %w", workBranch, err)
		}
		return fetchedSHA, nil
	}

	if _, err := gitOutput(ctx, workspace, "checkout", "-B", workBranch, "FETCH_HEAD"); err != nil {
		return "", fmt.Errorf("checkout %q: %w", workBranch, err)
	}
	return gitOutput(ctx, workspace, "rev-parse", "HEAD")
}

func exportBundle(ctx context.Context, workspace, baseSHA string, maxBytes int64, result *domain.ResultPayload) error {
	tmpDir, err := os.MkdirTemp("", "overseer-bundle-*")
	if err != nil {
		return fmt.Errorf("create bundle temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	bundlePath := filepath.Join(tmpDir, bundleFileName)

	revRange := baseSHA + "..HEAD"
	if _, err := gitOutput(ctx, workspace, "bundle", "create", bundlePath, revRange); err != nil {
		return fmt.Errorf("git bundle create %s: %w", revRange, err)
	}
	info, err := os.Stat(bundlePath)
	if err != nil {
		return fmt.Errorf("stat bundle: %w", err)
	}
	if info.Size() > maxBytes {
		return fmt.Errorf("git bundle size %d exceeds limit %d bytes", info.Size(), maxBytes)
	}
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		return fmt.Errorf("read bundle: %w", err)
	}
	result.HasChanges = true
	result.BundleBase64 = base64.StdEncoding.EncodeToString(data)
	result.BundleBaseSHA = baseSHA
	return nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = buildGitEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func runAgent(
	ctx context.Context,
	cfg config,
	root *os.Root,
	payload domain.PromptPayload,
	promptPath, outputPath string,
	result *domain.ResultPayload,
) error {
	logFile, err := root.OpenFile(runLogFileName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return fmt.Errorf("open run.log: %w", err)
	}
	defer logFile.Close()

	tail := newTailBuffer(maxLogTailBytes)
	mw := io.MultiWriter(logFile, tail)

	cmd := exec.Command(payload.AgentCommand[0], payload.AgentCommand[1:]...)
	cmd.Dir = cfg.Workspace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = buildAgentEnv(os.Environ(), promptPath, outputPath, payload.GitUserName, payload.GitUserEmail)
	cmd.Stdout = mw
	cmd.Stderr = mw

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start agent command: %w", err)
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()

	var (
		timeoutCh <-chan time.Time
		timer     *time.Timer
	)
	if payload.TimeoutSeconds > 0 {
		timer = time.NewTimer(time.Duration(payload.TimeoutSeconds) * time.Second)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	var (
		waitErr     error
		timedOut    bool
		interrupted bool
	)
	select {
	case waitErr = <-doneCh:
	case <-timeoutCh:
		timedOut = true
		waitErr = terminateProcessGroup(cmd.Process.Pid, cfg.GracePeriod, doneCh)
	case <-ctx.Done():
		interrupted = true
		grace := min(cfg.GracePeriod, defaultInterruptGracePeriod)
		waitErr = terminateProcessGroup(cmd.Process.Pid, grace, doneCh)
	}

	result.DurationMS = time.Since(start).Milliseconds()
	result.LogTail = tail.String()

	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
			if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				result.Signal = ws.Signal().String()
			}
		} else {
			result.ExitCode = -1
			result.Error = appendErr(result.Error, waitErr.Error())
		}
	}

	switch {
	case timedOut:
		result.State = domain.TurnTimedOut
		result.Error = appendErr(result.Error, fmt.Sprintf("agent timed out after %ds", payload.TimeoutSeconds))
	case interrupted:
		result.State = domain.TurnInterrupted
		result.Error = appendErr(result.Error, "agent interrupted by signal")
	case waitErr == nil:
		result.State = domain.TurnSucceeded
	default:
		result.State = domain.TurnFailed
	}
	return nil
}

func terminateProcessGroup(pid int, grace time.Duration, doneCh <-chan error) error {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	var err error
	select {
	case err = <-doneCh:
	case <-timer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		killTimer := time.NewTimer(defaultKillWaitTimeout)
		defer killTimer.Stop()
		select {
		case err = <-doneCh:
		case <-killTimer.C:
			err = fmt.Errorf("process group %d did not exit after SIGKILL", pid)
		}
	}
	// Follow-up SIGKILL to clean up any lingering grandchildren in the process group.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return err
}

func buildGitEnv(base []string) []string {
	env := make([]string, 0, len(base)+3)
	for _, kv := range base {
		if strings.HasPrefix(kv, "OVERSEER_TURN_TOKEN=") ||
			strings.HasPrefix(kv, "GIT_TERMINAL_PROMPT=") ||
			strings.HasPrefix(kv, "GIT_CONFIG_NOSYSTEM=") ||
			strings.HasPrefix(kv, "GIT_CONFIG_GLOBAL=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
	return env
}

func configureGitIdentity(ctx context.Context, workspace, name, email string) error {
	if strings.ContainsAny(name, "\r\n\x00") || strings.ContainsAny(email, "\r\n\x00") {
		return errors.New("git identity must not contain control characters")
	}
	name = strings.TrimSpace(name)
	email = strings.TrimSpace(email)
	if name == "" && email == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(workspace, ".git")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if name != "" {
		if _, err := gitOutput(ctx, workspace, "config", "--local", "--", "user.name", name); err != nil {
			return err
		}
	}
	if email != "" {
		if _, err := gitOutput(ctx, workspace, "config", "--local", "--", "user.email", email); err != nil {
			return err
		}
	}
	return nil
}

func buildAgentEnv(base []string, promptPath, outputPath, gitUserName, gitUserEmail string) []string {
	replyPath := filepath.Join(filepath.Dir(outputPath), "agent-reply.txt")
	gitUserName = strings.TrimSpace(gitUserName)
	gitUserEmail = strings.TrimSpace(gitUserEmail)
	env := make([]string, 0, len(base)+8)
	for _, kv := range base {
		// Strip OVERSEER_TURN_TOKEN and other control-plane env vars before execing the agent.
		// Note: the Task.Spec.Env fallback token only isolates across sandboxes/pods (not
		// against a compromised agent in the same sandbox or AX GetTask readers) until
		// Substrate actorJwt is wired.
		if strings.HasPrefix(kv, "OVERSEER_TURN_TOKEN=") ||
			strings.HasPrefix(kv, "OVERSEER_CALLBACK_URL=") ||
			strings.HasPrefix(kv, "OVERSEER_TURN_ID=") ||
			strings.HasPrefix(kv, "OVERSEER_PROMPT_FILE=") ||
			strings.HasPrefix(kv, "OVERSEER_OUTPUT_FILE=") ||
			strings.HasPrefix(kv, "AX_METADATA_URL=") ||
			strings.HasPrefix(kv, "AX_TASK_YAML=") ||
			strings.HasPrefix(kv, "AX_GOAL_FILE=") ||
			strings.HasPrefix(kv, "AX_OUTPUT_FILE=") {
			continue
		}
		if gitUserName != "" && (strings.HasPrefix(kv, "GIT_AUTHOR_NAME=") || strings.HasPrefix(kv, "GIT_COMMITTER_NAME=")) {
			continue
		}
		if gitUserEmail != "" && (strings.HasPrefix(kv, "GIT_AUTHOR_EMAIL=") || strings.HasPrefix(kv, "GIT_COMMITTER_EMAIL=")) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"OVERSEER_PROMPT_FILE="+promptPath,
		"OVERSEER_OUTPUT_FILE="+outputPath,
		// Standard env vars expected by ghcr.io/agentexecutor/agy-cli's /usr/local/bin/ax-launcher.
		"AX_GOAL_FILE="+promptPath,
		"AX_OUTPUT_FILE="+replyPath,
	)
	if gitUserName != "" {
		env = append(env, "GIT_AUTHOR_NAME="+gitUserName, "GIT_COMMITTER_NAME="+gitUserName)
	}
	if gitUserEmail != "" {
		env = append(env, "GIT_AUTHOR_EMAIL="+gitUserEmail, "GIT_COMMITTER_EMAIL="+gitUserEmail)
	}
	return env
}

func atomicWriteFileInRoot(root *os.Root, name string, data []byte, perm os.FileMode) error {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmpName := "." + name + ".tmp-" + hex.EncodeToString(suffix[:])
	tmp, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpName, name); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func appendErr(existing, msg string) string {
	if existing == "" {
		return msg
	}
	return existing + "; " + msg
}

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	overflow := len(b.buf) + len(p) - b.max
	if overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
