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

package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// RepoRef identifies a repository in a forge-neutral way.
type RepoRef struct {
	Host  string `yaml:"host" json:"host"`   // e.g. "github.com"
	Owner string `yaml:"owner" json:"owner"` // e.g. "gke-labs"
	Name  string `yaml:"name" json:"name"`   // e.g. "my-repo"
}

func (r RepoRef) String() string {
	host := r.Host
	if host == "" {
		host = "github.com"
	}
	return fmt.Sprintf("%s/%s/%s", host, r.Owner, r.Name)
}

const (
	maxSlugLen       = 63
	slugHashHexLen   = 8
	slugMaxPrefixLen = maxSlugLen - 1 - slugHashHexLen
)

// Slug returns a DNS-label-safe lowercase identifier for the repo (at most 63
// chars), suffixed with an 8-hex-char SHA-256 digest of r.String() to prevent
// collisions.
func (r RepoRef) Slug() string {
	s := strings.ToLower(r.Owner + "-" + r.Name)
	var b strings.Builder
	prevDash := false
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	prefix := strings.Trim(b.String(), "-")
	if len(prefix) > slugMaxPrefixLen {
		prefix = strings.TrimRight(prefix[:slugMaxPrefixLen], "-")
	}
	sum := sha256.Sum256([]byte(r.String()))
	suffix := hex.EncodeToString(sum[:])[:slugHashHexLen]
	if prefix == "" {
		return suffix
	}
	return prefix + "-" + suffix
}

// ItemKind distinguishes issues from change proposals (PRs/MRs/CLs).
type ItemKind string

const (
	ItemIssue    ItemKind = "issue"
	ItemProposal ItemKind = "proposal"
)

// ItemID is an opaque forge identifier (e.g. "42", "!42", "Iabc123").
type ItemID string

// CommentID is an opaque forge comment identifier hiding forge-specific ID spaces.
type CommentID string

// TrustLevel classifies the author of an issue, proposal, or comment.
type TrustLevel string

const (
	TrustBot          TrustLevel = "bot"
	TrustOwner        TrustLevel = "owner"
	TrustMember       TrustLevel = "member"
	TrustCollaborator TrustLevel = "collaborator"
	TrustExternal     TrustLevel = "external"
)

// IsTrusted returns true for non-external authors.
func (t TrustLevel) IsTrusted() bool {
	switch t {
	case TrustBot, TrustOwner, TrustMember, TrustCollaborator:
		return true
	default:
		return false
	}
}

// MergeState is a tri-state mergeability indicator.
type MergeState string

const (
	MergeClean       MergeState = "clean"
	MergeConflicting MergeState = "conflicting"
	MergeUnknown     MergeState = "unknown"
)

// CheckState summarizes CI/presubmit status for a head commit.
type CheckState string

const (
	CheckGreen   CheckState = "green"
	CheckPending CheckState = "pending"
	CheckFailing CheckState = "failing"
	CheckNone    CheckState = "none"
)

// CommentKind distinguishes conversation, inline diff, and review summary comments.
type CommentKind string

const (
	CommentConversation  CommentKind = "conversation"
	CommentInline        CommentKind = "inline"
	CommentReviewSummary CommentKind = "review_summary"
)

