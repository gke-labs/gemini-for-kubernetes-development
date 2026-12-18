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

package fake

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
)

var _ vcs.Provider = (*Provider)(nil)

// RecordedReview captures a SubmitReview call for assertions in tests.
type RecordedReview struct {
	Repo   domain.RepoRef
	ID     domain.ItemID
	Review vcs.ReviewSubmission
}

// RecordedComment captures a PostComment call for assertions in tests.
type RecordedComment struct {
	Repo      domain.RepoRef
	ID        domain.ItemID
	CommentID domain.CommentID
	Body      string
}

// RecordedReply captures a ReplyToComment call for assertions in tests.
type RecordedReply struct {
	Repo      domain.RepoRef
	ID        domain.ItemID
	Parent    domain.CommentID
	CommentID domain.CommentID
	Body      string
}

// Provider is a thread-safe in-memory vcs.Provider for deterministic unit and
// engine E2E tests.
type Provider struct {
	mu sync.RWMutex

	botLogin string
	nowFn    func() time.Time

	nextCommentID  int64
	nextProposalID int64
	nextPushSeq    uint64

	issues          map[string]map[domain.ItemID]domain.Issue
	proposals       map[string]map[domain.ItemID]domain.Proposal
	comments        map[string]map[domain.ItemID][]domain.Comment
	checks          map[string]map[string]domain.CheckSummary
	diffs           map[string]map[domain.ItemID]string
	branches        map[string]map[string]string
	keyedCommentIDs map[string]domain.CommentID

	// Recorded mutations for convenient test assertions.
	// Read these only after concurrent callers have settled, or use the
	// corresponding Get* / helper methods.
	PushedBundles    []vcs.PushBundleReq
	Reviews          []RecordedReview
	PostedComments   []RecordedComment
	Replies          []RecordedReply
	CreatedProposals []domain.Proposal
	KeyedComments    map[string]string   // KeyedCommentKey(repo, id, key) -> body
	Labels           map[string][]string // ItemKey(repo, id) -> current labels

	// OnPush, if non-nil, overrides PushBundle after basic input validation and
	// before recording into PushedBundles.
	OnPush func(req vcs.PushBundleReq) (string, error)
}

// New constructs an empty fake Provider acting as botLogin.
func New(botLogin string) *Provider {
	return &Provider{
		botLogin:        botLogin,
		nowFn:           func() time.Time { return time.Now().UTC() },
		issues:          make(map[string]map[domain.ItemID]domain.Issue),
		proposals:       make(map[string]map[domain.ItemID]domain.Proposal),
		comments:        make(map[string]map[domain.ItemID][]domain.Comment),
		checks:          make(map[string]map[string]domain.CheckSummary),
		diffs:           make(map[string]map[domain.ItemID]string),
		branches:        make(map[string]map[string]string),
		keyedCommentIDs: make(map[string]domain.CommentID),
		KeyedComments:   make(map[string]string),
		Labels:          make(map[string][]string),
	}
}

// ItemKey returns the map key used in Labels for a given repo and item ID.
func ItemKey(repo domain.RepoRef, id domain.ItemID) string {
	return fmt.Sprintf("%s#%s", repo.String(), id)
}

// KeyedCommentKey returns the map key used in KeyedComments.
func KeyedCommentKey(repo domain.RepoRef, id domain.ItemID, key string) string {
	return fmt.Sprintf("%s#%s:%s", repo.String(), id, key)
}

func commentMarker(key string) string {
	return fmt.Sprintf("<!-- overseer:key=%s -->", key)
}

// SetNow overrides the clock used for newly created comments and proposals.
func (p *Provider) SetNow(fn func() time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if fn == nil {
		p.nowFn = func() time.Time { return time.Now().UTC() }
		return
	}
	p.nowFn = fn
}

// AddIssue inserts or replaces an issue in the fake store.
func (p *Provider) AddIssue(repo domain.RepoRef, iss domain.Issue) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rk := repo.String()
	if p.issues[rk] == nil {
		p.issues[rk] = make(map[domain.ItemID]domain.Issue)
	}
	cp := cloneIssue(iss)
	if cp.State == "" {
		cp.State = "open"
	}
	p.issues[rk][cp.ID] = cp
	p.Labels[ItemKey(repo, cp.ID)] = slices.Clone(cp.Labels)
	p.bumpNextID(cp.ID)
}

