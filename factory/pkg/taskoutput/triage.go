package taskoutput

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	githubv39 "github.com/google/go-github/v39/github"
)

// triageCloses are the ways the close action closes an issue, and what
// GitHub calls each (the REST state_reason; duplicate is GraphQL's).
var triageCloses = map[string]string{
	"completed":   "completed",
	"not_planned": "not_planned",
	"duplicate":   "duplicate",
}

var outcomeRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// maxBlockedBy bounds the dependencies one triage records.
const maxBlockedBy = 10

// validateTriage checks a Triage's acting fields: what close and block
// would do must be well formed before either is offered.
func validateTriage(t *Triage) error {
	if t.Outcome != "" && !outcomeRE.MatchString(t.Outcome) {
		return fmt.Errorf("triage outcome %q: lower-case letters, digits, - and _ (at most 64)", t.Outcome)
	}
	if t.Close != "" {
		if _, ok := triageCloses[t.Close]; !ok {
			return fmt.Errorf("triage close %q is not one of: completed, not_planned, duplicate", t.Close)
		}
	}
	if t.Close == "duplicate" && t.DuplicateOf <= 0 {
		return fmt.Errorf("triage close duplicate needs duplicate_of")
	}
	if t.DuplicateOf < 0 {
		return fmt.Errorf("triage duplicate_of %d is not an issue number", t.DuplicateOf)
	}
	if len(t.BlockedBy) > maxBlockedBy {
		return fmt.Errorf("triage blocked_by: %d issues, at most %d", len(t.BlockedBy), maxBlockedBy)
	}
	for name, nums := range map[string][]int{"blocked_by": t.BlockedBy, "partially_implemented_by": t.PartiallyImplementedBy, "related": t.Related} {
		for _, n := range nums {
			if n <= 0 {
				return fmt.Errorf("triage %s: %d is not an issue number", name, n)
			}
		}
	}
	return nil
}

// closeNoteMarker is hidden in the note the close action posts, once per
// task: found on an open issue, a person reopened it after the close.
func closeNoteMarker(doc *Document) string {
	if doc.Source.Task == "" {
		return ""
	}
	return fmt.Sprintf("<!-- factory:triage-close task=%s -->", doc.Source.Task)
}

// closeNote is what the close action says on the issue it closes.
func closeNote(t *Triage) string {
	var why string
	switch t.Close {
	case "duplicate":
		why = fmt.Sprintf("as a duplicate of #%d", t.DuplicateOf)
	case "not_planned":
		why = "as not planned"
	default:
		why = "as completed"
	}
	return fmt.Sprintf("Closed by triage %s. If the triage got this wrong, please reopen the issue.", why)
}

