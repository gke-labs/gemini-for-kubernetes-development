package graph

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Phases of a graph (Result.Phase).
const (
	PhaseRunning   = "Running"
	PhaseBlocked   = "Blocked"
	PhasePaused    = "Paused"
	PhaseSucceeded = "Succeeded"
	PhaseCancelled = "Cancelled"
	PhaseInvalid   = "Invalid"
)

// States of a step (StepStatus.State).
const (
	StepPending = "Pending"
	StepReady   = "Ready"
	StepActive  = "Active"
	// StepInGroup is a step of a grouped graph whose work is in its
	// group's PR (pushed, and ready: GroupPR.Ready), the step after it continuing
	// that PR: done but for the PR's merge. It counts toward neither
	// maxActive nor completion.
	StepInGroup   = "InGroup"
	StepSucceeded = "Succeeded"
	StepSkipped   = "Skipped"
)

// What closed the parent (Parent.ClosedBy).
const (
	ClosedByPerson = "person"
	ClosedByCommit = "commit" // a PR's "Fixes #N", or a commit
)

// Observed is what a pass reads of GitHub, for Reconcile to decide on.
type Observed struct {
	Parent Parent
	// Source names where the steps came from: a template's name, or
	// "plan". It goes into every child's marker.
	Source string
	// Spec is the steps; nil with SpecErr when they could not be read or
	// are not valid.
	Spec    *Spec
	SpecErr error
	// Params are the params the parent supplies (a template's); nil for a
	// plan.
	Params map[string]string
	// Children are the issues marked as this parent's, by step id (the
	// finally step's under FinallyID), as found on GitHub.
	Children map[string][]Child
	// State is the status comment's state block, the zero State before the
	// first pass.
	State State
	// Trigger is the deployment's trigger label: the label a child to be
	// fixed gets, and the prefix of the plan, needs-human and stop labels.
	Trigger string
	// MaxDepth is how deep graphs may nest: a parent at this depth or more
	// starts none. 0 is the default, 3.
	MaxDepth int
	// Grouped is the start block's grouped: consecutive steps share one
	// PR (Spec.GroupPrev).
	Grouped bool
	// Done are the start block's done steps, as read: their receipts, and
	// for a PR receipt whether it merged and its labels.
	Done map[string]Receipt
}

// Parent is the graph's parent issue, as observed.
type Parent struct {
	Number int
	// URL is the parent's page (its html_url): the status's diagram links
	// each step's issue beside it.
	URL  string
	Open bool
	// ClosedBy is who closed a closed parent: ClosedByPerson or
	// ClosedByCommit.
	ClosedBy string
	Labels   []string
	// Humans are the people among the parent's assignees - neither the
	// pool's bots, the watcher, nor an app - as Observe reads them: every
	// child is assigned to them, at creation and when one is added later.
	Humans []string
	// Depth is the parent's own depth: 0 for an issue that is no graph's
	// child, a child's marker depth otherwise.
	Depth int
}

// Child is one issue marked as a step's child, as observed.
type Child struct {
	Number int
	Open   bool
	// NotPlanned is a closed child closed as not planned or as a
	// duplicate: its step is skipped.
	NotPlanned bool
	// Group and Last are the child's marker's (ChildInfo): its place in a
	// grouped graph's PR when it was created. In a v1alpha2 graph they,
	// not the file, decide where a started PR ends (Spec.withMarkerEnds).
	Group string
	Last  bool
	// Linked is whether it is a sub-issue of the parent.
	Linked    bool
	Labels    []string
	Assignees []string
	// MergedBotPR is a bot-authored PR that fixes the open child ("Fixes
	// #n") and has merged, 0 for none: the child is done all the same. A
	// PR that only mentions the child is not its.
	MergedBotPR int
	// GroupPR is, in a grouped graph, the open bot PR that fixes the open
	// child of a step another continues (Spec.GroupNext); nil for none, or
	// when not read.
	GroupPR *GroupPR
	// MergedPR is, for a closed child, the newest bot PR fixing it ("Fixes
	// #n") that merged; read only when a step after it requires labels
	// (Step.Requires), 0 otherwise. MergedPRLabels are its labels - or, for
	// an open child, MergedBotPR's. See WorkPR.
	MergedPR       int
	MergedPRLabels []string
	// OpenPRs are, for an open child, the open bot PRs that fix it (their
	// body says so: "Fixes #n"), with their labels: where the parent's
	// labels the template names (Spec.PRLabelsFromParent) go.
	OpenPRs []PRRef
	// Before is, for a step the start block lists as done (and that has no
	// child), its receipt: the step stands for work done outside the graph,
	// no issue of its own (Number 0).
	Before string
	// Assess is, for an open child of a step with assess, the PR its work
	// is in, as its assessment reads it; nil when not read or none yet.
	Assess *AssessPR
	// OverrideBy is, for an open child labelled <trigger>/assessment-override
	// (OverrideLabel), who put the label on: a person, whose override
	// counts. OverrideIgnored is a pool bot who did, whose does not - an
	// override is a maintainer's call on a model's grade, not another
	// model's.
	OverrideBy, OverrideIgnored string
}

// overridden is whether a person has overridden the child's step's
// assessment (Child.OverrideBy).
func (c Child) overridden() bool { return c.OverrideBy != "" }

// Receipt is a done step's receipt as observed: the PR that did its work
// (0 for ReceiptMaster), whether it is a merged PR, and its labels.
type Receipt struct {
	Text   string
	PR     int
	Merged bool
	Labels []string
}

// PRRef is a PR as observed: its number and labels.
type PRRef struct {
	Number int
	Labels []string
}

// WorkPR is the PR carrying the child's step's work, and its labels, for a
// later step's requires: its group's open PR, else the bot PR that merged
// for it; 0 for none known (no PR, or not read).
func (c Child) WorkPR() (int, []string) {
	switch {
	case c.GroupPR != nil:
		return c.GroupPR.Number, c.GroupPR.Labels
	case c.MergedPR > 0:
		return c.MergedPR, c.MergedPRLabels
	case c.MergedBotPR > 0:
		return c.MergedBotPR, c.MergedPRLabels
	}
	return 0, nil
}

