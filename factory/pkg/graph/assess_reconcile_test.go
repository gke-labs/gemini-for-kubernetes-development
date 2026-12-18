package graph

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	githubv39 "github.com/google/go-github/v39/github"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/graph/graphtest"
)

// assessGraph is one PR of three steps: mockgcp graded and gating
// controller (good or fair), validate-promotion graded as the merge grade.
const assessGraph = "apiVersion: factory.gemini.google.com/v1alpha2\nkind: IssueGraph\nmetadata: {name: bf}\nspec:\n  prs:\n" +
	"    - id: direct\n      steps:\n" +
	"        - {id: mockgcp, title: M, body: m, assess: {recipe: assess-mockgcp, pass: [good, fair]}}\n" +
	"        - {id: controller, title: C, body: c}\n" +
	"        - {id: vp, title: V, body: v, assess: {recipe: assess-vp}}\n"

const h1, h2 = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"

func assessed(pr AssessPR) func(Child) Child {
	return func(c Child) Child { p := pr; c.Assess = &p; return c }
}

func graded(step, head, grade string) AssessComment {
	return AssessComment{Grades: []Grade{{Step: step, Head: head, Grade: grade}}}
}

func asked(step, recipe, head string) AssessComment {
	return AssessComment{Request: &AssessRequest{Step: step, Recipe: recipe, Head: head}}
}

func TestReconcileAssessments(t *testing.T) {
	s := parseValid(t, assessGraph)
	run := func(children map[string][]Child) Result {
		o := groupedObserved(s, withFirst(children))
		o.Grouped = true
		return Reconcile(o)
	}
	mock := func(pr AssessPR, ready bool) Child {
		return assessed(pr)(inPR(open(101), 500, ready))
	}
	waiting := func(r Result, id string) string {
		for _, ss := range r.Steps {
			if ss.ID == id {
				return ss.State + ": " + ss.Waiting
			}
		}
		return ""
	}

	// Pushed but not ready: nothing asked.
	r := run(map[string][]Child{"mockgcp": {mock(AssessPR{Number: 500, Head: h1, Draft: true}, false)}})
	if len(r.Actions) != 0 {
		t.Errorf("not ready: %v", kinds(r))
	}
	// Ready: asked for, with the grade labels off; controller waits.
	r = run(map[string][]Child{"mockgcp": {mock(AssessPR{Number: 500, Head: h1, Draft: true, Labels: []string{"overseer/assessment/good"}}, true)}})
	if got := strings.Join(kinds(r), ","); got != "ask-assessment:mockgcp" {
		t.Fatalf("ready: %s", got)
	}
	a := r.Actions[0]
	if req, ok := ParseAssessRequest(a.Body); !ok || req.Step != "mockgcp" || req.Recipe != "assess-mockgcp" || req.Head != h1 || req.Inputs != nil || !IsAssessComment(a.Body) ||
		strings.Join(a.Labels, ",") != "overseer/graph-assess" || strings.Join(a.Unlabel, ",") != "overseer/assessment/good" || a.Issue != 500 {
		t.Errorf("ask: %+v", a)
	}
	if w := waiting(r, "controller"); w != "Pending: the assessment of step mockgcp on #500" {
		t.Errorf("controller: %s", w)
	}
	// Asked, the label on: the run is queued or running.
	r = run(map[string][]Child{"mockgcp": {mock(AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Labels: []string{"overseer/graph-assess"}, Comment: asked("mockgcp", "assess-mockgcp", h1)}, true)}})
	if len(r.Actions) != 0 {
		t.Errorf("running: %v", kinds(r))
	}
	// The run ended with a grade label: recorded, in the same comment.
	r = run(map[string][]Child{"mockgcp": {mock(AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Labels: []string{"overseer/assessment/fair"}, Comment: asked("mockgcp", "assess-mockgcp", h1)}, true)}})
	if got := strings.Join(kinds(r), ","); got != "record-grade:mockgcp" {
		t.Fatalf("graded: %s", got)
	}
	if a := r.Actions[0]; a.CommentID != 9 || a.Grade != GradeFair {
		t.Errorf("record: %+v", a)
	} else if c := ParseAssessComment(a.Body); c.Request != nil || len(c.Grades) != 1 || c.Grades[0] != (Grade{Step: "mockgcp", Head: h1, Grade: GradeFair}) {
		t.Errorf("recorded comment: %+v", c)
	}
	// The run ended with no grade: asked again, the label alone.
	r = run(map[string][]Child{"mockgcp": {mock(AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Comment: asked("mockgcp", "assess-mockgcp", h1)}, true)}})
	if got := strings.Join(kinds(r), ","); got != "ask-assessment:mockgcp" || r.Actions[0].Body != "" || strings.Join(r.Actions[0].Labels, ",") != "overseer/graph-assess" {
		t.Errorf("failed run: %s %+v", got, r.Actions)
	}
	// A grade in pass at the head: controller continues the PR.
	r = run(map[string][]Child{"mockgcp": {mock(AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Comment: graded("mockgcp", h1, GradeFair)}, true)}})
	if got := strings.Join(kinds(r), ","); got != "create-child:controller" {
		t.Errorf("passed: %s", got)
	}
	// A grade not in pass: controller waits, saying why.
	r = run(map[string][]Child{"mockgcp": {mock(AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Comment: graded("mockgcp", h1, GradePoor)}, true)}})
	if w := waiting(r, "controller"); strings.Join(kinds(r), ",") != "flag-assessment:mockgcp" || w != "Pending: step mockgcp graded poor on #500, not one of good, fair" {
		t.Errorf("poor: %v %s", kinds(r), w)
	} else if a := r.Actions[0]; a.Issue != 101 || strings.Join(a.Labels, ",") != "overseer/needs-human" {
		t.Errorf("poor: flags %+v", a)
	}
	// A grade of an earlier head: asked again at this one.
	r = run(map[string][]Child{"mockgcp": {mock(AssessPR{Number: 500, Head: h2, Draft: true, CommentID: 9, Comment: graded("mockgcp", h1, GradeGood)}, true)}})
	if got := strings.Join(kinds(r), ","); got != "ask-assessment:mockgcp" {
		t.Errorf("stale grade: %s", got)
	} else if c := ParseAssessComment(r.Actions[0].Body); c.Request.Head != h2 || len(c.Grades) != 1 {
		t.Errorf("stale grade: asks %+v, keeps %+v", c.Request, c.Grades)
	}
	// Once controller started, a later push does not have mockgcp graded again.
	r = run(map[string][]Child{
		"mockgcp":    {mock(AssessPR{Number: 500, Head: h2, Draft: true, CommentID: 9, Comment: graded("mockgcp", h1, GradeGood)}, true)},
		"controller": {open(102)},
	})
	if len(r.Actions) != 0 {
		t.Errorf("after controller started: %v", kinds(r))
	}

	// The last step: graded once the PR is handed to people, not before.
	last := func(pr AssessPR) map[string][]Child {
		return map[string][]Child{
			"mockgcp":    {inPR(open(101), 500, true)},
			"controller": {inPR(open(102), 500, true)},
			"vp":         {assessed(pr)(inPR(open(103), 500, true))},
		}
	}
	if r = run(last(AssessPR{Number: 500, Head: h2, Draft: true})); len(r.Actions) != 0 {
		t.Errorf("last step, a draft: %v", kinds(r))
	}
	r = run(last(AssessPR{Number: 500, Head: h2, Labels: []string{"overseer/ready-for-human"}}))
	if got := strings.Join(kinds(r), ","); got != "ask-assessment:vp" {
		t.Errorf("last step, handed over: %s", got)
	}
}

