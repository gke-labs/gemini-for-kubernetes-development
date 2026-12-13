package graph

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	githubv39 "github.com/google/go-github/v39/github"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/graph/graphtest"
)

// childOf is the open or closed child of step, 0 for none.
func childOf(f *graphtest.Fake, parent int, step string) int {
	for n, is := range f.Issues {
		if m, ok := ParseChildMarker(is.Body); ok && m.Parent == parent && m.Step == step {
			return n
		}
	}
	return 0
}

func statusComments(f *graphtest.Fake, n int) []string {
	var out []string
	for _, c := range f.Issues[n].Comments {
		if IsStatusComment(c.GetBody()) {
			out = append(out, c.GetBody())
		}
	}
	return out
}

const planComment = "**Implementation plan** · v2 · updated x\n\n## Breakdown\n" +
	"```yaml graph\nmaxActive: 2\nsteps:\n" +
	"  - {id: a, title: A, body: 'do a'}\n" +
	"  - {id: b, after: [a], title: B, body: 'after #{{ (step \"a\").Issue }}'}\n" +
	"  - {id: c, after: [a], title: C, body: c, then: plan}\n" +
	"finally: {title: F, body: f}\n```\n\n<!-- factory:comment key=plan v=2 -->"

func planParent(t *testing.T) (*graphtest.Fake, Options) {
	t.Helper()
	f := graphtest.New()
	f.Issues[100] = &graphtest.Issue{Title: "Epic", Body: "Build it.", Author: "alice", Assoc: "MEMBER", Open: true, Labels: []string{"overseer/planned"}}
	f.Comment(100, "hopper-coder-bot", "NONE", planComment)
	f.Comment(100, "hopper-coder-bot", "NONE", Start{Source: SourcePlan}.StartComment())
	return f, Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"hopper-coder-bot", "watcher"}}
}