// GroupPR is an open bot PR a step's work was pushed to, as observed.
type GroupPR struct {
	Number int
	Author string
	// Labels are the PR's labels, for a later step's requires.
	Labels []string
	// ActedOn is, for a PR its step handed to people (its child made
	// ungrouped, or its PR's last), that they have moved it towards
	// merging: approved, in the merge queue, set to merge on its own, or
	// labelled <trigger>/auto-merge. The step after it then does not push to it
	// (Spec.withHandedOverEnds): it waits for the merge and opens a new PR.
	ActedOn bool
	// Ready is that the step after may start on it: the PR is as the
	// watch's ready rule would hand it to people, were it not a draft -
	// green, mergeable, no trusted feedback waiting, and reviewed at its
	// head without changes asked when a review is wanted (Options.StepReady);
	// without the watch, that its head's checks all passed.
	Ready bool
}

// Result is what Reconcile decides: the phase, every step's state, the
// actions to apply in order, and the state to keep.
type Result struct {
	Phase string
	// Reason says why the phase is Invalid, Blocked or Paused.
	Reason  string
	Steps   []StepStatus
	Actions []Action
	State   State
	// Orphans are children of steps no longer in the definition.
	Orphans []int
	// Grouped is the graph's grouped: the status draws each group's PR.
	Grouped bool
	// MissingLabels are labels the graph names that the repository lacks
	// (and the watcher may not create): the pass's writes went without
	// them, and the status names them, for someone to create.
	MissingLabels []string
	// IssuesURL is where the repository's issues are
	// (https://github.com/<owner>/<repo>/issues/), from the parent's page:
	// the diagram links each step's issue there. Empty: no links.
	IssuesURL string
}

// StepStatus is one step's state, and its child (0 for none yet).
type StepStatus struct {
	ID    string
	State string
	Child int
	// PR is, in a grouped graph, the group's PR the step's work is in, as
	// observed; 0 when not known.
	PR int
	// Waiting says what a Pending step whose after steps are done waits
	// for: the labels its requires names, on the PR missing them.
	Waiting string
	// Before is a step done outside the graph's receipt (Child.Before).
	Before string
	// Assess is, for a v1alpha2 step with assess whose PR is known, its
	// assessment there (the status comment's Assessments section).
	Assess *AssessStatus
}

// AssessStatus is a step's assessment on its PR, as the status shows it.
type AssessStatus struct {
	PR int
	// Grade is the step's latest grade on the PR, given at Head; AtHead is
	// whether that is still the PR's head (a push since makes it stale).
	Grade, Head string
	AtHead      bool
	// Asked is whether an assessment is asked for at the PR's head, and
	// Running whether its run is queued or running (the trigger label).
	Asked, Running bool
	// Passes is whether Grade is in the step's pass.
	Passes bool
	// OverrideBy is the person who let the PR go on regardless
	// (Child.OverrideBy); OverrideIgnored a pool bot whose override does
	// not count.
	OverrideBy, OverrideIgnored string
}

// Kinds of action (Action.Kind).
const (
	ActCreateChild         = "create-child"
	ActLinkChild           = "link-child"
	ActCloseDuplicate      = "close-duplicate"
	ActAddChildLabels      = "add-child-labels"
	ActRemoveChildLabels   = "remove-child-labels"
	ActAddChildAssignees   = "add-child-assignees"
	ActCloseChildCompleted = "close-child-completed"
	ActAddParentLabels     = "add-parent-labels"
	ActReopenParent        = "reopen-parent"
	ActCloseParent         = "close-parent"
	// ActMarkGroupPRReady marks a group's PR ready for review when the
	// group's last step closed needing no change: no push of its marks it.
	ActMarkGroupPRReady = "mark-group-pr-ready"
	// A v1alpha2 step's assessment (design/issue-graph-v1alpha2.md §5.2):
	// ask for it on the step's PR (the keyed comment, the grade labels
	// off, <trigger>/graph-assess on), and record the grade it gave.
	ActAskAssessment = "ask-assessment"
	ActRecordGrade   = "record-grade"
	// ActDropGradeLabels takes grade labels off a PR whose merge grade is
	// the graph's: the label is the grade recorded at the PR's head, or
	// none (a push made it stale; a person or another rule put it on).
	ActDropGradeLabels = "drop-grade-labels"
	// ActFlagAssessment labels the child of a step whose grade at its PR's
	// head fails (on-fail: needs-human); ActClearAssessment takes the label
	// off once the step's grade at the head passes again.
	ActFlagAssessment  = "flag-assessment"
	ActClearAssessment = "clear-assessment"
	// ActAddPRLabels and ActRemovePRLabels keep the parent's labels the
	// template names (Spec.PRLabelsFromParent) on the open PRs carrying the
	// children's work.
	ActAddPRLabels    = "add-pr-labels"
	ActRemovePRLabels = "remove-pr-labels"
)

// Action is one write a pass makes. Every action is safe to repeat.
type Action struct {
	Kind string
	Step string
	// Issue is the issue acted on: a child, its duplicate, or the parent.
	Issue int
	// Of is the canonical child a duplicate is closed as a duplicate of,
	// or the PR a child is closed as completed by.
	Of     int
	Labels []string
	// Assignees are, for a child to create, the step's and the parent's
	// humans (childAssignees), given it when it is created (GitHub
	// notifies them); for an open child, the parent's humans added since
	// they were last handed down that it lacks. AskPerson is a then: ask
	// step's child: with no one from either, it goes to whoever approved
	// the graph (approverAssignees).
	Assignees []string
	AskPerson bool
	// Title, Body and Child are a child to create: the rendered title,
	// body (without the marker) and what its marker says.
	Title string
	Body  string
	Child ChildInfo
	// As is, for a group's PR to mark ready, its author: the watcher may
	// not change a PR on someone's fork, its author may
	// (Options.MarkReadyAs).
	As string
	// Regrouped is, for a group's PR to mark ready, that a v1alpha2 file
	// now ends the PR at the step that pushed last (Spec.withMarkerEnds).
	Regrouped bool
	// CommentID is, for an assessment to ask for or a grade to record, the
	// PR's graph-assess keyed comment to edit (0: write one), Body its new
	// body ("" leaves it); Unlabel are labels to take off the PR (Labels,
	// to put on).
	CommentID int64
	Unlabel   []string
	// Grade is a grade to record (ActRecordGrade), and From where it came
	// from (Grade.From: GradeFromLabel, adopted from the PR's label).
	Grade, From string
	// By is, for an assessment asked for again, the person whose label
	// asked (AssessPR.ReassessBy).
	By string
}