// applyClose closes a Triage's issue the way its close says, and says so
// on it, with a hint to reopen. No close, an issue already closed, or one
// a person reopened after this task closed it (its note is there) is left
// as it is; a close whose note did not get posted gets it on a second
// apply.
func applyClose(ctx context.Context, gh *githubv39.Client, doc *Document, dryRun bool, out io.Writer) error {
	t, err := doc.TriageSpec()
	if err != nil {
		return err
	}
	if t.Close == "" {
		return nil
	}
	owner, repo, num, err := issueTarget(doc)
	if err != nil {
		return err
	}
	if t.DuplicateOf == num {
		return fmt.Errorf("triage: #%d cannot be a duplicate of itself", num)
	}
	issue, _, err := gh.Issues.Get(ctx, owner, repo, num)
	if err != nil {
		return fmt.Errorf("reading #%d: %w", num, err)
	}
	noted := false
	if mark := closeNoteMarker(doc); mark != "" {
		if noted, err = hasComment(ctx, gh, owner, repo, num, mark); err != nil {
			return err
		}
	}
	prs, err := closingPRs(ctx, gh, owner, repo, num)
	if err != nil {
		return err
	}
	if issue.GetState() != "closed" {
		if noted {
			fmt.Fprintf(out, "%s was reopened after task %s closed it; leaving it open\n", doc.Target.URL, doc.Source.Task)
			return nil
		}
		if pr, ok := activePR(prs, time.Now()); ok {
			fmt.Fprintf(out, "Not closing %s: pull request #%d, which would close it, was updated %s (within %d days): it is being worked on\n",
				doc.Target.URL, pr.Number, pr.UpdatedAt.Format(time.DateOnly), ActivePRDays)
			return nil
		}
		fmt.Fprintf(out, "%s %s (%s)\n", doing(dryRun, "Closing", "close"), doc.Target.URL, closeWhy(t))
		if !dryRun {
			if err := closeIssue(ctx, gh, owner, repo, issue, t); err != nil {
				return err
			}
		}
	} else if noted || doc.Source.Task == "" {
		fmt.Fprintf(out, "%s is already closed\n", doc.Target.URL)
		return settlePRs(ctx, gh, doc, t, prs, owner, repo, num, dryRun, out)
	}
	if err := sayClosed(ctx, gh, doc, t, owner, repo, num, dryRun, out); err != nil {
		return err
	}
	return settlePRs(ctx, gh, doc, t, prs, owner, repo, num, dryRun, out)
}

// sayClosed is the close action's note on the issue it closed.
func sayClosed(ctx context.Context, gh *githubv39.Client, doc *Document, t *Triage, owner, repo string, num int, dryRun bool, out io.Writer) error {
	note := closeNote(t)
	fmt.Fprintf(out, "%s on %s: %s\n", doing(dryRun, "Commenting", "comment"), doc.Target.URL, note)
	if dryRun {
		return nil
	}
	body := doc.Comment.withPrefix(note)
	if mark := closeNoteMarker(doc); mark != "" {
		body += "\n\n" + mark
	}
	if _, _, err := gh.Issues.CreateComment(ctx, owner, repo, num, &githubv39.IssueComment{Body: &body}); err != nil {
		return fmt.Errorf("saying why #%d was closed: %w", num, err)
	}
	return nil
}

func closeWhy(t *Triage) string {
	if t.Close == "duplicate" {
		return fmt.Sprintf("duplicate of #%d", t.DuplicateOf)
	}
	return strings.ReplaceAll(t.Close, "_", " ")
}

// closeIssue closes issue: as a duplicate with GraphQL's closeIssue, which
// records what it duplicates, otherwise with REST and a state_reason (which
// go-github v39 does not know, hence the raw request).
func closeIssue(ctx context.Context, gh *githubv39.Client, owner, repo string, issue *githubv39.Issue, t *Triage) error {
	num := issue.GetNumber()
	if t.Close != "duplicate" {
		req, err := gh.NewRequest("PATCH", fmt.Sprintf("repos/%s/%s/issues/%d", owner, repo, num), map[string]string{"state": "closed", "state_reason": triageCloses[t.Close]})
		if err != nil {
			return err
		}
		if _, err := gh.Do(ctx, req, nil); err != nil {
			return fmt.Errorf("closing #%d: %w", num, err)
		}
		return nil
	}
	dup, _, err := gh.Issues.Get(ctx, owner, repo, t.DuplicateOf)
	if err != nil {
		return fmt.Errorf("reading #%d, which #%d duplicates: %w", t.DuplicateOf, num, err)
	}
	req, err := gh.NewRequest("POST", "graphql", map[string]any{
		"query":     `mutation($id:ID!,$dup:ID!){closeIssue(input:{issueId:$id,stateReason:DUPLICATE,duplicateIssueId:$dup}){issue{state}}}`,
		"variables": map[string]string{"id": issue.GetNodeID(), "dup": dup.GetNodeID()},
	})
	if err != nil {
		return err
	}
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := gh.Do(ctx, req, &resp); err != nil {
		return fmt.Errorf("closing #%d as a duplicate of #%d: %w", num, t.DuplicateOf, err)
	}
	if len(resp.Errors) > 0 {
		return fmt.Errorf("closing #%d as a duplicate of #%d: %s", num, t.DuplicateOf, resp.Errors[0].Message)
	}
	return nil
}