// AddProposal inserts or replaces a proposal in the fake store and records its
// HeadBranch -> HeadSHA mapping when both are non-empty.
func (p *Provider) AddProposal(repo domain.RepoRef, pr domain.Proposal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rk := repo.String()
	if p.proposals[rk] == nil {
		p.proposals[rk] = make(map[domain.ItemID]domain.Proposal)
	}
	cp := cloneProposal(pr)
	if cp.State == "" {
		cp.State = "open"
	}
	p.proposals[rk][cp.ID] = cp
	p.Labels[ItemKey(repo, cp.ID)] = slices.Clone(cp.Labels)
	if cp.HeadBranch != "" && cp.HeadSHA != "" {
		p.setBranchHeadLocked(rk, cp.HeadBranch, cp.HeadSHA)
	}
	p.bumpNextID(cp.ID)
}

// AddComment appends a comment to an issue or proposal, assigning an ID, kind,
// and timestamp when omitted.
func (p *Provider) AddComment(repo domain.RepoRef, id domain.ItemID, c domain.Comment) domain.CommentID {
	p.mu.Lock()
	defer p.mu.Unlock()
	rk := repo.String()
	if p.comments[rk] == nil {
		p.comments[rk] = make(map[domain.ItemID][]domain.Comment)
	}
	if c.Kind == "" {
		c.Kind = domain.CommentConversation
	}
	if c.ID == "" {
		p.nextCommentID++
		prefix := "ic"
		switch c.Kind {
		case domain.CommentInline:
			prefix = "rc"
		case domain.CommentReviewSummary:
			prefix = "rv"
		}
		c.ID = domain.CommentID(fmt.Sprintf("%s:%d", prefix, p.nextCommentID))
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = p.nowFn()
	}
	p.comments[rk][id] = append(p.comments[rk][id], c)
	return c.ID
}

// SetChecks stores the CheckSummary returned by GetChecks for headSHA.
func (p *Provider) SetChecks(repo domain.RepoRef, headSHA string, summary domain.CheckSummary) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rk := repo.String()
	if p.checks[rk] == nil {
		p.checks[rk] = make(map[string]domain.CheckSummary)
	}
	cp := domain.CheckSummary{
		State:   summary.State,
		Failed:  slices.Clone(summary.Failed),
		Pending: slices.Clone(summary.Pending),
	}
	p.checks[rk][headSHA] = cp
}

// SetDiff stores the raw diff returned by GetDiff for an item.
func (p *Provider) SetDiff(repo domain.RepoRef, id domain.ItemID, diff string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rk := repo.String()
	if p.diffs[rk] == nil {
		p.diffs[rk] = make(map[domain.ItemID]string)
	}
	p.diffs[rk][id] = diff
}

// SetBranchHead sets the stored head SHA for a branch in repo.
func (p *Provider) SetBranchHead(repo domain.RepoRef, branch, sha string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.setBranchHeadLocked(repo.String(), branch, sha)
}

func (p *Provider) setBranchHeadLocked(rk, branch, sha string) {
	if p.branches[rk] == nil {
		p.branches[rk] = make(map[string]string)
	}
	p.branches[rk][branch] = sha
}

// BranchHead returns the stored head SHA for a branch in repo.
func (p *Provider) BranchHead(repo domain.RepoRef, branch string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	sha, ok := p.branches[repo.String()][branch]
	return sha, ok
}

// GetPushedBundles returns a snapshot of recorded PushBundle requests.
func (p *Provider) GetPushedBundles() []vcs.PushBundleReq {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]vcs.PushBundleReq, len(p.PushedBundles))
	for i, req := range p.PushedBundles {
		req.BundleBytes = slices.Clone(req.BundleBytes)
		out[i] = req
	}
	return out
}

// GetReviews returns a snapshot of recorded SubmitReview calls.
func (p *Provider) GetReviews() []RecordedReview {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]RecordedReview, len(p.Reviews))
	for i, r := range p.Reviews {
		r.Review.InlineComments = slices.Clone(r.Review.InlineComments)
		out[i] = r
	}
	return out
}

// GetKeyedComment returns the latest body stored for (repo, id, key).
func (p *Provider) GetKeyedComment(repo domain.RepoRef, id domain.ItemID, key string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	body, ok := p.KeyedComments[KeyedCommentKey(repo, id, key)]
	return body, ok
}

func (p *Provider) bumpNextID(id domain.ItemID) {
	if n, err := strconv.ParseInt(string(id), 10, 64); err == nil && n > p.nextProposalID {
		p.nextProposalID = n
	}
}

func (p *Provider) Name() string { return "fake" }

func (p *Provider) CloneURL(repo domain.RepoRef) string {
	return fmt.Sprintf("https://%s.git", repo.String())
}

func (p *Provider) BotIdentity() string { return p.botLogin }

