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
scan: {order: oldest}
when: {labels: {none: [overseer/triaged, overseer/triage]}}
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
	base, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	y := strings.NewReplacer("%IN%", strconv.Itoa(inFlight), "%DAY%", strconv.Itoa(perDay)).Replace(backlogRule)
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