// Reconcile decides one pass over a graph: from the steps, the params and
// what GitHub holds, the phase, every step's state and the actions to
// take. It reads no clock and does no I/O: the same input always gives the
// same result.
func Reconcile(o Observed) Result {
	r := Result{State: o.State.clone(), Phase: PhaseRunning, Grouped: o.Grouped, IssuesURL: issuesURL(o.Parent.URL)}
	stop := o.Trigger + "/stop"
	maxDepth := o.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 3
	}

	// 1. A closed parent.
	if !o.Parent.Open {
		switch {
		case o.State.Completed:
			r.Phase = PhaseSucceeded
			return r
		case o.Parent.ClosedBy == ClosedByCommit:
			r.Actions = append(r.Actions, Action{Kind: ActReopenParent, Issue: o.Parent.Number})
		default:
			r.Phase, r.Reason = PhaseCancelled, "closed by a person"
			return r
		}
	}
	if o.State.Completed {
		// Completion is final: a parent reopened afterwards is left alone.
		r.Phase = PhaseSucceeded
		return r
	}

	// 3. Steps that cannot be used.
	switch {
	case o.SpecErr != nil:
		r.Phase, r.Reason = PhaseInvalid, o.SpecErr.Error()
		return r
	case o.Spec == nil:
		r.Phase, r.Reason = PhaseInvalid, "no steps"
		return r
	case o.Parent.Depth >= maxDepth:
		r.Phase, r.Reason = PhaseInvalid, fmt.Sprintf("the parent is at depth %d; graphs nest at most %d deep", o.Parent.Depth, maxDepth)
		return r
	}
	s := o.Spec

	// The canonical child of each step, and the duplicates; orphans.
	canonical := map[string]Child{}
	var duplicates []Action
	ids := stepIDs(s)
	for id, children := range o.Children {
		if !slices.Contains(ids, id) {
			for _, c := range children {
				r.Orphans = append(r.Orphans, c.Number)
			}
			continue
		}
		canon, dups := pickCanonical(children)
		canonical[id] = canon
		for _, d := range dups {
			duplicates = append(duplicates, Action{Kind: ActCloseDuplicate, Step: id, Issue: d.Number, Of: canon.Number})
		}
	}
	slices.Sort(r.Orphans)
	slices.SortFunc(duplicates, func(a, b Action) int { return a.Issue - b.Issue })
	// A file that groups a step with the one before it after that step's
	// PR went to people (a graph regrouped, or grouped late): the PR is
	// continued and made a draft again - unless they have moved it towards
	// merging, when it ends there.
	s = s.withHandedOverEnds(canonical)

	// Steps done outside the graph (the start block's done): succeeded,
	// with no child - unless one exists already, which wins. A PR receipt
	// must be a merged PR; its labels are what a later step's requires
	// checks.
	for _, id := range slices.Sorted(maps.Keys(o.Done)) {
		rc := o.Done[id]
		if _, has := canonical[id]; has {
			continue
		}
		if rc.PR > 0 && !rc.Merged {
			r.Phase, r.Reason = PhaseInvalid, fmt.Sprintf("done: %s: #%d is not a merged pull request", id, rc.PR)
			return r
		}
		canonical[id] = Child{Linked: true, MergedPR: rc.PR, MergedPRLabels: rc.Labels, Before: rc.Text}
	}

	r.Steps = statuses(s, ids, canonical, o.Grouped, o.Trigger)
	if s.HasPRs() {
		withAssessStatus(s, r.Steps, canonical, o.Trigger)
	}

	// 2. The stop label: only the status - and the PR labels the parent no
	// longer has taken off, so stopping a graph and taking its
	// overseer/auto-merge off does stop its PRs merging. Nothing is added.
	if containsFold(o.Parent.Labels, stop) {
		r.Phase, r.Reason = PhasePaused, "the parent has "+stop
		var prActions []Action
		prActions, r.State.PRLabels = prLabels(o, ids, canonical, false)
		r.Actions = append(r.Actions, prActions...)
		return r
	}

	// 4. Params changed after start: likewise.
	hash := HashParams(o.Params)
	if o.State.Params != "" && o.State.Params != hash {
		r.Phase, r.Reason = PhaseBlocked, "the parent's params changed after the graph started; restore them, or file a new parent"
		var prActions []Action
		prActions, r.State.PRLabels = prLabels(o, ids, canonical, false)
		r.Actions = append(r.Actions, prActions...)
		return r
	}

	// 5. Repair: duplicates, and children not yet linked.
	r.Actions = append(r.Actions, duplicates...)
	for _, id := range ids {
		if c, ok := canonical[id]; ok && !c.Linked {
			r.Actions = append(r.Actions, Action{Kind: ActLinkChild, Step: id, Issue: c.Number})
		}
	}

	// 6. Active children: labels a child to be fixed must keep, the
	// parent's humans added since they were last handed down, and
	// children done by a merged bot PR.
	added := missingLogins(o.State.Inherited, o.Parent.Humans)
	for _, id := range ids {
		c, ok := canonical[id]
		if !ok || !c.Open {
			continue
		}
		st := s.Step(id)
		switch {
		case st.ThenOrDefault() == ThenFix && o.Grouped && inGroup(s, id, c, canonical):
			// Its work is in its group's PR, which a later step carries on:
			// its review request is the later step's to make, or the PR
			// would be reviewed again for steps already reviewed - so it
			// is taken off, and its labels are no longer kept.
			if review := o.Trigger + "/review"; containsFold(c.Labels, review) {
				r.Actions = append(r.Actions, Action{Kind: ActRemoveChildLabels, Step: id, Issue: c.Number, Labels: []string{review}})
			}
			if !slices.Contains(r.State.ReviewOff, id) {
				r.State.ReviewOff = append(r.State.ReviewOff, id)
			}
		case st.ThenOrDefault() == ThenFix:
			// A plan or needs-human label is taken off when it is acted on: only a
			// child to be fixed keeps its labels.
			missing := missingLabels(c.Labels, childLabels(s, *st, o.Trigger))
			if slices.Contains(o.State.ReviewOff, id) {
				// Taken off once its work was in its group's PR: not put
				// back when the PR stops looking ready (State.ReviewOff).
				missing = slices.DeleteFunc(missing, func(l string) bool { return strings.EqualFold(l, o.Trigger+"/review") })
			}
			if len(missing) > 0 {
				r.Actions = append(r.Actions, Action{Kind: ActAddChildLabels, Step: id, Issue: c.Number, Labels: missing})
			}
		}
		// A child a merged bot PR completes is closed below: assigning it
		// first would only notify people of a closed issue.
		if missing := missingLogins(c.Assignees, added); len(missing) > 0 && c.MergedBotPR == 0 {
			r.Actions = append(r.Actions, Action{Kind: ActAddChildAssignees, Step: id, Issue: c.Number, Assignees: missing})
		}
		if c.MergedBotPR > 0 {
			r.Actions = append(r.Actions, Action{Kind: ActCloseChildCompleted, Step: id, Issue: c.Number, Of: c.MergedBotPR})
			c.Open = false
			canonical[id] = c
		}
	}
	// A group whose last step closed without a push of its own - needing
	// no change, or closed by a person - an earlier step's work in an open
	// PR: no last push marks that PR ready, so the reconciler does, as the
	// PR's author (a PR ready already is left as it is).
	if o.Grouped {
		for _, st := range s.Steps {
			if s.GroupPrev(st.ID) == "" || s.GroupNext(st.ID) != "" {
				continue // not a group's last step
			}
			if c, ok := canonical[st.ID]; ok && !c.Open && c.GroupPR == nil {
				if carrier := groupCarrier(s, st.ID, canonical); carrier != "" {
					pr := canonical[carrier].GroupPR
					r.Actions = append(r.Actions, Action{Kind: ActMarkGroupPRReady, Step: st.ID, Issue: pr.Number, As: pr.Author})
				}
			}
		}
	}
	// A v1alpha2 graph's assessments.
	if s.HasPRs() {
		r.Actions = append(r.Actions, assessments(s, ids, canonical, o.Trigger, !o.State.Assessed)...)
		r.State.Assessed = true
	}
	// A v1alpha2 graph's file that ends a PR at a step made to go on to
	// another (its marker grouped, not last): that step's push is the
	// PR's last, so once it is ready the reconciler marks the PR ready, as
	// a last step's push would have.
	if s.HasPRs() {
		for _, id := range ids {
			c, ok := canonical[id]
			if !ok || !c.Open || c.Group == "" || c.Last || c.GroupPR == nil || !c.GroupPR.Ready || s.GroupNext(id) != "" {
				continue
			}
			r.Actions = append(r.Actions, Action{Kind: ActMarkGroupPRReady, Step: id, Issue: c.GroupPR.Number, As: c.GroupPR.Author, Regrouped: true})
		}
	}
	// The parent's labels the template names on the open PRs carrying the
	// children's work (a child a merged PR completes has none left open).
	var prActions []Action
	prActions, r.State.PRLabels = prLabels(o, ids, canonical, true)
	r.Actions = append(r.Actions, prActions...)
	// Who is handed down from now on: the parent's humans as they are, so
	// one taken off the parent and put back is handed down again.
	r.State.Inherited = slices.Clone(o.Parent.Humans)
	r.Steps = statuses(s, ids, canonical, o.Grouped, o.Trigger)
	if s.HasPRs() {
		withAssessStatus(s, r.Steps, canonical, o.Trigger)
	}
	// A step whose open child waits for a person - a fix that was blocked,
	// or a then: ask step - says so in the status.
	for i, ss := range r.Steps {
		if c, ok := canonical[ss.ID]; ok && c.Open && ss.Waiting == "" && containsFold(c.Labels, o.Trigger+"/"+NeedsHumanLabel) {
			r.Steps[i].Waiting = fmt.Sprintf("a person (#%d is labelled %s/%s)", c.Number, o.Trigger, NeedsHumanLabel)
		}
	}
	state := map[string]string{}
	for _, ss := range r.Steps {
		state[ss.ID] = ss.State
	}

	// 7. Checkpoints: once each, when their step is done. A stop ends the
	// pass.
	for _, st := range s.Steps {
		if len(st.Checkpoint) == 0 || !done(state[st.ID]) || r.State.fired(st.ID) {
			continue
		}
		var labels []string
		if st.Checkpoint.Has(CheckpointReplan) {
			labels = append(labels, o.Trigger+"/plan")
		}
		if st.Checkpoint.Has(CheckpointStop) {
			labels = append(labels, stop)
		}
		r.Actions = append(r.Actions, Action{Kind: ActAddParentLabels, Step: st.ID, Issue: o.Parent.Number, Labels: labels})
		r.State.Checkpoints = append(r.State.Checkpoints, st.ID)
		if st.Checkpoint.Has(CheckpointStop) {
			r.Phase, r.Reason = PhasePaused, "checkpoint "+st.ID
			return r
		}
	}

	// 8. Create: ready steps, in definition order, within maxActive.
	active := 0
	for _, ss := range r.Steps {
		if ss.State == StepActive {
			active++
		}
	}
	children := map[string]StepRef{}
	for id, c := range canonical {
		if c.Number > 0 { // a step done outside the graph has no issue
			children[id] = StepRef{Issue: c.Number}
		}
	}
	for i, ss := range r.Steps {
		if ss.State != StepReady || active >= s.ActiveLimit() {
			continue
		}
		st := s.Step(ss.ID)
		title, terr := s.Render(ss.ID, st.Title, o.Params, children)
		body, berr := s.Render(ss.ID, st.Body, o.Params, children)
		if terr != nil || berr != nil {
			r.Phase, r.Reason = PhaseInvalid, fmt.Sprintf("step %s does not render: %v", ss.ID, firstErr(terr, berr))
			return r
		}
		if st.Review != "" {
			review, err := s.Render(ss.ID, st.Review, o.Params, children)
			if err != nil {
				r.Phase, r.Reason = PhaseInvalid, fmt.Sprintf("step %s's review does not render: %v", ss.ID, err)
				return r
			}
			body = strings.TrimRight(body, "\n") + "\n\n## Review Instructions\n\n" + review
		}
		if st.ThenOrDefault() == ThenAsk {
			body = strings.TrimRight(body, "\n") + "\n\n" + needsHumanSection(o.Parent.Number, o.Trigger)
		}
		info := ChildInfo{Parent: o.Parent.Number, Source: o.Source, Step: ss.ID, Depth: o.Parent.Depth + 1, Params: hash, NoChange: st.NoChange == NoChangeOK}
		if o.Grouped {
			info, body = groupChild(s, ss.ID, canonical, info, body)
		}
		r.Actions = append(r.Actions, Action{
			Kind: ActCreateChild, Step: ss.ID, Title: strings.TrimSpace(title), Body: body,
			Labels:    childLabels(s, *st, o.Trigger),
			Assignees: childAssignees(st.Assignees, o.Parent.Humans),
			// A child whose description asks (its own ## Questions) waits
			// for an answer too: it goes to a person all the same.
			AskPerson: st.ThenOrDefault() == ThenAsk || len(OpenQuestions(body)) > 0,
			Child:     info,
		})
		r.Steps[i].State = StepActive
		active++
		if r.State.Params == "" {
			r.State.Params = hash
		}
	}

	// 9. Complete: every step, and the finally step if there is one, done.
	for _, ss := range r.Steps {
		if !done(ss.State) {
			return r
		}
	}
	r.Actions = append(r.Actions, Action{Kind: ActCloseParent, Issue: o.Parent.Number})
	r.State.Completed = true
	r.Phase = PhaseSucceeded
	return r
}

