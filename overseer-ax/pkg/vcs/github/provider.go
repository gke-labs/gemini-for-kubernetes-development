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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	gh "github.com/google/go-github/v68/github"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
)

const (
	defaultPageSize        = 100
	maxCheckFailureSnippet = 2048
)

var (
	_ vcs.Provider = (*Provider)(nil)

	closingIssueRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+#(\d+)\b`)
)

// Options configures the GitHub vcs.Provider adapter.
type Options struct {
	TokenSource     vcs.TokenSource
	BotLogin        string
	BaseURL         string
	TrustedUsers    []string
	AllowlistedBots []string // trusted bots whose reviews/comments are acted on (e.g. roles.reviewer)
	PeerBots        []string // other managed bots (watcher/coder/agent) mapped to TrustBot
	HTTPClient      *http.Client
	CacheDir        string
	UseFork         bool
	ForkOwner       string
}

// Provider implements vcs.Provider against the GitHub REST API and Git HTTPS.
type Provider struct {
	client          *gh.Client
	tokenSource     vcs.TokenSource
	botLogin        string
	trustedUsers    map[string]struct{}
	allowlistedBots map[string]struct{}
	peerBots        map[string]struct{}
	cacheDir        string
	useFork         bool
	forkOwner       string
	allowFileRemote bool // test-only gate for file:// git push remotes
}

// New constructs a GitHub Provider using go-github/v68, per-request token
// injection via TokenSource, and bounded in-memory ETag caching for GET reads.
func New(opts Options) (*Provider, error) {
	if opts.UseFork && opts.ForkOwner == "" {
		return nil, errors.New("github: fork_owner is required when use_fork is true")
	}

	var hc http.Client
	if opts.HTTPClient != nil {
		hc = *opts.HTTPClient
	} else {
		hc.Timeout = 30 * time.Second
	}
	baseRT := hc.Transport
	if baseRT == nil {
		baseRT = http.DefaultTransport
	}
	authRT := &tokenTransport{
		source:        opts.TokenSource,
		base:          baseRT,
		allowedScheme: "https",
		allowedHost:   "api.github.com",
	}
	hc.Transport = newETagTransport(authRT, defaultMaxCacheEntries)

	client := gh.NewClient(&hc)
	if opts.BaseURL != "" {
		u, err := url.Parse(opts.BaseURL)
		if err != nil {
			return nil, fmt.Errorf("github: invalid base_url %q: %w", opts.BaseURL, err)
		}
		if !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
		}
		client.BaseURL = u
		client.UploadURL = u
	}
	if client.BaseURL != nil {
		if client.BaseURL.Scheme != "" {
			authRT.allowedScheme = client.BaseURL.Scheme
		}
		if client.BaseURL.Host != "" {
			authRT.allowedHost = client.BaseURL.Host
		}
	}

	return &Provider{
		client:          client,
		tokenSource:     opts.TokenSource,
		botLogin:        opts.BotLogin,
		trustedUsers:    toLowerSet(opts.TrustedUsers),
		allowlistedBots: toLowerSet(opts.AllowlistedBots),
		peerBots:        toLowerSet(opts.PeerBots),
		cacheDir:        opts.CacheDir,
		useFork:         opts.UseFork,
		forkOwner:       opts.ForkOwner,
	}, nil
}

func toLowerSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	m := make(map[string]struct{}, len(items))
	for _, s := range items {
		if s != "" {
			m[strings.ToLower(s)] = struct{}{}
		}
	}
	return m
}

func (p *Provider) Name() string { return "github" }

func (p *Provider) CloneURL(repo domain.RepoRef) string {
	return fmt.Sprintf("https://%s.git", repo.String())
}

func (p *Provider) BotIdentity() string { return p.botLogin }

