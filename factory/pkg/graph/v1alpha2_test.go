package graph

import (
	"strconv"
	"strings"
	"testing"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/graph/graphtest"
)

// prsGraph is groupedGraph in v1alpha2: prepopulate and types one PR,
// controller, mockgcp and alignment the next, then finally.
const prsGraph = "apiVersion: factory.gemini.google.com/v1alpha2\nkind: IssueGraph\nmetadata: {name: gf}\nspec:\n" +
	"  maxActive: 1\n  prs:\n" +
	"    - id: judged\n      steps:\n" +
	"        - {id: prepopulate, title: P, body: p}\n" +
	"        - {id: types, title: T, body: t}\n" +
	"    - id: direct\n      after: [judged]\n      steps:\n" +
	"        - {id: controller, title: C, body: c}\n" +
	"        - {id: mockgcp, title: M, body: m}\n" +
	"        - {id: alignment, title: A, body: a}\n" +
	"  finally: {title: F, body: f}\n"

func parseValid(t *testing.T, file string) *Spec {
	t.Helper()
	tp, err := ParseTemplate([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if err := tp.Validate(); err != nil {
		t.Fatal(err)
	}
	return &tp.Spec
}

// A v1alpha2 file's PRs become the steps and group gates a v1alpha1 file
// and its parent's grouped: true would give: the same after edges, the
// same groups, and the same pass after pass.
func TestV1alpha2RunsAsItsV1alpha1Equivalent(t *testing.T) {
	v1, v2 := groupedSpec(t), parseValid(t, prsGraph)
	if !v2.HasPRs() || !v2.Grouped() || v1.HasPRs() {
		t.Fatalf("HasPRs %v/%v, Grouped %v", v1.HasPRs(), v2.HasPRs(), v2.Grouped())
	}
	for _, id := range []string{"prepopulate", "types", "controller", "mockgcp", "alignment", FinallyID} {
		a, b := v1.Step(id), v2.Step(id)
		if b == nil {
			t.Fatalf("v1alpha2 has no step %s", id)
		}
		// (Gates may differ where nothing but finally follows, which opens
		// its own PR either way: a PR's last step is always a gate.)
		if strings.Join(a.After, ",") != strings.Join(b.After, ",") {
			t.Errorf("%s: v1alpha1 after %v, v1alpha2 after %v", id, a.After, b.After)
		}
		if v1.GroupPrev(id) != v2.GroupPrev(id) || v1.GroupNext(id) != v2.GroupNext(id) {
			t.Errorf("%s: groups differ: v1alpha1 %q<%q, v1alpha2 %q<%q", id, v1.GroupPrev(id), v1.GroupNext(id), v2.GroupPrev(id), v2.GroupNext(id))
		}
	}
	if v2.PROf("types") != "judged" || v2.PROf("alignment") != "direct" || v2.PROf(FinallyID) != "" || v1.PROf("types") != "" {
		t.Errorf("PROf: %q %q %q %q", v2.PROf("types"), v2.PROf("alignment"), v2.PROf(FinallyID), v1.PROf("types"))
	}

	for name, children := range map[string]map[string][]Child{
		"start":                   nil,
		"prepopulate pushed":      {"prepopulate": {inPR(open(101), 500, true)}},
		"types pushed, unmerged":  {"prepopulate": {inPR(open(101), 500, true)}, "types": {inPR(open(102), 500, true)}},
		"merged":                  {"prepopulate": {closed(101)}, "types": {closed(102)}},
		"controller pushed":       {"prepopulate": {closed(101)}, "types": {closed(102)}, "controller": {inPR(open(103), 600, true)}},
		"mockgcp pushed":          {"prepopulate": {closed(101)}, "types": {closed(102)}, "controller": {inPR(open(103), 600, true)}, "mockgcp": {inPR(open(104), 600, true)}},
		"all merged but finally":  {"prepopulate": {closed(101)}, "types": {closed(102)}, "controller": {closed(103)}, "mockgcp": {closed(104)}, "alignment": {closed(105)}},
		"alignment pushed, draft": {"prepopulate": {closed(101)}, "types": {closed(102)}, "controller": {inPR(open(103), 600, true)}, "mockgcp": {inPR(open(104), 600, true)}, "alignment": {inPR(open(105), 600, true)}},
	} {
		children = withMarkers(children)
		o1 := groupedObserved(v1, children)
		o2 := groupedObserved(v2, children)
		o2.Grouped = v2.Grouped()
		r1, r2 := Reconcile(o1), Reconcile(o2)
		if k1, k2 := strings.Join(kinds(r1), ","), strings.Join(kinds(r2), ","); k1 != k2 {
			t.Errorf("%s: actions v1alpha1 %s, v1alpha2 %s", name, k1, k2)
		}
		if s1, s2 := states(r1), states(r2); s1 != s2 {
			t.Errorf("%s: steps\n  v1alpha1 %s\n  v1alpha2 %s", name, s1, s2)
		}
		for i := range r1.Actions {
			if i < len(r2.Actions) && r1.Actions[i].Kind == ActCreateChild && r1.Actions[i].Child != r2.Actions[i].Child {
				t.Errorf("%s: %s's marker v1alpha1 %+v, v1alpha2 %+v", name, r1.Actions[i].Step, r1.Actions[i].Child, r2.Actions[i].Child)
			}
		}
	}
}

// PRs of one step each are an ungrouped graph: each step its own PR,
// merged before the next.
func TestV1alpha2OneStepPRsAreNotGrouped(t *testing.T) {
	s := parseValid(t, "apiVersion: factory.gemini.google.com/v1alpha2\nkind: IssueGraph\nmetadata: {name: g}\nspec:\n  prs:\n"+
		"    - {id: a, steps: [{id: types, title: T, body: t}]}\n"+
		"    - {id: b, after: [a], steps: [{id: controller, title: C, body: c}]}\n")
	if s.Grouped() {
		t.Error("Grouped() with one step per PR")
	}
	if c := s.Step("controller"); strings.Join(c.After, ",") != "types" || s.GroupPrev("controller") != "" {
		t.Errorf("controller after %v, continues %q", c.After, s.GroupPrev("controller"))
	}
}

// A DAG of PRs: cli and web after core, release after both. A PR's first
// step is after the last steps of the PRs it is after; a PR's requires go
// on its first step.
func TestV1alpha2DAG(t *testing.T) {
	s := parseValid(t, "apiVersion: factory.gemini.google.com/v1alpha2\nkind: IssueGraph\nmetadata: {name: g}\nspec:\n  maxActive: 2\n  prs:\n"+
		"    - {id: core, steps: [{id: api, title: A, body: a}, {id: storage, title: S, body: s}]}\n"+
		"    - {id: cli, after: [core], steps: [{id: cmd, title: C, body: c}]}\n"+
		"    - id: web\n      after: [core]\n      requires: {labels: {any: [approved]}}\n      steps: [{id: ui, title: U, body: u}, {id: docs, title: D, body: d}]\n"+
		"    - {id: release, after: [cli, web], steps: [{id: ship, title: R, body: r}]}\n")
	for id, want := range map[string]string{"api": "", "storage": "api", "cmd": "storage", "ui": "storage", "docs": "ui", "ship": "cmd,docs"} {
		if got := strings.Join(s.Step(id).After, ","); got != want {
			t.Errorf("%s after %q, want %q", id, got, want)
		}
	}
	for id, want := range map[string]string{"storage": "api", "ui": "", "docs": "ui", "cmd": "", "ship": ""} {
		if got := s.GroupPrev(id); got != want {
			t.Errorf("GroupPrev(%s) = %q, want %q", id, got, want)
		}
	}
	if !s.Step("ui").Requires.Labels.Match([]string{"approved"}) || !s.Step("docs").Requires.IsZero() {
		t.Errorf("requires: ui %+v, docs %+v", s.Step("ui").Requires, s.Step("docs").Requires)
	}
}

func TestV1alpha2Errors(t *testing.T) {
	const head = "apiVersion: factory.gemini.google.com/v1alpha2\nkind: IssueGraph\nmetadata: {name: g}\nspec:\n"
	for _, tc := range []struct{ name, file, want string }{
		{"v1alpha1 with prs", strings.Replace(head, "v1alpha2", "v1alpha1", 1) + "  prs: [{id: a, steps: [{id: s, title: T, body: b}]}]\n", "prs is factory.gemini.google.com/v1alpha2's"},
		{"v1alpha2 with steps only", head + "  steps: [{id: s, title: T, body: b}]\n", "has prs"},
		{"both", head + "  steps: [{id: x, title: T, body: b}]\n  prs: [{id: a, steps: [{id: s, title: T, body: b}]}]\n", "steps are in its prs"},
		{"a step's after", head + "  prs: [{id: a, steps: [{id: s, title: T, body: b}, {id: t, after: [s], title: T, body: b}]}]\n", "after is a PR's"},
		{"group-gate", head + "  prs: [{id: a, steps: [{id: s, title: T, body: b, group-gate: true}]}]\n", "group-gate is v1alpha1's"},
		{"a step's requires", head + "  prs: [{id: a, steps: [{id: s, title: T, body: b, requires: {labels: {all: [x]}}}]}]\n", "requires is a PR's"},
		{"a plan step among several", head + "  prs: [{id: a, steps: [{id: s, title: T, body: b}, {id: t, then: plan, title: T, body: b}]}]\n", "only fix steps"},
		{"a checkpoint not last", head + "  prs: [{id: a, steps: [{id: s, title: T, body: b, checkpoint: stop}, {id: t, title: T, body: b}]}]\n", "only a PR's last step"},
		{"no steps", head + "  prs: [{id: a, steps: []}]\n", "pr a: no steps"},
		{"no id", head + "  prs: [{steps: [{id: s, title: T, body: b}]}]\n", "prs[0]: no id"},
		{"a PR id twice", head + "  prs: [{id: a, steps: [{id: s, title: T, body: b}]}, {id: a, steps: [{id: t, title: T, body: b}]}]\n", "given twice"},
		{"a PR and a step one id", head + "  prs: [{id: a, steps: [{id: a, title: T, body: b}]}]\n", "one namespace"},
		{"after an unknown PR", head + "  prs: [{id: a, after: [z], steps: [{id: s, title: T, body: b}]}]\n", "no PR of the graph"},
		{"after a step", head + "  prs: [{id: a, steps: [{id: s, title: T, body: b}]}, {id: c, after: [s], steps: [{id: t, title: T, body: b}]}]\n", "after s, a step"},
		{"after itself", head + "  prs: [{id: a, after: [a], steps: [{id: s, title: T, body: b}]}]\n", "after itself"},
		{"a cycle", head + "  prs: [{id: a, after: [c], steps: [{id: s, title: T, body: b}]}, {id: c, after: [a], steps: [{id: t, title: T, body: b}]}]\n", "a cycle: a -> c -> a"},
		{"requires without after", head + "  prs: [{id: a, requires: {labels: {all: [x]}}, steps: [{id: s, title: T, body: b}]}]\n", "requires labels with no after"},
		{"a step id twice across PRs", head + "  prs: [{id: a, steps: [{id: s, title: T, body: b}]}, {id: c, after: [a], steps: [{id: s, title: T, body: b}]}]\n", "given twice"},
	} {
		tp, err := ParseTemplate([]byte(tc.file))
		if err == nil {
			err = tp.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want it to mention %q", tc.name, err, tc.want)
		}
	}
}

// A plan's graph block can give PRs too.
func TestV1alpha2PlanBlock(t *testing.T) {
	s, err := ParsePlanBlock("```yaml graph\nprs:\n  - {id: one, steps: [{id: a, title: A, body: a}, {id: b, title: B, body: b}]}\n  - {id: two, after: [one], steps: [{id: c, title: C, body: c}]}\n```\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ValidatePlan(); err != nil {
		t.Fatal(err)
	}
	if s.GroupPrev("b") != "a" || strings.Join(s.Step("c").After, ",") != "b" || s.GroupPrev("c") != "" {
		t.Errorf("b<%q, c after %v <%q", s.GroupPrev("b"), s.Step("c").After, s.GroupPrev("c"))
	}
	if _, err := ParsePlanBlock("```yaml graph\nprs:\n  - {id: one, steps: [{id: a, after: [x], title: A, body: a}]}\n```\n"); err == nil || !strings.Contains(err.Error(), "after is a PR's") {
		t.Errorf("a plan's step with after: %v", err)
	}
}

// A v1alpha2 graph runs grouped as its file says, with no grouped in the
// parent's block; grouped or gates there makes the graph Invalid.
func TestSyncV1alpha2(t *testing.T) {
	f := graphtest.New()
	f.Files[".agents/graphs/gf.yaml"] = prsGraph
	f.Issues[100] = &graphtest.Issue{Title: "Onboard X", Body: "```factory-graph\ngraph: gf\n```\n", Author: "alice", Assoc: "MEMBER", Open: true}
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"lovelace-coder-bot", "watcher"}}
	sync(t, f, opts)
	pre := childOf(f, 100, "prepopulate")
	if m, _ := ParseChildMarker(f.Issues[pre].Body); pre == 0 || m.Group != GroupFirst {
		t.Fatalf("prepopulate #%d, marker %+v", pre, m)
	}
	f.Issues[500] = &graphtest.Issue{Title: "Prepopulate X", Body: "Fixes #" + strconv.Itoa(pre), Author: "lovelace-coder-bot", Open: true, IsPR: true, Head: "abc123", Checks: []string{"success"}}
	f.Issues[pre].Refs = []int{500}
	sync(t, f, opts)
	types := childOf(f, 100, "types")
	if m, _ := ParseChildMarker(f.Issues[types].Body); types == 0 || m.Group != GroupNext || m.PR != 500 || !m.Last {
		t.Errorf("types #%d, marker %+v", types, m)
	}

	for name, block := range map[string]string{
		"grouped": "```factory-graph\ngraph: gf\ngrouped: true\n```\n",
		"gates":   "```factory-graph\ngraph: gf\ngrouped: true\ngates: [types]\n```\n",
	} {
		f.Issues[101] = &graphtest.Issue{Title: "Onboard Y", Body: block, Author: "alice", Assoc: "MEMBER", Open: true}
		o := opts
		o.Issue = 101
		// Ignored: the file says its PRs (a parent started under v1alpha1
		// keeps its block until a cleanup strips it).
		p := sync(t, f, o)
		pre := childOf(f, 101, "prepopulate")
		if m, _ := ParseChildMarker(f.Issues[pre].Body); p.Result.Phase != PhaseRunning || pre == 0 || m.Group != GroupFirst {
			t.Errorf("%s in the block: phase %s (%s), prepopulate #%d %+v", name, p.Result.Phase, p.Result.Reason, pre, m)
		}
	}
}