// stepIDs are the steps' ids in definition order, the finally step last.
func stepIDs(s *Spec) []string {
	var ids []string
	for _, st := range s.Steps {
		ids = append(ids, st.ID)
	}
	if s.Finally != nil {
		ids = append(ids, FinallyID)
	}
	return ids
}

// pickCanonical is a step's child - the oldest open one, else the newest
// closed - and the other open ones, duplicates of it.
func pickCanonical(children []Child) (Child, []Child) {
	sorted := slices.Clone(children)
	slices.SortFunc(sorted, func(a, b Child) int { return a.Number - b.Number })
	var open []Child
	for _, c := range sorted {
		if c.Open {
			open = append(open, c)
		}
	}
	if len(open) > 0 {
		return open[0], open[1:]
	}
	return sorted[len(sorted)-1], nil
}

// groupChild is a grouped graph's child's place in its group's PR, and
// its body saying so: the first of a group opens the PR, as a draft; a
// step continuing one commits on its PR's branch, as its author, and the
// last marks it ready.
func groupChild(s *Spec, id string, canonical map[string]Child, info ChildInfo, body string) (ChildInfo, string) {
	next := s.GroupNext(id)
	// The PR to continue: the nearest earlier step's of the group that has
	// one, past steps that closed needing no change (no-change: ok).
	carrier := groupCarrier(s, id, canonical)
	var note string
	switch {
	case carrier != "":
		pr := canonical[carrier].GroupPR
		info.Group, info.PR, info.As, info.Last = GroupNext, pr.Number, pr.Author, next == ""
		first := carrier
		for p := s.GroupPrev(first); p != ""; p = s.GroupPrev(first) {
			first = p
		}
		info.In = canonical[first].Number
		note = fmt.Sprintf("This step continues #%d, step `%s`'s pull request (the graph is grouped): commit on its branch, and #%d fixes this issue too.", pr.Number, carrier, pr.Number)
		if info.Last {
			note += " It is the group's last step: the pull request is marked ready for review once it is pushed."
		}
	case next != "":
		info.Group = GroupFirst
		note = fmt.Sprintf("This step opens a draft pull request that the steps after it (from `%s`) continue (the graph is grouped); it is marked ready for review after the group's last step.", next)
	default:
		return info, body
	}
	return info, strings.TrimRight(body, "\n") + "\n\n## Pull request\n\n" + note
}

