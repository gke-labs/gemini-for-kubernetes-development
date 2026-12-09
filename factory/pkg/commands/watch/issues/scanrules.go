package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	githubv39 "github.com/google/go-github/v39/github"
	"k8s.io/klog/v2"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/act"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/concurrency"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/conventions"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/watch/rules"
)

// maxScanPages bounds how far one sweep pages a scan rule's listing: 20
// pages of 100, the oldest 2000 open issues.
const maxScanPages = 20

// scanRules runs each enabled scan rule on issues (rules.Rule.Scan), on
// the sweep: what its pace allows, it hands on.
func (s *Scanner) scanRules(ctx context.Context) {
	for _, r := range s.rules.Set() {
		if r.On != rules.OnIssue || r.Scan == nil || !r.IsEnabled() || s.rules.Off(r.Name) {
			continue
		}
		if err := s.scanRule(ctx, r); err != nil {
			klog.Errorf("Scan rule %s: %v", r.Name, err)
		}
	}
}

// scanRule lists open issues in r's order - by priority (scanPriorityRank),
// then oldest or newest first within a level (rules.Scan.Order) - and labels, as r says, the first that
// r holds for, as many as its pace leaves room for. It lists them all (to
// maxScanPages) before it decides any, as a high-priority issue may be
// anywhere in the listing, and stops at the pace or the end.
func (s *Scanner) scanRule(ctx context.Context, r *rules.Rule) error {
	room, why, err := s.paceRoom(ctx, r)
	if err != nil {
		return err
	}
	if room <= 0 {
		klog.Infof("Scan rule %s hands on nothing this sweep: %s", r.Name, why)
		return nil
	}
	issues, err := s.listOpen(ctx, r.Scan.Order)
	if err != nil {
		return err
	}
	// Stable: within a level in r's order, as listed.
	slices.SortStableFunc(issues, func(a, b *githubv39.Issue) int {
		return scanPriorityRank(a.Labels) - scanPriorityRank(b.Labels)
	})
	handed := 0
	for _, issue := range issues {
		if s.scanIssue(ctx, r, issue) {
			handed++
			if handed == room {
				klog.Infof("Scan rule %s handed on %d issues; its pace is full (%s)", r.Name, handed, why)
				return nil
			}
		}
	}
	klog.Infof("Scan rule %s handed on %d issues of the %d its pace allowed: no more hold", r.Name, handed, room)
	return nil
}