// withFirst gives assessGraph's children the markers the reconciler made
// them with.
func withFirst(children map[string][]Child) map[string][]Child {
	marks := map[string]struct {
		group string
		last  bool
	}{"mockgcp": {GroupFirst, false}, "controller": {GroupNext, false}, "vp": {GroupNext, true}}
	out := map[string][]Child{}
	for id, cs := range children {
		for _, c := range cs {
			c.Group, c.Last = marks[id].group, marks[id].last
			out[id] = append(out[id], c)
		}
	}
	return out
}

func TestAssessValidation(t *testing.T) {
	head := "apiVersion: factory.gemini.google.com/v1alpha2\nkind: IssueGraph\nmetadata: {name: g}\nspec:\n  prs:\n"
	for _, tc := range []struct{ name, file, want string }{
		{"v1alpha1", "apiVersion: factory.gemini.google.com/v1alpha1\nkind: IssueGraph\nmetadata: {name: g}\nspec:\n  steps: [{id: s, title: T, body: b, assess: {recipe: r}}]\n", "assess is factory.gemini.google.com/v1alpha2's"},
		{"a bad recipe", head + "    - {id: p, steps: [{id: s, title: T, body: b, assess: {recipe: ../x}}]}\n", "not a recipe name"},
		{"a bad grade", head + "    - {id: p, steps: [{id: s, title: T, body: b, assess: {recipe: r, pass: [great]}}]}\n", "not one of good, fair, poor"},
		{"a grade twice", head + "    - {id: p, steps: [{id: s, title: T, body: b, assess: {recipe: r, pass: [good, good]}}]}\n", "given twice"},
		{"on-fail fix (not built)", head + "    - {id: p, steps: [{id: s, title: T, body: b, assess: {recipe: r, on-fail: fix}}]}\n", "on-fail"},
	} {
		tp, err := ParseTemplate([]byte(tc.file))
		if err == nil {
			err = tp.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	plan := "```yaml graph\nprs:\n  - {id: p, steps: [{id: s, title: T, body: b, assess: {recipe: r}}]}\n```\n"
	if s, err := ParsePlanBlock(plan); err == nil {
		err = s.ValidatePlan()
		if err == nil || !strings.Contains(err.Error(), "a plan") {
			t.Errorf("a plan's assess: %v", err)
		}
	}
	s := parseValid(t, head+"    - {id: a, steps: [{id: s, title: T, body: b}]}\n    - {id: c, after: [a], steps: [{id: t, title: T, body: b, assess: {recipe: r}}]}\n")
	if w := s.Warnings(); len(w) != 1 || !strings.Contains(w[0], "pr a ends at step s") {
		t.Errorf("warnings: %v", w)
	}
}

// The watch's pass: asks on the PR, records the grade the run left, and
// starts the next step on it.
func TestSyncAssessment(t *testing.T) {
	f := graphtest.New()
	f.Files[".agents/graphs/bf.yaml"] = assessGraph
	f.Issues[100] = &graphtest.Issue{Title: "Migrate X", Body: "```factory-graph\ngraph: bf\n```\n", Author: "alice", Assoc: "MEMBER", Open: true}
	opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"lovelace-coder-bot", "watcher"}}
	sync(t, f, opts)
	mock := childOf(f, 100, "mockgcp")
	f.Issues[500] = &graphtest.Issue{Title: "Mock X", Body: "Fixes #" + strconv.Itoa(mock), Author: "lovelace-coder-bot", Open: true, IsPR: true, Draft: true, Head: h1, Checks: []string{"success"}, Labels: []string{"overseer"}}
	f.Issues[mock].Refs = []int{500}

	sync(t, f, opts)
	pr := f.Issues[500]
	if !containsFold(pr.Labels, "overseer/graph-assess") || len(pr.Comments) != 1 || AssessRecipe(pr.Comments, "watcher", h1) != "assess-mockgcp" {
		t.Fatalf("asked: labels %v, comments %d", pr.Labels, len(pr.Comments))
	}
	if childOf(f, 100, "controller") != 0 {
		t.Fatal("controller started before mockgcp was graded")
	}
	// The run: its grade label on, the trigger label off.
	pr.Labels = []string{"overseer", "overseer/assessment/good"}
	sync(t, f, opts)
	if c := ParseAssessComment(pr.Comments[0].GetBody()); len(pr.Comments) != 1 || len(c.Grades) != 1 || c.Grades[0].Grade != GradeGood || c.Request != nil {
		t.Fatalf("recorded: %d comments, %+v", len(pr.Comments), c)
	}
	sync(t, f, opts)
	if childOf(f, 100, "controller") == 0 {
		t.Error("controller did not start on a passing grade")
	}
}

