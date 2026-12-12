package watch

import (
	"context"
	"time"

	githubv39 "github.com/google/go-github/v39/github"
	"k8s.io/klog/v2"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
)

// failurePruneInterval is how often the watch looks for failures whose issue
// or PR has closed.
const failurePruneInterval = 10 * time.Minute

// failurePruneTimeout bounds one pass, so a hung GitHub request cannot hold
// the loop.
const failurePruneTimeout = 2 * time.Minute

// failureQueue is the part of the task queue the pruner reads and writes.
type failureQueue interface {
	Failures() []api.Failure
	ForgetFailures(fileNames []string) int
}

// openPRs tells a PR the open-PR cache knows is open. The cache lists every
// open PR, so a PR it holds is open; the open-issue cache holds only the
// issues a sweep has seen, so it is no proof either way and is not read.
type openPRs interface {
	IsOpenPR(num int) bool
}

// issueGetter reads one issue or PR.
type issueGetter interface {
	GetIssue(ctx context.Context, number int) (*githubv39.Issue, error)
}

// failurePruner drops failures from the queue's list once their issue or PR
// has closed: the overseer page's "Needs attention" shows that list, and a
// failure on closed work needs no one's attention. It lives outside the
// reconciler, which must never mutate queue state.
type failurePruner struct {
	Queue    failureQueue
	Open     openPRs
	GitHub   issueGetter
	Interval time.Duration
}

// Run prunes once at start and then every Interval until ctx is done.
func (p *failurePruner) Run(ctx context.Context) error {
	interval := p.Interval
	if interval <= 0 {
		interval = failurePruneInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		passCtx, cancel := context.WithTimeout(ctx, failurePruneTimeout)
		p.prune(passCtx)
		cancel()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// prune reads each failed item once and forgets the failures on the closed
// (or deleted) ones. An item it cannot read stays on the list.
func (p *failurePruner) prune(ctx context.Context) int {
	byNumber := map[int][]string{}
	for _, f := range p.Queue.Failures() {
		if f.Number <= 0 {
			continue
		}
		byNumber[f.Number] = append(byNumber[f.Number], f.FileName)
	}
	var closed []string
	for n, files := range byNumber {
		if ctx.Err() != nil {
			break
		}
		if p.Open != nil && p.Open.IsOpenPR(n) {
			continue
		}
		issue, err := p.GitHub.GetIssue(ctx, n)
		switch {
		case github.IsNotFound(err):
			closed = append(closed, files...)
		case err != nil:
			klog.V(2).Infof("Failures: cannot read #%d, keeping its failures: %v", n, err)
		case issue.GetState() == "closed":
			closed = append(closed, files...)
		}
	}
	dropped := p.Queue.ForgetFailures(closed)
	if dropped > 0 {
		klog.Infof("Failures: dropped %d whose issue or PR has closed", dropped)
	}
	return dropped
}

// newFailurePruner returns the watch's pruner, or nil when it has no queue
// or no GitHub to ask.
func (w *Watcher) newFailurePruner() *failurePruner {
	if w.queueMgr == nil || w.repoClient == nil {
		return nil
	}
	p := &failurePruner{Queue: w.queueMgr, GitHub: w.repoClient}
	if w.entityCache != nil {
		p.Open = w.entityCache
	}
	return p
}
