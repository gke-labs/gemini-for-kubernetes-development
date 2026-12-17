// Package graph is an issue graph's definition (design/issue-graph.md): a
// set of steps under a parent issue, each a templated GitHub issue, with
// after edges between them (a DAG), at most maxActive open at a time, and
// an optional finally step once every other step is done.
//
// A graph's steps come from a template in the repository
// (.agents/graphs/<name>.yaml, ParseTemplate) instantiated with params, or
// from an issue's approved plan: the fenced `yaml graph` block of its plan
// comment (ParsePlanBlock, PlanFromComments). Validate checks either; the
// reconciler that turns them into sub-issues is not here yet.
package graph

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// APIVersion and Kind are a template file's schema header: not a
// Kubernetes resource, a way for the format to evolve and for tools to
// recognise a graph file. APIVersion is v1alpha1's: steps with after
// edges, grouped per parent (Start.Grouped, Start.Gates). APIVersionV2's
// file says its pull requests itself (Spec.PRs; design/issue-graph-v1alpha2.md).
const (
	APIVersion   = "factory.gemini.google.com/v1alpha1"
	APIVersionV2 = "factory.gemini.google.com/v1alpha2"
	Kind         = "IssueGraph"
)

// What a step's child does first (Step.Then).
const (
	ThenFix  = "fix"
	ThenPlan = "plan"
	ThenAsk  = "ask"
)

// What a checkpoint does when its step is done (Step.Checkpoint).
const (
	CheckpointStop   = "stop"
	CheckpointReplan = "replan"
)

// FinallyID is the finally step's id: no step may take it.
const FinallyID = "finally"

// Template is a graph template file, .agents/graphs/<name>.yaml.
type Template struct {
	APIVersion string   `yaml:"apiVersion"`
	Kind       string   `yaml:"kind"`
	Metadata   Metadata `yaml:"metadata"`
	Spec       Spec     `yaml:"spec"`
}

// Metadata names a template.
type Metadata struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description,omitempty"`
}

// Spec is a graph's steps and settings: a template's spec, or the whole of
// a plan's `yaml graph` block (which has no params).
type Spec struct {
	// Params are the inputs a template's start block supplies.
	Params []Param `yaml:"params,omitempty"`
	// MaxActive is how many steps may be open at once; 0 is the default, 1.
	MaxActive int      `yaml:"maxActive,omitempty"`
	Defaults  Defaults `yaml:"defaults,omitempty"`
	// Steps are v1alpha1's steps, each with its after edges. A v1alpha2
	// graph gives PRs instead, and Steps is made from them (expandPRs).
	Steps []Step `yaml:"steps,omitempty"`
	// PRs are a v1alpha2 graph's pull requests: after edges between them
	// (each merged first), and in each the steps that push to it, in
	// order. Parsing fills Steps from them: each PR's first step is after
	// the last steps of the PRs it is after, every other step after the
	// one before it, and each PR's last step is a group gate. So the
	// graph runs grouped (Grouped) exactly as its file says, with no
	// grouping from the parent.
	PRs []PR `yaml:"prs,omitempty"`
	// Finally is the optional step created once every other step is done.
	Finally *Step `yaml:"finally,omitempty"`
	// PRLabelsFromParent are the parent's labels that go on the open bot
	// PRs carrying the children's work, while the parent has them: a
	// maintainer labels the parent (overseer/auto-merge, say) to have every
	// PR of its graph labelled, and takes it off to have the graph take off
	// what it put there. A template's only: a plan is an agent's writing.
	PRLabelsFromParent []string `yaml:"pr-labels-from-parent,omitempty"`
}

// PR is a v1alpha2 graph's pull request: the steps that push to it, in
// order, once the PRs it is after have merged.
type PR struct {
	// ID names the PR in other PRs' after; unique among PRs and steps.
	ID string `yaml:"id"`
	// After are the PRs that must be done (merged, or closed needing no
	// change) before this PR's first step starts.
	After []string `yaml:"after,omitempty"`
	// Requires are labels the PRs this one is after must carry before its
	// first step starts: a judgement a person makes with a label.
	Requires Requires `yaml:"requires,omitempty"`
	// Steps push to the PR one after another, in this order. Each is a
	// child issue, as in v1alpha1, without after, group-gate or requires.
	Steps []Step `yaml:"steps"`
}

// Defaults apply to every step unless the step overrides them.
type Defaults struct {
	Labels []string `yaml:"labels,omitempty"`
}