// applyBlock records each of a Triage's blocked_by as a GitHub "blocked
// by" dependency of its issue (the issue dependencies API, which go-github
// v39 does not know). One already recorded is skipped, so applying again
// adds nothing.
func applyBlock(ctx context.Context, gh *githubv39.Client, doc *Document, dryRun bool, out io.Writer) error {
	t, err := doc.TriageSpec()
	if err != nil {
		return err
	}
	if len(t.BlockedBy) == 0 {
		return nil
	}
	owner, repo, num, err := issueTarget(doc)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("repos/%s/%s/issues/%d/dependencies/blocked_by", owner, repo, num)
	req, err := gh.NewRequest("GET", path+"?per_page=100", nil)
	if err != nil {
		return err
	}
	var have []struct {
		Number int `json:"number"`
	}
	if _, err := gh.Do(ctx, req, &have); err != nil {
		return fmt.Errorf("listing what blocks #%d: %w", num, err)
	}
	var recorded []int
	for _, h := range have {
		recorded = append(recorded, h.Number)
	}
	for _, b := range t.BlockedBy {
		switch {
		case b == num:
			return fmt.Errorf("triage: #%d cannot block itself", num)
		case slices.Contains(recorded, b):
			fmt.Fprintf(out, "#%d already blocks %s\n", b, doc.Target.URL)
			continue
		}
		fmt.Fprintf(out, "%s #%d as blocking %s\n", doing(dryRun, "Recording", "record"), b, doc.Target.URL)
		if dryRun {
			continue
		}
		blocker, _, err := gh.Issues.Get(ctx, owner, repo, b)
		if err != nil {
			return fmt.Errorf("reading #%d, which blocks #%d: %w", b, num, err)
		}
		req, err := gh.NewRequest("POST", path, map[string]int64{"issue_id": blocker.GetID()})
		if err != nil {
			return err
		}
		if _, err := gh.Do(ctx, req, nil); err != nil {
			return fmt.Errorf("recording #%d as blocking #%d: %w", b, num, err)
		}
		recorded = append(recorded, b)
	}
	return nil
}

type poolKey struct{}

// WithPool is ctx for applies that tell the pool's pull requests from
// others': the logins of factory's roles. Without one no pull request is
// the pool's.
func WithPool(ctx context.Context, logins []string) context.Context {
	return context.WithValue(ctx, poolKey{}, logins)
}

func inPool(ctx context.Context, login string) bool {
	logins, _ := ctx.Value(poolKey{}).([]string)
	return slices.ContainsFunc(logins, func(l string) bool { return strings.EqualFold(l, login) })
}

// isBot is whether a pull request's author is a bot, whose pull requests a
// triage's close closes: the pool's, a GitHub App's (GitHub's Bot type),
// or an account named like one (-bot, -robot).
func isBot(ctx context.Context, login, typename string) bool {
	l := strings.ToLower(login)
	return inPool(ctx, login) || typename == "Bot" || strings.HasSuffix(l, "-bot") || strings.HasSuffix(l, "-robot")
}

// ActivePRDays is how recently a pull request that would close an issue
// must have been updated for the close action to leave the issue open: it
// is being worked on.
const ActivePRDays = 90

// closingPR is an open pull request that would close an issue.
type closingPR struct {
	Number    int       `json:"number"`
	UpdatedAt time.Time `json:"updatedAt"`
	Author    struct {
		Login    string `json:"login"`
		Typename string `json:"__typename"`
	} `json:"author"`
}

