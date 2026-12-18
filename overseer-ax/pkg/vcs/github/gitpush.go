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
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
)

const askpassScript = `#!/bin/sh
case "$1" in
  *Username*|*username*) printf '%s\n' "x-access-token" ;;
  *) printf '%s\n' "$OVERSEER_GIT_TOKEN" ;;
esac
`

// PushBundle verifies a git bundle exported from an unprivileged sandbox in a
// temporary bare repository and pushes HEAD to req.TargetBranch using a
// compare-and-swap lease against req.ExpectedHeadSHA.
//
// Authentication tokens are never placed in the remote URL or command-line
// arguments; they are passed via a 0700 temporary GIT_ASKPASS script reading
// OVERSEER_GIT_TOKEN from the subprocess environment.
func (p *Provider) PushBundle(ctx context.Context, req vcs.PushBundleReq) (string, error) {
	if err := validateBranchName(req.TargetBranch); err != nil {
		return "", fmt.Errorf("github push: invalid target branch: %w", err)
	}
	if req.BaseBranch != "" {
		if err := validateBranchName(req.BaseBranch); err != nil {
			return "", fmt.Errorf("github push: invalid base branch: %w", err)
		}
	}
	if req.ExpectedHeadSHA != "" && !isValidHexSHA(req.ExpectedHeadSHA) {
		return "", fmt.Errorf("github push: invalid expected head SHA %q", req.ExpectedHeadSHA)
	}
	if len(req.BundleBytes) == 0 {
		return "", errors.New("github push: empty bundle")
	}

	remoteURL := req.RemoteURL
	if remoteURL == "" {
		targetRepo := req.Repo
		if p.useFork {
			targetRepo.Owner = p.forkOwner
		}
		remoteURL = p.CloneURL(targetRepo)
	}
	if err := p.validateRemoteURL(remoteURL, req.Repo); err != nil {
		return "", err
	}

	tmpDir, err := os.MkdirTemp("", "overseer-push-*")
	if err != nil {
		return "", fmt.Errorf("github push: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	bundlePath := filepath.Join(tmpDir, "changes.bundle")
	if err := os.WriteFile(bundlePath, req.BundleBytes, 0o600); err != nil {
		return "", fmt.Errorf("github push: write bundle: %w", err)
	}

	localEnv := baseGitEnv()
	authEnv := localEnv
	var token string
	if p.tokenSource != nil && isHTTPRemote(remoteURL) {
		token, err = p.tokenSource.Token(ctx)
		if err != nil {
			return "", fmt.Errorf("github push: obtain token: %w", err)
		}
		askpassPath := filepath.Join(tmpDir, "askpass.sh")
		if err := os.WriteFile(askpassPath, []byte(askpassScript), 0o700); err != nil {
			return "", fmt.Errorf("github push: write askpass helper: %w", err)
		}
		authEnv = append(append([]string(nil), localEnv...),
			"GIT_ASKPASS="+askpassPath,
			"OVERSEER_GIT_TOKEN="+token,
		)
	}

	isFile := p.allowFileRemote && isFileRemote(remoteURL)
	repoDir := filepath.Join(tmpDir, "repo.git")
	runLocal := func(args ...string) (string, string, error) {
		return runGit(ctx, repoDir, localEnv, args...)
	}
	runRemote := func(args ...string) (string, string, error) {
		if isFile {
			args = append([]string{"-c", "protocol.file.allow=always"}, args...)
		}
		return runGit(ctx, repoDir, authEnv, args...)
	}

	if stdout, stderr, err := runGit(ctx, "", localEnv, "init", "--bare", "--", repoDir); err != nil {
		return "", fmt.Errorf("github push: git init: %s: %w", formatGitOutput(stdout, stderr, token), err)
	}
	if stdout, stderr, err := runLocal("remote", "add", "origin", "--", remoteURL); err != nil {
		return "", fmt.Errorf("github push: git remote add: %s: %w", formatGitOutput(stdout, stderr, token), err)
	}

	var ancestorRefs []string
	if req.BaseBranch != "" {
		upstreamURL := p.CloneURL(req.Repo)
		if !isFile && !sameRemoteURL(remoteURL, upstreamURL) {
			if stdout, stderr, err := runLocal("remote", "add", "upstream", "--", upstreamURL); err != nil {
				return "", fmt.Errorf("github push: git remote add upstream: %s: %w", formatGitOutput(stdout, stderr, token), err)
			}
			upstreamRef := "refs/remotes/upstream/" + req.BaseBranch
			refspec := fmt.Sprintf("refs/heads/%s:%s", req.BaseBranch, upstreamRef)
			if stdout, stderr, err := runGit(ctx, repoDir, authEnv, "fetch", "--no-tags", "upstream", "--", refspec); err != nil {
				return "", fmt.Errorf("github push: fetch upstream base branch %q: %s: %w", req.BaseBranch, formatGitOutput(stdout, stderr, token), err)
			}
			ancestorRefs = append(ancestorRefs, upstreamRef)
		} else {
			originBaseRef := "refs/remotes/origin/" + req.BaseBranch
			refspec := fmt.Sprintf("refs/heads/%s:%s", req.BaseBranch, originBaseRef)
			if stdout, stderr, err := runRemote("fetch", "--no-tags", "origin", "--", refspec); err != nil {
				return "", fmt.Errorf("github push: fetch base branch %q: %s: %w", req.BaseBranch, formatGitOutput(stdout, stderr, token), err)
			}
			ancestorRefs = append(ancestorRefs, originBaseRef)
		}
	}

	targetRef := "refs/heads/" + req.TargetBranch
	lsOut, lsErrOut, lsErr := runRemote("ls-remote", "--refs", "origin", "--", targetRef)
	if lsErr != nil {
		return "", fmt.Errorf("github push: ls-remote: %s: %w", formatGitOutput(lsOut, lsErrOut, token), lsErr)
	}
	remoteSHA := parseLSRemoteSHA(lsOut, targetRef)

	if remoteSHA != "" {
		targetRemoteRef := "refs/remotes/origin/" + req.TargetBranch
		refspec := fmt.Sprintf("%s:%s", targetRef, targetRemoteRef)
		if stdout, stderr, err := runRemote("fetch", "--no-tags", "origin", "--", refspec); err != nil {
			return "", fmt.Errorf("github push: fetch target branch %q: %s: %w", req.TargetBranch, formatGitOutput(stdout, stderr, token), err)
		}
		ancestorRefs = append(ancestorRefs, targetRemoteRef)
	}

	if stdout, stderr, err := runLocal("bundle", "verify", "--", bundlePath); err != nil {
		// If the bundle itself is structurally valid (list-heads succeeds) and
		// verification only failed because the remote branch moved away from
		// ExpectedHeadSHA (e.g., via a concurrent force-push), surface ErrConflict.
		if req.ExpectedHeadSHA != "" && remoteSHA != req.ExpectedHeadSHA {
			if _, _, lhErr := runLocal("bundle", "list-heads", "--", bundlePath); lhErr == nil {
				return "", fmt.Errorf("%w: target branch %q moved from %q to %q", vcs.ErrConflict, req.TargetBranch, req.ExpectedHeadSHA, remoteSHA)
			}
		}
		return "", fmt.Errorf("github push: verify bundle: %s: %w", formatGitOutput(stdout, stderr, token), err)
	}

	const incomingRef = "refs/overseer/incoming"
	if stdout, stderr, err := runLocal("-c", "protocol.file.allow=always", "-c", "fetch.fsckObjects=true", "fetch", "--no-tags", "--", bundlePath, "HEAD:"+incomingRef); err != nil {
		return "", fmt.Errorf("github push: fetch bundle HEAD: %s: %w", formatGitOutput(stdout, stderr, token), err)
	}
	shaOut, shaErrOut, err := runLocal("rev-parse", "--verify", incomingRef+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("github push: resolve bundle HEAD: %s: %w", formatGitOutput(shaOut, shaErrOut, token), err)
	}
	newHeadSHA := strings.TrimSpace(shaOut)
	if !isValidHexSHA(newHeadSHA) {
		return "", fmt.Errorf("github push: unexpected resolved commit SHA %q", newHeadSHA)
	}

	if len(ancestorRefs) == 0 {
		return "", errors.New("github push: cannot verify shared history without a base branch or existing target branch")
	}
	sharesHistory := false
	for _, ref := range ancestorRefs {
		if mbOut, _, mbErr := runLocal("merge-base", ref, newHeadSHA); mbErr == nil && isValidHexSHA(strings.TrimSpace(mbOut)) {
			sharesHistory = true
			break
		}
	}
	if !sharesHistory {
		return "", errors.New("github push: bundle does not share history with base or target branch")
	}

	if req.ExpectedHeadSHA == "" {
		if remoteSHA != "" {
			return "", fmt.Errorf("%w: target branch %q already exists at %s", vcs.ErrConflict, req.TargetBranch, remoteSHA)
		}
		lease := fmt.Sprintf("--force-with-lease=%s:", targetRef)
		pushOut, pushErrOut, err := runRemote("push", lease, "origin", "--", fmt.Sprintf("%s:%s", newHeadSHA, targetRef))
		if err != nil {
			clean := formatGitOutput(pushOut, pushErrOut, token)
			if isPushConflict(clean) {
				return "", fmt.Errorf("%w: %s", vcs.ErrConflict, clean)
			}
			return "", fmt.Errorf("github push: git push: %s: %w", clean, err)
		}
		return newHeadSHA, nil
	}

	if remoteSHA != req.ExpectedHeadSHA {
		return "", fmt.Errorf("%w: target branch %q is at %q, expected %q", vcs.ErrConflict, req.TargetBranch, remoteSHA, req.ExpectedHeadSHA)
	}
	lease := fmt.Sprintf("--force-with-lease=%s:%s", targetRef, req.ExpectedHeadSHA)
	pushOut, pushErrOut, err := runRemote("push", lease, "origin", "--", fmt.Sprintf("%s:%s", newHeadSHA, targetRef))
	if err != nil {
		clean := formatGitOutput(pushOut, pushErrOut, token)
		if isPushConflict(clean) {
			return "", fmt.Errorf("%w: %s", vcs.ErrConflict, clean)
		}
		return "", fmt.Errorf("github push: git push: %s: %w", clean, err)
	}
	return newHeadSHA, nil
}

func validateBranchName(branch string) error {
	if branch == "" {
		return errors.New("branch name is empty")
	}
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("branch name %q must not start with '-'", branch)
	}
	if strings.ContainsAny(branch, " \t\n\r~^:?*[\\") || strings.Contains(branch, "..") {
		return fmt.Errorf("branch name %q contains disallowed characters", branch)
	}
	return nil
}

func (p *Provider) validateRemoteURL(rawURL string, repo domain.RepoRef) error {
	if rawURL == "" || strings.HasPrefix(rawURL, "-") {
		return fmt.Errorf("github push: invalid remote URL %q", rawURL)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("github push: invalid remote URL %q: %w", rawURL, err)
	}
	if u.User != nil {
		return errors.New("github push: remote URL must not contain userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("github push: remote URL %q must not contain query or fragment", rawURL)
	}
	if strings.EqualFold(u.Scheme, "file") {
		if !p.allowFileRemote {
			return fmt.Errorf("github push: file:// remote URLs are not allowed (%q)", rawURL)
		}
		if (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) || u.Path == "" {
			return fmt.Errorf("github push: invalid file:// remote URL %q", rawURL)
		}
		return nil
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("github push: remote URL %q must use https://", rawURL)
	}
	if u.RawPath != "" {
		return fmt.Errorf("github push: remote URL %q must not contain escaped path segments", rawURL)
	}
	expectedHost := repo.Host
	if expectedHost == "" {
		expectedHost = "github.com"
	}
	if !strings.EqualFold(u.Host, expectedHost) {
		return fmt.Errorf("github push: remote URL host %q does not match expected host %q", u.Host, expectedHost)
	}
	if repo.Owner == "" || repo.Name == "" {
		return errors.New("github push: repo owner and name are required")
	}
	allowedPaths := []string{
		fmt.Sprintf("/%s/%s", repo.Owner, repo.Name),
		fmt.Sprintf("/%s/%s.git", repo.Owner, repo.Name),
	}
	if p.useFork && p.forkOwner != "" {
		allowedPaths = append(allowedPaths,
			fmt.Sprintf("/%s/%s", p.forkOwner, repo.Name),
			fmt.Sprintf("/%s/%s.git", p.forkOwner, repo.Name),
		)
	}
	for _, allowed := range allowedPaths {
		if strings.EqualFold(u.Path, allowed) {
			return nil
		}
	}
	return fmt.Errorf("github push: remote URL path %q does not match expected repository", u.Path)
}

func sameRemoteURL(a, b string) bool {
	na := strings.TrimSuffix(strings.ToLower(a), ".git")
	nb := strings.TrimSuffix(strings.ToLower(b), ".git")
	return na == nb
}

func isValidHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isHTTPRemote(rawURL string) bool {
	return strings.HasPrefix(strings.ToLower(rawURL), "https://")
}

func isFileRemote(rawURL string) bool {
	return strings.HasPrefix(strings.ToLower(rawURL), "file://")
}

func baseGitEnv() []string {
	orig := os.Environ()
	env := make([]string, 0, len(orig)+3)
	for _, kv := range orig {
		if strings.HasPrefix(kv, "GIT_") ||
			strings.HasPrefix(kv, "SSH_ASKPASS=") ||
			strings.HasPrefix(kv, "SSH_ASKPASS_REQUIRE=") ||
			strings.HasPrefix(kv, "OVERSEER_GIT_TOKEN=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
}

var baseGitArgs = []string{
	"-c", "protocol.allow=never",
	"-c", "protocol.https.allow=always",
	"-c", "http.followRedirects=false",
	"-c", "core.hooksPath=/dev/null",
	"-c", "credential.helper=",
}

func runGit(ctx context.Context, gitDir string, env []string, args ...string) (stdout, stderr string, err error) {
	fullArgs := make([]string, 0, 1+len(baseGitArgs)+len(args))
	if gitDir != "" {
		// Pass --git-dir explicitly so bare repos work when git's
		// safe.bareRepository=explicit is enabled.
		fullArgs = append(fullArgs, "--git-dir="+gitDir)
	}
	fullArgs = append(fullArgs, baseGitArgs...)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), err
}

func formatGitOutput(stdout, stderr, token string) string {
	var combined string
	switch {
	case stdout != "" && stderr != "":
		combined = stderr + "\n" + stdout
	case stderr != "":
		combined = stderr
	default:
		combined = stdout
	}
	return sanitizeOutput(combined, token)
}

func parseLSRemoteSHA(stdout, targetRef string) string {
	for _, line := range strings.Split(stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == targetRef && isValidHexSHA(fields[0]) {
			return fields[0]
		}
	}
	return ""
}

func isPushConflict(out string) bool {
	lower := strings.ToLower(out)
	for _, needle := range []string{
		"stale info",
		"non-fast-forward",
		"fetch first",
		"cannot lock ref",
		"already exists",
		"atomic push failed",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func sanitizeOutput(out, token string) string {
	if token == "" {
		return out
	}
	return strings.ReplaceAll(out, token, "[REDACTED]")
}