// Param is one input a template's start block supplies: constrained by a
// pattern or an enum, so free text never reaches a template.
type Param struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description,omitempty"`
	Pattern     string   `yaml:"pattern,omitempty"`
	Enum        []string `yaml:"enum,omitempty"`
	// Required is true unless set false.
	Required *bool  `yaml:"required,omitempty"`
	Default  string `yaml:"default,omitempty"`
	// Example is the value Validate renders the steps with.
	Example string `yaml:"example,omitempty"`
}

// IsRequired is whether the start block must supply the param.
func (p Param) IsRequired() bool { return p.Required == nil || *p.Required }

// Step is one node of the graph: a templated issue, and when it may start.
type Step struct {
	// ID identifies the step, and its child across passes; the finally
	// step has none (it is FinallyID).
	ID    string `yaml:"id,omitempty"`
	Title string `yaml:"title"`
	Body  string `yaml:"body"`
	// After are the steps that must be done before this one starts.
	After []string `yaml:"after,omitempty"`
	// Then is what the child does first: fix (default), plan or ask.
	Then string `yaml:"then,omitempty"`
	// Checkpoint is what the reconciler does when the step is done: stop
	// the graph, have the plan revised, or both.
	Checkpoint Checkpoint `yaml:"checkpoint,omitempty"`
	Labels     []string   `yaml:"labels,omitempty"`
	// Review is review instructions for the child's PR (a template).
	Review    string   `yaml:"review,omitempty"`
	Assignees []string `yaml:"assignees,omitempty"`
	// GroupGate ends a group (a graph started grouped: true): the group's
	// PR ends with this step, and must merge before any step after it
	// starts. Without grouped it changes nothing: every step's PR merges
	// before the next starts.
	GroupGate bool `yaml:"group-gate,omitempty"`
	// NoChange "ok" is a step whose fix may rightly need no PR - its work
	// already done, say: a fix that commits nothing closes its issue as
	// completed, saying why, and the graph goes on. Unset, such a fix's
	// issue stays open for a person, since an unexpected no-op may be a
	// wrong conclusion.
	NoChange string `yaml:"no-change,omitempty"`
	// Requires are conditions beyond After for the step to start: labels
	// the PR carrying each After step's work must have (Requires).
	Requires Requires `yaml:"requires,omitempty"`
	// Assess is how the step's push is graded (v1alpha2 only;
	// design/issue-graph-v1alpha2.md §5): mid-PR, its grade gates the next
	// step in the PR (Pass); on a PR's last step it is the PR's merge
	// grade.
	Assess *Assess `yaml:"assess,omitempty"`
}

// Assess is a step's assessment: the recipe that grades its push (good,
// fair or poor, as an <trigger>/assessment/<grade> label), the grades
// that let the next step in its PR start, and what a failing grade does.
type Assess struct {
	Recipe string `yaml:"recipe"`
	// Inputs are the recipe's inputs, as a rule's run.inputs: the same
	// recipe grades different steps (assess-controller in tf-field mode).
	Inputs map[string]string `yaml:"inputs,omitempty"`
	Pass   []string          `yaml:"pass,omitempty"`
	OnFail string            `yaml:"on-fail,omitempty"`
}

// The grades an assessment gives (Assess), and what a failing one does
// (Assess.OnFail).
const (
	GradeGood        = "good"
	GradeFair        = "fair"
	GradePoor        = "poor"
	OnFailNeedsHuman = "needs-human"
)

// Grades are every grade, best first.
var Grades = []string{GradeGood, GradeFair, GradePoor}

// PassGrades are the grades that pass: Pass, good when it is not given.
// An assessment is always a gate; Pass only relaxes it.
func (a *Assess) PassGrades() []string {
	if len(a.Pass) > 0 {
		return a.Pass
	}
	return []string{GradeGood}
}

// Passes is whether grade passes (PassGrades).
func (a *Assess) Passes(grade string) bool { return containsFold(a.PassGrades(), grade) }

// Requires is what a step needs, beyond its After steps being done (or in
// its group's PR), to start.
type Requires struct {
	// Labels the PR carrying each After step's work must have: the
	// group's open PR, in a grouped graph, or the step's merged PR. A
	// rule or a person adds them, so a step can wait on a judgement made
	// of the work before it (an assessment, say) without the graph knowing
	// what makes it.
	Labels LabelMatch `yaml:"labels,omitempty"`
}

// IsZero is whether nothing is required (yaml's omitempty).
func (r Requires) IsZero() bool { return r.Labels.IsZero() }

// LabelMatch is a condition on a set of labels: every one of All, and at
// least one of Any (when Any is given).
type LabelMatch struct {
	All []string `yaml:"all,omitempty"`
	Any []string `yaml:"any,omitempty"`
}

