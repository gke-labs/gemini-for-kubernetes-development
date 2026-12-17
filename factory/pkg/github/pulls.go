package github

import (
	"context"
	"fmt"

	githubv39 "github.com/google/go-github/v39/github"
)

// GetPullRequest returns a single pull request. Callers that need to tell "does
// not exist" apart from a transient failure should test the error with
// IsNotFound.
func (c *Client) GetPullRequest(ctx context.Context, number int) (*githubv39.PullRequest, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	pr, _, err := c.gh.PullRequests.Get(ctx, c.owner, c.repo, number)
	if err != nil {
		return nil, fmt.Errorf("fetching PR #%d: %w", number, err)
	}
	return pr, nil
}

// ListOpenPRs returns every open pull request in the repository, following
// pagination.
func (c *Client) ListOpenPRs(ctx context.Context) ([]*githubv39.PullRequest, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	var all []*githubv39.PullRequest
	opt := &githubv39.PullRequestListOptions{
		State:       "open",
		ListOptions: githubv39.ListOptions{PerPage: 100},
	}
	for {
		prs, resp, err := c.gh.PullRequests.List(ctx, c.owner, c.repo, opt)
		if err != nil {
			return nil, err
		}
		all = append(all, prs...)
		if resp == nil || resp.NextPage == 0 {
			return all, nil
		}
		opt.Page = resp.NextPage
	}
}

// ListCommits returns every commit on a pull request, following pagination.
func (c *Client) ListCommits(ctx context.Context, number int) ([]*githubv39.RepositoryCommit, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	var all []*githubv39.RepositoryCommit
	opt := &githubv39.ListOptions{PerPage: 100}
	for {
		commits, resp, err := c.gh.PullRequests.ListCommits(ctx, c.owner, c.repo, number, opt)
		if err != nil {
			return nil, err
		}
		all = append(all, commits...)
		if resp == nil || resp.NextPage == 0 {
			return all, nil
		}
		opt.Page = resp.NextPage
	}
}

// ListReviews returns every review submitted on a pull request, following
// pagination.
func (c *Client) ListReviews(ctx context.Context, number int) ([]*githubv39.PullRequestReview, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	var all []*githubv39.PullRequestReview
	opt := &githubv39.ListOptions{PerPage: 100}
	for {
		reviews, resp, err := c.gh.PullRequests.ListReviews(ctx, c.owner, c.repo, number, opt)
		if err != nil {
			return nil, err
		}
		all = append(all, reviews...)
		if resp == nil || resp.NextPage == 0 {
			return all, nil
		}
		opt.Page = resp.NextPage
	}
}

// ListReviewComments returns the inline comments belonging to one review of a
// pull request, following pagination.
//
// Prefer ListAllReviewComments when the comments of every review are wanted:
// this endpoint is per-review, so asking it for all of them costs one request
// per review, and a long-lived pull request accumulates reviews without bound.
func (c *Client) ListReviewComments(ctx context.Context, number int, reviewID int64) ([]*githubv39.PullRequestComment, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	var all []*githubv39.PullRequestComment
	opt := &githubv39.ListOptions{PerPage: 100}
	for {
		comments, resp, err := c.gh.PullRequests.ListReviewComments(ctx, c.owner, c.repo, number, reviewID, opt)
		if err != nil {
			return nil, err
		}
		all = append(all, comments...)
		if resp == nil || resp.NextPage == 0 {
			return all, nil
		}
		opt.Page = resp.NextPage
	}
}

// ListAllReviewComments returns every inline review comment on a pull request,
// following pagination.
//
// This is the whole-pull-request endpoint rather than the per-review one, which
// is the point: it answers in a single paginated call what ListReviewComments
// answers in one call per review. Each comment carries the review it belongs to
// in PullRequestReviewID, so the per-review grouping the caller wants is
// recovered locally instead of being bought a request at a time.
func (c *Client) ListAllReviewComments(ctx context.Context, number int) ([]*githubv39.PullRequestComment, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	var all []*githubv39.PullRequestComment
	opt := &githubv39.PullRequestListCommentsOptions{
		ListOptions: githubv39.ListOptions{PerPage: 100},
	}
	for {
		comments, resp, err := c.gh.PullRequests.ListComments(ctx, c.owner, c.repo, number, opt)
		if err != nil {
			return nil, err
		}
		all = append(all, comments...)
		if resp == nil || resp.NextPage == 0 {
			return all, nil
		}
		opt.Page = resp.NextPage
	}
}

