package issues

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	githubv39 "github.com/google/go-github/v39/github"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/scan/scantest"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/watch/rules"
)

const backlogRule = `name: triage-backlog
on: issue
order: 7
scan: {order: %ORDER%}
when: {labels: {none: [overseer/triaged, overseer/triage]}%WHEN%}
run: {label: [overseer/triage]}
policy: {pace: {in-flight: %IN%, per-day: %DAY%}}
`

// backlogScan is a scanner with the factory rules and a triage-backlog scan
// rule of the pace given, over repo; labelled lists each label write, which
// the fake repository takes too, so the next count sees it.
type backlogScan struct {
	s        *Scanner
	repo     *scantest.Repo
	mu       sync.Mutex
	labelled []int
}

func newBacklogScan(t *testing.T, repo *scantest.Repo, inFlight, perDay int, paceFile string, cfg Config) *backlogScan {
	t.Helper()
	return newScanWhen(t, repo, rules.ScanOldest, "", inFlight, perDay, paceFile, cfg)
}

// newScanWhen is newBacklogScan with the order given and when
// (", opened-by: human") added to its rule's condition.
func newScanWhen(t *testing.T, repo *scantest.Repo, order, when string, inFlight, perDay int, paceFile string, cfg Config) *backlogScan {
	t.Helper()
	base, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	y := strings.NewReplacer("%ORDER%", order, "%WHEN%", when, "%IN%", strconv.Itoa(inFlight), "%DAY%", strconv.Itoa(perDay)).Replace(backlogRule)
	own, err := rules.LoadFiles(map[string][]byte{"triage-backlog.yaml": []byte(y)})
	if err != nil {
		t.Fatal(err)
	}
	set, err := rules.Overlay(base, own)
	if err != nil {
		t.Fatal(err)
	}
	control, err := rules.NewControl(nil, set)
	if err != nil {
		t.Fatal(err)
	}
	b := &backlogScan{repo: repo}
	repo.Extra = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/labels") {
			parts := strings.Split(r.URL.Path, "/")
			n, _ := strconv.Atoi(parts[len(parts)-2])
			var names []string
			_ = json.NewDecoder(r.Body).Decode(&names)
			b.mu.Lock()
			b.labelled = append(b.labelled, n)
			b.mu.Unlock()
			repo.Update(n, time.Now(), func(it *scantest.Item) { it.Labels = append(it.Labels, names...) })
			_, _ = w.Write([]byte("[]"))
			return
		}
		_, _ = w.Write([]byte("{}"))
	}
	srv := repo.Server()
	t.Cleanup(srv.Close)
	gh := githubv39.NewClient(nil)
	gh.BaseURL, _ = url.Parse(srv.URL + "/")
	cfg.TriggerLabel, cfg.TargetAssignee, cfg.BotUsers, cfg.PaceState = "overseer", "bot1", []string{"bot1"}, paceFile
	b.s, _, _ = newScanner(t, cfg, Deps{
		GitHub:   github.ForRepo(gh, "test-owner", "test-repo"),
		Recorder: rules.NewRecorder(filepath.Join(t.TempDir(), "d.jsonl"), 0, nil),
		Rules:    control,
	})
	return b
}

func (b *backlogScan) took() []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := slices.Clone(b.labelled)
	b.labelled = nil
	return out
}

// seedBacklog is a repository's open issues 1 to 9, oldest first: some
// done, in flight, stopped, closed or a PR, the rest the backlog.
func seedBacklog(repo *scantest.Repo) {
	start := time.Now().Add(-1000 * time.Hour)
	put := func(n int, it scantest.Item) {
		it.Number, it.Author, it.Association = n, "someone", "NONE"
		it.Created, it.Updated = start.Add(time.Duration(n)*time.Hour), start.Add(time.Duration(n)*time.Hour)
		repo.Put(it)
	}
	put(1, scantest.Item{Labels: []string{"overseer/triaged"}})
	put(2, scantest.Item{PR: true})
	put(3, scantest.Item{})
	put(4, scantest.Item{State: "closed"})
	put(5, scantest.Item{Labels: []string{"overseer/stop"}})
	put(6, scantest.Item{})
	put(7, scantest.Item{Labels: []string{"overseer/triage"}}) // in flight
	put(8, scantest.Item{})
	put(9, scantest.Item{})
}