// groupCarrier is, in a grouped graph, the earlier step of id's group whose
// PR id continues: its group predecessor if that one's work is in an open
// PR, else - past predecessors whose issues closed needing no change - the
// nearest earlier one whose is. "" for none (the group's PR is id's to
// open, or it merged).
func groupCarrier(s *Spec, id string, canonical map[string]Child) string {
	for p := s.GroupPrev(id); p != ""; p = s.GroupPrev(p) {
		c, ok := canonical[p]
		switch {
		case !ok:
			return ""
		case c.GroupPR != nil:
			return p
		case c.Open:
			return "" // its work not in a PR yet
		}
		// Closed without the group's PR merging (that would close the
		// earlier steps too): it needed no change. Look further back.
	}
	return ""
}

// statuses is every step's state, from its canonical child and its
// dependencies. In a grouped graph a step whose work is in its group's PR
// - pushed and ready (GroupPR.Ready), or the step after it already started
// on it - is StepInGroup, and the step after it may start.
func statuses(s *Spec, ids []string, canonical map[string]Child, grouped bool, trigger string) []StepStatus {
	out := make([]StepStatus, 0, len(ids))
	state := map[string]string{}
	stateOf := func(id string) string {
		c, ok := canonical[id]
		switch {
		case ok && c.Open && grouped && inGroup(s, id, c, canonical):
			return StepInGroup
		case ok && c.Open:
			return StepActive
		case ok && c.NotPlanned:
			return StepSkipped
		case ok:
			return StepSucceeded
		}
		return ""
	}
	for _, st := range s.Steps {
		if v := stateOf(st.ID); v != "" {
			state[st.ID] = v
		}
	}
	for _, id := range ids {
		v := stateOf(id)
		if v == "" {
			v = StepReady
			deps := s.Step(id).After
			if id == FinallyID {
				deps = ids[:len(ids)-1]
			}
			for _, d := range deps {
				if !done(state[d]) && (state[d] != StepInGroup || s.GroupPrev(id) != d) {
					v = StepPending
					break
				}
			}
		}
		var waiting string
		if v == StepReady {
			if waiting = unmetRequires(s.Step(id), canonical); waiting != "" {
				v = StepPending
			}
		}
		if v == StepReady {
			if waiting = unmetAssessment(s, s.GroupPrev(id), canonical, trigger); waiting != "" {
				v = StepPending
			}
		}
		ss := StepStatus{ID: id, State: v, Child: canonical[id].Number, Waiting: waiting, Before: canonical[id].Before}
		if pr := canonical[id].GroupPR; pr != nil {
			ss.PR = pr.Number
		}
		out = append(out, ss)
	}
	return out
}

func done(state string) bool { return state == StepSucceeded || state == StepSkipped }