func (p *Provider) ListIssues(ctx context.Context, repo domain.RepoRef, filter vcs.ListFilter) ([]domain.Issue, error) {
	state := filter.State
	if state == "" {
		state = "open"
	}

	labelQueries := filter.Labels
	if len(labelQueries) == 0 {
		labelQueries = []string{""}
	}

	seen := make(map[int]domain.Issue)
	for _, label := range labelQueries {
		opts := &gh.IssueListByRepoOptions{
			State:       state,
			Creator:     filter.Author,
			ListOptions: gh.ListOptions{PerPage: defaultPageSize},
		}
		if label != "" {
			opts.Labels = []string{label}
		}
		for {
			issues, resp, err := p.client.Issues.ListByRepo(ctx, repo.Owner, repo.Name, opts)
			if err != nil {
				return nil, mapError(resp, err)
			}
			for _, iss := range issues {
				if iss == nil || iss.IsPullRequest() {
					continue
				}
				num := iss.GetNumber()
				if _, dup := seen[num]; dup {
					continue
				}
				seen[num] = p.toIssue(iss)
			}
			if resp == nil || resp.NextPage == 0 {
				break
			}
			opts.Page = resp.NextPage
		}
	}

	nums := make([]int, 0, len(seen))
	for n := range seen {
		nums = append(nums, n)
	}
	sort.Ints(nums)

	out := make([]domain.Issue, 0, len(nums))
	for _, n := range nums {
		conv := seen[n]
		linked, err := p.listLinkedProposalIDs(ctx, repo, n)
		if err != nil {
			return nil, err
		}
		conv.LinkedProposalIDs = linked
		out = append(out, conv)
	}
	return out, nil
}

func (p *Provider) GetIssue(ctx context.Context, repo domain.RepoRef, id domain.ItemID) (domain.Issue, error) {
	num, err := parseItemID(id)
	if err != nil {
		return domain.Issue{}, err
	}
	iss, resp, err := p.client.Issues.Get(ctx, repo.Owner, repo.Name, num)
	if err != nil {
		return domain.Issue{}, mapError(resp, err)
	}
	conv := p.toIssue(iss)
	linked, err := p.listLinkedProposalIDs(ctx, repo, num)
	if err != nil {
		return domain.Issue{}, err
	}
	conv.LinkedProposalIDs = linked
	return conv, nil
}