// IsZero is whether the match has no condition (yaml's omitempty).
func (m LabelMatch) IsZero() bool { return len(m.All) == 0 && len(m.Any) == 0 }

// Match is whether labels satisfy m, ignoring case as GitHub does.
func (m LabelMatch) Match(labels []string) bool {
	has := func(want string) bool {
		return slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, want) })
	}
	for _, l := range m.All {
		if !has(l) {
			return false
		}
	}
	return len(m.Any) == 0 || slices.ContainsFunc(m.Any, has)
}

// String describes m for a person: "`a` and `b`, and one of `c`, `d`".
func (m LabelMatch) String() string {
	quote := func(ls []string) []string {
		out := make([]string, len(ls))
		for i, l := range ls {
			out[i] = "`" + l + "`"
		}
		return out
	}
	var parts []string
	if len(m.All) > 0 {
		parts = append(parts, strings.Join(quote(m.All), " and "))
	}
	switch {
	case len(m.Any) == 1:
		parts = append(parts, quote(m.Any)[0])
	case len(m.Any) > 1:
		parts = append(parts, "one of "+strings.Join(quote(m.Any), ", "))
	}
	return strings.Join(parts, ", and ")
}

// NoChangeOK is Step.NoChange's one value.
const NoChangeOK = "ok"

// ThenOrDefault is the step's then, fix when unset.
func (s Step) ThenOrDefault() string {
	if s.Then == "" {
		return ThenFix
	}
	return s.Then
}

// Checkpoint is one checkpoint action or a list of them.
type Checkpoint []string

// UnmarshalYAML reads one action or a list.
func (c *Checkpoint) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var one string
		if err := n.Decode(&one); err != nil {
			return err
		}
		*c = nil
		if one != "" {
			*c = Checkpoint{one}
		}
		return nil
	}
	var many []string
	if err := n.Decode(&many); err != nil {
		return err
	}
	*c = many
	return nil
}

// Has is whether the checkpoint includes action.
func (c Checkpoint) Has(action string) bool {
	for _, a := range c {
		if a == action {
			return true
		}
	}
	return false
}

// ActiveLimit is how many steps may be open at once.
func (s Spec) ActiveLimit() int {
	if s.MaxActive <= 0 {
		return 1
	}
	return s.MaxActive
}

// Step is the step of id, the finally step for FinallyID; nil for none.
func (s Spec) Step(id string) *Step {
	if id == FinallyID {
		return s.Finally
	}
	for i := range s.Steps {
		if s.Steps[i].ID == id {
			return &s.Steps[i]
		}
	}
	return nil
}

// GroupPrev is, in a grouped graph (a start block's grouped: true), the
// step whose PR the step of id continues: "" when it opens a PR of its
// own. A step continues its one after's PR when both are fix steps and
// that step neither ends a group (group-gate), nor has a checkpoint (which
// acts when it is done, its PR merged), nor is any other step's after: a
// PR goes on in one line. The finally step always opens its own.
func (s Spec) GroupPrev(id string) string {
	st := s.Step(id)
	if id == FinallyID || st == nil || len(st.After) != 1 || st.ThenOrDefault() != ThenFix {
		return ""
	}
	p := s.Step(st.After[0])
	if p == nil || p.GroupGate || len(p.Checkpoint) > 0 || p.ThenOrDefault() != ThenFix {
		return ""
	}
	dependents := 0
	for _, t := range s.Steps {
		if slices.Contains(t.After, p.ID) {
			dependents++
		}
	}
	if dependents != 1 {
		return ""
	}
	return p.ID
}

// GroupNext is, in a grouped graph, the step that continues the PR of the
// step of id: "" when its PR ends with it.
func (s Spec) GroupNext(id string) string {
	for _, t := range s.Steps {
		if s.GroupPrev(t.ID) == id {
			return t.ID
		}
	}
	return ""
}

// PRLast is the last step of the PR the step of id pushes to, following
// GroupNext (so as the PR runs, with handed-over ends): id itself when its
// PR ends with it.
func (s Spec) PRLast(id string) string {
	for n := s.GroupNext(id); n != ""; n = s.GroupNext(id) {
		id = n
	}
	return id
}

// HasPRs is whether the graph gives its pull requests (v1alpha2's prs).
func (s Spec) HasPRs() bool { return len(s.PRs) > 0 }

// Grouped is whether a v1alpha2 graph runs grouped: some PR of it has more
// than one step. A v1alpha1 graph's grouping is its parent's
// (Start.Grouped).
func (s Spec) Grouped() bool {
	return slices.ContainsFunc(s.PRs, func(p PR) bool { return len(p.Steps) > 1 })
}