func (p *Provider) ListIssues(_ context.Context, repo domain.RepoRef, filter vcs.ListFilter) ([]domain.Issue, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	state := filter.State
	if state == "" {
		state = "open"
	}
	var out []domain.Issue
	for _, iss := range p.issues[repo.String()] {
		if !matchesFilter(iss.State, iss.Author, iss.Labels, state, filter.Author, filter.Labels) {
			continue
		}
		out = append(out, cloneIssue(iss))
	}
	sort.Slice(out, func(i, j int) bool { return compareItemID(out[i].ID, out[j].ID) })
	return out, nil
}

func (p *Provider) GetIssue(_ context.Context, repo domain.RepoRef, id domain.ItemID) (domain.Issue, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	iss, ok := p.issues[repo.String()][id]
	if !ok {
		return domain.Issue{}, fmt.Errorf("%w: issue %s", vcs.ErrNotFound, id)
	}
	return cloneIssue(iss), nil
}

func (p *Provider) ListProposals(_ context.Context, repo domain.RepoRef, filter vcs.ListFilter) ([]domain.Proposal, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	state := filter.State
	if state == "" {
		state = "open"
	}
	var out []domain.Proposal
	for _, pr := range p.proposals[repo.String()] {
		if !matchesFilter(pr.State, pr.Author, pr.Labels, state, filter.Author, filter.Labels) {
			continue
		}
		out = append(out, cloneProposal(pr))
	}
	sort.Slice(out, func(i, j int) bool { return compareItemID(out[i].ID, out[j].ID) })
	return out, nil
}

func (p *Provider) GetProposal(_ context.Context, repo domain.RepoRef, id domain.ItemID) (domain.Proposal, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	pr, ok := p.proposals[repo.String()][id]
	if !ok {
		return domain.Proposal{}, fmt.Errorf("%w: proposal %s", vcs.ErrNotFound, id)
	}
	return cloneProposal(pr), nil
}