func (p *Provider) listLinkedProposalIDs(ctx context.Context, repo domain.RepoRef, num int) ([]domain.ItemID, error) {
	opts := &gh.ListOptions{PerPage: defaultPageSize}
	seen := make(map[int]struct{})
	var out []domain.ItemID
	for {
		events, resp, err := p.client.Issues.ListIssueTimeline(ctx, repo.Owner, repo.Name, num, opts)
		if err != nil {
			mapped := mapError(resp, err)
			if errors.Is(mapped, vcs.ErrNotFound) {
				return nil, nil
			}
			return nil, mapped
		}
		for _, ev := range events {
			if ev == nil || !strings.EqualFold(ev.GetEvent(), "cross-referenced") {
				continue
			}
			src := ev.GetSource().GetIssue()
			if src == nil || !src.IsPullRequest() {
				continue
			}
			if !strings.EqualFold(src.GetState(), "open") {
				continue
			}
			if src.PullRequestLinks != nil && src.PullRequestLinks.MergedAt != nil && !src.PullRequestLinks.MergedAt.IsZero() {
				continue
			}
			if srcRepo := src.GetRepository(); srcRepo != nil {
				if (repo.Owner != "" && !strings.EqualFold(srcRepo.GetOwner().GetLogin(), repo.Owner)) ||
					(repo.Name != "" && !strings.EqualFold(srcRepo.GetName(), repo.Name)) {
					continue
				}
			}
			prNum := src.GetNumber()
			if prNum <= 0 {
				continue
			}
			if _, dup := seen[prNum]; dup {
				continue
			}
			seen[prNum] = struct{}{}
			out = append(out, domain.ItemID(strconv.Itoa(prNum)))
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

func (p *Provider) ListProposals(ctx context.Context, repo domain.RepoRef, filter vcs.ListFilter) ([]domain.Proposal, error) {
	state := filter.State
	if state == "" {
		state = "open"
	}

	opts := &gh.PullRequestListOptions{
		State:       state,
		ListOptions: gh.ListOptions{PerPage: defaultPageSize},
	}

	var out []domain.Proposal
	for {
		prs, resp, err := p.client.PullRequests.List(ctx, repo.Owner, repo.Name, opts)
		if err != nil {
			return nil, mapError(resp, err)
		}
		for _, pr := range prs {
			if pr == nil {
				continue
			}
			conv := p.toProposal(pr)
			if filter.Author != "" && !strings.EqualFold(conv.Author, filter.Author) {
				continue
			}
			if len(filter.Labels) > 0 {
				matched := false
				for _, want := range filter.Labels {
					if domain.HasLabel(conv.Labels, want) {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			out = append(out, conv)
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

func (p *Provider) GetProposal(ctx context.Context, repo domain.RepoRef, id domain.ItemID) (domain.Proposal, error) {
	num, err := parseItemID(id)
	if err != nil {
		return domain.Proposal{}, err
	}
	pr, resp, err := p.client.PullRequests.Get(ctx, repo.Owner, repo.Name, num)
	if err != nil {
		return domain.Proposal{}, mapError(resp, err)
	}
	conv := p.toProposal(pr)

	reviews, err := p.listReviews(ctx, repo, num)
	if err != nil {
		return domain.Proposal{}, err
	}
	conv.Approved, conv.ChangesRequested, conv.ReviewedAtHead = p.summarizeReviews(reviews, conv.HeadSHA, conv.Author)
	return conv, nil
}

func (p *Provider) listReviews(ctx context.Context, repo domain.RepoRef, num int) ([]*gh.PullRequestReview, error) {
	opts := &gh.ListOptions{PerPage: defaultPageSize}
	var all []*gh.PullRequestReview
	for {
		revs, resp, err := p.client.PullRequests.ListReviews(ctx, repo.Owner, repo.Name, num, opts)
		if err != nil {
			return nil, mapError(resp, err)
		}
		all = append(all, revs...)
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

func (p *Provider) summarizeReviews(reviews []*gh.PullRequestReview, headSHA, prAuthor string) (approved, changesRequested, reviewedAtHead bool) {
	if len(reviews) == 0 {
		return false, false, false
	}
	ordered := append([]*gh.PullRequestReview(nil), reviews...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ti := ordered[i].GetSubmittedAt().Time
		tj := ordered[j].GetSubmittedAt().Time
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return ordered[i].GetID() < ordered[j].GetID()
	})

	decisions := make(map[string]string)
	for _, r := range ordered {
		if r == nil {
			continue
		}
		state := strings.ToUpper(r.GetState())
		if state == "DISMISSED" || state == "PENDING" || state == "" {
			continue
		}
		if headSHA != "" && r.GetCommitID() != headSHA {
			continue
		}
		login := r.GetUser().GetLogin()
		reviewer := strings.ToLower(login)
		if reviewer == "" || (prAuthor != "" && strings.EqualFold(reviewer, prAuthor)) {
			continue
		}
		trust := p.resolveTrustUser(r.GetUser(), r.GetAuthorAssociation())
		if !trust.IsTrusted() || trust == domain.TrustBot {
			continue
		}
		switch state {
		case "APPROVED":
			reviewedAtHead = true
			decisions[reviewer] = state
		case "CHANGES_REQUESTED":
			reviewedAtHead = true
			decisions[reviewer] = state
		case "COMMENTED":
			if strings.TrimSpace(r.GetBody()) != "" {
				reviewedAtHead = true
			}
		}
	}
	for _, state := range decisions {
		switch state {
		case "APPROVED":
			approved = true
		case "CHANGES_REQUESTED":
			changesRequested = true
		}
	}
	return approved, changesRequested, reviewedAtHead
}

func (p *Provider) ListComments(ctx context.Context, repo domain.RepoRef, id domain.ItemID) ([]domain.Comment, error) {
	num, err := parseItemID(id)
	if err != nil {
		return nil, err
	}

	var out []domain.Comment

	// 1. Issue conversation comments.
	icOpts := &gh.IssueListCommentsOptions{ListOptions: gh.ListOptions{PerPage: defaultPageSize}}
	for {
		comments, resp, err := p.client.Issues.ListComments(ctx, repo.Owner, repo.Name, num, icOpts)
		if err != nil {
			return nil, mapError(resp, err)
		}
		for _, c := range comments {
			if c == nil {
				continue
			}
			login := c.GetUser().GetLogin()
			out = append(out, domain.Comment{
				ID:        domain.CommentID(fmt.Sprintf("ic:%d", c.GetID())),
				Kind:      domain.CommentConversation,
				Author:    login,
				IsBot:     p.isBotUser(c.GetUser()),
				Trust:     p.resolveTrustUser(c.GetUser(), c.GetAuthorAssociation()),
				Body:      c.GetBody(),
				CreatedAt: c.GetCreatedAt().Time,
			})
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		icOpts.Page = resp.NextPage
	}

	// 2. Inline PR review comments (404 on plain issues is ignored).
	rcOpts := &gh.PullRequestListCommentsOptions{ListOptions: gh.ListOptions{PerPage: defaultPageSize}}
	for {
		comments, resp, err := p.client.PullRequests.ListComments(ctx, repo.Owner, repo.Name, num, rcOpts)
		if err != nil {
			mapped := mapError(resp, err)
			if errors.Is(mapped, vcs.ErrNotFound) {
				break
			}
			return nil, mapped
		}
		for _, c := range comments {
			if c == nil {
				continue
			}
			login := c.GetUser().GetLogin()
			line := c.GetLine()
			if line == 0 {
				line = c.GetOriginalLine()
			}
			threadID := fmt.Sprintf("rc:%d", c.GetID())
			if c.GetInReplyTo() != 0 {
				threadID = fmt.Sprintf("rc:%d", c.GetInReplyTo())
			}
			out = append(out, domain.Comment{
				ID:        domain.CommentID(fmt.Sprintf("rc:%d", c.GetID())),
				ThreadID:  threadID,
				Kind:      domain.CommentInline,
				Author:    login,
				IsBot:     p.isBotUser(c.GetUser()),
				Trust:     p.resolveTrustUser(c.GetUser(), c.GetAuthorAssociation()),
				Body:      c.GetBody(),
				Path:      c.GetPath(),
				Line:      line,
				CreatedAt: c.GetCreatedAt().Time,
			})
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		rcOpts.Page = resp.NextPage
	}

	// 3. Non-empty PR review summary bodies (404 on plain issues is ignored).
	reviews, err := p.listReviews(ctx, repo, num)
	if err != nil && !errors.Is(err, vcs.ErrNotFound) {
		return nil, err
	}
	for _, r := range reviews {
		if r == nil || strings.TrimSpace(r.GetBody()) == "" {
			continue
		}
		// Skip APPROVED review summaries (e.g. "LGTM") so approving a PR does not
		// trigger a care-comments turn; inline review comments are fetched separately.
		if strings.EqualFold(r.GetState(), "APPROVED") || strings.EqualFold(r.GetState(), "PENDING") {
			continue
		}
		login := r.GetUser().GetLogin()
		out = append(out, domain.Comment{
			ID:        domain.CommentID(fmt.Sprintf("rv:%d", r.GetID())),
			Kind:      domain.CommentReviewSummary,
			Author:    login,
			IsBot:     p.isBotUser(r.GetUser()),
			Trust:     p.resolveTrustUser(r.GetUser(), r.GetAuthorAssociation()),
			Body:      r.GetBody(),
			CreatedAt: r.GetSubmittedAt().Time,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (p *Provider) GetChecks(ctx context.Context, repo domain.RepoRef, headSHA string) (domain.CheckSummary, error) {
	summary := domain.CheckSummary{State: domain.CheckNone}
	total := 0
	hasFailing := false
	hasPending := false

	// 1. Checks API.
	crOpts := &gh.ListCheckRunsOptions{
		Filter:      gh.Ptr("latest"),
		ListOptions: gh.ListOptions{PerPage: defaultPageSize},
	}
	for {
		res, resp, err := p.client.Checks.ListCheckRunsForRef(ctx, repo.Owner, repo.Name, headSHA, crOpts)
		if err != nil {
			return domain.CheckSummary{}, mapError(resp, err)
		}
		for _, cr := range res.CheckRuns {
			if cr == nil {
				continue
			}
			total++
			if !strings.EqualFold(cr.GetStatus(), "completed") {
				hasPending = true
				summary.Pending = append(summary.Pending, cr.GetName())
				continue
			}
			switch strings.ToLower(cr.GetConclusion()) {
			case "success", "neutral", "skipped":
				// Passing.
			default:
				hasFailing = true
				summary.Failed = append(summary.Failed, domain.CheckFailure{
					Name:    cr.GetName(),
					URL:     firstNonEmpty(cr.GetHTMLURL(), cr.GetDetailsURL()),
					Summary: truncateUTF8(formatCheckOutput(cr.GetOutput()), maxCheckFailureSnippet),
				})
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		crOpts.Page = resp.NextPage
	}

	// 2. Legacy Commit Status API.
	stOpts := &gh.ListOptions{PerPage: defaultPageSize}
	for {
		cs, resp, err := p.client.Repositories.GetCombinedStatus(ctx, repo.Owner, repo.Name, headSHA, stOpts)
		if err != nil {
			return domain.CheckSummary{}, mapError(resp, err)
		}
		for _, st := range cs.Statuses {
			if st == nil {
				continue
			}
			total++
			switch strings.ToLower(st.GetState()) {
			case "success":
				// Passing.
			case "pending":
				hasPending = true
				summary.Pending = append(summary.Pending, st.GetContext())
			default: // "failure", "error", etc.
				hasFailing = true
				summary.Failed = append(summary.Failed, domain.CheckFailure{
					Name:    st.GetContext(),
					URL:     st.GetTargetURL(),
					Summary: truncateUTF8(st.GetDescription(), maxCheckFailureSnippet),
				})
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		stOpts.Page = resp.NextPage
	}

	switch {
	case hasFailing:
		summary.State = domain.CheckFailing
	case hasPending:
		summary.State = domain.CheckPending
	case total > 0:
		summary.State = domain.CheckGreen
	default:
		summary.State = domain.CheckNone
	}
	return summary, nil
}

func formatCheckOutput(out *gh.CheckRunOutput) string {
	if out == nil {
		return ""
	}
	var parts []string
	for _, s := range []string{out.GetTitle(), out.GetSummary(), out.GetText()} {
		if t := strings.TrimSpace(s); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

func (p *Provider) GetDiff(ctx context.Context, repo domain.RepoRef, id domain.ItemID, maxBytes int) (string, error) {
	num, err := parseItemID(id)
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("repos/%s/%s/pulls/%d", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), num)
	req, err := p.client.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github.v3.diff")
	resp, err := p.client.BareDo(ctx, req)
	if err != nil {
		return "", mapError(resp, err)
	}
	defer resp.Body.Close()

	if maxBytes > 0 {
		data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
		if err != nil {
			return "", err
		}
		raw := string(data)
		if len(data) > maxBytes {
			const note = "\n... (truncated)"
			if maxBytes > len(note) {
				return truncateUTF8(raw, maxBytes-len(note)) + note, nil
			}
			return truncateUTF8(raw, maxBytes), nil
		}
		return raw, nil
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (p *Provider) UpsertKeyedComment(ctx context.Context, repo domain.RepoRef, id domain.ItemID, key, body string) (domain.CommentID, error) {
	num, err := parseItemID(id)
	if err != nil {
		return "", err
	}
	if strings.Contains(key, "-->") || strings.IndexFunc(key, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("github: invalid comment key %q", key)
	}
	marker := fmt.Sprintf("<!-- overseer:key=%s -->", key)
	fullBody := marker + "\n" + body

	var existingID int64
	if p.botLogin != "" {
		opts := &gh.IssueListCommentsOptions{ListOptions: gh.ListOptions{PerPage: defaultPageSize}}
		for {
			comments, resp, err := p.client.Issues.ListComments(ctx, repo.Owner, repo.Name, num, opts)
			if err != nil {
				return "", mapError(resp, err)
			}
			for _, c := range comments {
				if c != nil && strings.EqualFold(c.GetUser().GetLogin(), p.botLogin) && strings.Contains(c.GetBody(), marker) {
					existingID = c.GetID()
					break
				}
			}
			if existingID != 0 || resp == nil || resp.NextPage == 0 {
				break
			}
			opts.Page = resp.NextPage
		}
	}

	if existingID != 0 {
		updated, resp, err := p.client.Issues.EditComment(ctx, repo.Owner, repo.Name, existingID, &gh.IssueComment{
			Body: gh.Ptr(fullBody),
		})
		if err != nil {
			return "", mapError(resp, err)
		}
		return domain.CommentID(fmt.Sprintf("ic:%d", updated.GetID())), nil
	}

	return p.PostComment(ctx, repo, id, fullBody)
}

func (p *Provider) PostComment(ctx context.Context, repo domain.RepoRef, id domain.ItemID, body string) (domain.CommentID, error) {
	num, err := parseItemID(id)
	if err != nil {
		return "", err
	}
	created, resp, err := p.client.Issues.CreateComment(ctx, repo.Owner, repo.Name, num, &gh.IssueComment{
		Body: gh.Ptr(body),
	})
	if err != nil {
		return "", mapError(resp, err)
	}
	return domain.CommentID(fmt.Sprintf("ic:%d", created.GetID())), nil
}

func (p *Provider) ReplyToComment(ctx context.Context, repo domain.RepoRef, id domain.ItemID, parent domain.CommentID, body string) (domain.CommentID, error) {
	num, err := parseItemID(id)
	if err != nil {
		return "", err
	}
	raw := string(parent)
	switch {
	case strings.HasPrefix(raw, "rc:"):
		parentID, err := strconv.ParseInt(strings.TrimPrefix(raw, "rc:"), 10, 64)
		if err != nil {
			return "", fmt.Errorf("invalid review comment ID %q: %w", parent, err)
		}
		existing, resp, err := p.client.PullRequests.GetComment(ctx, repo.Owner, repo.Name, parentID)
		if err != nil {
			return "", mapError(resp, err)
		}
		if existing != nil && existing.GetInReplyTo() != 0 {
			parentID = existing.GetInReplyTo()
		}
		created, resp, err := p.client.PullRequests.CreateCommentInReplyTo(ctx, repo.Owner, repo.Name, num, body, parentID)
		if err != nil {
			return "", mapError(resp, err)
		}
		return domain.CommentID(fmt.Sprintf("rc:%d", created.GetID())), nil
	case strings.HasPrefix(raw, "ic:"), strings.HasPrefix(raw, "rv:"):
		return p.PostComment(ctx, repo, id, body)
	default:
		return "", fmt.Errorf("unsupported parent comment ID prefix: %q", parent)
	}
}

func (p *Provider) SubmitReview(ctx context.Context, repo domain.RepoRef, id domain.ItemID, rev vcs.ReviewSubmission) error {
	num, err := parseItemID(id)
	if err != nil {
		return err
	}
	var event string
	switch rev.Verdict {
	case domain.VerdictApprove:
		event = "APPROVE"
	case domain.VerdictRequestChanges:
		event = "REQUEST_CHANGES"
	case domain.VerdictComment:
		event = "COMMENT"
	default:
		return fmt.Errorf("unsupported review verdict: %q", rev.Verdict)
	}

	req := &gh.PullRequestReviewRequest{
		Body:  gh.Ptr(rev.Summary),
		Event: gh.Ptr(event),
	}
	if rev.HeadSHA != "" {
		req.CommitID = gh.Ptr(rev.HeadSHA)
	}
	for _, ic := range rev.InlineComments {
		line := ic.Line
		req.Comments = append(req.Comments, &gh.DraftReviewComment{
			Path: gh.Ptr(ic.Path),
			Line: gh.Ptr(line),
			Side: gh.Ptr("RIGHT"),
			Body: gh.Ptr(ic.Body),
		})
	}
	_, resp, err := p.client.PullRequests.CreateReview(ctx, repo.Owner, repo.Name, num, req)
	return mapError(resp, err)
}

func (p *Provider) CreateProposal(ctx context.Context, repo domain.RepoRef, req vcs.CreateProposalReq) (domain.Proposal, error) {
	head := req.HeadBranch
	if p.useFork && !strings.Contains(head, ":") {
		head = fmt.Sprintf("%s:%s", p.forkOwner, req.HeadBranch)
	}
	created, resp, err := p.client.PullRequests.Create(ctx, repo.Owner, repo.Name, &gh.NewPullRequest{
		Title: gh.Ptr(req.Title),
		Body:  gh.Ptr(req.Body),
		Base:  gh.Ptr(req.BaseBranch),
		Head:  gh.Ptr(head),
		Draft: gh.Ptr(req.Draft),
	})
	if err != nil {
		return domain.Proposal{}, mapError(resp, err)
	}
	return p.toProposal(created), nil
}

func (p *Provider) AddLabels(ctx context.Context, repo domain.RepoRef, id domain.ItemID, labels ...string) error {
	if len(labels) == 0 {
		return nil
	}
	num, err := parseItemID(id)
	if err != nil {
		return err
	}
	_, resp, err := p.client.Issues.AddLabelsToIssue(ctx, repo.Owner, repo.Name, num, labels)
	return mapError(resp, err)
}

func (p *Provider) RemoveLabels(ctx context.Context, repo domain.RepoRef, id domain.ItemID, labels ...string) error {
	if len(labels) == 0 {
		return nil
	}
	num, err := parseItemID(id)
	if err != nil {
		return err
	}
	for _, label := range labels {
		resp, err := p.client.Issues.RemoveLabelForIssue(ctx, repo.Owner, repo.Name, num, label)
		if err != nil {
			mapped := mapError(resp, err)
			if errors.Is(mapped, vcs.ErrNotFound) {
				continue
			}
			return mapped
		}
	}
	return nil
}

func (p *Provider) toIssue(iss *gh.Issue) domain.Issue {
	login := iss.GetUser().GetLogin()
	return domain.Issue{
		ID:          domain.ItemID(strconv.Itoa(iss.GetNumber())),
		Title:       iss.GetTitle(),
		Body:        iss.GetBody(),
		State:       iss.GetState(),
		URL:         iss.GetHTMLURL(),
		Author:      login,
		AuthorTrust: p.resolveTrustUser(iss.GetUser(), iss.GetAuthorAssociation()),
		Labels:      extractLabels(iss.Labels),
		Assignees:   extractLogins(iss.Assignees),
		UpdatedAt:   iss.GetUpdatedAt().Time,
	}
}

func (p *Provider) toProposal(pr *gh.PullRequest) domain.Proposal {
	login := pr.GetUser().GetLogin()
	state := pr.GetState()
	if pr.GetMerged() {
		state = "merged"
	}
	mergeable := domain.MergeUnknown
	if pr.Mergeable != nil {
		if *pr.Mergeable {
			mergeable = domain.MergeClean
		} else {
			mergeable = domain.MergeConflicting
		}
	}
	return domain.Proposal{
		ID:               domain.ItemID(strconv.Itoa(pr.GetNumber())),
		Title:            pr.GetTitle(),
		Body:             pr.GetBody(),
		State:            state,
		URL:              pr.GetHTMLURL(),
		Draft:            pr.GetDraft(),
		Author:           login,
		AuthorTrust:      p.resolveTrustUser(pr.GetUser(), pr.GetAuthorAssociation()),
		Labels:           extractLabels(pr.Labels),
		Assignees:        extractLogins(pr.Assignees),
		BaseBranch:       pr.GetBase().GetRef(),
		BaseSHA:          pr.GetBase().GetSHA(),
		HeadBranch:       pr.GetHead().GetRef(),
		HeadSHA:          pr.GetHead().GetSHA(),
		HeadRepoCloneURL: pr.GetHead().GetRepo().GetCloneURL(),
		Mergeable:        mergeable,
		ClosingIssueIDs:  parseClosingIssueIDs(pr.GetBody()),
		UpdatedAt:        pr.GetUpdatedAt().Time,
	}
}

func (p *Provider) resolveTrustUser(u *gh.User, association string) domain.TrustLevel {
	login := u.GetLogin()
	ll := strings.ToLower(login)
	// Non-reviewer peer bots (watcher/coder/agent) stay TrustBot even if also
	// listed in github.allowlisted_bots.
	if _, ok := p.peerBots[ll]; ok {
		return domain.TrustBot
	}
	// Check allowlistedBots before p.botLogin so overlapping watcher == reviewer
	// (or single-bot) configs still trust their own reviews/comments.
	if _, ok := p.allowlistedBots[ll]; ok {
		return domain.TrustMember
	}
	if p.botLogin != "" && strings.EqualFold(login, p.botLogin) {
		return domain.TrustBot
	}
	// Non-allowlisted GitHub Bot accounts are untrusted so they cannot bypass
	// trusted_author: true on issue rules.
	if u != nil && (strings.EqualFold(u.GetType(), "Bot") || strings.HasSuffix(ll, "[bot]")) {
		return domain.TrustExternal
	}
	assoc := strings.ToUpper(association)
	if assoc == "OWNER" {
		return domain.TrustOwner
	}
	if assoc == "MEMBER" {
		return domain.TrustMember
	}
	if _, ok := p.trustedUsers[ll]; ok {
		return domain.TrustMember
	}
	if assoc == "COLLABORATOR" {
		return domain.TrustCollaborator
	}
	return domain.TrustExternal
}

func (p *Provider) isBotUser(u *gh.User) bool {
	if u == nil {
		return false
	}
	login := u.GetLogin()
	if p.botLogin != "" && strings.EqualFold(login, p.botLogin) {
		return true
	}
	return strings.EqualFold(u.GetType(), "Bot") || strings.HasSuffix(strings.ToLower(login), "[bot]")
}

func extractLabels(labels []*gh.Label) []string {
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		if l != nil && l.GetName() != "" {
			out = append(out, l.GetName())
		}
	}
	return out
}

func extractLogins(users []*gh.User) []string {
	if len(users) == 0 {
		return nil
	}
	out := make([]string, 0, len(users))
	for _, u := range users {
		if u != nil && u.GetLogin() != "" {
			out = append(out, u.GetLogin())
		}
	}
	return out
}

func parseClosingIssueIDs(body string) []domain.ItemID {
	matches := closingIssueRe.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]domain.ItemID, 0, len(matches))
	for _, m := range matches {
		if _, ok := seen[m[1]]; ok {
			continue
		}
		seen[m[1]] = struct{}{}
		out = append(out, domain.ItemID(m[1]))
	}
	return out
}

func parseItemID(id domain.ItemID) (int, error) {
	n, err := strconv.Atoi(string(id))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("github: invalid item ID %q", id)
	}
	return n, nil
}

func mapError(resp *gh.Response, err error) error {
	if err == nil {
		return nil
	}
	var rlErr *gh.RateLimitError
	if errors.As(err, &rlErr) {
		return fmt.Errorf("%w: %v", vcs.ErrRateLimited, err)
	}
	var abuseErr *gh.AbuseRateLimitError
	if errors.As(err, &abuseErr) {
		return fmt.Errorf("%w: %v", vcs.ErrRateLimited, err)
	}

	var statusCode int
	var hdr http.Header
	if resp != nil && resp.Response != nil {
		statusCode = resp.StatusCode
		hdr = resp.Header
	} else {
		var ghErr *gh.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response != nil {
			statusCode = ghErr.Response.StatusCode
			hdr = ghErr.Response.Header
		}
	}

	switch statusCode {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %v", vcs.ErrNotFound, err)
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %v", vcs.ErrUnauthorized, err)
	case http.StatusTooManyRequests:
		return fmt.Errorf("%w: %v", vcs.ErrRateLimited, err)
	case http.StatusForbidden:
		if isRateLimitResponse(hdr, err) {
			return fmt.Errorf("%w: %v", vcs.ErrRateLimited, err)
		}
		return err
	case http.StatusConflict, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %v", vcs.ErrConflict, err)
	default:
		return err
	}
}

func isRateLimitResponse(hdr http.Header, err error) bool {
	if hdr != nil {
		if hdr.Get("X-RateLimit-Remaining") == "0" || hdr.Get("Retry-After") != "" {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "rate limit") || strings.Contains(msg, "secondary rate")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