// PROf is the id of the v1alpha2 PR the step of id pushes to; "" for a
// v1alpha1 graph, the finally step, or no such step.
func (s Spec) PROf(id string) string {
	for _, p := range s.PRs {
		if slices.ContainsFunc(p.Steps, func(st Step) bool { return st.ID == id }) {
			return p.ID
		}
	}
	return ""
}

// expandPRs checks a v1alpha2 graph's PRs as PRs - ids, after edges
// between PRs without a cycle, what a step in a PR may have - and fills
// Steps from them (Spec.PRs). Step-level checks are Validate's, on the
// steps made.
func (s *Spec) expandPRs() error {
	if len(s.Steps) > 0 {
		return errors.New("steps: a v1alpha2 graph's steps are in its prs, each PR listing the steps that push to it")
	}
	ids := map[string]bool{}
	stepIDs := map[string]bool{}
	for i, p := range s.PRs {
		where := fmt.Sprintf("prs[%d]", i)
		if p.ID != "" {
			where = "pr " + p.ID
		}
		switch {
		case p.ID == "":
			return fmt.Errorf("%s: no id", where)
		case p.ID == FinallyID:
			return fmt.Errorf("%s: %q is the finally step's id", where, FinallyID)
		case !stepIDRE.MatchString(p.ID):
			return fmt.Errorf("%s: the id is not lowercase letters, digits and dashes, starting with a letter", where)
		case ids[p.ID]:
			return fmt.Errorf("%s: the id is given twice", where)
		case len(p.Steps) == 0:
			return fmt.Errorf("%s: no steps", where)
		case !p.Requires.IsZero() && len(p.After) == 0:
			return fmt.Errorf("%s: requires labels with no after: they are checked on the PRs it is after", where)
		}
		ids[p.ID] = true
		for j, st := range p.Steps {
			at := fmt.Sprintf("%s: steps[%d]", where, j)
			if st.ID != "" {
				at = fmt.Sprintf("%s: step %s", where, st.ID)
				stepIDs[st.ID] = true
			}
			switch {
			case len(st.After) > 0:
				return fmt.Errorf("%s: after is a PR's in v1alpha2: a PR's steps run in the order listed, and a PR's after names the PRs merged before it", at)
			case st.GroupGate:
				return fmt.Errorf("%s: group-gate is v1alpha1's: a PR ends where its steps do", at)
			case !st.Requires.IsZero():
				return fmt.Errorf("%s: requires is a PR's in v1alpha2", at)
			case len(p.Steps) > 1 && st.ThenOrDefault() != ThenFix:
				return fmt.Errorf("%s: then %s: a PR of several steps has only fix steps (a step that is planned or asked is a PR of its own)", at, st.ThenOrDefault())
			case len(st.Checkpoint) > 0 && j != len(p.Steps)-1:
				return fmt.Errorf("%s: a checkpoint acts once its PR merges, so only a PR's last step may have one", at)
			}
		}
	}
	for _, p := range s.PRs {
		if stepIDs[p.ID] {
			return fmt.Errorf("pr %s: a step has the same id; PR and step ids are one namespace", p.ID)
		}
		for _, a := range p.After {
			switch {
			case a == p.ID:
				return fmt.Errorf("pr %s: after itself", p.ID)
			case stepIDs[a]:
				return fmt.Errorf("pr %s: after %s, a step: a PR is after other PRs", p.ID, a)
			case !ids[a]:
				return fmt.Errorf("pr %s: after %s, which is no PR of the graph", p.ID, a)
			}
		}
	}
	if cycle := prCycle(s.PRs); cycle != "" {
		return fmt.Errorf("prs: a cycle: %s", cycle)
	}
	last := map[string]string{}
	for _, p := range s.PRs {
		last[p.ID] = p.Steps[len(p.Steps)-1].ID
	}
	for _, p := range s.PRs {
		for j, st := range p.Steps {
			st.After = nil
			if j == 0 {
				for _, a := range p.After {
					st.After = append(st.After, last[a])
				}
				st.Requires = p.Requires
			} else {
				st.After = []string{p.Steps[j-1].ID}
			}
			st.GroupGate = j == len(p.Steps)-1
			s.Steps = append(s.Steps, st)
		}
	}
	return nil
}