func sync(t *testing.T, f *graphtest.Fake, opts Options) *Pass {
	t.Helper()
	p, err := Sync(context.Background(), f, opts)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A graph-labelled issue with no start block whose plan has a Breakdown
// is a graph started from its plan (the label is the approval: the watch's
// implement-graph rule, or a maintainer's); without the label, or with only
// an outsider's plan, it is no graph's parent.
func TestSyncImplicitPlanStart(t *testing.T) {
	for _, tc := range []struct {
		name, label, author, assoc string
		started                    bool
	}{
		{"graph label, the pool's plan", "overseer/graph", "hopper-coder-bot", "NONE", true},
		{"trigger's graph label, a member's plan", "kcc/graph", "alice", "MEMBER", true},
		{"planned only", "overseer/planned", "hopper-coder-bot", "NONE", false},
		{"graph label, an outsider's plan", "overseer/graph", "mallory", "NONE", false},
	} {
		f := graphtest.New()
		f.Issues[100] = &graphtest.Issue{Title: "Epic", Body: "Build it.", Author: "alice", Assoc: "MEMBER", Open: true, Labels: []string{tc.label}}
		f.Comment(100, tc.author, tc.assoc, planComment)
		opts := Options{Issue: 100, Trigger: "kcc", BotLogin: "watcher", Pool: []string{"hopper-coder-bot", "watcher"}}
		p := sync(t, f, opts)
		a := childOf(f, 100, "a")
		if started := !p.NoGraph && a != 0; started != tc.started {
			t.Errorf("%s: started %v (NoGraph %v, a=#%d), want %v", tc.name, started, p.NoGraph, a, tc.started)
		}
		if tc.started && (len(statusComments(f, 100)) != 1 || !strings.Contains(statusComments(f, 100)[0], "steps: plan v2")) {
			t.Errorf("%s: status:\n%s", tc.name, strings.Join(statusComments(f, 100), "\n---\n"))
		}
	}
}

// A then: ask step's child is created labelled needs-human, saying what
// a person can do, and assigned: to the step's assignees and the parent's
// humans (not the pool's bots), else whoever approved the graph - the last
// human to label the parent implement or graph (not the watcher, which
// labels it graph on implement) - else no one.
func TestSyncAskStep(t *testing.T) {
	labeled := func(label, actor string) *githubv39.Timeline {
		return &githubv39.Timeline{Event: githubv39.String("labeled"), Label: &githubv39.Label{Name: githubv39.String(label)}, Actor: &githubv39.User{Login: githubv39.String(actor)}}
	}
	approved := []*githubv39.Timeline{
		labeled("overseer/plan", "dave"),
		labeled("overseer/implement", "carol"),
		labeled("overseer/graph", "watcher"),
	}
	for _, tc := range []struct {
		name      string
		assignees string // the step's, as YAML
		parent    []string
		events    []*githubv39.Timeline
		want      []string
	}{
		{"the step's and the parent's humans", "[alice]", []string{"bob"}, approved, []string{"alice", "bob"}},
		{"the step's, once", "[bob]", []string{"Bob"}, approved, []string{"bob"}},
		{"the parent's humans", "[]", []string{"hopper-coder-bot", "bob"}, approved, []string{"bob"}},
		{"the approver", "[]", []string{"hopper-coder-bot"}, approved, []string{"carol"}},
		{"a maintainer's graph label", "[]", nil, []*githubv39.Timeline{labeled("overseer/graph", "erin")}, []string{"erin"}},
		{"only the watcher labelled", "[]", nil, []*githubv39.Timeline{labeled("overseer/graph", "watcher"), labeled("overseer/plan", "dave")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := graphtest.New()
			f.Issues[100] = &graphtest.Issue{Title: "Epic", Body: "Build it.", Author: "alice", Assoc: "MEMBER", Open: true,
				Labels: []string{"overseer/graph"}, Assignees: tc.parent, Events: tc.events}
			f.Comment(100, "hopper-coder-bot", "NONE", "**Implementation plan** · v1\n\n```yaml graph\nsteps:\n"+
				"  - {id: decide, title: Pick the storage, body: 'Spanner or Bigtable?', then: ask, assignees: "+tc.assignees+"}\n```\n\n<!-- factory:comment key=plan v=1 -->")
			sync(t, f, Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"hopper-coder-bot", "watcher"}})
			n := childOf(f, 100, "decide")
			if n == 0 {
				t.Fatal("no child for the ask step")
			}
			is := f.Issues[n]
			if !slices.Equal(is.Labels, []string{"overseer/needs-human", "overseer/stop"}) || !strings.Contains(is.Body, "Spanner or Bigtable?\n\n## Needs a person") || !slices.Contains(f.Issues[100].SubIssues, n) {
				t.Errorf("child = %+v", is)
			}
			if !slices.Equal(is.Assignees, tc.want) {
				t.Errorf("assigned %v, want %v", is.Assignees, tc.want)
			}
		})
	}
}

// Every step's child, not only an ask step's, is created assigned to the
// parent's human assignees - not the pool's bots, the watcher or an app -
// as a pool's PR takes its closing issues' humans. Only an ask step's
// child falls back to the graph's approver.
func TestSyncChildrenInheritParentHumans(t *testing.T) {
	for _, tc := range []struct {
		name   string
		parent []string
		want   []string
	}{
		{"the parent's humans", []string{"hopper-coder-bot", "bob", "watcher", "renovate[bot]", "alice"}, []string{"bob", "alice"}},
		{"no humans, no one", []string{"hopper-coder-bot"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := graphtest.New()
			f.Issues[100] = &graphtest.Issue{Title: "Epic", Body: "Build it.", Author: "alice", Assoc: "MEMBER", Open: true,
				Labels: []string{"overseer/graph"}, Assignees: tc.parent,
				Events: []*githubv39.Timeline{{Event: githubv39.String("labeled"), Label: &githubv39.Label{Name: githubv39.String("overseer/implement")}, Actor: &githubv39.User{Login: githubv39.String("carol")}}}}
			f.Comment(100, "hopper-coder-bot", "NONE", "**Implementation plan** · v1\n\n```yaml graph\nmaxActive: 2\nsteps:\n"+
				"  - {id: build, title: Build it, body: b}\n"+
				"  - {id: design, title: Design it, body: d, then: plan}\n```\n\n<!-- factory:comment key=plan v=1 -->")
			sync(t, f, Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"hopper-coder-bot", "watcher"}})
			for _, step := range []string{"build", "design"} {
				n := childOf(f, 100, step)
				if n == 0 {
					t.Fatalf("no child for step %s", step)
				}
				if got := f.Issues[n].Assignees; !slices.Equal(got, tc.want) {
					t.Errorf("step %s's child assigned %v, want %v", step, got, tc.want)
				}
			}
		})
	}
}