// §5.3 and on-fail: the merge grade's label is the graph's, a failing grade
// flags the step's child, and a maintainer's override lets the PR go on.
func TestAssessLabelsAndOnFail(t *testing.T) {
	s := parseValid(t, assessGraph)
	run := func(children map[string][]Child) Result {
		o := groupedObserved(s, withFirst(children))
		o.Grouped = true
		return Reconcile(o)
	}
	acts := func(r Result) string {
		var out []string
		for _, a := range r.Actions {
			out = append(out, fmt.Sprintf("%s:%s#%d[%s]", a.Kind, a.Step, a.Issue, strings.Join(a.Labels, ",")))
		}
		return strings.Join(out, " ")
	}
	mid := func(pr AssessPR, labels ...string) Child {
		c := assessed(pr)(inPR(open(101), 500, true))
		c.Labels = labels
		return c
	}
	all := func(pr AssessPR) map[string][]Child {
		return map[string][]Child{
			"mockgcp":    {assessed(pr)(inPR(open(101), 500, true))},
			"controller": {inPR(open(102), 500, true)},
			"vp":         {assessed(pr)(inPR(open(103), 500, true))},
		}
	}

	// Mid-PR: the run's label stays until the grade is recorded, then goes
	// (it is not the merge grade).
	pr := AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Labels: []string{"overseer/assessment/good"}, Comment: graded("mockgcp", h1, GradeGood)}
	if got := acts(run(map[string][]Child{"mockgcp": {mid(pr)}})); got != "drop-grade-labels:vp#500[overseer/assessment/good] create-child:controller#0[overseer]" {
		t.Errorf("mid-PR label: %s", got)
	}
	// The merge grade at head: kept. A push (new head): taken off.
	pr = AssessPR{Number: 500, Head: h1, Labels: []string{"overseer/ready-for-human", "overseer/assessment/good"}, CommentID: 9,
		Comment: AssessComment{Grades: []Grade{{Step: "mockgcp", Head: h1, Grade: GradeGood}, {Step: "vp", Head: h1, Grade: GradeGood}}}}
	if got := acts(run(all(pr))); got != "" {
		t.Errorf("merge grade at head: %s", got)
	}
	pushed := pr
	pushed.Head, pushed.Labels = h2, []string{"overseer/assessment/good"}
	pushed.Draft = true
	if got := acts(run(all(pushed))); got != "drop-grade-labels:vp#500[overseer/assessment/good]" {
		t.Errorf("after a push: %s", got)
	}
	// A label a person put on, not the recorded grade: taken off.
	hand := pr
	hand.Labels = []string{"overseer/ready-for-human", "overseer/assessment/good", "overseer/assessment/fair"}
	if got := acts(run(all(hand))); got != "drop-grade-labels:vp#500[overseer/assessment/fair]" {
		t.Errorf("a hand label: %s", got)
	}
	// Asked at head: left to the run and its record.
	asking := pushed
	asking.Comment.Request = &AssessRequest{Step: "mockgcp", Recipe: "assess-mockgcp", Head: h2}
	asking.Labels = []string{"overseer/graph-assess", "overseer/assessment/fair"}
	if got := acts(run(map[string][]Child{"mockgcp": {mid(asking)}})); got != "" {
		t.Errorf("asked at head: %s", got)
	}

	// The last step graded poor, or fair (no pass: only good passes): its
	// child flagged; with fair in pass, fair is no failure.
	poor := pr
	poor.Labels = []string{"overseer/ready-for-human", "overseer/assessment/poor"}
	poor.Comment = AssessComment{Grades: []Grade{{Step: "mockgcp", Head: h1, Grade: GradeGood}, {Step: "vp", Head: h1, Grade: GradePoor}}}
	if got := acts(run(all(poor))); got != "flag-assessment:vp#103[overseer/needs-human]" {
		t.Errorf("last step poor: %s", got)
	}
	fair := poor
	fair.Labels = []string{"overseer/ready-for-human", "overseer/assessment/fair"}
	fair.Comment.Grades[1].Grade = GradeFair
	if got := acts(run(all(fair))); got != "flag-assessment:vp#103[overseer/needs-human]" {
		t.Errorf("last step fair: %s", got)
	}
	relaxed := parseValid(t, strings.Replace(assessGraph, "assess: {recipe: assess-vp}", "assess: {recipe: assess-vp, pass: [good, fair]}", 1))
	o := groupedObserved(relaxed, withFirst(all(fair)))
	o.Grouped = true
	if got := acts(Reconcile(o)); got != "" {
		t.Errorf("last step fair, fair in pass: %s", got)
	}

	// Mid-PR poor, flagged already: nothing more; a passing grade at a new
	// head takes the flag off.
	bad := AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Comment: graded("mockgcp", h1, GradePoor)}
	if got := acts(run(map[string][]Child{"mockgcp": {mid(bad, "overseer/needs-human")}})); got != "" {
		t.Errorf("flagged: %s", got)
	}
	good := AssessPR{Number: 500, Head: h2, Draft: true, CommentID: 9, Comment: graded("mockgcp", h2, GradeGood)}
	if got := acts(run(map[string][]Child{"mockgcp": {mid(good, "overseer/needs-human")}})); got != "clear-assessment:mockgcp#101[overseer/needs-human] create-child:controller#0[overseer]" {
		t.Errorf("passed again: %s", got)
	}
	// Override by a person: the next step starts despite poor, and nothing
	// is flagged.
	over := mid(bad, "overseer/assessment-override")
	over.OverrideBy = "alice"
	if got := acts(run(map[string][]Child{"mockgcp": {over}})); got != "create-child:controller#0[overseer]" {
		t.Errorf("override: %s", got)
	}
	// By a pool bot, or no one known: it does not count.
	byBot := mid(bad, "overseer/assessment-override")
	byBot.OverrideIgnored = "walle-agent-bot"
	if got := acts(run(map[string][]Child{"mockgcp": {byBot}})); got != "flag-assessment:mockgcp#101[overseer/needs-human]" {
		t.Errorf("override by a bot: %s", got)
	}
	// The step passes on its own at a later head: the override comes off
	// (with the flag), so the next failing grade gates again.
	passed := mid(good, "overseer/assessment-override", "overseer/needs-human")
	passed.OverrideBy = "alice"
	if got := acts(run(map[string][]Child{"mockgcp": {passed}})); got != "clear-assessment:mockgcp#101[overseer/needs-human,overseer/assessment-override] create-child:controller#0[overseer]" {
		t.Errorf("passed after an override: %s", got)
	}
}