// unmetRequires is what step st, its after steps done, still waits for:
// the labels its requires names, on the first PR carrying an after step's
// work that lacks them ("" when none does). An after step with no PR known
// - skipped, closed needing no change, or closed by a person - has nothing
// to check. Only a step not yet started is asked: once its child exists,
// a label taken off later does not take it back.
func unmetRequires(st *Step, canonical map[string]Child) string {
	if st == nil || st.Requires.IsZero() {
		return ""
	}
	for _, d := range st.After {
		pr, labels := canonical[d].WorkPR()
		if pr == 0 || st.Requires.Labels.Match(labels) {
			continue
		}
		return fmt.Sprintf("#%d needs %s", pr, st.Requires.Labels)
	}
	return ""
}

// unmetAssessment is what a step continuing prev's PR still waits for when
// prev's assess gates it (Assess.Gates): a grade of prev at the PR's head,
// in prev's pass. "" when nothing holds it (no prev, prev's assess has no
// pass, or its grade passes).
func unmetAssessment(s *Spec, prev string, canonical map[string]Child, trigger string) string {
	if prev == "" {
		return ""
	}
	st := s.Step(prev)
	// No gate: no assess, a maintainer's override, or the step closed
	// without a push of its own (nothing of its to grade).
	if st == nil || st.Assess == nil || !canonical[prev].Open || canonical[prev].overridden() {
		return ""
	}
	pr := canonical[prev].Assess
	if pr == nil {
		return fmt.Sprintf("the assessment of step %s", prev)
	}
	grade, ok := pr.Comment.GradeAt(prev, pr.Head)
	switch {
	case !ok:
		return fmt.Sprintf("the assessment of step %s on #%d", prev, pr.Number)
	case !st.Assess.Passes(grade):
		return fmt.Sprintf("step %s graded %s on #%d, not one of %s", prev, grade, pr.Number, strings.Join(st.Assess.PassGrades(), ", "))
	}
	return ""
}

// assessments are the actions a v1alpha2 graph's assessments take this
// pass (design/issue-graph-v1alpha2.md §5): for each open child of a step
// with assess whose assessment is due and has no grade at its PR's head -
// ask for it, wait for the run, record the grade it gave, or ask again
// after a run that gave none. Due is, mid-PR, the step's push ready and
// the next step not started; on a PR's last step, the PR handed to people
// (ready-for-human, not a draft).
// assessPROf is the PR a step's assessment reads: its open child's, or,
// for a PR's last step closed without a push of its own (it needed no
// change), the PR the earlier step's work is in - the PR still merges, on
// its last step's grade. nil when there is none.
func assessPROf(s *Spec, id string, canonical map[string]Child) *AssessPR {
	c, ok := canonical[id]
	if c.Open {
		return c.Assess
	}
	if ok && s.GroupNext(id) == "" && c.GroupPR == nil {
		if carrier := groupCarrier(s, id, canonical); carrier != "" {
			return canonical[carrier].Assess
		}
	}
	return nil
}

// withAssessStatus fills each step's AssessStatus, for the status.
func withAssessStatus(s *Spec, steps []StepStatus, canonical map[string]Child, trigger string) {
	for i, ss := range steps {
		st := s.Step(ss.ID)
		if st == nil || st.Assess == nil {
			continue
		}
		pr := assessPROf(s, ss.ID, canonical)
		if pr == nil {
			continue
		}
		a := &AssessStatus{PR: pr.Number, OverrideBy: canonical[ss.ID].OverrideBy, OverrideIgnored: canonical[ss.ID].OverrideIgnored}
		for _, g := range pr.Comment.Grades {
			if g.Step == ss.ID {
				a.Grade, a.Head, a.AtHead = g.Grade, g.Head, g.Head == pr.Head
				a.Passes = st.Assess.Passes(g.Grade)
			}
		}
		if req := pr.Comment.Request; req != nil && req.Step == ss.ID && req.Head == pr.Head {
			a.Asked, a.Running = true, containsFold(pr.Labels, trigger+"/graph-assess")
		}
		steps[i].Assess = a
	}
}

// adopt is the first such pass over the parent (State.Assessed): a PR's
// last step due, on a PR with no graph-assess comment yet and one grade
// label, takes that label as its grade - the grade the assess rules gave
// before the file moved to v1alpha2 - instead of asking again.
func assessments(s *Spec, ids []string, canonical map[string]Child, trigger string, adopt bool) []Action {
	var out []Action
	asking := trigger + "/graph-assess"
	reassess := reassessed(s, ids, canonical)
	for _, id := range ids {
		st, c := s.Step(id), canonical[id]
		if st == nil || st.Assess == nil {
			continue
		}
		next := s.GroupNext(id)
		pr := assessPROf(s, id, canonical)
		if pr == nil || pr.Head == "" {
			continue
		}
		if pr.ReassessBy != "" && reassess[pr.Number] == id {
			// A person asked for the head again (evidence outside the
			// repository changed, say, with no push): the grade goes and
			// a run is asked for, as when it was due.
			cm := pr.Comment.without(id)
			cm.Request = &AssessRequest{Step: id, Recipe: st.Assess.Recipe, Head: pr.Head, Inputs: st.Assess.Inputs}
			out = append(out, Action{Kind: ActAskAssessment, Step: id, Issue: pr.Number, CommentID: pr.CommentID, Body: cm.Body(1),
				Unlabel: gradeLabels(pr.Labels, trigger), Labels: []string{asking}, By: pr.ReassessBy})
			continue
		}
		if g, ok := pr.Comment.GradeAt(id, pr.Head); ok {
			if c.Open {
				out = append(out, onFail(st, id, g, c, trigger)...)
			}
			continue
		}
		req := pr.Comment.Request
		asked := req != nil && req.Step == id && req.Head == pr.Head
		grade := gradeLabel(pr.Labels, trigger)
		// Asked at the head: the run is seen through - waited for,
		// recorded, or asked again - even once the next step has started
		// (a maintainer's override let it).
		switch {
		case asked && containsFold(pr.Labels, asking):
			// Queued or running.
			continue
		case asked && grade != "":
			g := Grade{Step: id, Head: pr.Head, Grade: grade}
			a := Action{Kind: ActRecordGrade, Step: id, Issue: pr.Number, CommentID: pr.CommentID, Body: pr.Comment.with(g).Body(1), Grade: grade}
			if next != "" {
				// A mid-PR grade is the comment's: the label only carried
				// it back. Only the last step's stays, the merge grade.
				a.Unlabel = gradeLabels(pr.Labels, trigger)
			}
			out = append(out, a)
			continue
		case asked:
			// The run ended without a grade (it failed): ask again; the
			// rule's cooldown and give-up pace it.
			out = append(out, Action{Kind: ActAskAssessment, Step: id, Issue: pr.Number, Labels: []string{asking}})
			continue
		}
		// Due: mid-PR, the step's push ready and the next step not
		// started; on a PR's last step, the PR handed to people.
		var due bool
		if next == "" {
			due = !pr.Draft && containsFold(pr.Labels, trigger+"/ready-for-human")
		} else {
			_, started := canonical[next]
			due = c.GroupPR != nil && c.GroupPR.Ready && !started
		}
		if labels := gradeLabels(pr.Labels, trigger); due && adopt && next == "" && pr.CommentID == 0 && pr.Comment.Request == nil && len(labels) == 1 {
			g := Grade{Step: id, Head: pr.Head, Grade: gradeLabel(labels, trigger), From: GradeFromLabel}
			out = append(out, Action{Kind: ActRecordGrade, Step: id, Issue: pr.Number, Body: pr.Comment.with(g).Body(1), Grade: g.Grade, From: GradeFromLabel})
			continue
		}
		if due {
			cm := pr.Comment
			cm.Request = &AssessRequest{Step: id, Recipe: st.Assess.Recipe, Head: pr.Head, Inputs: st.Assess.Inputs}
			out = append(out, Action{Kind: ActAskAssessment, Step: id, Issue: pr.Number, CommentID: pr.CommentID, Body: cm.Body(1),
				Unlabel: gradeLabels(pr.Labels, trigger), Labels: []string{asking}})
		}
	}
	return append(out, ownGradeLabels(s, ids, canonical, trigger, out)...)
}