func (p *Provider) ListComments(_ context.Context, repo domain.RepoRef, id domain.ItemID) ([]domain.Comment, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	out := slices.Clone(p.comments[repo.String()][id])
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (p *Provider) GetChecks(_ context.Context, repo domain.RepoRef, headSHA string) (domain.CheckSummary, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	summary, ok := p.checks[repo.String()][headSHA]
	if !ok {
		return domain.CheckSummary{State: domain.CheckNone}, nil
	}
	return domain.CheckSummary{
		State:   summary.State,
		Failed:  slices.Clone(summary.Failed),
		Pending: slices.Clone(summary.Pending),
	}, nil
}

func (p *Provider) GetDiff(_ context.Context, repo domain.RepoRef, id domain.ItemID, maxBytes int) (string, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	rk := repo.String()
	diff, ok := p.diffs[rk][id]
	if !ok {
		if _, exists := p.proposals[rk][id]; !exists {
			return "", fmt.Errorf("%w: proposal %s", vcs.ErrNotFound, id)
		}
		return "", nil
	}
	if maxBytes > 0 && len(diff) > maxBytes {
		const note = "\n... (truncated)"
		if maxBytes > len(note) {
			return diff[:maxBytes-len(note)] + note, nil
		}
		return diff[:maxBytes], nil
	}
	return diff, nil
}

func (p *Provider) UpsertKeyedComment(_ context.Context, repo domain.RepoRef, id domain.ItemID, key, body string) (domain.CommentID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	rk := repo.String()
	ck := KeyedCommentKey(repo, id, key)
	marker := commentMarker(key)
	fullBody := marker + "\n" + body

	existingID := p.keyedCommentIDs[ck]
	if existingID != "" {
		list := p.comments[rk][id]
		for i := range list {
			if list[i].ID == existingID {
				list[i].Body = fullBody
				p.KeyedComments[ck] = body
				return existingID, nil
			}
		}
	}
	for i := range p.comments[rk][id] {
		if strings.Contains(p.comments[rk][id][i].Body, marker) {
			cid := p.comments[rk][id][i].ID
			p.comments[rk][id][i].Body = fullBody
			p.keyedCommentIDs[ck] = cid
			p.KeyedComments[ck] = body
			return cid, nil
		}
	}

	cid := p.appendCommentLocked(rk, id, domain.CommentConversation, "", fullBody)
	p.keyedCommentIDs[ck] = cid
	p.KeyedComments[ck] = body
	return cid, nil
}

func (p *Provider) PostComment(_ context.Context, repo domain.RepoRef, id domain.ItemID, body string) (domain.CommentID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	cid := p.appendCommentLocked(repo.String(), id, domain.CommentConversation, "", body)
	p.PostedComments = append(p.PostedComments, RecordedComment{
		Repo:      repo,
		ID:        id,
		CommentID: cid,
		Body:      body,
	})
	return cid, nil
}

func (p *Provider) ReplyToComment(_ context.Context, repo domain.RepoRef, id domain.ItemID, parent domain.CommentID, body string) (domain.CommentID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	kind := domain.CommentConversation
	threadID := ""
	switch {
	case strings.HasPrefix(string(parent), "rc:"):
		kind = domain.CommentInline
		threadID = string(parent)
	case strings.HasPrefix(string(parent), "ic:"), strings.HasPrefix(string(parent), "rv:"):
		kind = domain.CommentConversation
	default:
		return "", fmt.Errorf("unsupported parent comment ID: %q", parent)
	}

	cid := p.appendCommentLocked(repo.String(), id, kind, threadID, body)
	p.Replies = append(p.Replies, RecordedReply{
		Repo:      repo,
		ID:        id,
		Parent:    parent,
		CommentID: cid,
		Body:      body,
	})
	return cid, nil
}

func (p *Provider) appendCommentLocked(rk string, id domain.ItemID, kind domain.CommentKind, threadID, body string) domain.CommentID {
	if p.comments[rk] == nil {
		p.comments[rk] = make(map[domain.ItemID][]domain.Comment)
	}
	p.nextCommentID++
	prefix := "ic"
	if kind == domain.CommentInline {
		prefix = "rc"
	} else if kind == domain.CommentReviewSummary {
		prefix = "rv"
	}
	cid := domain.CommentID(fmt.Sprintf("%s:%d", prefix, p.nextCommentID))
	p.comments[rk][id] = append(p.comments[rk][id], domain.Comment{
		ID:        cid,
		ThreadID:  threadID,
		Kind:      kind,
		Author:    p.botLogin,
		IsBot:     true,
		Trust:     domain.TrustBot,
		Body:      body,
		CreatedAt: p.nowFn(),
	})
	return cid
}

func (p *Provider) SubmitReview(_ context.Context, repo domain.RepoRef, id domain.ItemID, rev vcs.ReviewSubmission) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	rk := repo.String()
	pr, ok := p.proposals[rk][id]
	if !ok {
		return fmt.Errorf("%w: proposal %s", vcs.ErrNotFound, id)
	}

	cp := rev
	cp.InlineComments = slices.Clone(rev.InlineComments)
	p.Reviews = append(p.Reviews, RecordedReview{Repo: repo, ID: id, Review: cp})

	if rev.HeadSHA == "" || rev.HeadSHA == pr.HeadSHA {
		pr.ReviewedAtHead = true
		switch rev.Verdict {
		case domain.VerdictApprove:
			pr.Approved = true
			pr.ChangesRequested = false
		case domain.VerdictRequestChanges:
			pr.ChangesRequested = true
			pr.Approved = false
		}
		p.proposals[rk][id] = pr
	}
	return nil
}

func (p *Provider) CreateProposal(_ context.Context, repo domain.RepoRef, req vcs.CreateProposalReq) (domain.Proposal, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	rk := repo.String()
	if p.proposals[rk] == nil {
		p.proposals[rk] = make(map[domain.ItemID]domain.Proposal)
	}
	p.nextProposalID++
	id := domain.ItemID(strconv.FormatInt(p.nextProposalID, 10))
	now := p.nowFn()

	pr := domain.Proposal{
		ID:               id,
		Title:            req.Title,
		Body:             req.Body,
		State:            "open",
		URL:              fmt.Sprintf("https://%s/pull/%s", rk, id),
		Draft:            req.Draft,
		Author:           p.botLogin,
		AuthorTrust:      domain.TrustBot,
		BaseBranch:       req.BaseBranch,
		BaseSHA:          p.branches[rk][req.BaseBranch],
		HeadBranch:       req.HeadBranch,
		HeadSHA:          p.branches[rk][req.HeadBranch],
		HeadRepoCloneURL: fmt.Sprintf("https://%s.git", rk),
		Mergeable:        domain.MergeClean,
		UpdatedAt:        now,
	}
	p.proposals[rk][id] = pr
	p.Labels[ItemKey(repo, id)] = nil
	p.CreatedProposals = append(p.CreatedProposals, cloneProposal(pr))
	return cloneProposal(pr), nil
}