// A mid-PR grade's label comes off as it is recorded (only the merge grade
// stays); a run asked for is recorded after an override started the next step; a
// gating step closed with no push of its own holds nothing; and a PR's
// last step closed with no push is graded at handover on the PR.
func TestAssessRecordAndNoChange(t *testing.T) {
	run := func(s *Spec, children map[string][]Child) Result {
		o := groupedObserved(s, withFirst(children))
		o.Grouped = true
		return Reconcile(o)
	}
	s := parseValid(t, assessGraph)
	ended := AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Labels: []string{"overseer/assessment/good"}, Comment: asked("mockgcp", "assess-mockgcp", h1)}
	r := run(s, map[string][]Child{"mockgcp": {assessed(ended)(inPR(open(101), 500, true))}})
	if len(r.Actions) != 1 || r.Actions[0].Kind != ActRecordGrade || strings.Join(r.Actions[0].Unlabel, ",") != "overseer/assessment/good" {
		t.Errorf("mid-PR record: %+v", r.Actions)
	}
	lastEnded := AssessPR{Number: 500, Head: h1, CommentID: 9, Labels: []string{"overseer/ready-for-human", "overseer/assessment/good"}, Comment: asked("vp", "assess-vp", h1)}
	r = run(s, map[string][]Child{
		"mockgcp":    {inPR(open(101), 500, true)},
		"controller": {inPR(open(102), 500, true)},
		"vp":         {assessed(lastEnded)(inPR(open(103), 500, true))},
	})
	if len(r.Actions) != 1 || r.Actions[0].Kind != ActRecordGrade || len(r.Actions[0].Unlabel) != 0 {
		t.Errorf("last step record: %+v", r.Actions)
	}

	// No pass is still a gate (good only): fair holds the next step.
	noPass := parseValid(t, strings.Replace(assessGraph, ", pass: [good, fair]", "", 1))
	ready := AssessPR{Number: 500, Head: h1, Draft: true}
	if got := strings.Join(kinds(run(noPass, map[string][]Child{"mockgcp": {assessed(ready)(inPR(open(101), 500, true))}})), ","); got != "ask-assessment:mockgcp" {
		t.Errorf("no pass, ready: %s", got)
	}
	fairAt := AssessPR{Number: 500, Head: h1, Draft: true, CommentID: 9, Comment: graded("mockgcp", h1, GradeFair)}
	if got := strings.Join(kinds(run(noPass, map[string][]Child{"mockgcp": {assessed(fairAt)(inPR(open(101), 500, true))}})), ","); got != "flag-assessment:mockgcp" {
		t.Errorf("no pass, fair: %s", got)
	}
	// Overridden while asked: the next step started, and the run is still
	// recorded.
	over := assessed(ended)(inPR(open(101), 500, true))
	over.Labels = append(over.Labels, "overseer/assessment-override")
	if got := strings.Join(kinds(run(s, map[string][]Child{"mockgcp": {over}, "controller": {open(102)}})), ","); got != "record-grade:mockgcp" {
		t.Errorf("overridden while asked: %s", got)
	}

	// mockgcp (pass) closed with no change: controller starts.
	if got := strings.Join(kinds(run(s, map[string][]Child{"mockgcp": {closed(101)}})), ","); got != "create-child:controller" {
		t.Errorf("gate closed with no change: %s", got)
	}

	// vp not started yet: nothing is asked for it.
	notYet := AssessPR{Number: 500, Head: h2, Labels: []string{"overseer/ready-for-human"}}
	if got := strings.Join(kinds(run(s, map[string][]Child{
		"mockgcp":    {inPR(open(101), 500, true)},
		"controller": {assessed(notYet)(inPR(open(102), 500, true))},
	})), ","); got != "create-child:vp" {
		t.Errorf("last step not started: %s", got)
	}
	// vp closed with no change, the PR (controller's work) handed over:
	// vp's assessment is asked for on it.
	handed := AssessPR{Number: 500, Head: h2, Labels: []string{"overseer/ready-for-human"}}
	r = run(s, map[string][]Child{
		"mockgcp":    {inPR(open(101), 500, true)},
		"controller": {assessed(handed)(inPR(open(102), 500, true))},
		"vp":         {closed(103)},
	})
	var ask *Action
	for i, a := range r.Actions {
		if a.Kind == ActAskAssessment {
			ask = &r.Actions[i]
		}
	}
	if ask == nil || ask.Step != "vp" || ask.Issue != 500 {
		t.Fatalf("last step closed with no change: %v", kinds(r))
	}
	if req, _ := ParseAssessRequest(ask.Body); req.Recipe != "assess-vp" || req.Head != h2 {
		t.Errorf("last step closed with no change asks %+v", req)
	}
	// ... and records its grade there, keeping the label (the merge grade).
	handed.Comment, handed.CommentID = asked("vp", "assess-vp", h2), 9
	handed.Labels = append(handed.Labels, "overseer/assessment/fair")
	r = run(s, map[string][]Child{
		"mockgcp":    {inPR(open(101), 500, true)},
		"controller": {assessed(handed)(inPR(open(102), 500, true))},
		"vp":         {closed(103)},
	})
	for _, a := range r.Actions {
		if a.Kind == ActRecordGrade && (a.Step != "vp" || a.Grade != GradeFair || len(a.Unlabel) != 0) {
			t.Errorf("last step closed, record: %+v", a)
		}
	}
	if !slices.Contains(kinds(r), "record-grade:vp") {
		t.Errorf("last step closed, record: %v", kinds(r))
	}
}

