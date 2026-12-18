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

package vcs

import (
	"context"
	"errors"
	"fmt"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

// Sentinel errors returned by Provider and GitPusher implementations so the
// engine can handle rate limits, missing items, and lease conflicts uniformly
// across forges.
var (
	ErrRateLimited  = errors.New("vcs: rate limited")
	ErrNotFound     = errors.New("vcs: not found")
	ErrTooLarge     = errors.New("vcs: response too large")
	ErrConflict     = errors.New("vcs: conflict or lease mismatch")
	ErrUnauthorized = errors.New("vcs: unauthorized")
)

// TokenSource supplies an auth token for a VCS provider.
// Implement this to swap between a static PAT and a GitHub App installation
// token (or any other short-lived credential) without changing the adapter.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// StaticTokenSource returns a fixed token (e.g. fine-grained PAT).
type StaticTokenSource struct {
	Value string
}

func (s StaticTokenSource) Token(_ context.Context) (string, error) {
	if s.Value == "" {
		return "", fmt.Errorf("%w: empty token", ErrUnauthorized)
	}
	return s.Value, nil
}

// ListFilter scopes ListIssues and ListProposals queries.
type ListFilter struct {
	State  string   // "open" | "closed" | "all" (default "open")
	Labels []string // match items carrying ANY of these labels (OR semantics)
	Author string   // optional author login filter
}

// ReviewSubmission submits a review on a proposal.
type ReviewSubmission struct {
	HeadSHA        string
	Verdict        domain.ReviewVerdict
	Summary        string
	InlineComments []domain.InlineCommentDraft
}

// CreateProposalReq describes a new PR / MR / CL to open.
type CreateProposalReq struct {
	Title      string
	Body       string
	BaseBranch string
	HeadBranch string
	Draft      bool
}

// PushBundleReq instructs GitPusher to unpack and push a git bundle exported
// from an unprivileged sandbox using a compare-and-swap lease against
// ExpectedHeadSHA (empty string means the branch must not yet exist).
type PushBundleReq struct {
	Repo            domain.RepoRef
	RemoteURL       string
	BaseBranch      string
	TargetBranch    string
	ExpectedHeadSHA string
	BundleBytes     []byte
}

// Provider is the forge-neutral VCS interface. Implementations encapsulate all
// forge SDK types (e.g. go-github), ETag caching, pagination, and API quirks.
type Provider interface {
	Name() string
	CloneURL(repo domain.RepoRef) string
	BotIdentity() string

	// Reads
	ListIssues(ctx context.Context, repo domain.RepoRef, filter ListFilter) ([]domain.Issue, error)
	GetIssue(ctx context.Context, repo domain.RepoRef, id domain.ItemID) (domain.Issue, error)
	ListProposals(ctx context.Context, repo domain.RepoRef, filter ListFilter) ([]domain.Proposal, error)
	GetProposal(ctx context.Context, repo domain.RepoRef, id domain.ItemID) (domain.Proposal, error)
	ListComments(ctx context.Context, repo domain.RepoRef, id domain.ItemID) ([]domain.Comment, error)
	GetChecks(ctx context.Context, repo domain.RepoRef, headSHA string) (domain.CheckSummary, error)
	GetDiff(ctx context.Context, repo domain.RepoRef, id domain.ItemID, maxBytes int) (string, error)

	// Writes (called ONLY by overseer-ax's OutputApplier and rule hooks)
	UpsertKeyedComment(ctx context.Context, repo domain.RepoRef, id domain.ItemID, key, body string) (domain.CommentID, error)
	PostComment(ctx context.Context, repo domain.RepoRef, id domain.ItemID, body string) (domain.CommentID, error)
	ReplyToComment(ctx context.Context, repo domain.RepoRef, id domain.ItemID, parent domain.CommentID, body string) (domain.CommentID, error)
	SubmitReview(ctx context.Context, repo domain.RepoRef, id domain.ItemID, rev ReviewSubmission) error
	CreateProposal(ctx context.Context, repo domain.RepoRef, req CreateProposalReq) (domain.Proposal, error)
	AddLabels(ctx context.Context, repo domain.RepoRef, id domain.ItemID, labels ...string) error
	RemoveLabels(ctx context.Context, repo domain.RepoRef, id domain.ItemID, labels ...string) error

	// Git push (used by overseer-ax to push a verified git bundle from the sandbox)
	PushBundle(ctx context.Context, req PushBundleReq) (newHeadSHA string, err error)
}