// A human added to the parent after a child exists is assigned to it on
// the next pass - once, kept in the status comment's state: one taken off
// the child by hand afterwards is not put back.
func TestSyncHandsDownParentHumansAdded(t *testing.T) {
	f := graphtest.New()
	f.Issues[100] = &graphtest.Issue{Title: "Epic", Body: "Build it.", Author: "alice", Assoc: "MEMBER", Open: true,
		Labels: []string{"overseer/graph"}, Assignees: []string{"hopper-coder-bot", "bob"}}
	f.Comment(100, "hopper-coder-bot", "NONE", "**Implementation plan** · v1\n\n```yaml graph\nsteps:\n"+
		"  - {id: build, title: Build it, body: b}\n```\n\n<!-- factory:comment key=plan v=1 -->")
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"hopper-coder-bot", "watcher"}}
	sync(t, f, opts)
	n := childOf(f, 100, "build")
	if n == 0 {
		t.Fatal("no child")
	}
	if got := f.Issues[n].Assignees; !slices.Equal(got, []string{"bob"}) {
		t.Fatalf("created assigned %v, want [bob]", got)
	}

	f.Issues[100].Assignees = append(f.Issues[100].Assignees, "carol", "renovate[bot]")
	f.AssignErr = errors.New("502 Bad Gateway")
	sync(t, f, opts)
	if got := f.Issues[n].Assignees; !slices.Equal(got, []string{"bob"}) {
		t.Fatalf("with GitHub failing, assigned %v, want [bob]", got)
	}
	f.AssignErr = nil
	sync(t, f, opts) // retried: the failed pass did not record carol as handed down
	if got := f.Issues[n].Assignees; !slices.Equal(got, []string{"bob", "carol"}) {
		t.Fatalf("after carol joined the parent, assigned %v, want [bob carol]", got)
	}

	f.Issues[n].Assignees = []string{"carol"} // bob steps off the child
	sync(t, f, opts)
	if got := f.Issues[n].Assignees; !slices.Equal(got, []string{"carol"}) {
		t.Errorf("after bob left the child, assigned %v, want [carol]", got)
	}
}