// The status's Assessments section: one row per assessed step.
func TestRenderAssessments(t *testing.T) {
	s := parseValid(t, assessGraph)
	pr := AssessPR{Number: 500, Head: h2, Draft: true, CommentID: 9, Labels: []string{"overseer/graph-assess"},
		Comment: AssessComment{Request: &AssessRequest{Step: "vp", Recipe: "assess-vp", Head: h2}, Grades: []Grade{{Step: "mockgcp", Head: h1, Grade: GradeFair}}}}
	o := groupedObserved(s, withFirst(map[string][]Child{
		"mockgcp":    {assessed(pr)(inPR(open(101), 500, true))},
		"controller": {inPR(open(102), 500, true)},
		"vp":         {assessed(pr)(inPR(open(103), 500, true))},
	}))
	o.Grouped = true
	body := RenderStatus("bf", 0, s, Reconcile(o))
	for _, want := range []string{
		"#### Assessments",
		"| mockgcp | #500 | ~~fair~~ at 11111111 (pushed since) | gates controller · passes on good, fair |",
		"| vp | #500 | ⏳ assessing | merge grade · passes on good |",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	pr.Labels, pr.Comment = nil, graded("mockgcp", h2, GradePoor)
	o = groupedObserved(s, withFirst(map[string][]Child{"mockgcp": {assessed(pr)(inPR(open(101), 500, true))}}))
	o.Grouped = true
	body = RenderStatus("bf", 0, s, Reconcile(o))
	for _, want := range []string{
		"| mockgcp | #500 | **poor** | ❌ fails · gates controller · passes on good, fair |",
		"| vp | - | not yet | merge grade · passes on good |",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	// No assess: no section.
	plain := parseValid(t, strings.NewReplacer(", assess: {recipe: assess-mockgcp, pass: [good, fair]}", "", ", assess: {recipe: assess-vp}", "").Replace(assessGraph))
	if body := RenderStatus("bf", 0, plain, Reconcile(groupedObserved(plain, nil))); strings.Contains(body, "Assessments") {
		t.Error("a section with no assess")
	}
}

// The first v1alpha2 pass over a parent adopts a handed-over PR's grade
// label as its last step's grade (the old assess rules'), once.
func TestAssessAdoptsLabelOnFirstPass(t *testing.T) {
	s := parseValid(t, assessGraph)
	run := func(firstDone bool, pr AssessPR) Result {
		o := groupedObserved(s, withFirst(map[string][]Child{
			"mockgcp":    {inPR(open(101), 500, true)},
			"controller": {inPR(open(102), 500, true)},
			"vp":         {assessed(pr)(inPR(open(103), 500, true))},
		}))
		o.Grouped, o.State.Assessed = true, firstDone
		return Reconcile(o)
	}
	handed := AssessPR{Number: 500, Head: h1, Labels: []string{"overseer/ready-for-human", "overseer/assessment/good"}}
	r := run(false, handed)
	if len(r.Actions) != 1 || r.Actions[0].Kind != ActRecordGrade || r.Actions[0].From != GradeFromLabel || r.Actions[0].CommentID != 0 || !r.State.Assessed {
		t.Fatalf("first pass: %+v, assessed %v", r.Actions, r.State.Assessed)
	}
	c := ParseAssessComment(r.Actions[0].Body)
	if len(c.Grades) != 1 || c.Grades[0] != (Grade{Step: "vp", Head: h1, Grade: GradeGood, From: GradeFromLabel}) || !strings.Contains(r.Actions[0].Body, "adopted from the PR's label") {
		t.Errorf("first pass records %+v:\n%s", c, r.Actions[0].Body)
	}
	// After the first pass, a label with no grade recorded is asked about.
	if got := strings.Join(kinds(run(true, handed)), ","); got != "ask-assessment:vp" {
		t.Errorf("later pass: %s", got)
	}
	// Two grade labels: no telling which; asked.
	two := handed
	two.Labels = append(slices.Clone(handed.Labels), "overseer/assessment/poor")
	if got := strings.Join(kinds(run(false, two)), ","); got != "ask-assessment:vp" {
		t.Errorf("two labels: %s", got)
	}
	// A graph-assess comment already there: the graph's, nothing adopted.
	commented := handed
	commented.CommentID = 9
	if got := strings.Join(kinds(run(false, commented)), ","); got != "ask-assessment:vp" {
		t.Errorf("a comment there: %s", got)
	}
	// Mid-PR: never adopted (the old rules' mid-PR grades raced pushes).
	mid := AssessPR{Number: 500, Head: h1, Draft: true, Labels: []string{"overseer/assessment/good"}}
	o := groupedObserved(s, withFirst(map[string][]Child{"mockgcp": {assessed(mid)(inPR(open(101), 500, true))}}))
	o.Grouped = true
	if got := strings.Join(kinds(Reconcile(o)), ","); got != "ask-assessment:mockgcp" {
		t.Errorf("mid-PR: %s", got)
	}
}

// A step's assess.inputs ride in the ask; bad ones are rejected up front.
func TestAssessInputs(t *testing.T) {
	g := strings.Replace(assessGraph, "assess: {recipe: assess-vp}", "assess: {recipe: assess-vp, inputs: {mode: tf-field, code_paths: \"apis/,go.mod\"}}", 1)
	s := parseValid(t, g)
	o := groupedObserved(s, withFirst(map[string][]Child{
		"mockgcp":    {inPR(open(101), 500, true)},
		"controller": {inPR(open(102), 500, true)},
		"vp":         {assessed(AssessPR{Number: 500, Head: h1, CommentID: 9, Labels: []string{"overseer/ready-for-human"}})(inPR(open(103), 500, true))},
	}))
	o.Grouped, o.State.Assessed = true, true
	r := Reconcile(o)
	if len(r.Actions) != 1 || r.Actions[0].Kind != ActAskAssessment {
		t.Fatalf("ask: %v", kinds(r))
	}
	if req, ok := ParseAssessRequest(r.Actions[0].Body); !ok || req.Inputs["mode"] != "tf-field" || req.Inputs["code_paths"] != "apis/,go.mod" {
		t.Errorf("ask carries %+v", req)
	}
	bad := strings.Replace(assessGraph, "assess: {recipe: assess-vp}", "assess: {recipe: assess-vp, inputs: {Bad Name: x}}", 1)
	tp, err := ParseTemplate([]byte(bad))
	if err == nil {
		err = tp.Validate()
	}
	if err == nil || !strings.Contains(err.Error(), "assess.inputs") {
		t.Errorf("a bad input name: %v", err)
	}
}

// Who put the override on is read from the child's timeline: a person's
// counts and the status names them; a pool bot's is ignored.
func TestSyncOverrideBy(t *testing.T) {
	for _, tc := range []struct{ who, want string }{
		{"alice", "overridden by @alice"},
		{"walle-agent-bot", "override by @walle-agent-bot ignored (a bot)"},
	} {
		f := graphtest.New()
		f.Files[".agents/graphs/bf.yaml"] = assessGraph
		f.Issues[100] = &graphtest.Issue{Title: "Migrate X", Body: "```factory-graph\ngraph: bf\n```\n", Author: "alice", Assoc: "MEMBER", Open: true}
		opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"lovelace-coder-bot", "walle-agent-bot", "watcher"}}
		sync(t, f, opts)
		mock := childOf(f, 100, "mockgcp")
		pr := &graphtest.Issue{Title: "Mock X", Body: "Fixes #" + strconv.Itoa(mock), Author: "lovelace-coder-bot", Open: true, IsPR: true, Draft: true, Head: h1, Checks: []string{"success"}, Labels: []string{"overseer"}}
		f.Issues[500] = pr
		f.Issues[mock].Refs = []int{500}
		sync(t, f, opts) // asks
		pr.Labels = []string{"overseer", "overseer/assessment/poor"}
		sync(t, f, opts) // records poor
		f.Issues[mock].Labels = append(f.Issues[mock].Labels, "overseer/assessment-override")
		f.Issues[mock].Events = append(f.Issues[mock].Events, &githubv39.Timeline{Event: githubv39.String("labeled"),
			Label: &githubv39.Label{Name: githubv39.String("overseer/assessment-override")}, Actor: &githubv39.User{Login: githubv39.String(tc.who)}})
		p := sync(t, f, opts)
		started := childOf(f, 100, "controller") != 0
		if started != (tc.who == "alice") || !strings.Contains(p.Status, tc.want) {
			t.Errorf("%s: controller started %v; status:\n%s", tc.who, started, p.Status)
		}
	}
}