// The scan labels the oldest issues that hold, as many as its in-flight
// leaves room for, counting one labelled by hand; once they are in flight
// it labels none, and once they are done (their label off) the next.
func TestScanRuleOldestFirstAtItsPace(t *testing.T) {
	ctx := context.Background()
	repo := scantest.NewRepo("test-owner", "test-repo")
	seedBacklog(repo)
	b := newBacklogScan(t, repo, 3, 10, filepath.Join(t.TempDir(), "pace.json"), Config{})
	b.s.scanRules(ctx)
	if got := b.took(); !slices.Equal(got, []int{3, 6}) {
		t.Fatalf("first sweep labelled %v, want [3 6]: oldest that hold, room for 2 beside #7", got)
	}
	b.s.scanRules(ctx)
	if got := b.took(); len(got) != 0 {
		t.Fatalf("with 3 in flight it labelled %v", got)
	}
	for _, n := range []int{3, 7} {
		repo.Update(n, time.Now(), func(it *scantest.Item) { it.Labels = []string{"overseer/triaged"} })
	}
	b.s.scanRules(ctx)
	if got := b.took(); !slices.Equal(got, []int{8, 9}) {
		t.Fatalf("after two were done it labelled %v, want [8 9]", got)
	}
}

// A scan hands on by the issue's priority/<level> label first - critical,
// high, medium, then none, then low - the oldest first within a level, and
// past what oldest first alone would reach in its room; done, in flight and
// stopped issues are still skipped.
func TestScanRuleByPriority(t *testing.T) {
	ctx := context.Background()
	repo := scantest.NewRepo("test-owner", "test-repo")
	seedBacklog(repo)
	start := time.Now().Add(-500 * time.Hour)
	put := func(n int, labels ...string) {
		repo.Put(scantest.Item{Number: n, Author: "someone", Association: "NONE", Labels: labels,
			Created: start.Add(time.Duration(n) * time.Hour), Updated: start.Add(time.Duration(n) * time.Hour)})
	}
	put(10, "priority/low")
	put(11, "priority/medium")
	put(12, "priority/high", "bug")
	put(13, "priority/critical")
	put(14, "priority/high")
	put(15, "priority/critical", "overseer/triaged") // done
	put(16, "priority/critical", "overseer/stop")    // stopped
	// Room for 6 beside #7 in flight: 3, 6, 8 and 9 have no level.
	b := newScanWhen(t, repo, rules.ScanOldest, "", 7, 50, "", Config{})
	b.s.scanRules(ctx)
	if got, want := b.took(), []int{13, 12, 14, 11, 3, 6}; !slices.Equal(got, want) {
		t.Fatalf("by priority it labelled %v, want %v", got, want)
	}
	b.s.scanRules(ctx)
	if got := b.took(); len(got) != 0 {
		t.Fatalf("with its in-flight full it labelled %v", got)
	}
	for _, n := range []int{13, 12, 14, 11, 3, 6, 7} {
		repo.Update(n, time.Now(), func(it *scantest.Item) { it.Labels = []string{"overseer/triaged"} })
	}
	b.s.scanRules(ctx)
	if got, want := b.took(), []int{8, 9, 10}; !slices.Equal(got, want) {
		t.Fatalf("after those were done it labelled %v, want %v: none before low", got, want)
	}
}

// order: newest goes newest first within a level, priority still first.
func TestScanRuleNewestFirst(t *testing.T) {
	ctx := context.Background()
	repo := scantest.NewRepo("test-owner", "test-repo")
	seedBacklog(repo)
	repo.Update(3, time.Now(), func(it *scantest.Item) { it.Labels = []string{"priority/high"} })
	b := newScanWhen(t, repo, rules.ScanNewest, "", 4, 50, "", Config{})
	b.s.scanRules(ctx)
	if got, want := b.took(), []int{3, 9, 8}; !slices.Equal(got, want) {
		t.Fatalf("newest first it labelled %v, want %v: #3 (high), then the newest", got, want)
	}
}

// opened-by: human leaves the bots' issues - a GitHub App's, one named
// like a bot, the pool's - to the rules that work on them, even a
// high-priority one.
func TestScanRuleOpenedByHuman(t *testing.T) {
	ctx := context.Background()
	repo := scantest.NewRepo("test-owner", "test-repo")
	seedBacklog(repo)
	start := time.Now().Add(-500 * time.Hour)
	put := func(n int, author string, labels ...string) {
		repo.Put(scantest.Item{Number: n, Author: author, Association: "MEMBER", Labels: labels,
			Created: start.Add(time.Duration(n) * time.Hour), Updated: start.Add(time.Duration(n) * time.Hour)})
	}
	put(10, "renovate[bot]")
	put(11, "feynman-agent-bot", "priority/high")
	put(12, "bot1", "priority/critical") // the pool's
	put(13, "a-person", "priority/high")
	b := newScanWhen(t, repo, rules.ScanOldest, ", opened-by: human", 50, 50, "", Config{})
	b.s.scanRules(ctx)
	if got, want := b.took(), []int{13, 3, 6, 8, 9}; !slices.Equal(got, want) {
		t.Fatalf("opened-by human labelled %v, want %v: no bot's issue", got, want)
	}
}