// A plan's graph from start to finish: children created as their steps
// become ready, linked as sub-issues and labelled by their then; one
// status comment, edited in place; the parent closed at the end.
func TestSyncLifecycle(t *testing.T) {
	f, opts := planParent(t)

	p := sync(t, f, opts)
	a := childOf(f, 100, "a")
	if p.Result.Phase != PhaseRunning || a == 0 || childOf(f, 100, "b") != 0 {
		t.Fatalf("pass 1: phase %s, a=#%d", p.Result.Phase, a)
	}
	if is := f.Issues[a]; !slices.Contains(is.Labels, "overseer") || !slices.Contains(f.Issues[100].SubIssues, a) || !strings.Contains(is.Body, "do a") {
		t.Errorf("a = %+v", is)
	}
	if m, _ := ParseChildMarker(f.Issues[a].Body); m.Depth != 1 || m.Source != SourcePlan {
		t.Errorf("a's marker = %+v", m)
	}
	if len(statusComments(f, 100)) != 1 || !strings.Contains(statusComments(f, 100)[0], fmt.Sprintf("| a | - | fix | #%d | 🔄 Active |", a)) {
		t.Errorf("status:\n%s", strings.Join(statusComments(f, 100), "\n---\n"))
	}

	// Nothing changed: nothing written, not even the status.
	before := f.Writes
	sync(t, f, opts)
	if f.Writes != before {
		t.Errorf("an idle pass wrote %d times", f.Writes-before)
	}

	f.CloseChild(a, "completed")
	sync(t, f, opts)
	b, c := childOf(f, 100, "b"), childOf(f, 100, "c")
	if b == 0 || c == 0 {
		t.Fatalf("after a: b=#%d c=#%d", b, c)
	}
	if !strings.Contains(f.Issues[b].Body, fmt.Sprintf("after #%d", a)) || !slices.Equal(f.Issues[c].Labels, []string{"overseer/plan"}) {
		t.Errorf("b body %q, c labels %v", f.Issues[b].Body, f.Issues[c].Labels)
	}

	f.CloseChild(b, "completed")
	f.CloseChild(c, "not_planned")
	sync(t, f, opts)
	fin := childOf(f, 100, FinallyID)
	if fin == 0 {
		t.Fatal("no finally child")
	}
	f.CloseChild(fin, "completed")
	p = sync(t, f, opts)
	if p.Result.Phase != PhaseSucceeded || f.Issues[100].Open || f.Issues[100].Reason != "completed" {
		t.Errorf("end: phase %s, parent open %v reason %q", p.Result.Phase, f.Issues[100].Open, f.Issues[100].Reason)
	}
	if n := len(statusComments(f, 100)); n != 1 {
		t.Errorf("%d status comments, want one edited in place", n)
	}
	if st, _ := ParseState(statusComments(f, 100)[0]); !st.Completed || st.Children["a"] != a {
		t.Errorf("state = %+v", st)
	}
	// Completed: a reopened parent is left alone.
	f.Issues[100].Open = true
	before = f.Writes
	if p = sync(t, f, opts); p.Result.Phase != PhaseSucceeded || f.Writes != before {
		t.Errorf("reopened after completion: %s, %d writes", p.Result.Phase, f.Writes-before)
	}
}

// A child created whose link and status were lost (a crash) is found by
// its marker among the bot's issues and linked, not created again.
func TestSyncRecoversAnUnlinkedChild(t *testing.T) {
	f, opts := planParent(t)
	f.Issues[150] = &graphtest.Issue{Title: "A", Body: "do a\n\n" + ChildInfo{Parent: 100, Source: SourcePlan, Step: "a", Depth: 1, Params: HashParams(nil)}.Marker(),
		Author: "watcher", Open: true, Labels: []string{"overseer"}}
	sync(t, f, opts)
	if !slices.Contains(f.Issues[100].SubIssues, 150) {
		t.Error("the lost child is not linked")
	}
	n := 0
	for _, is := range f.Issues {
		if m, ok := ParseChildMarker(is.Body); ok && m.Step == "a" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d children of a, want 1", n)
	}
}

// A merged PR by a pool bot completes its child; one by anyone else does
// not.
func TestSyncMergedBotPR(t *testing.T) {
	f, opts := planParent(t)
	sync(t, f, opts)
	a := childOf(f, 100, "a")
	f.Issues[300] = &graphtest.Issue{Title: "human PR", Author: "mallory", IsPR: true, Merged: true}
	f.Issues[a].Refs = []int{300}
	sync(t, f, opts)
	if !f.Issues[a].Open {
		t.Fatal("a PR by someone outside the pool completed the child")
	}
	// A bot PR that only mentions the child (a fix of a blocker it found,
	// naming the step it unblocks: KCC #18126 for #17975) is not its work.
	f.Issues[302] = &graphtest.Issue{Title: "blocker fix", Author: "lovelace-coder-bot", IsPR: true, Merged: true, Body: fmt.Sprintf("Unblocks #%d.\n\nFixes #999", a)}
	f.Issues[a].Refs = []int{300, 302}
	sync(t, f, opts)
	if !f.Issues[a].Open {
		t.Fatal("a merged bot PR that only mentions the child completed it")
	}
	f.Issues[301] = &graphtest.Issue{Title: "bot PR", Author: "hopper-coder-bot", IsPR: true, Merged: true, Body: fmt.Sprintf("Fixes #%d", a)}
	f.Issues[a].Refs = []int{300, 302, 301}
	sync(t, f, opts)
	if f.Issues[a].Open || f.Issues[a].Reason != "completed" || childOf(f, 100, "b") == 0 {
		t.Errorf("a open %v reason %q, b=#%d", f.Issues[a].Open, f.Issues[a].Reason, childOf(f, 100, "b"))
	}
}