// A person's <trigger>/graph-assess on a PR whose step has a grade at its
// head asks for the head again: the grade goes and a run is asked for. One
// per PR - its last graded step - and a bot's label is not heeded.
func TestReassessByLabel(t *testing.T) {
	run := func(children map[string][]Child) Result {
		o := groupedObserved(parseValid(t, assessGraph), withFirst(children))
		o.Grouped = true
		return Reconcile(o)
	}
	poorAt := AssessPR{Number: 500, Head: h1, CommentID: 9, Labels: []string{"overseer/ready-for-human", "overseer/assessment/poor", "overseer/graph-assess"},
		Comment: AssessComment{Grades: []Grade{{Step: "mockgcp", Head: h1, Grade: GradeGood}, {Step: "vp", Head: h1, Grade: GradePoor, From: GradeFromLabel}}}}
	children := func(pr AssessPR) map[string][]Child {
		return map[string][]Child{
			"mockgcp":    {assessed(pr)(inPR(open(101), 500, true))},
			"controller": {inPR(open(102), 500, true)},
			"vp":         {assessed(pr)(inPR(open(103), 500, true))},
		}
	}

	by := poorAt
	by.ReassessBy = "alice"
	r := run(children(by))
	var asks []Action
	for _, a := range r.Actions {
		if a.Kind == ActAskAssessment {
			asks = append(asks, a)
		}
	}
	if len(asks) != 1 {
		t.Fatalf("asks %v, want one: %v", asks, kinds(r))
	}
	a := asks[0]
	if a.Step != "vp" || a.By != "alice" || a.CommentID != 9 || strings.Join(a.Unlabel, ",") != "overseer/assessment/poor" {
		t.Errorf("ask = %+v", a)
	}
	cm := ParseAssessComment(a.Body)
	if cm.Request == nil || cm.Request.Step != "vp" || cm.Request.Recipe != "assess-vp" || cm.Request.Head != h1 {
		t.Errorf("request = %+v", cm.Request)
	}
	if _, ok := cm.GradeAt("vp", h1); ok {
		t.Errorf("vp's grade kept: %s", a.Body)
	}
	if g, ok := cm.GradeAt("mockgcp", h1); !ok || g != GradeGood {
		t.Errorf("mockgcp's grade lost: %s", a.Body)
	}

	// A pool bot's label, or none: the grade stands.
	for _, ignored := range []AssessPR{func() AssessPR { p := poorAt; p.ReassessIgnored = "hopper-coder-bot"; return p }(), poorAt} {
		for _, a := range run(children(ignored)).Actions {
			if a.Kind == ActAskAssessment {
				t.Errorf("asked with ReassessIgnored %q: %+v", ignored.ReassessIgnored, a)
			}
		}
	}
	// Nothing graded at the head (a push since): nothing to re-open; the
	// assessment due is asked for as ever.
	stale := by
	stale.Head = h2
	for _, a := range run(children(stale)).Actions {
		if a.Kind == ActAskAssessment && a.By != "" {
			t.Errorf("re-asked with no grade at the head: %+v", a)
		}
	}
}