// IsInMergeQueue reports whether a pull request is currently sitting in the
// repository's merge queue.
func (c *Client) IsInMergeQueue(ctx context.Context, number int) (bool, error) {
	return IsPRInMergeQueue(ctx, c.owner, c.repo, number)
}

// MarkPullRequestReady marks draft PR number ready for review (GraphQL's
// markPullRequestReadyForReview: REST cannot); a PR ready already is left
// as it is.
func (c *Client) MarkPullRequestReady(ctx context.Context, number int) error {
	if !c.Ready() {
		return errNoClient
	}
	pr, err := c.GetPullRequest(ctx, number)
	if err != nil {
		return err
	}
	if !pr.GetDraft() {
		return nil
	}
	req, err := c.gh.NewRequest("POST", "graphql", map[string]any{
		"query":     `mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{isDraft}}}`,
		"variables": map[string]string{"id": pr.GetNodeID()},
	})
	if err != nil {
		return err
	}
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.gh.Do(ctx, req, &resp); err != nil {
		return fmt.Errorf("marking #%d ready for review: %w", number, err)
	}
	if len(resp.Errors) > 0 {
		return fmt.Errorf("marking #%d ready for review: %s", number, resp.Errors[0].Message)
	}
	return nil
}

// PRHandover is what people have done with a pull request handed to them:
// whether it is a draft, approved (its review decision, or any latest
// review approving), in the merge queue, or set to merge on its own.
type PRHandover struct {
	Draft        bool
	Approved     bool
	InMergeQueue bool
	AutoMerge    bool
}

// ActedOn is whether people have moved a PR handed to them towards merging:
// a draft never is (not handed over); otherwise approved, queued, or set to
// merge on its own.
func (h PRHandover) ActedOn() bool {
	return !h.Draft && (h.Approved || h.InMergeQueue || h.AutoMerge)
}

// PullRequestHandover reads a pull request's PRHandover in one GraphQL query.
func (c *Client) PullRequestHandover(ctx context.Context, number int) (PRHandover, error) {
	if !c.Ready() {
		return PRHandover{}, errNoClient
	}
	req, err := c.gh.NewRequest("POST", "graphql", map[string]any{
		"query": `query($owner:String!,$repo:String!,$n:Int!){repository(owner:$owner,name:$repo){pullRequest(number:$n){
  isDraft reviewDecision mergeQueueEntry{state} autoMergeRequest{enabledAt}
  latestOpinionatedReviews(first:50){nodes{state}}}}}`,
		"variables": map[string]any{"owner": c.owner, "repo": c.repo, "n": number},
	})
	if err != nil {
		return PRHandover{}, err
	}
	var resp struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					IsDraft          bool                        `json:"isDraft"`
					ReviewDecision   string                      `json:"reviewDecision"`
					MergeQueueEntry  *struct{ State string }     `json:"mergeQueueEntry"`
					AutoMergeRequest *struct{ EnabledAt string } `json:"autoMergeRequest"`
					Reviews          struct {
						Nodes []struct {
							State string `json:"state"`
						} `json:"nodes"`
					} `json:"latestOpinionatedReviews"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.gh.Do(ctx, req, &resp); err != nil {
		return PRHandover{}, fmt.Errorf("reading #%d's reviews and merge state: %w", number, err)
	}
	if len(resp.Errors) > 0 {
		return PRHandover{}, fmt.Errorf("reading #%d's reviews and merge state: %s", number, resp.Errors[0].Message)
	}
	pr := resp.Data.Repository.PullRequest
	if pr == nil {
		return PRHandover{}, fmt.Errorf("reading #%d's reviews and merge state: no such pull request", number)
	}
	h := PRHandover{Draft: pr.IsDraft, Approved: pr.ReviewDecision == "APPROVED", InMergeQueue: pr.MergeQueueEntry != nil, AutoMerge: pr.AutoMergeRequest != nil}
	for _, r := range pr.Reviews.Nodes {
		if r.State == "APPROVED" {
			h.Approved = true
		}
	}
	return h, nil
}