func TestSyncDryRun(t *testing.T) {
	f, opts := planParent(t)
	opts.DryRun = true
	var log []string
	opts.Logf = func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) }
	before := f.Writes
	p := sync(t, f, opts)
	if f.Writes != before || childOf(f, 100, "a") != 0 {
		t.Errorf("a dry run wrote %d times", f.Writes-before)
	}
	if !slices.ContainsFunc(log, func(l string) bool { return strings.HasPrefix(l, "would create step a's child") }) || p.Status == "" {
		t.Errorf("log %v, status %q", log, p.Status)
	}
}

func TestSyncTemplate(t *testing.T) {
	f := graphtest.New()
	f.Files[".agents/graphs/two.yaml"] = `apiVersion: factory.gemini.google.com/v1alpha1
kind: IssueGraph
metadata: {name: two}
spec:
  params: [{name: kind, pattern: '^[A-Z][a-z]+$', example: Foo}]
  steps:
    - {id: types, title: 'Types for {{ .Params.kind }}', body: b}
    - {id: controller, after: [types], title: 'Controller for {{ .Params.kind }}', body: c}
`
	f.Issues[100] = &graphtest.Issue{Title: "Kind", Body: "```factory-graph\ngraph: two\nparams: {kind: Spanner}\n```\n", Author: "alice", Assoc: "MEMBER", Open: true}
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher"}
	sync(t, f, opts)
	if n := childOf(f, 100, "types"); n == 0 || f.Issues[n].Title != "Types for Spanner" {
		t.Fatalf("types child #%d", n)
	}
	// A required param missing, or one that breaks its pattern: invalid,
	// nothing created.
	for name, body := range map[string]string{
		"missing":   "```factory-graph\ngraph: two\n```\n",
		"bad value": "```factory-graph\ngraph: two\nparams: {kind: lower}\n```\n",
		"unknown":   "```factory-graph\ngraph: two\nparams: {kind: Spanner, colour: red}\n```\n",
		"no file":   "```factory-graph\ngraph: three\n```\n",
	} {
		f.Issues[101] = &graphtest.Issue{Title: "Kind", Body: body, Author: "alice", Assoc: "MEMBER", Open: true}
		o := opts
		o.Issue = 101
		if p := sync(t, f, o); p.Result.Phase != PhaseInvalid || childOf(f, 101, "types") != 0 {
			t.Errorf("%s: phase %s (%s)", name, p.Result.Phase, p.Result.Reason)
		}
	}
}

func TestSyncReopensAParentClosedByACommit(t *testing.T) {
	f, opts := planParent(t)
	sync(t, f, opts)
	f.Issues[100].Open, f.Issues[100].ClosedByCommit = false, true
	sync(t, f, opts)
	if !f.Issues[100].Open {
		t.Error("a parent closed by a commit with steps left was not reopened")
	}
	f.Issues[100].Open, f.Issues[100].ClosedByCommit = false, false
	if p := sync(t, f, opts); p.Result.Phase != PhaseCancelled || f.Issues[100].Open {
		t.Errorf("closed by a person: %s, open %v", p.Result.Phase, f.Issues[100].Open)
	}
}