func TestSyncReassessBy(t *testing.T) {
	for _, tc := range []struct {
		who  string
		asks bool
	}{
		{"alice", true},
		{"hopper-coder-bot", false},
	} {
		f := graphtest.New()
		f.Files[".agents/graphs/bf.yaml"] = assessGraph
		f.Issues[100] = &graphtest.Issue{Title: "Migrate X", Body: "```factory-graph\ngraph: bf\n```\n", Author: "alice", Assoc: "MEMBER", Open: true}
		opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"lovelace-coder-bot", "hopper-coder-bot", "watcher"}}
		sync(t, f, opts)
		mock := childOf(f, 100, "mockgcp")
		pr := &graphtest.Issue{Title: "Mock X", Body: "Fixes #" + strconv.Itoa(mock), Author: "lovelace-coder-bot", Open: true, IsPR: true, Draft: true, Head: h1, Checks: []string{"success"}, Labels: []string{"overseer"}}
		f.Issues[500] = pr
		f.Issues[mock].Refs = []int{500}
		sync(t, f, opts) // asks
		pr.Labels = []string{"overseer", "overseer/assessment/poor"}
		sync(t, f, opts) // records poor
		if !strings.Contains(assessCommentOf(t, pr), "grade=poor") {
			t.Fatalf("%s: poor not recorded:\n%s", tc.who, assessCommentOf(t, pr))
		}
		pr.Labels = append(pr.Labels, "overseer/graph-assess")
		pr.Events = append(pr.Events, &githubv39.Timeline{Event: githubv39.String("labeled"),
			Label: &githubv39.Label{Name: githubv39.String("overseer/graph-assess")}, Actor: &githubv39.User{Login: githubv39.String(tc.who)}})
		sync(t, f, opts)
		body := assessCommentOf(t, pr)
		cm := ParseAssessComment(body)
		_, graded := cm.GradeAt("mockgcp", h1)
		asked := cm.Request != nil && cm.Request.Step == "mockgcp" && cm.Request.Head == h1
		if asked != tc.asks || graded == tc.asks {
			t.Errorf("%s: asked %v, graded %v, labels %v:\n%s", tc.who, asked, graded, pr.Labels, body)
		}
	}
}

// assessCommentOf is the body of the PR's graph-assess keyed comment.
func assessCommentOf(t *testing.T, pr *graphtest.Issue) string {
	t.Helper()
	for _, c := range pr.Comments {
		if IsAssessComment(c.GetBody()) {
			return c.GetBody()
		}
	}
	return ""
}