// listOpen is the open issues (and pull requests, which the scan skips)
// by when they were opened, oldest or newest (rules.ScanNewest) first, to
// maxScanPages.
func (s *Scanner) listOpen(ctx context.Context, order string) ([]*githubv39.Issue, error) {
	direction := "asc"
	if order == rules.ScanNewest {
		direction = "desc"
	}
	opts := &githubv39.IssueListByRepoOptions{
		State:       "open",
		Sort:        "created",
		Direction:   direction,
		ListOptions: githubv39.ListOptions{PerPage: 100},
	}
	var out []*githubv39.Issue
	for page := 0; page < maxScanPages; page++ {
		issues, resp, err := s.gh.ListIssues(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("listing open issues, %s first: %w", order, err)
		}
		out = append(out, issues...)
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

// scanPriorityRank is where an issue goes in a scan, lowest
// first: its priority/<level> label ranked as the task queue ranks it
// (concurrency.PriorityRankValue: critical first), except that an issue
// without one goes after an explicit priority/medium and before
// priority/low - a level someone set comes ahead of none.
func scanPriorityRank(labels []*githubv39.Label) int {
	for _, l := range labels {
		if strings.HasPrefix(l.GetName(), "priority/") {
			return 2 * concurrency.PriorityRankValue(conventions.Priority(labels))
		}
	}
	return 2*concurrency.PriorityRankValue(api.PriorityMedium) + 1
}

// scanIssue decides r alone for an issue its scan listed and, when r
// holds, writes its labels; true when it did (or, dry, would have).
func (s *Scanner) scanIssue(ctx context.Context, r *rules.Rule, issue *githubv39.Issue) bool {
	num := issue.GetNumber()
	switch {
	case issue.PullRequestLinks != nil:
		return false
	case s.cfg.MinNumber > 0 && num < s.cfg.MinNumber:
		return false
	case conventions.HasStopLabel(issue.Labels, s.cfg.TriggerLabel):
		return false
	}
	env := s.rulesEnv()
	env.Scan = r.Name
	rec := s.recorder.Start("issues", env, s.issueItemOf(issue))
	defer rec.Finish()
	it := s.issueItemOf(issue)
	if rec != nil {
		it = *rec.Item
	}
	for _, d := range s.rules.Decide(it, env) {
		if d.Rule != r.Name {
			continue
		}
		rec.Decided(d.Rule, d.Outcome)
		klog.Infof("Issue #%d: scan rule %s decides %s: %+v", num, d.Rule, d.Outcome, d.Writes)
		done := act.ApplyWrites(ctx, s.gh, num, d.Writes, s.cfg.TriggerLabel, s.cfg.DryRun)
		if s.cfg.DryRun {
			return true
		}
		if len(done.Labeled) == 0 {
			return false // the write failed, and was logged; not counted
		}
		s.pace().note(r.Name, env.Now)
		return true
	}
	return false
}

// paceRoom is how many issues r may hand on now: its in-flight less the
// open issues carrying its labels, and its per-day less what it handed on
// in the last 24 hours; with why, for the log.
func (s *Scanner) paceRoom(ctx context.Context, r *rules.Rule) (int, string, error) {
	p := r.Policy.Pace
	if p == nil {
		return 0, "no pace", nil
	}
	carrying, err := s.gh.OpenIssuesLabelled(ctx, r.Run.Label)
	if err != nil {
		return 0, "", fmt.Errorf("counting the open issues labelled %v: %w", r.Run.Label, err)
	}
	inFlight := len(issuesOnly(carrying))
	today := s.pace().count(r.Name, time.Now().UTC())
	why := fmt.Sprintf("%d of %d in flight, %d of %d in 24h", inFlight, p.InFlight, today, p.PerDay)
	return min(p.InFlight-inFlight, p.PerDay-today), why, nil
}

// pace is the scanner's record of what its scan rules handed on, loaded
// from Config.PaceState the first time it is needed.
func (s *Scanner) pace() *paceLog {
	if s.paceLog == nil {
		s.paceLog = loadPaceLog(s.cfg.PaceState)
	}
	return s.paceLog
}

// paceLog is when each scan rule handed an issue on, over the last 24
// hours, kept in a file (when it has one) so a restart does not reset a
// rule's per-day.
type paceLog struct {
	path  string
	Rules map[string][]time.Time `json:"rules"`
}

func loadPaceLog(path string) *paceLog {
	l := &paceLog{path: path, Rules: map[string][]time.Time{}}
	if path == "" {
		return l
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			klog.Warningf("Reading the scan rules' pace %s: %v", path, err)
		}
		return l
	}
	if err := json.Unmarshal(b, l); err != nil {
		klog.Warningf("Reading the scan rules' pace %s: %v", path, err)
	}
	if l.Rules == nil {
		l.Rules = map[string][]time.Time{}
	}
	return l
}

// count is how many issues rule handed on in the 24 hours before now.
func (l *paceLog) count(rule string, now time.Time) int {
	l.prune(rule, now)
	return len(l.Rules[rule])
}

// note records that rule handed an issue on at t, and saves.
func (l *paceLog) note(rule string, t time.Time) {
	l.prune(rule, t)
	l.Rules[rule] = append(l.Rules[rule], t)
	l.save()
}

func (l *paceLog) prune(rule string, now time.Time) {
	l.Rules[rule] = slices.DeleteFunc(l.Rules[rule], func(t time.Time) bool { return now.Sub(t) >= 24*time.Hour })
}

func (l *paceLog) save() {
	if l.path == "" {
		return
	}
	b, err := json.Marshal(l)
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(l.path), 0o755); err == nil {
			tmp := l.path + ".tmp"
			if err = os.WriteFile(tmp, b, 0o644); err == nil {
				err = os.Rename(tmp, l.path)
			}
		}
	}
	if err != nil {
		klog.Warningf("Saving the scan rules' pace %s: %v", l.path, err)
	}
}