func TestStartGraph(t *testing.T) {
	f := graphtest.New()
	f.Issues[100] = &graphtest.Issue{Title: "Epic", Body: "x", Author: "alice", Open: true}
	f.Comment(100, "hopper-coder-bot", "NONE", planComment)
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"hopper-coder-bot", "watcher"}}
	ctx := context.Background()
	if err := StartGraph(ctx, f, opts, Start{Source: SourcePlan}); err != nil {
		t.Fatal(err)
	}
	s, err := FindStart(f.Issues[100].Body, f.Issues[100].Comments, opts.env())
	if err != nil || s == nil || s.Source != SourcePlan {
		t.Fatalf("start = %+v, %v", s, err)
	}
	before := f.Writes
	if err := StartGraph(ctx, f, opts, Start{Source: SourcePlan}); err != nil || f.Writes != before {
		t.Errorf("started twice: %v, %d writes", err, f.Writes-before)
	}
	// A plan without a graph block, and an issue with no trusted plan,
	// cannot start one.
	f.Issues[101] = &graphtest.Issue{Title: "One PR", Body: "x", Author: "alice", Open: true}
	f.Comment(101, "hopper-coder-bot", "NONE", "**Implementation plan**\n\nOne PR.\n<!-- factory:comment key=plan v=1 -->")
	f.Issues[102] = &graphtest.Issue{Title: "Forged", Body: "x", Author: "alice", Open: true}
	f.Comment(102, "mallory", "NONE", planComment)
	for _, n := range []int{101, 102} {
		o := opts
		o.Issue = n
		if err := StartGraph(ctx, f, o, Start{Source: SourcePlan}); err == nil {
			t.Errorf("#%d started a graph", n)
		}
	}
	// A start block posted by someone outside the trusted kinds is not one.
	f.Issues[103] = &graphtest.Issue{Title: "x", Body: "x", Author: "alice", Open: true}
	f.Comment(103, "mallory", "NONE", Start{Source: SourcePlan}.StartComment())
	if s, _ := FindStart(f.Issues[103].Body, f.Issues[103].Comments, opts.env()); s != nil {
		t.Error("an outsider's start block counted")
	}
}

func TestAdopt(t *testing.T) {
	f, opts := planParent(t)
	f.Issues[160] = &graphtest.Issue{Title: "Already filed", Body: "I did a.", Author: "alice", Open: true}
	ctx := context.Background()
	if err := Adopt(ctx, f, opts, "a", 160); err != nil {
		t.Fatal(err)
	}
	if m, ok := ParseChildMarker(f.Issues[160].Body); !ok || m.Step != "a" || !slices.Contains(f.Issues[100].SubIssues, 160) {
		t.Errorf("adopted: %+v, linked %v", m, f.Issues[100].SubIssues)
	}
	if err := Adopt(ctx, f, opts, "a", 160); err == nil {
		t.Error("adopted twice")
	}
	if err := Adopt(ctx, f, opts, "nope", 161); err == nil {
		t.Error("adopted into a step that is not there")
	}
	// The next pass takes it as a's child.
	sync(t, f, opts)
	if childOf(f, 100, "a") != 160 {
		t.Errorf("a's child = #%d", childOf(f, 100, "a"))
	}
}

func TestParseStart(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"```factory-graph\ngraph: two\nsource: plan\n```", "both"},
		{"```factory-graph\nparams: {a: b}\n```", "neither"},
		{"```factory-graph\nsource: elsewhere\n```", "is not"},
		{"```factory-graph\ngraph: ../x\n```", "bare name"},
		{"```factory-graph\nsource: plan\nparams: {a: b}\n```", "take none"},
		{"```factory-graph\ngraph: two\n", "not closed"},
		{"```factory-graph\ngraph: two\ndone: {types: \"PR 5\"}\n```", "neither a merged PR"},
		{"```factory-graph\ngraph: two\ndone: types\n```", "a list of steps, or a map"},
	} {
		if _, err := ParseStart(tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.body, err, tc.want)
		}
	}
	s := Start{Graph: "kcc-greenfield", Params: map[string]string{"kind": "Foo", "version": "v1alpha1"}}
	got, err := ParseStart(s.StartBlock())
	if err != nil || got.Graph != s.Graph || got.Params["kind"] != "Foo" || got.Params["version"] != "v1alpha1" {
		t.Errorf("round trip: %+v, %v", got, err)
	}
}