// withMarkers gives groupedGraph's children the markers the reconciler
// made them with (groupChild): each group's first step first, the others
// next, the group's last step last.
func withMarkers(children map[string][]Child) map[string][]Child {
	marks := map[string]struct {
		group string
		last  bool
	}{
		"prepopulate": {GroupFirst, false}, "types": {GroupNext, true},
		"controller": {GroupFirst, false}, "mockgcp": {GroupNext, false}, "alignment": {GroupNext, true},
	}
	out := map[string][]Child{}
	for id, cs := range children {
		for _, c := range cs {
			c.Group, c.Last = marks[id].group, marks[id].last
			out[id] = append(out[id], c)
		}
	}
	return out
}

// splitGraph is prsGraph with its first PR split in two: prepopulate and
// types each a PR of its own.
var splitGraph = strings.Replace(prsGraph,
	"    - id: judged\n      steps:\n        - {id: prepopulate, title: P, body: p}\n        - {id: types, title: T, body: t}\n",
	"    - id: pre\n      steps:\n        - {id: prepopulate, title: P, body: p}\n    - id: judged\n      after: [pre]\n      steps:\n        - {id: types, title: T, body: t}\n", 1)

// A file changed under a running parent (design/issue-graph-v1alpha2.md
// §6): started work follows its children's markers, the rest the file.
func TestV1alpha2Regrouped(t *testing.T) {
	grouped := parseValid(t, prsGraph)
	split := parseValid(t, splitGraph)
	if split.PROf("prepopulate") != "pre" {
		t.Fatalf("splitGraph did not split: %q", split.PROf("prepopulate"))
	}
	run := func(s *Spec, children map[string][]Child) Result {
		o := groupedObserved(s, children)
		o.Grouped = s.Grouped()
		return Reconcile(o)
	}
	ungrouped := func(c Child) Child { c.Group, c.Last = "", false; return c }
	first := func(c Child) Child { c.Group, c.Last = GroupFirst, false; return c }

	// An ungrouped parent's step, its PR handed to people, under a file
	// that groups it with the next: the next continues that PR (its push
	// makes it a draft again), as a grouped graph always has...
	r := run(grouped, map[string][]Child{"prepopulate": {ungrouped(inPR(open(101), 500, true))}})
	if info, _ := createdInfo(t, r, "types"); info.Group != GroupNext || info.PR != 500 || !info.Last {
		t.Errorf("handed-over PR, untouched: types %+v", info)
	}
	// ...unless people have moved it towards merging: then the next waits
	// for the merge, and opens a PR of its own.
	locked := ungrouped(inPR(open(101), 500, true))
	locked.GroupPR.ActedOn = true
	r = run(grouped, map[string][]Child{"prepopulate": {locked}})
	if len(r.Actions) != 0 || !strings.HasPrefix(states(r), "prepopulate=Active types=Pending") {
		t.Errorf("handed-over PR, acted on: %v %s", kinds(r), states(r))
	}
	r = run(grouped, map[string][]Child{"prepopulate": {ungrouped(closed(101))}})
	if info, body := createdInfo(t, r, "types"); info.Group != "" || strings.Contains(body, "## Pull request") {
		t.Errorf("types after a handed-over PR merged: %+v\n%s", info, body)
	}
	// Further on, the steps not started group as the file says: mockgcp
	// opens the PR alignment continues, after controller's own PR merged.
	r = run(grouped, map[string][]Child{"prepopulate": {ungrouped(closed(101))}, "types": {ungrouped(closed(102))}, "controller": {ungrouped(closed(103))}})
	if info, _ := createdInfo(t, r, "mockgcp"); info.Group != GroupFirst {
		t.Errorf("mockgcp: %+v", info)
	}

	// A file that splits a started PR: the PR ends at its last made step,
	// which the reconciler hands over once its push is ready; the next
	// step waits for the merge.
	r = run(split, map[string][]Child{"prepopulate": {first(inPR(open(101), 500, true))}})
	if got := strings.Join(kinds(r), ","); got != "mark-group-pr-ready:prepopulate" {
		t.Errorf("split, pushed and ready: actions %s", got)
	} else if a := r.Actions[0]; a.Issue != 500 || a.As != "lovelace-coder-bot" || !a.Regrouped {
		t.Errorf("split: %+v", a)
	}
	if !strings.HasPrefix(states(r), "prepopulate=Active types=Pending") {
		t.Errorf("split: %s", states(r))
	}
	if r = run(split, map[string][]Child{"prepopulate": {first(inPR(open(101), 500, false))}}); len(r.Actions) != 0 {
		t.Errorf("split, not ready yet: %v", kinds(r))
	}
	// The same child under the file it was made for goes on as before.
	if r = run(grouped, map[string][]Child{"prepopulate": {first(inPR(open(101), 500, true))}}); strings.Join(kinds(r), ",") != "create-child:types" {
		t.Errorf("unchanged file: %v", kinds(r))
	}
}