// prCycle is a cycle among PRs' after edges, "a -> b -> a"; "" for none.
func prCycle(prs []PR) string {
	after := map[string][]string{}
	for _, p := range prs {
		after[p.ID] = p.After
	}
	const (
		unseen = iota
		visiting
		visited
	)
	state := map[string]int{}
	var path []string
	var visit func(id string) string
	visit = func(id string) string {
		switch state[id] {
		case visiting:
			i := slices.Index(path, id)
			return strings.Join(append(slices.Clone(path[i:]), id), " -> ")
		case visited:
			return ""
		}
		state[id] = visiting
		path = append(path, id)
		for _, a := range after[id] {
			if c := visit(a); c != "" {
				return c
			}
		}
		path = path[:len(path)-1]
		state[id] = visited
		return ""
	}
	for _, p := range prs {
		if c := visit(p.ID); c != "" {
			return c
		}
	}
	return ""
}

// withHandedOverEnds is the spec with a group gate at every step whose
// child handed its PR to people who have since moved it towards merging
// (GroupPR.ActedOn: approved, queued, set to merge): the step after it
// waits for the merge and opens a new PR, rather than push commits under a
// PR on its way in (or have it merge mid-step). Any other handed-over PR
// is continued and made a draft again, as a grouped graph always has. The
// spec itself is not changed.
func (s *Spec) withHandedOverEnds(canonical map[string]Child) *Spec {
	var out *Spec
	for i, st := range s.Steps {
		c, ok := canonical[st.ID]
		if !ok || st.GroupGate || c.GroupPR == nil || !c.GroupPR.ActedOn {
			continue
		}
		if out == nil {
			cp := *s
			cp.Steps = slices.Clone(s.Steps)
			out = &cp
		}
		out.Steps[i].GroupGate = true
	}
	if out == nil {
		return s
	}
	return out
}

// RequiresLabelsAfter is whether a step after the step of id requires
// labels (Step.Requires): the PR carrying id's work is then read for them,
// even once id's child has closed.
func (s Spec) RequiresLabelsAfter(id string) bool {
	return slices.ContainsFunc(s.Steps, func(t Step) bool {
		return !t.Requires.IsZero() && slices.Contains(t.After, id)
	})
}

// ParseTemplate reads a template file strictly: an unknown field is an
// error, and the schema header must be this one.
func ParseTemplate(data []byte) (*Template, error) {
	var t Template
	if err := decodeStrict(data, &t); err != nil {
		return nil, err
	}
	if (t.APIVersion != APIVersion && t.APIVersion != APIVersionV2) || t.Kind != Kind {
		return nil, fmt.Errorf("apiVersion/kind is %q/%q, not %s (or %s)/%s", t.APIVersion, t.Kind, APIVersion, APIVersionV2, Kind)
	}
	if t.Metadata.Name == "" {
		return nil, errors.New("metadata.name is not set")
	}
	switch {
	case t.APIVersion == APIVersion && t.Spec.HasPRs():
		return nil, fmt.Errorf("prs is %s's; a %s graph has steps", APIVersionV2, APIVersion)
	case t.APIVersion == APIVersionV2:
		if !t.Spec.HasPRs() {
			return nil, fmt.Errorf("a %s graph has prs, each listing the steps that push to it", APIVersionV2)
		}
		if err := t.Spec.expandPRs(); err != nil {
			return nil, err
		}
	}
	return &t, nil
}

// ParsePlanBlock reads a plan's steps: the first fenced `yaml graph` block
// in markdown, strictly. A plan with no such block has no steps: nil, no
// error.
func ParsePlanBlock(markdown string) (*Spec, error) {
	block, ok := planBlock(markdown)
	if !ok {
		return nil, nil
	}
	var s Spec
	if err := decodeStrict([]byte(block), &s); err != nil {
		return nil, fmt.Errorf("the plan's graph block: %w", err)
	}
	if len(s.Params) > 0 {
		return nil, errors.New("the plan's graph block: params are a template's; a plan's steps have none")
	}
	if s.HasPRs() {
		if err := s.expandPRs(); err != nil {
			return nil, fmt.Errorf("the plan's graph block: %w", err)
		}
	}
	return &s, nil
}

// planFenceRE opens a `yaml graph` fenced block: three or more backticks,
// then the info string.
var planFenceRE = regexp.MustCompile("^(`{3,})\\s*yaml\\s+graph\\s*$")

// planBlock is the content of markdown's first `yaml graph` block.
func planBlock(markdown string) (string, bool) {
	lines := strings.Split(markdown, "\n")
	for i, line := range lines {
		m := planFenceRE.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		fence := m[1]
		var body []string
		for _, l := range lines[i+1:] {
			if strings.TrimSpace(strings.TrimRight(l, "\r")) == fence {
				return strings.Join(body, "\n"), true
			}
			body = append(body, l)
		}
		return "", false // not closed
	}
	return "", false
}

func decodeStrict(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("empty")
		}
		return err
	}
	return nil
}