// An issue labelled to start a graph with no factory-graph block (and no
// plan to start from) says so in its status comment, once, naming what the
// block needs, rather than nothing happening with nothing said; one without
// the label gets no comment.
func TestSyncLabelledWithoutAStartBlock(t *testing.T) {
	f := graphtest.New()
	f.Issues[100] = &graphtest.Issue{Title: "ai:feat: KCC support for Foo", Body: "Implement Foo.", Author: "alice", Assoc: "MEMBER", Open: true, Labels: []string{"overseer/graph", "workflow/greenfield"}}
	f.Issues[101] = &graphtest.Issue{Title: "unlabelled", Body: "Nothing.", Author: "alice", Assoc: "MEMBER", Open: true}
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: f.Login, Pool: []string{"hopper-coder-bot", f.Login}}
	p := sync(t, f, opts)
	if !p.NoGraph || !p.Unstarted {
		t.Fatalf("NoGraph %v, Unstarted %v", p.NoGraph, p.Unstarted)
	}
	status := statusComments(f, 100)
	if len(status) != 1 || !strings.Contains(status[0], "Not started") || !strings.Contains(status[0], "`overseer/graph`") || !strings.Contains(status[0], "```factory-graph") {
		t.Fatalf("status:\n%s", strings.Join(status, "\n---\n"))
	}
	writes := f.Writes
	sync(t, f, opts)
	if f.Writes != writes || len(statusComments(f, 100)) != 1 {
		t.Errorf("a second pass wrote again: %d writes, %d comments", f.Writes-writes, len(statusComments(f, 100)))
	}
	opts.Issue = 101
	if p := sync(t, f, opts); p.Unstarted || len(statusComments(f, 101)) != 0 {
		t.Errorf("an unlabelled issue: Unstarted %v, comments %v", p.Unstarted, statusComments(f, 101))
	}
}

// pr-labels-from-parent end to end: a template names overseer/auto-merge;
// labelling the parent puts it on the bot PR fixing its open child (not on
// a PR outside the pool), the record survives in the status comment, and
// taking it off the parent takes it off the PR.
func TestSyncPRLabelsFromParent(t *testing.T) {
	f := graphtest.New()
	f.Files[".agents/graphs/one.yaml"] = `apiVersion: factory.gemini.google.com/v1alpha1
kind: IssueGraph
metadata: {name: one}
spec:
  pr-labels-from-parent: [overseer/auto-merge]
  steps:
    - {id: controller, title: Controller, body: c}
`
	f.Issues[100] = &graphtest.Issue{Title: "Kind", Body: "```factory-graph\ngraph: one\n```\n", Author: "alice", Assoc: "MEMBER", Open: true, Labels: []string{"overseer/graph"}}
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"hopper-coder-bot"}}
	sync(t, f, opts)
	c := childOf(f, 100, "controller")
	if c == 0 {
		t.Fatal("no child")
	}
	f.Issues[300] = &graphtest.Issue{Title: "PR", Body: fmt.Sprintf("Fixes #%d", c), Author: "hopper-coder-bot", IsPR: true, Open: true, Labels: []string{"overseer"}}
	f.Issues[301] = &graphtest.Issue{Title: "someone's PR", Body: fmt.Sprintf("Fixes #%d", c), Author: "mallory", IsPR: true, Open: true}
	f.Issues[c].Refs = []int{300, 301}
	sync(t, f, opts)
	if slices.Contains(f.Issues[300].Labels, "overseer/auto-merge") {
		t.Fatalf("labelled before the parent was: %v", f.Issues[300].Labels)
	}
	f.Issues[100].Labels = append(f.Issues[100].Labels, "overseer/auto-merge")
	sync(t, f, opts)
	if !slices.Contains(f.Issues[300].Labels, "overseer/auto-merge") || slices.Contains(f.Issues[300].Labels, "overseer/graph") {
		t.Fatalf("bot PR labels %v", f.Issues[300].Labels)
	}
	if len(f.Issues[301].Labels) != 0 {
		t.Errorf("a PR outside the pool was labelled %v", f.Issues[301].Labels)
	}
	if slices.Contains(f.Issues[c].Labels, "overseer/auto-merge") {
		t.Errorf("the child was labelled %v", f.Issues[c].Labels)
	}
	f.Issues[100].Labels = []string{"overseer/graph"}
	sync(t, f, opts)
	if slices.Contains(f.Issues[300].Labels, "overseer/auto-merge") || !slices.Contains(f.Issues[300].Labels, "overseer") {
		t.Errorf("after the parent lost it, PR labels %v", f.Issues[300].Labels)
	}
}