// reassessed is, by PR, the step a person's <trigger>/graph-assess asks to
// assess again (AssessPR.ReassessBy): the PR's last step with assess and a
// grade at its head - its merge grade when that is the PR's last step. One
// per PR; a PR with no grade at its head has nothing to re-open (an
// assessment due is asked for anyway).
func reassessed(s *Spec, ids []string, canonical map[string]Child) map[int]string {
	out := map[int]string{}
	for _, id := range ids {
		if st := s.Step(id); st == nil || st.Assess == nil {
			continue
		}
		pr := assessPROf(s, id, canonical)
		if pr == nil || pr.Head == "" || pr.ReassessBy == "" {
			continue
		}
		if _, ok := pr.Comment.GradeAt(id, pr.Head); ok {
			out[pr.Number] = id
		}
	}
	return out
}

// onFail is what a step's grade at its PR's head does to the step's child
// (Assess.OnFail, needs-human the only one so far): a failing grade - not
// in pass, good when pass is not given - labels it <trigger>/needs-human,
// unless a person overrode it (Child.OverrideBy); a passing one takes that
// label off, and the override too: an override is for the grade it was
// given over, and once the step passes on its own the next failing grade
// gates again.
func onFail(st *Step, id string, grade string, c Child, trigger string) []Action {
	label := trigger + "/" + NeedsHumanLabel
	passes := st.Assess.Passes(grade)
	if !passes && !c.overridden() && !containsFold(c.Labels, label) {
		return []Action{{Kind: ActFlagAssessment, Step: id, Issue: c.Number, Of: c.Assess.Number, Grade: grade, Labels: []string{label}}}
	}
	if !passes {
		return nil
	}
	var off []string
	for _, l := range []string{label, trigger + "/" + OverrideLabel} {
		if containsFold(c.Labels, l) {
			off = append(off, l)
		}
	}
	if len(off) == 0 {
		return nil
	}
	return []Action{{Kind: ActClearAssessment, Step: id, Issue: c.Number, Of: c.Assess.Number, Grade: grade, Labels: off}}
}

// ownGradeLabels keeps the grade labels of each PR whose last step has
// assess (its merge grade is the graph's, §5.3): only the grade recorded
// for that step at the PR's head may be on it. A push makes the label
// stale, a mid-PR step's run leaves one that is not the merge grade, and
// one a person or another rule put on does not count. A PR with an
// assessment asked for at its head is left alone (the run and its record
// own the label), as is one this pass asks on (asking takes them off).
func ownGradeLabels(s *Spec, ids []string, canonical map[string]Child, trigger string, asks []Action) []Action {
	var out []Action
	seen := map[int]bool{}
	for _, a := range asks {
		if (a.Kind == ActAskAssessment && a.Body != "") || a.Kind == ActRecordGrade {
			seen[a.Issue] = true
		}
	}
	for _, id := range ids {
		c := canonical[id]
		pr := c.Assess
		if !c.Open || pr == nil || pr.Head == "" || seen[pr.Number] {
			continue
		}
		seen[pr.Number] = true
		last := s.PRLast(id)
		if st := s.Step(last); st == nil || st.Assess == nil {
			continue
		}
		if req := pr.Comment.Request; req != nil && req.Head == pr.Head {
			continue
		}
		keep, _ := pr.Comment.GradeAt(last, pr.Head)
		var drop []string
		for _, l := range gradeLabels(pr.Labels, trigger) {
			if keep == "" || !strings.EqualFold(l, trigger+"/assessment/"+keep) {
				drop = append(drop, l)
			}
		}
		if len(drop) > 0 {
			out = append(out, Action{Kind: ActDropGradeLabels, Step: last, Issue: pr.Number, Labels: drop})
		}
	}
	return out
}

// gradeLabel is the grade a PR's <trigger>/assessment/<grade> label gives,
// the best when it has several; "" for none.
func gradeLabel(labels []string, trigger string) string {
	for _, g := range Grades {
		if containsFold(labels, trigger+"/assessment/"+g) {
			return g
		}
	}
	return ""
}

// gradeLabels are the PR's grade labels, as named on it.
func gradeLabels(labels []string, trigger string) []string {
	var out []string
	for _, l := range labels {
		for _, g := range Grades {
			if strings.EqualFold(l, trigger+"/assessment/"+g) {
				out = append(out, l)
			}
		}
	}
	return out
}