// The watch's pass reads the PR of a step its file no longer continues,
// and marks it ready as the PR's last push would have.
func TestSyncV1alpha2SplitHandsThePROver(t *testing.T) {
	f := graphtest.New()
	f.Files[".agents/graphs/gf.yaml"] = prsGraph
	f.Issues[100] = &graphtest.Issue{Title: "Onboard X", Body: "```factory-graph\ngraph: gf\n```\n", Author: "alice", Assoc: "MEMBER", Open: true}
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"lovelace-coder-bot", "watcher"}}
	sync(t, f, opts)
	pre := childOf(f, 100, "prepopulate")
	f.Issues[500] = &graphtest.Issue{Title: "Prepopulate X", Body: "Fixes #" + strconv.Itoa(pre), Author: "lovelace-coder-bot", Open: true, IsPR: true, Draft: true, Head: "abc123", Checks: []string{"success"}}
	f.Issues[pre].Refs = []int{500}
	f.Files[".agents/graphs/gf.yaml"] = splitGraph
	sync(t, f, opts)
	if len(f.Readied) != 1 || f.Readied[0] != 500 || childOf(f, 100, "types") != 0 {
		t.Errorf("readied %v, types #%d", f.Readied, childOf(f, 100, "types"))
	}
}

// The pass asks what people did with a handed-over PR before a step goes
// on in it: approved, queued, set to merge or labelled auto-merge, it is
// not continued; a draft or one untouched is. v1alpha1 and v1alpha2 alike.
func TestSyncHandedOverPRActedOn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		set       func(*graphtest.Issue)
		continued bool
	}{
		{"untouched", func(*graphtest.Issue) {}, true},
		{"approved", func(p *graphtest.Issue) { p.Approved = true }, false},
		{"in the merge queue", func(p *graphtest.Issue) { p.InMergeQueue = true }, false},
		{"set to merge", func(p *graphtest.Issue) { p.AutoMerge = true }, false},
		{"labelled auto-merge", func(p *graphtest.Issue) { p.Labels = []string{"overseer/auto-merge"} }, false},
		{"a draft with auto-merge", func(p *graphtest.Issue) { p.Draft, p.Labels = true, []string{"overseer/auto-merge"} }, true},
	} {
		for _, format := range []struct{ name, file, block string }{
			{"v1alpha2", prsGraph, "```factory-graph\ngraph: gf\n```\n"},
			{"v1alpha1", groupedGraph, "```factory-graph\ngraph: gf\ngrouped: true\n```\n"},
		} {
			f := graphtest.New()
			f.Files[".agents/graphs/gf.yaml"] = format.file
			// prepopulate made ungrouped (before the graph was grouped), its
			// PR handed to people.
			f.Issues[201] = &graphtest.Issue{Title: "P", Body: "p\n\n" + ChildInfo{Parent: 100, Source: "gf", Step: "prepopulate", Depth: 1}.Marker(), Author: "watcher", Open: true}
			f.Issues[100] = &graphtest.Issue{Title: "Onboard X", Body: format.block, Author: "alice", Assoc: "MEMBER", Open: true, SubIssues: []int{201}}
			pr := &graphtest.Issue{Title: "Prepopulate X", Body: "Fixes #201", Author: "lovelace-coder-bot", Open: true, IsPR: true, Head: "abc123", Checks: []string{"success"}}
			tc.set(pr)
			f.Issues[500] = pr
			f.Issues[201].Refs = []int{500}
			sync(t, f, Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"lovelace-coder-bot", "watcher"}})
			types := childOf(f, 100, "types")
			if continued := types != 0; continued != tc.continued {
				t.Errorf("%s, %s: types started %v, want %v", format.name, tc.name, continued, tc.continued)
				continue
			}
			if types == 0 {
				continue
			}
			if m, _ := ParseChildMarker(f.Issues[types].Body); m.Group != GroupNext || m.PR != 500 {
				t.Errorf("%s, %s: types' marker %+v", format.name, tc.name, m)
			}
		}
	}
}