// Issue is a forge-neutral representation of an issue or work item.
type Issue struct {
	ID                ItemID     `json:"id"`
	Title             string     `json:"title"`
	Body              string     `json:"body"`
	State             string     `json:"state"` // "open" | "closed"
	URL               string     `json:"url"`
	Author            string     `json:"author"`
	AuthorTrust       TrustLevel `json:"author_trust"`
	Labels            []string   `json:"labels"`
	Assignees         []string   `json:"assignees"`
	LinkedProposalIDs []ItemID   `json:"linked_proposal_ids"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// Proposal is a forge-neutral representation of a PR / MR / CL.
type Proposal struct {
	ID               ItemID     `json:"id"`
	Title            string     `json:"title"`
	Body             string     `json:"body"`
	State            string     `json:"state"` // "open" | "closed" | "merged"
	URL              string     `json:"url"`
	Draft            bool       `json:"draft"`
	Author           string     `json:"author"`
	AuthorTrust      TrustLevel `json:"author_trust"`
	Labels           []string   `json:"labels"`
	Assignees        []string   `json:"assignees"`
	BaseBranch       string     `json:"base_branch"`
	BaseSHA          string     `json:"base_sha"`
	HeadBranch       string     `json:"head_branch"`
	HeadSHA          string     `json:"head_sha"`
	HeadRepoCloneURL string     `json:"head_repo_clone_url"` // HTTPS; supports same-repo or fork
	Mergeable        MergeState `json:"mergeable"`
	Approved         bool       `json:"approved"`
	ChangesRequested bool       `json:"changes_requested"`
	ReviewedAtHead   bool       `json:"reviewed_at_head"`
	ClosingIssueIDs  []ItemID   `json:"closing_issue_ids"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// Comment is a unified comment across conversation, inline, and review summary streams.
type Comment struct {
	ID        CommentID   `json:"id"`
	ThreadID  string      `json:"thread_id,omitempty"`
	Kind      CommentKind `json:"kind"`
	Author    string      `json:"author"`
	IsBot     bool        `json:"is_bot"`
	Trust     TrustLevel  `json:"trust"`
	Body      string      `json:"body"`
	Path      string      `json:"path,omitempty"`
	Line      int         `json:"line,omitempty"`
	CreatedAt time.Time   `json:"created_at"`
}

// CheckFailure describes a single failing CI check.
type CheckFailure struct {
	Name    string `json:"name"`
	URL     string `json:"url,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// CheckSummary aggregates all checks/statuses for a commit.
type CheckSummary struct {
	State   CheckState     `json:"state"`
	Failed  []CheckFailure `json:"failed,omitempty"`
	Pending []string       `json:"pending,omitempty"`
}

// AccessMode defines whether a turn is allowed to return code changes (git bundle).
// Note: the sandbox NEVER holds GitHub write credentials; AccessReadWrite only
// permits overseer-ax to accept and push a returned git bundle.
type AccessMode string

const (
	AccessReadOnly  AccessMode = "read_only"
	AccessReadWrite AccessMode = "read_write"
)

// TurnKind identifies the agent workflow step being executed.
type TurnKind string

const (
	TurnTriage       TurnKind = "triage"
	TurnPlan         TurnKind = "plan"
	TurnImplement    TurnKind = "implement"
	TurnFix          TurnKind = "fix"
	TurnCareComments TurnKind = "care-comments"
	TurnCareRebase   TurnKind = "care-rebase"
	TurnCareCI       TurnKind = "care-ci"
	TurnReview       TurnKind = "review"
)

// TurnState tracks the lifecycle of a dispatched turn.
type TurnState string

const (
	TurnQueued      TurnState = "queued"
	TurnRunning     TurnState = "running"
	TurnSucceeded   TurnState = "succeeded"
	TurnFailed      TurnState = "failed"
	TurnTimedOut    TurnState = "timed_out"
	TurnInterrupted TurnState = "interrupted"
	TurnCrashed     TurnState = "crashed"
	TurnDropped     TurnState = "dropped"
)

// IsTerminal returns true once the turn will no longer execute.
func (s TurnState) IsTerminal() bool {
	switch s {
	case TurnSucceeded, TurnFailed, TurnTimedOut, TurnInterrupted, TurnCrashed, TurnDropped:
		return true
	default:
		return false
	}
}

// Turn represents a single unit of agent execution (1:1 with an AX Task in PoC).
type Turn struct {
	ID            string          `json:"id"`
	SessionID     string          `json:"session_id"`
	Repo          RepoRef         `json:"repo"`
	ItemKind      ItemKind        `json:"item_kind"`
	ItemID        ItemID          `json:"item_id"`
	RuleName      string          `json:"rule_name"`
	Kind          TurnKind        `json:"kind"`
	Access        AccessMode      `json:"access"`
	BotLogin      string          `json:"bot_login,omitempty"`   // acting bot identity for this turn
	ExternalID    string          `json:"external_id,omitempty"` // e.g. AX task name
	State         TurnState       `json:"state"`
	HeadSHA       string          `json:"head_sha,omitempty"`
	BaseBranch    string          `json:"base_branch,omitempty"`
	HeadBranch    string          `json:"head_branch,omitempty"`
	ItemUpdatedAt time.Time       `json:"item_updated_at"`
	Attempt       int             `json:"attempt"`
	CreatedAt     time.Time       `json:"created_at"`
	StartedAt     *time.Time      `json:"started_at,omitempty"`
	FinishedAt    *time.Time      `json:"finished_at,omitempty"`
	AppliedAt     *time.Time      `json:"applied_at,omitempty"`
	Error         string          `json:"error,omitempty"`
	OutputJSON    json.RawMessage `json:"output_json,omitempty"`
	LogTail       string          `json:"log_tail,omitempty"`
	AckCommentIDs []CommentID     `json:"ack_comment_ids,omitempty"`
	Summary       string          `json:"summary,omitempty"`
}

// SessionKey builds the stable session ID grouping turns for the same item.
func SessionKey(repo RepoRef, kind ItemKind, id ItemID) string {
	return fmt.Sprintf("%s-%s-%s", repo.Slug(), kind, strings.ToLower(string(id)))
}

// RunRecord is persisted for cooldown, dedupe, and give-up evaluation.
type RunRecord struct {
	TurnID        string    `json:"turn_id"`
	Repo          RepoRef   `json:"repo"`
	ItemKind      ItemKind  `json:"item_kind"`
	ItemID        ItemID    `json:"item_id"`
	RuleName      string    `json:"rule_name"`
	State         TurnState `json:"state"`
	HeadSHA       string    `json:"head_sha,omitempty"`
	ItemUpdatedAt time.Time `json:"item_updated_at"`
	Summary       string    `json:"summary,omitempty"`
	FinishedAt    time.Time `json:"finished_at"`
}

// PromptPayload is served by GET /v1/turns/{id}/prompt to overseer-wrap.
// Keeping prompts out of AX Task YAML avoids the 31 KiB AX size limit.
type PromptPayload struct {
	TurnID           string     `json:"turn_id"`
	SessionID        string     `json:"session_id"`
	Kind             TurnKind   `json:"kind"`
	Access           AccessMode `json:"access"`
	RepoCloneURL     string     `json:"repo_clone_url"`
	BaseBranch       string     `json:"base_branch"`
	BaseSHA          string     `json:"base_sha,omitempty"`
	HeadRepoCloneURL string     `json:"head_repo_clone_url,omitempty"`
	HeadBranch       string     `json:"head_branch,omitempty"`
	ExpectedHeadSHA  string     `json:"expected_head_sha,omitempty"`
	WorkBranch       string     `json:"work_branch"`
	Prompt           string     `json:"prompt"`
	TimeoutSeconds   int        `json:"timeout_seconds"`
	AgentCommand     []string   `json:"agent_command"`
	GitUserName      string     `json:"git_user_name,omitempty"`
	GitUserEmail     string     `json:"git_user_email,omitempty"`
}

// ResultPayload is uploaded by POST /v1/turns/{id}/result from overseer-wrap.
type ResultPayload struct {
	TurnID        string          `json:"turn_id"`
	State         TurnState       `json:"state"`
	ExitCode      int             `json:"exit_code"`
	Signal        string          `json:"signal,omitempty"`
	DurationMS    int64           `json:"duration_ms"`
	HeadSHA       string          `json:"head_sha,omitempty"`
	HasChanges    bool            `json:"has_changes"`
	BundleBase64  string          `json:"bundle_base64,omitempty"` // git bundle of base..HEAD
	BundleBaseSHA string          `json:"bundle_base_sha,omitempty"`
	OutputJSON    json.RawMessage `json:"output_json,omitempty"`
	LogTail       string          `json:"log_tail,omitempty"`
	Error         string          `json:"error,omitempty"`
}

// --- Structured TaskOutput schemas (written by agent to output.json) ---

type TriageOutput struct {
	Summary           string   `json:"summary"`
	RecommendedLabels []string `json:"recommended_labels,omitempty"`
	NeedsHuman        bool     `json:"needs_human,omitempty"`
	Comment           string   `json:"comment"`
}

type PlanOutput struct {
	Summary      string   `json:"summary"`
	BodyMarkdown string   `json:"body_markdown"`
	Questions    []string `json:"questions,omitempty"`
}

type ReplyDraft struct {
	CommentID CommentID `json:"comment_id"`
	Body      string    `json:"body"`
}

type ChangeOutput struct {
	Summary       string       `json:"summary"`
	PRTitle       string       `json:"pr_title,omitempty"`
	PRBody        string       `json:"pr_body,omitempty"`
	Replies       []ReplyDraft `json:"replies,omitempty"`
	BlockedReason string       `json:"blocked_reason,omitempty"`
}

type ReviewVerdict string

const (
	VerdictApprove        ReviewVerdict = "approve"
	VerdictComment        ReviewVerdict = "comment"
	VerdictRequestChanges ReviewVerdict = "request_changes"
)

type InlineCommentDraft struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

type ReviewOutput struct {
	Verdict        ReviewVerdict        `json:"verdict"`
	Summary        string               `json:"summary"`
	InlineComments []InlineCommentDraft `json:"inline_comments,omitempty"`
}

// HasLabel checks whether labels contains target (case-insensitive).
func HasLabel(labels []string, target string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, target) {
			return true
		}
	}
	return false
}