// The start block's done, as a list (each master) or a map of receipts,
// round-trips through StartBlock.
func TestParseStartDone(t *testing.T) {
	l, err := ParseStart("```factory-graph\ngraph: two\ndone: [prepopulate, types-judgement]\n```")
	if err != nil || l.Done["prepopulate"] != ReceiptMaster || l.Done["types-judgement"] != ReceiptMaster {
		t.Fatalf("list form: %+v, %v", l, err)
	}
	m, err := ParseStart("```factory-graph\ngraph: two\ndone:\n  controller: \"#14390\"\n  mockgcp: master\n```")
	if err != nil || m.Done["controller"] != "#14390" || m.Done.PR("controller") != 14390 || m.Done.PR("mockgcp") != 0 {
		t.Fatalf("map form: %+v, %v", m, err)
	}
	back, err := ParseStart(m.StartBlock())
	if err != nil || !maps.Equal(back.Done, m.Done) {
		t.Errorf("round trip: %+v, %v", back, err)
	}
}

// done end to end: a template graph whose start block lists its first two
// steps as done - one by a merged PR, one on master - creates only the last
// step's child; the status names the receipts. A done step that is no step
// of the graph, or a receipt that did not merge, makes it invalid.
func TestSyncDone(t *testing.T) {
	f := graphtest.New()
	f.Files[".agents/graphs/three.yaml"] = `apiVersion: factory.gemini.google.com/v1alpha1
kind: IssueGraph
metadata: {name: three}
spec:
  steps:
    - {id: types, title: Types, body: t}
    - {id: controller, after: [types], title: Controller, body: c}
    - {id: release, after: [controller], title: Release, body: r}
`
	f.Issues[300] = &graphtest.Issue{Title: "controller PR", Author: "hopper-coder-bot", IsPR: true, Merged: true}
	f.Issues[301] = &graphtest.Issue{Title: "open PR", Author: "hopper-coder-bot", IsPR: true, Open: true}
	body := func(done string) string { return "```factory-graph\ngraph: three\n" + done + "\n```\n" }
	f.Issues[100] = &graphtest.Issue{Title: "Kind", Body: body("done:\n  types: master\n  controller: \"#300\""), Author: "alice", Assoc: "MEMBER", Open: true}
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher"}
	p := sync(t, f, opts)
	if childOf(f, 100, "types") != 0 || childOf(f, 100, "controller") != 0 || childOf(f, 100, "release") == 0 {
		t.Fatalf("children: types #%d controller #%d release #%d", childOf(f, 100, "types"), childOf(f, 100, "controller"), childOf(f, 100, "release"))
	}
	if !strings.Contains(p.Status, "Done before the graph (#300)") || !strings.Contains(p.Status, "Done before the graph (master)") {
		t.Errorf("status:\n%s", p.Status)
	}
	for name, done := range map[string]string{
		"unknown step":     "done: [deploy]",
		"unmerged receipt": "done:\n  types: \"#301\"",
	} {
		f.Issues[101] = &graphtest.Issue{Title: "Kind", Body: body(done), Author: "alice", Assoc: "MEMBER", Open: true}
		o := opts
		o.Issue = 101
		if p := sync(t, f, o); p.Result.Phase != PhaseInvalid || childOf(f, 101, "release") != 0 {
			t.Errorf("%s: phase %s (%s)", name, p.Result.Phase, p.Result.Reason)
		}
	}
}