func TestScanPriorityRank(t *testing.T) {
	rank := func(names ...string) int {
		var ls []*githubv39.Label
		for _, n := range names {
			ls = append(ls, &githubv39.Label{Name: githubv39.String(n)})
		}
		return scanPriorityRank(ls)
	}
	order := []int{rank("priority/critical"), rank("priority/urgent"), rank("priority/important"), rank("priority/high"),
		rank("priority/medium"), rank("bug"), rank("priority/low")}
	if !slices.IsSorted(order) || len(slices.Compact(slices.Clone(order))) != len(order) {
		t.Errorf("ranks %v: want critical < urgent < important < high < medium < none < low", order)
	}
	if rank("priority/Medium") != rank("priority/medium") {
		t.Errorf("a level is matched in any case, as the queue does")
	}
}

// per-day holds across a restart: the pace is kept in its file.
func TestScanRulePerDaySurvivesARestart(t *testing.T) {
	ctx := context.Background()
	pace := filepath.Join(t.TempDir(), "pace.json")
	repo := scantest.NewRepo("test-owner", "test-repo")
	seedBacklog(repo)
	b := newBacklogScan(t, repo, 50, 3, pace, Config{})
	b.s.scanRules(ctx)
	if got := b.took(); !slices.Equal(got, []int{3, 6, 8}) {
		t.Fatalf("labelled %v, want the 3 per-day allows", got)
	}
	again := newBacklogScan(t, repo, 50, 3, pace, Config{})
	again.s.scanRules(ctx)
	if got := again.took(); len(got) != 0 {
		t.Fatalf("after a restart it labelled %v past its per-day", got)
	}
	l := loadPaceLog(pace)
	l.Rules["triage-backlog"] = []time.Time{time.Now().Add(-25 * time.Hour)}
	l.save()
	third := newBacklogScan(t, repo, 50, 3, pace, Config{})
	third.s.scanRules(ctx)
	if got := third.took(); !slices.Equal(got, []int{9}) {
		t.Fatalf("a day on it labelled %v, want [9]", got)
	}
}

// per-day 0 pauses; a dry run labels nothing and counts nothing; minNumber
// still holds.
func TestScanRulePausedDryAndMinNumber(t *testing.T) {
	ctx := context.Background()
	repo := scantest.NewRepo("test-owner", "test-repo")
	seedBacklog(repo)
	paused := newBacklogScan(t, repo, 3, 0, "", Config{})
	paused.s.scanRules(ctx)
	if got := paused.took(); len(got) != 0 {
		t.Errorf("paused, it labelled %v", got)
	}
	dry := newBacklogScan(t, repo, 3, 10, "", Config{DryRun: true})
	dry.s.scanRules(ctx)
	if got := dry.took(); len(got) != 0 || dry.s.pace().count("triage-backlog", time.Now()) != 0 {
		t.Errorf("dry, it labelled %v", got)
	}
	from7 := newBacklogScan(t, repo, 3, 10, "", Config{MinNumber: 7})
	from7.s.scanRules(ctx)
	if got := from7.took(); !slices.Equal(got, []int{8, 9}) {
		t.Errorf("with minNumber 7 it labelled %v, want [8 9]", got)
	}
}

// A scan rule is decided by its scan alone: an issue another listing
// brings (assigned to the pool) is not labelled by it.
func TestScanRuleNotDecidedOnOtherListings(t *testing.T) {
	repo := scantest.NewRepo("test-owner", "test-repo")
	seedBacklog(repo)
	b := newBacklogScan(t, repo, 3, 10, "", Config{})
	updated := time.Now().Add(-time.Hour)
	issue := &githubv39.Issue{Number: githubv39.Int(3), State: githubv39.String("open"), Assignees: []*githubv39.User{{Login: githubv39.String("bot1")}}, UpdatedAt: &updated}
	b.s.queueTasks(context.Background(), []*githubv39.Issue{issue}, map[int]bool{})
	if got := b.took(); slices.Contains(got, 3) {
		t.Errorf("the scan rule labelled #3 off its scan: %v", got)
	}
}
