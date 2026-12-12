package watch

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	githubv39 "github.com/google/go-github/v39/github"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
)

type fakeFailureQueue struct {
	failures  []api.Failure
	forgotten []string
}

func (q *fakeFailureQueue) Failures() []api.Failure { return q.failures }
func (q *fakeFailureQueue) ForgetFailures(fns []string) int {
	q.forgotten = append(q.forgotten, fns...)
	return len(fns)
}

type fakeOpenPRs map[int]bool

func (o fakeOpenPRs) IsOpenPR(n int) bool { return o[n] }

type fakeIssues struct {
	state map[int]string
	errs  map[int]error
	asked []int
}

func (g *fakeIssues) GetIssue(_ context.Context, n int) (*githubv39.Issue, error) {
	g.asked = append(g.asked, n)
	if err := g.errs[n]; err != nil {
		return nil, err
	}
	s := g.state[n]
	return &githubv39.Issue{Number: &n, State: &s}, nil
}

// The pruner forgets the failures of closed and deleted items, keeps the
// open ones and those GitHub would not read, and does not ask GitHub about
// a PR the open-PR cache holds.
func TestFailurePrunerForgetsClosedItems(t *testing.T) {
	q := &fakeFailureQueue{failures: []api.Failure{
		{FileName: "task-pr-1-rule-merge.yaml", Number: 1},
		{FileName: "task-pr-1-rule-care.yaml", Number: 1},
		{FileName: "task-issue-2-rule-fix.yaml", Number: 2},
		{FileName: "task-issue-3-rule-fix.yaml", Number: 3},
		{FileName: "task-issue-4-rule-fix.yaml", Number: 4},
		{FileName: "task-pr-5-rule-merge.yaml", Number: 5},
		{FileName: "task-pr-6-rule-merge.yaml", Number: 6},
	}}
	gh := &fakeIssues{
		state: map[int]string{1: "closed", 2: "open", 3: "closed"},
		errs: map[int]error{
			4: &githubv39.ErrorResponse{Response: &http.Response{StatusCode: http.StatusNotFound}},
			5: errors.New("502 bad gateway"),
		},
	}
	p := &failurePruner{Queue: q, Open: fakeOpenPRs{6: true}, GitHub: gh}

	p.prune(context.Background())

	slices.Sort(q.forgotten)
	want := []string{"task-issue-3-rule-fix.yaml", "task-issue-4-rule-fix.yaml", "task-pr-1-rule-care.yaml", "task-pr-1-rule-merge.yaml"}
	if !slices.Equal(q.forgotten, want) {
		t.Errorf("forgotten = %v, want %v", q.forgotten, want)
	}
	if slices.Contains(gh.asked, 6) {
		t.Error("asked GitHub about #6, which the open-PR cache holds")
	}
	slices.Sort(gh.asked)
	if !slices.Equal(gh.asked, []int{1, 2, 3, 4, 5}) {
		t.Errorf("asked about %v, want each failed item once", gh.asked)
	}
}