// activePR is the first of prs updated within ActivePRDays of now.
func activePR(prs []closingPR, now time.Time) (closingPR, bool) {
	for _, pr := range prs {
		if now.Sub(pr.UpdatedAt) < ActivePRDays*24*time.Hour {
			return pr, true
		}
	}
	return closingPR{}, false
}

// settlePRs settles the open pull requests that would close the issue the
// close action closed: a bot's (isBot) closed with a comment saying why,
// anyone else's commented on and left open. Once per task: a pull request with
// the task's comment is skipped, so applying again does nothing new.
func settlePRs(ctx context.Context, gh *githubv39.Client, doc *Document, t *Triage, prs []closingPR, owner, repo string, num int, dryRun bool, out io.Writer) error {
	mark := ""
	if doc.Source.Task != "" {
		mark = fmt.Sprintf("<!-- factory:triage-close-pr task=%s issue=%d -->", doc.Source.Task, num)
	}
	for _, pr := range prs {
		n := pr.Number
		if mark != "" {
			said, err := hasComment(ctx, gh, owner, repo, n, mark)
			if err != nil {
				return err
			}
			if said {
				fmt.Fprintf(out, "#%d already has task %s's comment\n", n, doc.Source.Task)
				continue
			}
		}
		bot := isBot(ctx, pr.Author.Login, pr.Author.Typename)
		var body string
		if bot {
			body = fmt.Sprintf("Closing this pull request: #%d, the issue it addresses, was closed by triage (%s). If the issue is reopened, this can be reopened too.", num, closeWhy(t))
			fmt.Fprintf(out, "%s pull request #%d, a bot's (%s), with a comment\n", doing(dryRun, "Closing", "close"), n, pr.Author.Login)
		} else {
			body = fmt.Sprintf("#%d, the issue this pull request addresses, was closed by triage (%s). If this change is still wanted, please say so here or reopen the issue; the pull request is left open.", num, closeWhy(t))
			fmt.Fprintf(out, "%s on pull request #%d (%s's: left open)\n", doing(dryRun, "Commenting", "comment"), n, pr.Author.Login)
		}
		if dryRun {
			continue
		}
		body = doc.Comment.withPrefix(body)
		if mark != "" {
			body += "\n\n" + mark
		}
		if _, _, err := gh.Issues.CreateComment(ctx, owner, repo, n, &githubv39.IssueComment{Body: &body}); err != nil {
			return fmt.Errorf("commenting on pull request #%d: %w", n, err)
		}
		if bot {
			if _, _, err := gh.PullRequests.Edit(ctx, owner, repo, n, &githubv39.PullRequest{State: githubv39.String("closed")}); err != nil {
				return fmt.Errorf("closing pull request #%d: %w", n, err)
			}
		}
	}
	return nil
}

// closingPRs are the open pull requests that would close issue num (its
// closing references, which GitHub keeps).
func closingPRs(ctx context.Context, gh *githubv39.Client, owner, repo string, num int) ([]closingPR, error) {
	req, err := gh.NewRequest("POST", "graphql", map[string]any{
		"query":     `query($o:String!,$r:String!,$n:Int!){repository(owner:$o,name:$r){issue(number:$n){closedByPullRequestsReferences(first:50,includeClosedPrs:false){nodes{number updatedAt author{login __typename}}}}}}`,
		"variables": map[string]any{"o": owner, "r": repo, "n": num},
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data struct {
			Repository struct {
				Issue struct {
					ClosedByPullRequestsReferences struct {
						Nodes []closingPR `json:"nodes"`
					} `json:"closedByPullRequestsReferences"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := gh.Do(ctx, req, &resp); err != nil {
		return nil, fmt.Errorf("listing the pull requests that would close #%d: %w", num, err)
	}
	if len(resp.Errors) > 0 {
		return nil, fmt.Errorf("listing the pull requests that would close #%d: %s", num, resp.Errors[0].Message)
	}
	return resp.Data.Repository.Issue.ClosedByPullRequestsReferences.Nodes, nil
}
