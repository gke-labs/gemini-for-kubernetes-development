package github

import (
	"context"
	"fmt"
	"strings"

	githubv39 "github.com/google/go-github/v39/github"
)

// GetIssue returns a single issue. GitHub also serves pull requests from this
// endpoint, so the result may describe a PR; test PullRequestLinks to tell.
//
// Callers that need to tell "does not exist" apart from a transient failure
// should test the error with IsNotFound.
func (c *Client) GetIssue(ctx context.Context, number int) (*githubv39.Issue, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	issue, _, err := c.gh.Issues.Get(ctx, c.owner, c.repo, number)
	if err != nil {
		return nil, fmt.Errorf("fetching issue #%d: %w", number, err)
	}
	return issue, nil
}

// ListIssues returns one page of issues matching opts, along with the response
// so the caller can follow pagination.
//
// Pagination is left to the caller here, unlike the other list helpers on this
// type. Scanners page these queries themselves so they can stop early once they
// have enough candidates for a cycle, rather than draining a backlog of
// thousands of issues before doing any work.
func (c *Client) ListIssues(ctx context.Context, opts *githubv39.IssueListByRepoOptions) ([]*githubv39.Issue, *githubv39.Response, error) {
	if !c.Ready() {
		return nil, nil, errNoClient
	}
	return c.gh.Issues.ListByRepo(ctx, c.owner, c.repo, opts)
}

// AddLabels applies labels to an issue or pull request. Labels already present
// are left alone rather than reported as an error.
func (c *Client) AddLabels(ctx context.Context, number int, labels []string) error {
	if !c.Ready() {
		return errNoClient
	}

	if _, _, err := c.gh.Issues.AddLabelsToIssue(ctx, c.owner, c.repo, number, labels); err != nil {
		return fmt.Errorf("adding labels %v to #%d: %w", labels, number, err)
	}
	return nil
}

// LabelExists reports whether the repository has a label of that name.
func (c *Client) LabelExists(ctx context.Context, name string) (bool, error) {
	if !c.Ready() {
		return false, errNoClient
	}
	_, _, err := c.gh.Issues.GetLabel(ctx, c.owner, c.repo, name)
	switch {
	case err == nil:
		return true, nil
	case IsNotFound(err):
		return false, nil
	}
	return false, fmt.Errorf("looking up label %q: %w", name, err)
}

// IsLabelCreateRefused reports whether GitHub refused a write because one
// of its labels does not exist and the caller may not create labels: a
// label named on an issue that the repository lacks is created on the fly,
// which takes more than triage access.
func IsLabelCreateRefused(err error) bool {
	return err != nil && strings.Contains(err.Error(), "permission to create labels")
}

// RemoveLabel removes a single label from an issue or pull request. Removing a
// label that is not applied reports a not-found error, which callers can
// recognise with IsNotFound and treat as success.
func (c *Client) RemoveLabel(ctx context.Context, number int, label string) error {
	if !c.Ready() {
		return errNoClient
	}

	if _, err := c.gh.Issues.RemoveLabelForIssue(ctx, c.owner, c.repo, number, label); err != nil {
		return fmt.Errorf("removing label %q from #%d: %w", label, number, err)
	}
	return nil
}

// AddAssignees assigns users to an issue or pull request.
func (c *Client) AddAssignees(ctx context.Context, number int, assignees []string) error {
	if !c.Ready() {
		return errNoClient
	}

	if _, _, err := c.gh.Issues.AddAssignees(ctx, c.owner, c.repo, number, assignees); err != nil {
		return fmt.Errorf("assigning %v to #%d: %w", assignees, number, err)
	}
	return nil
}

// RemoveAssignees unassigns users from an issue or pull request.
func (c *Client) RemoveAssignees(ctx context.Context, number int, assignees []string) error {
	if !c.Ready() {
		return errNoClient
	}

	if _, _, err := c.gh.Issues.RemoveAssignees(ctx, c.owner, c.repo, number, assignees); err != nil {
		return fmt.Errorf("unassigning %v from #%d: %w", assignees, number, err)
	}
	return nil
}

// SearchIssues runs a GitHub search query. The query is passed through as
// written, so callers are responsible for scoping it to this repository.
func (c *Client) SearchIssues(ctx context.Context, query string, opts *githubv39.SearchOptions) (*githubv39.IssuesSearchResult, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	result, _, err := c.gh.Search.Issues(ctx, query, opts)
	if err != nil {
		return nil, fmt.Errorf("searching issues: %w", err)
	}
	return result, nil
}

// CreateIssue opens an issue and returns its number.
func (c *Client) CreateIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	if !c.Ready() {
		return 0, errNoClient
	}

	req := &githubv39.IssueRequest{Title: githubv39.String(title), Body: githubv39.String(body)}
	if len(labels) > 0 {
		req.Labels = &labels
	}
	issue, _, err := c.gh.Issues.Create(ctx, c.owner, c.repo, req)
	if err != nil {
		return 0, fmt.Errorf("creating issue %q: %w", title, err)
	}
	return issue.GetNumber(), nil
}

// EditIssue replaces an issue's title and body.
func (c *Client) EditIssue(ctx context.Context, number int, title, body string) error {
	if !c.Ready() {
		return errNoClient
	}

	req := &githubv39.IssueRequest{Title: githubv39.String(title), Body: githubv39.String(body)}
	if _, _, err := c.gh.Issues.Edit(ctx, c.owner, c.repo, number, req); err != nil {
		return fmt.Errorf("editing #%d: %w", number, err)
	}
	return nil
}