func (p *Provider) AddLabels(_ context.Context, repo domain.RepoRef, id domain.ItemID, labels ...string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	rk := repo.String()
	if iss, ok := p.issues[rk][id]; ok {
		for _, l := range labels {
			if l != "" && !domain.HasLabel(iss.Labels, l) {
				iss.Labels = append(iss.Labels, l)
			}
		}
		p.issues[rk][id] = iss
		p.Labels[ItemKey(repo, id)] = slices.Clone(iss.Labels)
		return nil
	}
	if pr, ok := p.proposals[rk][id]; ok {
		for _, l := range labels {
			if l != "" && !domain.HasLabel(pr.Labels, l) {
				pr.Labels = append(pr.Labels, l)
			}
		}
		p.proposals[rk][id] = pr
		p.Labels[ItemKey(repo, id)] = slices.Clone(pr.Labels)
		return nil
	}
	return fmt.Errorf("%w: item %s", vcs.ErrNotFound, id)
}

func (p *Provider) RemoveLabels(_ context.Context, repo domain.RepoRef, id domain.ItemID, labels ...string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	rk := repo.String()
	remove := func(existing []string) []string {
		var kept []string
		for _, l := range existing {
			if !domain.HasLabel(labels, l) {
				kept = append(kept, l)
			}
		}
		return kept
	}

	if iss, ok := p.issues[rk][id]; ok {
		iss.Labels = remove(iss.Labels)
		p.issues[rk][id] = iss
		p.Labels[ItemKey(repo, id)] = slices.Clone(iss.Labels)
		return nil
	}
	if pr, ok := p.proposals[rk][id]; ok {
		pr.Labels = remove(pr.Labels)
		p.proposals[rk][id] = pr
		p.Labels[ItemKey(repo, id)] = slices.Clone(pr.Labels)
		return nil
	}
	return fmt.Errorf("%w: item %s", vcs.ErrNotFound, id)
}

func (p *Provider) PushBundle(_ context.Context, req vcs.PushBundleReq) (string, error) {
	if req.TargetBranch == "" || strings.HasPrefix(req.TargetBranch, "-") {
		return "", fmt.Errorf("invalid target branch: %q", req.TargetBranch)
	}
	if len(req.BundleBytes) == 0 {
		return "", fmt.Errorf("empty git bundle")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.OnPush != nil {
		sha, err := p.OnPush(req)
		if err != nil {
			return "", err
		}
		p.recordPushLocked(req, sha)
		return sha, nil
	}

	rk := req.Repo.String()
	cur := p.branches[rk][req.TargetBranch]
	if cur != req.ExpectedHeadSHA {
		return "", fmt.Errorf("%w: branch %s is at %q, expected %q", vcs.ErrConflict, req.TargetBranch, cur, req.ExpectedHeadSHA)
	}

	p.nextPushSeq++
	newSHA := fmt.Sprintf("00000000000000000000000000000000%08x", p.nextPushSeq)
	p.recordPushLocked(req, newSHA)
	return newSHA, nil
}

func (p *Provider) recordPushLocked(req vcs.PushBundleReq, newSHA string) {
	rk := req.Repo.String()
	p.setBranchHeadLocked(rk, req.TargetBranch, newSHA)
	for id, pr := range p.proposals[rk] {
		if pr.HeadBranch == req.TargetBranch {
			pr.HeadSHA = newSHA
			p.proposals[rk][id] = pr
		}
	}
	cp := req
	cp.BundleBytes = slices.Clone(req.BundleBytes)
	p.PushedBundles = append(p.PushedBundles, cp)
}

func matchesFilter(itemState, itemAuthor string, itemLabels []string, state, author string, labels []string) bool {
	if state != "all" && !strings.EqualFold(itemState, state) {
		return false
	}
	if author != "" && !strings.EqualFold(itemAuthor, author) {
		return false
	}
	if len(labels) > 0 {
		matched := false
		for _, want := range labels {
			if domain.HasLabel(itemLabels, want) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func compareItemID(a, b domain.ItemID) bool {
	ai, aerr := strconv.ParseInt(string(a), 10, 64)
	bi, berr := strconv.ParseInt(string(b), 10, 64)
	if aerr == nil && berr == nil {
		return ai < bi
	}
	return a < b
}

func cloneIssue(iss domain.Issue) domain.Issue {
	iss.Labels = slices.Clone(iss.Labels)
	iss.Assignees = slices.Clone(iss.Assignees)
	iss.LinkedProposalIDs = slices.Clone(iss.LinkedProposalIDs)
	return iss
}

func cloneProposal(pr domain.Proposal) domain.Proposal {
	pr.Labels = slices.Clone(pr.Labels)
	pr.Assignees = slices.Clone(pr.Assignees)
	pr.ClosingIssueIDs = slices.Clone(pr.ClosingIssueIDs)
	return pr
}