// issuesURL is where a parent's repository keeps its issues, from the
// parent's own page (https://github.com/o/r/issues/123 → …/issues/); ""
// for anything else.
func issuesURL(parent string) string {
	i := strings.LastIndex(parent, "/issues/")
	if i < 0 || !strings.HasPrefix(parent, "https://") {
		return ""
	}
	return parent[:i+len("/issues/")]
}

// inGroup is whether the open child c of step id has its work in its
// group's PR, for the step after it to continue: its PR is known, and
// ready (GroupPR.Ready), or the step after it has a child already (a later
// push to the PR that is not ready yet does not take the step back).
func inGroup(s *Spec, id string, c Child, canonical map[string]Child) bool {
	next := s.GroupNext(id)
	if next == "" || c.GroupPR == nil {
		return false
	}
	_, started := canonical[next]
	return c.GroupPR.Ready || started
}

// NeedsHumanLabel, under the trigger, marks the child of a then: ask step:
// it waits for a person, and no bot works on it until one decides - the
// child also carries the stop label, which every rule and the intake of the
// watcher's own issues respect (the graph files its children as the
// watcher).
const NeedsHumanLabel = "needs-human"

// OverrideLabel, under the trigger, on a step's child lets the steps after
// it go on despite its failing grade (design/issue-graph-v1alpha2.md
// §5.3), and keeps on-fail from flagging it - when a person put it on
// (Child.OverrideBy), and until the step's grade passes on its own.
const OverrideLabel = "assessment-override"

// needsHumanSection is what a then: ask step's child says under the step's
// own text: that it waits for a person, and what that person can do.
func needsHumanSection(parent int, trigger string) string {
	return fmt.Sprintf(`## Needs a person

This step of #%d's plan waits for a decision: no bot works on it until a person makes it - it carries `+"`%s/stop`"+` until then. What it needs is described above. Then either:

- remove `+"`%s/stop`"+` and label it `+"`%s`"+` to have it fixed (one PR),
- remove `+"`%s/stop`"+` and label it `+"`%s/plan`"+` to have it planned first,
- do it yourself and close it as completed, or
- close it as not planned to skip the step.

The steps after it start once it is closed.`, parent, trigger, trigger, trigger, trigger, trigger)
}

// prLabels decides the parent's labels the template names
// (Spec.PRLabelsFromParent) on the open PRs fixing the open children: each
// PR gets those the parent has that it lacks (only when add: a paused or
// blocked graph adds nothing), and loses those the graph put there
// (State.PRLabels) that the parent no longer has. It returns the actions and
// what the graph has put on each PR from now on - what it recorded and the
// parent still has, and what it adds now; a label a person put on first is
// not recorded, so never taken off. A PR no longer open (merged, closed) or
// no longer fixing an open child drops out of the record: nothing is taken
// off it.
func prLabels(o Observed, ids []string, canonical map[string]Child, add bool) ([]Action, map[int][]string) {
	var want []string
	for _, l := range o.Spec.PRLabelsFromParent {
		if containsFold(o.Parent.Labels, l) && !containsFold(want, l) {
			want = append(want, l)
		}
	}
	type openPR struct {
		step   string
		labels []string
	}
	prs := map[int]openPR{}
	var numbers []int
	for _, id := range ids {
		c, ok := canonical[id]
		if !ok || !c.Open {
			continue
		}
		for _, pr := range c.OpenPRs {
			if _, seen := prs[pr.Number]; !seen {
				prs[pr.Number] = openPR{step: id, labels: pr.Labels}
				numbers = append(numbers, pr.Number)
			}
		}
	}
	slices.Sort(numbers)
	var actions []Action
	record := map[int][]string{}
	for _, n := range numbers {
		pr := prs[n]
		var keep, drop []string
		for _, l := range o.State.PRLabels[n] {
			switch {
			case containsFold(want, l):
				keep = append(keep, l)
			case containsFold(pr.labels, l):
				drop = append(drop, l)
			}
		}
		if missing := missingLabels(pr.labels, want); add && len(missing) > 0 {
			actions = append(actions, Action{Kind: ActAddPRLabels, Step: pr.step, Issue: n, Labels: missing})
			for _, l := range missing {
				if !containsFold(keep, l) {
					keep = append(keep, l)
				}
			}
		}
		if len(drop) > 0 {
			actions = append(actions, Action{Kind: ActRemovePRLabels, Step: pr.step, Issue: n, Labels: drop})
		}
		if len(keep) > 0 {
			record[n] = keep
		}
	}
	if len(record) == 0 {
		record = nil
	}
	return actions, record
}

// childLabels are the labels a step's child is created with, by what it
// does first: to be fixed, the trigger label, the defaults, the step's own
// and the review label when it has review instructions; to be planned,
// <trigger>/plan; to wait for a person, <trigger>/needs-human.
func childLabels(s *Spec, st Step, trigger string) []string {
	switch st.ThenOrDefault() {
	case ThenPlan:
		return []string{trigger + "/plan"}
	case ThenAsk:
		return []string{trigger + "/" + NeedsHumanLabel, trigger + "/stop"}
	}
	labels := []string{trigger}
	labels = append(labels, s.Defaults.Labels...)
	labels = append(labels, st.Labels...)
	if st.Review != "" {
		labels = append(labels, trigger+"/review")
	}
	var out []string
	for _, l := range labels {
		if !containsFold(out, l) {
			out = append(out, l)
		}
	}
	return out
}

func missingLabels(have, want []string) []string {
	var out []string
	for _, l := range want {
		if !containsFold(have, l) {
			out = append(out, l)
		}
	}
	return out
}

// childAssignees is who a step's child is assigned to when it is created:
// the step's own assignees, then the parent's humans - as a pool's PR
// takes the human assignees of the issues it closes
// ({{closing-issue-assignees}}) - each once.
func childAssignees(step, humans []string) []string {
	var out []string
	for _, a := range append(slices.Clone(step), humans...) {
		if a != "" && !containsFold(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// missingLogins are the logins of want not in have, each once.
func missingLogins(have, want []string) []string {
	var out []string
	for _, a := range want {
		if a != "" && !containsFold(have, a) && !containsFold(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// containsFold is whether list holds s, ignoring case, as GitHub compares
// labels and logins.
func containsFold(list []string, s string) bool {
	return slices.ContainsFunc(list, func(l string) bool { return strings.EqualFold(l, s) })
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