// CloseIssue closes an issue as completed.
func (c *Client) CloseIssue(ctx context.Context, number int) error {
	if !c.Ready() {
		return errNoClient
	}

	req := &githubv39.IssueRequest{State: githubv39.String("closed")}
	if _, _, err := c.gh.Issues.Edit(ctx, c.owner, c.repo, number, req); err != nil {
		return fmt.Errorf("closing #%d: %w", number, err)
	}
	return nil
}

// SetIssueState opens or closes an issue: state "open", or "closed" with
// a reason ("completed", "not_planned"). go-github's IssueRequest predates
// state_reason, so this is the REST call itself.
func (c *Client) SetIssueState(ctx context.Context, number int, state, reason string) error {
	if !c.Ready() {
		return errNoClient
	}
	body := map[string]string{"state": state}
	if reason != "" {
		body["state_reason"] = reason
	}
	req, err := c.gh.NewRequest("PATCH", fmt.Sprintf("repos/%s/%s/issues/%d", c.owner, c.repo, number), body)
	if err != nil {
		return err
	}
	if _, err := c.gh.Do(ctx, req, nil); err != nil {
		return fmt.Errorf("setting #%d %s (%s): %w", number, state, reason, err)
	}
	return nil
}

// ListSubIssues returns the numbers of an issue's sub-issues.
func (c *Client) ListSubIssues(ctx context.Context, number int) ([]int, error) {
	if !c.Ready() {
		return nil, errNoClient
	}

	var out []int
	for page := 1; ; page++ {
		req, err := c.gh.NewRequest("GET", fmt.Sprintf("repos/%s/%s/issues/%d/sub_issues?per_page=100&page=%d", c.owner, c.repo, number, page), nil)
		if err != nil {
			return nil, err
		}
		var subs []struct {
			Number int `json:"number"`
		}
		resp, err := c.gh.Do(ctx, req, &subs)
		if err != nil {
			return nil, fmt.Errorf("listing the sub-issues of #%d: %w", number, err)
		}
		for _, s := range subs {
			out = append(out, s.Number)
		}
		if resp.NextPage == 0 {
			return out, nil
		}
	}
}

// subIssueRefsQuery lists an issue's sub-issues with only what an
// IssueRef needs. Unlike the REST sub-issue listing and the timeline, it
// asks for no embedded repository (whose pushed_at and open issue count
// change with every push and every issue in the repository), so an
// unchanged set of sub-issues reads the same each time.
const subIssueRefsQuery = `query($owner: String!, $repo: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $repo) {
    issue(number: $number) {
      subIssues(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes {
          number title body state stateReason
          labels(first: 100) { nodes { name } }
        }
      }
    }
  }
}`

// ListSubIssueRefs returns an issue's sub-issues as IssueRefs (number,
// title, body, open, state reason and labels; sub-issues are issues, never
// pull requests), in one paginated GraphQL query: on GraphQL's budget, not
// the REST rate limit.
func (c *Client) ListSubIssueRefs(ctx context.Context, number int) ([]IssueRef, error) {
	if !c.Ready() {
		return nil, errNoClient
	}
	var out []IssueRef
	vars := map[string]interface{}{"owner": c.owner, "repo": c.repo, "number": number}
	for {
		var data struct {
			Repository struct {
				Issue *struct {
					SubIssues struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []struct {
							Number      int    `json:"number"`
							Title       string `json:"title"`
							Body        string `json:"body"`
							State       string `json:"state"`
							StateReason string `json:"stateReason"`
							Labels      gqlList[struct {
								Name string `json:"name"`
							}] `json:"labels"`
						} `json:"nodes"`
					} `json:"subIssues"`
				} `json:"issue"`
			} `json:"repository"`
		}
		if err := c.graphQL(ctx, subIssueRefsQuery, vars, &data); err != nil {
			return nil, fmt.Errorf("listing the sub-issues of #%d: %w", number, err)
		}
		if data.Repository.Issue == nil {
			return nil, fmt.Errorf("listing the sub-issues of #%d: no such issue", number)
		}
		page := data.Repository.Issue.SubIssues
		for _, n := range page.Nodes {
			ref := IssueRef{
				Number: n.Number,
				Title:  n.Title,
				Body:   n.Body,
				Open:   n.State == "OPEN",
				// GraphQL's COMPLETED, NOT_PLANNED... as REST's completed,
				// not_planned...
				StateReason: strings.ToLower(n.StateReason),
			}
			for _, l := range n.Labels.Nodes {
				ref.Labels = append(ref.Labels, l.Name)
			}
			out = append(out, ref)
		}
		if !page.PageInfo.HasNextPage {
			return out, nil
		}
		vars["after"] = page.PageInfo.EndCursor
	}
}

// AddSubIssue makes child a sub-issue of parent. GitHub takes the child's
// id, not its number, so the child is fetched first.
func (c *Client) AddSubIssue(ctx context.Context, parent, child int) error {
	if !c.Ready() {
		return errNoClient
	}

	issue, _, err := c.gh.Issues.Get(ctx, c.owner, c.repo, child)
	if err != nil {
		return fmt.Errorf("fetching issue #%d: %w", child, err)
	}
	req, err := c.gh.NewRequest("POST", fmt.Sprintf("repos/%s/%s/issues/%d/sub_issues", c.owner, c.repo, parent), map[string]int64{"sub_issue_id": issue.GetID()})
	if err != nil {
		return err
	}
	if _, err := c.gh.Do(ctx, req, nil); err != nil {
		return fmt.Errorf("adding #%d as a sub-issue of #%d: %w", child, parent, err)
	}
	return nil
}
