package graph

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	githubv39 "github.com/google/go-github/v39/github"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/watch/rules"
)

// GitHub is what a pass reads and writes. *github.Client implements it.
type GitHub interface {
	GetIssue(ctx context.Context, number int) (*githubv39.Issue, error)
	GetIssueRef(ctx context.Context, number int) (github.IssueRef, error)
	ListIssueComments(ctx context.Context, number int) ([]*githubv39.IssueComment, error)
	ListIssueTimeline(ctx context.Context, number int) ([]*githubv39.Timeline, bool, error)
	ListIssues(ctx context.Context, opts *githubv39.IssueListByRepoOptions) ([]*githubv39.Issue, *githubv39.Response, error)
	ListCrossReferences(ctx context.Context, number int) ([]github.IssueRef, error)
	ListSubIssues(ctx context.Context, number int) ([]int, error)
	ReadFile(ctx context.Context, path string) ([]byte, string, error)
	CreateIssue(ctx context.Context, title, body string, labels []string) (int, error)
	EditIssue(ctx context.Context, number int, title, body string) error
	AddLabels(ctx context.Context, number int, labels []string) error
	LabelExists(ctx context.Context, name string) (bool, error)
	RemoveLabel(ctx context.Context, number int, label string) error
	// MarkPullRequestReady marks a draft PR ready for review; one ready
	// already is left as it is.
	MarkPullRequestReady(ctx context.Context, number int) error
	AddAssignees(ctx context.Context, number int, assignees []string) error
	AddSubIssue(ctx context.Context, parent, child int) error
	AddComment(ctx context.Context, number int, body string) error
	EditComment(ctx context.Context, commentID int64, body string) error
	SetIssueState(ctx context.Context, number int, state, reason string) error
	// A grouped graph's PR: its head, and its head's checks.
	GetPullRequest(ctx context.Context, number int) (*githubv39.PullRequest, error)
	ListCheckRuns(ctx context.Context, ref string) ([]*githubv39.CheckRun, error)
	ListStatuses(ctx context.Context, ref string) ([]*githubv39.RepoStatus, error)
	// PullRequestHandover is what people have done with a PR handed to
	// them, for the step after it: one approved, queued or set to merge is
	// not continued (GroupPR.ActedOn).
	PullRequestHandover(ctx context.Context, number int) (github.PRHandover, error)
}

var _ GitHub = (*github.Client)(nil)

// Options are a pass's.
type Options struct {
	// Issue is the parent.
	Issue int
	// Trigger is the deployment's trigger label.
	Trigger string
	// BotLogin is the account the pass writes as: its status comment is the
	// only one read, and the children it recently created are found by it.
	BotLogin string
	// Pool are the pool's bots: their PRs complete a child, and their plan
	// and start comments are trusted. Members are the logins the overseer
	// trusts as members.
	Pool, Members []string
	// MaxDepth is how deep graphs nest; 0 is the default, 3.
	MaxDepth int
	// DryRun reads and decides, and writes nothing.
	DryRun bool
	// Logf, when set, reports each write (or, in a dry run, each write it
	// would make).
	Logf func(format string, args ...any)
	// StepReady, when set, says whether a grouped graph's PR is ready for
	// the step after the one that pushed to it (GroupPR.Ready): the watch's,
	// its ready rule's conditions on the PR as though it were not a draft,
	// so the reviewer and the care rules catch up first. ErrNoStepReady, or
	// unset, falls back to the PR head's checks being green.
	StepReady func(ctx context.Context, pr int) (bool, error)
	// MarkReadyAs marks a group's PR ready for review as its author: the
	// watcher may not change a PR whose head is on someone's fork, and a
	// group's PR is its first step's bot's. Nil: the watcher's own client
	// tries (GitHub.MarkPullRequestReady).
	MarkReadyAs func(ctx context.Context, pr int, author string) error
}

// ErrNoStepReady is StepReady's answer when it cannot judge (the watch
// does not scan PRs, or its ready rule is off): the checks decide alone.
var ErrNoStepReady = errors.New("no ready rule to judge the step's PR by")

func (o Options) env() rules.Env { return rules.Env{Pool: o.Pool, Members: o.Members} }

func (o Options) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// Pass is what one pass read, decided and wrote.
type Pass struct {
	// NoGraph is that the issue has no start block: it is no graph's parent.
	NoGraph bool
	// Unstarted is a NoGraph issue that carries the graph label all the
	// same: labelled to start a graph, with no factory-graph block to say
	// which. Its status comment says so (NotStartedStatus), rather than
	// nothing happening with nothing said.
	Unstarted bool
	Start     *Start
	// Version is the plan's version, for steps from a plan.
	Version  int
	Observed Observed
	Result   Result
	// Status is the status comment as rendered.
	Status string
}

// Sync runs one pass over a parent: read (Observe), decide (Reconcile),
// write (the actions, then the status comment). A failure ends the pass;
// the next one reads again and carries on.
func Sync(ctx context.Context, gh GitHub, opts Options) (*Pass, error) {
	p, statusComment, err := Observe(ctx, gh, opts)
	if err != nil {
		return p, err
	}
	if p.NoGraph {
		if !p.Unstarted {
			return p, nil
		}
		p.Status = NotStartedStatus(opts.Trigger)
		return p, writeStatus(ctx, gh, opts, statusComment, p.Status, "not started: no factory-graph block")
	}
	p.Result = Reconcile(p.Observed)
	if p.Observed.State.Completed {
		// Finished before this pass: nothing more is written, the status
		// comment included.
		return p, nil
	}
	if err := apply(ctx, gh, opts, p); err != nil {
		return p, err
	}
	p.Status = RenderStatus(p.Start.SourceName(), p.Version, p.Observed.Spec, p.Result)
	return p, writeStatus(ctx, gh, opts, statusComment, p.Status, p.Result.Phase)
}

// writeStatus makes the parent's status comment status: edited when it is
// there and says something else, added when there is none, left as it is
// when it says status already. what is for a dry run's log.
func writeStatus(ctx context.Context, gh GitHub, opts Options, statusComment *githubv39.IssueComment, status, what string) error {
	switch {
	case statusComment != nil && statusComment.GetBody() == status:
		return nil
	case opts.DryRun:
		opts.logf("would write the status comment on #%d (%s)", opts.Issue, what)
		return nil
	case statusComment != nil:
		return gh.EditComment(ctx, statusComment.GetID(), status)
	default:
		return gh.AddComment(ctx, opts.Issue, status)
	}
}

// Observe reads what a pass decides on: the parent, its start block, its
// steps (a template file, or its plan), its children (its sub-issues, the
// children the state records, and the issues the bot recently created
// carrying its marker) and their PRs, and the status comment's state.
func Observe(ctx context.Context, gh GitHub, opts Options) (*Pass, *githubv39.IssueComment, error) {
	parent, err := gh.GetIssue(ctx, opts.Issue)
	if err != nil {
		return nil, nil, err
	}
	if parent.IsPullRequest() {
		return nil, nil, fmt.Errorf("#%d is a pull request; a graph's parent is an issue", opts.Issue)
	}
	comments, err := gh.ListIssueComments(ctx, opts.Issue)
	if err != nil {
		return nil, nil, err
	}
	start, err := FindStart(parent.GetBody(), comments, opts.env())
	if err == nil && start == nil && implicitPlanStart(parent, comments, opts) {
		start = &Start{Source: SourcePlan}
	}
	p := &Pass{Start: start}
	if err == nil && start == nil {
		p.NoGraph = true
		labels := labelNames(parent.Labels)
		if containsFold(labels, opts.Trigger+"/graph") || containsFold(labels, "overseer/graph") {
			p.Unstarted = true
			return p, botStatusComment(comments, opts), nil
		}
		return p, nil, nil
	}

	o := Observed{
		Parent:   Parent{Number: opts.Issue, URL: parent.GetHTMLURL(), Open: parent.GetState() == "open", Labels: labelNames(parent.Labels)},
		Trigger:  opts.Trigger,
		MaxDepth: opts.MaxDepth,
		Children: map[string][]Child{},
	}
	for _, a := range logins(parent.Assignees) {
		if isHuman(opts, a) {
			o.Parent.Humans = append(o.Parent.Humans, a)
		}
	}
	if m, ok := ParseChildMarker(parent.GetBody()); ok {
		o.Parent.Depth = m.Depth
	}
	statusComment := botStatusComment(comments, opts)
	if statusComment != nil {
		o.State, _ = ParseState(statusComment.GetBody())
	}
	if err != nil {
		o.SpecErr = err
		p.Observed = o
		return p, statusComment, nil
	}
	o.Source = start.SourceName()
	o.Params = start.Params
	o.Spec, p.Version, o.SpecErr = readSteps(ctx, gh, start, comments, opts)
	if o.SpecErr == nil {
		o.Spec, o.SpecErr = start.WithGates(o.Spec)
	}
	o.Grouped = start.IsGrouped(o.Spec)
	if o.SpecErr == nil {
		o.SpecErr = start.checkDone(o.Spec)
	}
	if o.SpecErr == nil && len(start.Done) > 0 {
		o.Done = map[string]Receipt{}
		for id, text := range start.Done {
			rc := Receipt{Text: text, PR: start.Done.PR(id)}
			if rc.PR > 0 {
				ref, err := gh.GetIssueRef(ctx, rc.PR)
				if err != nil {
					return nil, nil, fmt.Errorf("reading done step %s's receipt #%d: %w", id, rc.PR, err)
				}
				rc.Merged, rc.Labels = ref.IsPR && ref.Merged, ref.Labels
			}
			o.Done[id] = rc
		}
	}

	if !o.Parent.Open {
		o.Parent.ClosedBy = closedBy(ctx, gh, opts.Issue)
	}
	if err := observeChildren(ctx, gh, opts, &o); err != nil {
		return nil, nil, err
	}
	p.Observed = o
	return p, statusComment, nil
}

// botStatusComment is the parent's status comment, the bot's latest; nil
// for none.
func botStatusComment(comments []*githubv39.IssueComment, opts Options) *githubv39.IssueComment {
	var statusComment *githubv39.IssueComment
	for _, c := range comments {
		if IsStatusComment(c.GetBody()) && strings.EqualFold(c.GetUser().GetLogin(), opts.BotLogin) {
			statusComment = c
		}
	}
	return statusComment
}

// implicitPlanStart is whether an issue with no start block is a graph
// started from its plan all the same: it carries the graph label - a
// maintainer's (labelling takes triage access) or the watch's on
// overseer/implement (.agents/watch/implement-graph.yaml) - and its plan
// comment has a Breakdown (PlanShape graph). The label is the approval.
func implicitPlanStart(parent *githubv39.Issue, comments []*githubv39.IssueComment, opts Options) bool {
	labels := labelNames(parent.Labels)
	if !containsFold(labels, opts.Trigger+"/graph") && !containsFold(labels, "overseer/graph") {
		return false
	}
	return PlanShape(comments, opts.env()) == ShapeGraph
}

// readSteps reads and validates the steps: a template's file on the
// default branch (with its params checked), or the issue's plan.
func readSteps(ctx context.Context, gh GitHub, start *Start, comments []*githubv39.IssueComment, opts Options) (*Spec, int, error) {
	if start.Source == SourcePlan {
		plan, err := PlanFromComments(comments, opts.env())
		switch {
		case err != nil:
			return nil, 0, err
		case plan == nil:
			return nil, 0, errors.New("the issue has no plan comment by a trusted author")
		case plan.Steps == nil:
			return nil, plan.Version, fmt.Errorf("plan v%d has no graph block (a one-PR plan)", plan.Version)
		}
		if err := plan.Steps.ValidatePlan(); err != nil {
			return nil, plan.Version, fmt.Errorf("plan v%d: %w", plan.Version, err)
		}
		return plan.Steps, plan.Version, nil
	}
	path := TemplatePath(start.Graph)
	data, _, err := gh.ReadFile(ctx, path)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", path, err)
	}
	t, err := ParseTemplate(data)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", path, err)
	}
	if err := t.Validate(); err != nil {
		return nil, 0, fmt.Errorf("%s: %w", path, err)
	}
	if err := t.Spec.checkParams(start.Params); err != nil {
		return nil, 0, err
	}
	return &t.Spec, 0, nil
}

// checkParams checks a start block's params against a template's: every
// required one given, nothing unknown, each satisfying its constraint;
// optional ones left out take their default.
func (s *Spec) checkParams(given map[string]string) error {
	for k := range given {
		if !slices.ContainsFunc(s.Params, func(p Param) bool { return p.Name == k }) {
			return fmt.Errorf("param %s is not one of the template's", k)
		}
	}
	for _, p := range s.Params {
		v, ok := given[p.Name]
		if !ok {
			if p.IsRequired() {
				return fmt.Errorf("param %s is required", p.Name)
			}
			continue
		}
		if err := p.Check(v); err != nil {
			return fmt.Errorf("param %s: %w", p.Name, err)
		}
	}
	return nil
}

// labelledBy is who last put label on issue number, from its timeline;
// "" when it cannot tell.
func labelledBy(ctx context.Context, gh GitHub, number int, label string) string {
	events, _, err := gh.ListIssueTimeline(ctx, number)
	if err != nil {
		return ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		if e := events[i]; e.GetEvent() == "labeled" && strings.EqualFold(e.GetLabel().GetName(), label) {
			return e.GetActor().GetLogin()
		}
	}
	return ""
}

// isPoolBot is whether login is one of the pool's bots (or the watcher).
func isPoolBot(opts Options, login string) bool {
	return login != "" && (strings.EqualFold(login, opts.BotLogin) || slices.ContainsFunc(opts.Pool, func(b string) bool { return strings.EqualFold(b, login) }))
}

// closedBy is who closed a closed issue: a commit (a PR's "Fixes #N"), or a
// person.
func closedBy(ctx context.Context, gh GitHub, number int) string {
	events, _, err := gh.ListIssueTimeline(ctx, number)
	if err != nil {
		return ClosedByPerson
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].GetEvent() == "closed" {
			if events[i].GetCommitID() != "" {
				return ClosedByCommit
			}
			return ClosedByPerson
		}
	}
	return ClosedByPerson
}

// observeChildren finds the parent's children: its sub-issues, the ones
// the state records, and the bot's recently created issues carrying its
// marker (a create whose link was lost). Each is read; an open one's merged
// bot PRs too.
func observeChildren(ctx context.Context, gh GitHub, opts Options, o *Observed) error {
	linked, err := gh.ListSubIssues(ctx, opts.Issue)
	if err != nil {
		return err
	}
	candidates := slices.Clone(linked)
	for _, n := range o.State.Children {
		candidates = append(candidates, n)
	}
	if opts.BotLogin != "" {
		recent, _, err := gh.ListIssues(ctx, &githubv39.IssueListByRepoOptions{
			Creator: opts.BotLogin, State: "all", Sort: "created", Direction: "desc",
			ListOptions: githubv39.ListOptions{PerPage: 100},
		})
		if err != nil {
			return err
		}
		for _, is := range recent {
			if m, ok := ParseChildMarker(is.GetBody()); ok && m.Parent == opts.Issue {
				candidates = append(candidates, is.GetNumber())
			}
		}
	}
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)
	for _, n := range candidates {
		ref, err := gh.GetIssueRef(ctx, n)
		if err != nil {
			return err
		}
		m, ok := ParseChildMarker(ref.Body)
		if !ok || m.Parent != opts.Issue || ref.IsPR {
			continue // a sub-issue someone linked by hand: not the graph's
		}
		c := Child{
			Number:     n,
			Open:       ref.Open,
			NotPlanned: !ref.Open && ref.StateReason == "not_planned",
			Linked:     slices.Contains(linked, n),
			Labels:     ref.Labels,
			Assignees:  ref.Assignees,
			Group:      m.Group,
			Last:       m.Last,
		}
		isBot := func(login string) bool {
			return slices.ContainsFunc(opts.Pool, func(b string) bool { return strings.EqualFold(b, login) })
		}
		switch {
		case c.Open:
			refs, err := gh.ListCrossReferences(ctx, n)
			if err != nil {
				return err
			}
			fixes := fixesRE(n)
			for _, r := range refs {
				// Only a PR that fixes the child (its body says so) did
				// its work: one that merely mentions it - a fix of a
				// blocker the step found, naming the step it unblocks
				// (KCC #18126 for #17975) - neither completes it nor
				// stands in for its group's PR.
				if r.IsPR && r.Merged && isBot(r.Author) && fixes.MatchString(r.Body) {
					c.MergedBotPR, c.MergedPRLabels = r.Number, r.Labels
				}
				if r.IsPR && r.Open && isBot(r.Author) && fixes.MatchString(r.Body) {
					c.OpenPRs = append(c.OpenPRs, PRRef{Number: r.Number, Labels: r.Labels})
				}
			}
			// The PR of a step another continues; in a v1alpha2 graph, also
			// that of a step made to be continued that the file may now end
			// its PR at (Spec.withMarkerEnds), for the reconciler to hand
			// over once its push is ready.
			continued := o.Grouped && o.Spec != nil && o.Spec.GroupNext(m.Step) != ""
			regrouped := o.Spec != nil && o.Spec.HasPRs() && m.Group != "" && !m.Last
			if (continued || regrouped) && c.MergedBotPR == 0 {
				if c.GroupPR, err = groupPR(ctx, gh, opts, n, refs); err != nil {
					return err
				}
				// A child not made to be continued (ungrouped, or its PR's
				// last) has handed its PR to people: the step after it goes
				// on in it only if they have not moved it towards merging.
				if continued && c.GroupPR != nil && (m.Group == "" || m.Last) {
					h, err := gh.PullRequestHandover(ctx, c.GroupPR.Number)
					if err != nil {
						return err
					}
					c.GroupPR.ActedOn = h.ActedOn() || (!h.Draft && containsFold(c.GroupPR.Labels, opts.Trigger+"/auto-merge"))
				}
			}
			// A v1alpha2 step with assess, or in a PR whose last step has
			// it (that step may close with no push of its own, and be
			// graded on this one's PR): its PR as an assessment reads it.
			if o.Spec != nil && o.Spec.HasPRs() && c.MergedBotPR == 0 && (assesses(o.Spec, m.Step) || assesses(o.Spec, o.Spec.PRLast(m.Step))) {
				if c.Assess, err = assessPR(ctx, gh, opts, n, refs); err != nil {
					return err
				}
			}
			// Its assessment overridden: by whom.
			if assesses(o.Spec, m.Step) && o.Spec.HasPRs() && containsFold(c.Labels, opts.Trigger+"/"+OverrideLabel) {
				if who := labelledBy(ctx, gh, n, opts.Trigger+"/"+OverrideLabel); isPoolBot(opts, who) {
					c.OverrideIgnored = who
				} else {
					c.OverrideBy = who
				}
			}
		case !c.NotPlanned && o.Spec != nil && o.Spec.RequiresLabelsAfter(m.Step):
			// A step after this one waits on labels of the PR that carried
			// its work: find the newest bot PR referencing it that merged.
			refs, err := gh.ListCrossReferences(ctx, n)
			if err != nil {
				return err
			}
			fixes := fixesRE(n)
			for _, r := range refs {
				if r.IsPR && r.Merged && isBot(r.Author) && r.Number > c.MergedPR && fixes.MatchString(r.Body) {
					c.MergedPR, c.MergedPRLabels = r.Number, r.Labels
				}
			}
		}
		o.Children[m.Step] = append(o.Children[m.Step], c)
	}
	return nil
}

// addLabels labels issue n, leaving out - and recording on the pass
// (keepExistingLabels) - any label the repository lacks and the watcher may
// not create, rather than failing the pass on it.
func addLabels(ctx context.Context, gh GitHub, p *Pass, n int, labels []string) error {
	err := gh.AddLabels(ctx, n, labels)
	if !github.IsLabelCreateRefused(err) {
		return err
	}
	if labels, err = keepExistingLabels(ctx, gh, p, labels); err != nil || len(labels) == 0 {
		return err
	}
	return gh.AddLabels(ctx, n, labels)
}

// keepExistingLabels is labels without those the repository lacks, which
// go on the pass's result (MissingLabels) for the status to name.
func keepExistingLabels(ctx context.Context, gh GitHub, p *Pass, labels []string) ([]string, error) {
	var keep []string
	for _, l := range labels {
		ok, err := gh.LabelExists(ctx, l)
		if err != nil {
			return nil, err
		}
		if ok {
			keep = append(keep, l)
		} else if !slices.Contains(p.Result.MissingLabels, l) {
			p.Result.MissingLabels = append(p.Result.MissingLabels, l)
		}
	}
	return keep, nil
}

// groupPR is the open bot PR that fixes child n (its body says so, as
// the fix's does: "Fixes #n"), the newest of them, and whether it is ready
// for the next step (opts.StepReady, else its head's checks green); nil for
// none. Only a step another continues reads it.
func groupPR(ctx context.Context, gh GitHub, opts Options, n int, refs []github.IssueRef) (*GroupPR, error) {
	fixes := fixesRE(n)
	var found *github.IssueRef
	for i, r := range refs {
		if r.IsPR && r.Open && slices.ContainsFunc(opts.Pool, func(b string) bool { return strings.EqualFold(b, r.Author) }) &&
			fixes.MatchString(r.Body) && (found == nil || r.Number > found.Number) {
			found = &refs[i]
		}
	}
	if found == nil {
		return nil, nil
	}
	if opts.StepReady != nil {
		ready, err := opts.StepReady(ctx, found.Number)
		switch {
		case err == nil:
			return &GroupPR{Number: found.Number, Author: found.Author, Labels: found.Labels, Ready: ready}, nil
		case !errors.Is(err, ErrNoStepReady):
			return nil, err
		}
	}
	pr, err := gh.GetPullRequest(ctx, found.Number)
	if err != nil {
		return nil, err
	}
	green, err := checksGreen(ctx, gh, pr.GetHead().GetSHA())
	if err != nil {
		return nil, err
	}
	return &GroupPR{Number: found.Number, Author: found.Author, Labels: found.Labels, Ready: green}, nil
}

// assesses is whether step id of s has assess.
func assesses(s *Spec, id string) bool {
	st := stepOf(s, id)
	return st != nil && st.Assess != nil
}

func stepOf(s *Spec, id string) *Step {
	if s == nil {
		return nil
	}
	return s.Step(id)
}

// assessPR is the open bot PR that fixes child n, as a step's assessment
// reads it: its head, whether it is a draft, its labels and the watcher's
// graph-assess keyed comment on it. nil when there is none yet.
func assessPR(ctx context.Context, gh GitHub, opts Options, n int, refs []github.IssueRef) (*AssessPR, error) {
	fixes := fixesRE(n)
	var found *github.IssueRef
	for i, r := range refs {
		if r.IsPR && r.Open && slices.ContainsFunc(opts.Pool, func(b string) bool { return strings.EqualFold(b, r.Author) }) &&
			fixes.MatchString(r.Body) && (found == nil || r.Number > found.Number) {
			found = &refs[i]
		}
	}
	if found == nil {
		return nil, nil
	}
	pr, err := gh.GetPullRequest(ctx, found.Number)
	if err != nil {
		return nil, err
	}
	out := &AssessPR{Number: found.Number, Author: found.Author, Head: pr.GetHead().GetSHA(), Draft: pr.GetDraft(), Labels: found.Labels}
	comments, err := gh.ListIssueComments(ctx, found.Number)
	if err != nil {
		return nil, err
	}
	for _, c := range comments {
		if strings.EqualFold(c.GetUser().GetLogin(), opts.BotLogin) && IsAssessComment(c.GetBody()) {
			out.CommentID, out.Comment = c.GetID(), ParseAssessComment(c.GetBody())
		}
	}
	// The label with nothing asked at the head: not the graph's (it asks
	// before it labels), so whoever put it on wants the head assessed
	// again - a person; a pool bot is not heeded.
	label := opts.Trigger + "/graph-assess"
	if req := out.Comment.Request; containsFold(out.Labels, label) && (req == nil || !strings.HasPrefix(out.Head, req.Head)) {
		if who := labelledBy(ctx, gh, out.Number, label); isPoolBot(opts, who) {
			out.ReassessIgnored = who
		} else if who != "" {
			out.ReassessBy = who
		}
	}
	return out, nil
}

// fixesRE matches a PR body that closes issue n ("Fixes #n", as a fix's
// PR says).
func fixesRE(n int) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`(?i)\b(fix(es|ed)?|close[sd]?|resolve[sd]?)\s+#%d\b`, n))
}

// checksGreen is whether a commit's checks all passed: at least one check
// run or status, none pending, none failed. A commit no check has reported
// on yet is not green: CI has not started.
func checksGreen(ctx context.Context, gh GitHub, sha string) (bool, error) {
	if sha == "" {
		return false, nil
	}
	runs, err := gh.ListCheckRuns(ctx, sha)
	if err != nil {
		return false, err
	}
	statuses, err := gh.ListStatuses(ctx, sha)
	if err != nil {
		return false, err
	}
	seen := 0
	for _, r := range runs {
		seen++
		if r.GetStatus() != "completed" {
			return false, nil
		}
		switch r.GetConclusion() {
		case "success", "neutral", "skipped":
		default:
			return false, nil
		}
	}
	// The latest status per context: a commit's statuses list newest first.
	latest := map[string]bool{}
	for _, s := range statuses {
		if latest[s.GetContext()] {
			continue
		}
		latest[s.GetContext()] = true
		seen++
		if s.GetState() != "success" {
			return false, nil
		}
	}
	return seen > 0, nil
}

// apply carries out the result's actions, in order. A child created is
// recorded in the state at once, so a later failure in the pass does not
// lose it.
func apply(ctx context.Context, gh GitHub, opts Options, p *Pass) error {
	for _, a := range p.Result.Actions {
		opts.logf("%s", describe(a, opts.DryRun))
		if opts.DryRun {
			continue
		}
		if err := applyOne(ctx, gh, opts, p, a); err != nil {
			return fmt.Errorf("%s: %w", describe(a, false), err)
		}
	}
	return nil
}

func applyOne(ctx context.Context, gh GitHub, opts Options, p *Pass, a Action) error {
	switch a.Kind {
	case ActCreateChild:
		body := strings.TrimRight(a.Body, "\n") + "\n\n" + a.Child.Marker()
		labels := a.Labels
		n, err := gh.CreateIssue(ctx, a.Title, body, labels)
		if github.IsLabelCreateRefused(err) {
			// A label the graph names the repository lacks, which the
			// watcher may not create: the child is made without it, and
			// the status says which, rather than the graph stopping there.
			if labels, err = keepExistingLabels(ctx, gh, p, labels); err != nil {
				return err
			}
			n, err = gh.CreateIssue(ctx, a.Title, body, labels)
		}
		if err != nil {
			return err
		}
		if p.Result.State.Children == nil {
			p.Result.State.Children = map[string]int{}
		}
		p.Result.State.Children[a.Step] = n
		for i := range p.Result.Steps {
			if p.Result.Steps[i].ID == a.Step {
				p.Result.Steps[i].Child = n
			}
		}
		if len(labels) > 0 {
			// Labels set at creation are dropped silently without push
			// access; adding them is the write that takes.
			if err := addLabels(ctx, gh, p, n, labels); err != nil {
				return err
			}
		}
		assignees := a.Assignees
		if len(assignees) == 0 && a.AskPerson {
			assignees = approverAssignees(ctx, gh, opts, p.Observed.Parent)
		}
		if len(assignees) > 0 {
			// Not the pass's failure: the child stands, and a login GitHub
			// will not assign is the plan's to fix.
			if err := gh.AddAssignees(ctx, n, assignees); err != nil {
				opts.logf("assigning #%d (step %s) to %s: %v", n, a.Step, strings.Join(assignees, ", "), err)
			}
		}
		return gh.AddSubIssue(ctx, opts.Issue, n)
	case ActLinkChild:
		return gh.AddSubIssue(ctx, opts.Issue, a.Issue)
	case ActCloseDuplicate:
		if err := gh.AddComment(ctx, a.Issue, fmt.Sprintf("Duplicate of #%d, this step's child.", a.Of)); err != nil {
			return err
		}
		return gh.SetIssueState(ctx, a.Issue, "closed", "not_planned")
	case ActAskAssessment, ActRecordGrade:
		// The comment first: the scanner reads the request when it sees
		// the label.
		if a.Body != "" {
			var err error
			if a.CommentID > 0 {
				err = gh.EditComment(ctx, a.CommentID, a.Body)
			} else {
				err = gh.AddComment(ctx, a.Issue, a.Body)
			}
			if err != nil {
				return err
			}
		}
		for _, l := range a.Unlabel {
			if err := gh.RemoveLabel(ctx, a.Issue, l); err != nil && !github.IsNotFound(err) {
				return err
			}
		}
		if len(a.Labels) > 0 {
			return addLabels(ctx, gh, p, a.Issue, a.Labels)
		}
		return nil
	case ActMarkGroupPRReady:
		if opts.MarkReadyAs != nil && a.As != "" {
			return opts.MarkReadyAs(ctx, a.Issue, a.As)
		}
		return gh.MarkPullRequestReady(ctx, a.Issue)
	case ActRemoveChildLabels, ActRemovePRLabels, ActDropGradeLabels, ActClearAssessment:
		for _, l := range a.Labels {
			if err := gh.RemoveLabel(ctx, a.Issue, l); err != nil && !github.IsNotFound(err) {
				return err
			}
		}
		return nil
	case ActAddChildLabels, ActAddParentLabels, ActAddPRLabels, ActFlagAssessment:
		return addLabels(ctx, gh, p, a.Issue, a.Labels)
	case ActAddChildAssignees:
		// Not the pass's failure - the rest of the graph goes on - but not
		// forgotten either: the logins are left out of the state this pass
		// writes, so the next pass hands them down again.
		if err := gh.AddAssignees(ctx, a.Issue, a.Assignees); err != nil {
			opts.logf("assigning #%d (step %s) to %s, retried next pass: %v", a.Issue, a.Step, strings.Join(a.Assignees, ", "), err)
			p.Result.State.Inherited = slices.DeleteFunc(p.Result.State.Inherited, func(l string) bool { return containsFold(a.Assignees, l) })
		}
		return nil
	case ActCloseChildCompleted:
		if err := gh.AddComment(ctx, a.Issue, fmt.Sprintf("Completed by #%d.", a.Of)); err != nil {
			return err
		}
		return gh.SetIssueState(ctx, a.Issue, "closed", "completed")
	case ActReopenParent:
		if err := gh.SetIssueState(ctx, a.Issue, "open", ""); err != nil {
			return err
		}
		return gh.AddComment(ctx, a.Issue, "Reopened: this issue's graph still has steps to do. It closes when they are done.")
	case ActCloseParent:
		return gh.SetIssueState(ctx, a.Issue, "closed", "completed")
	}
	return fmt.Errorf("unknown action %q", a.Kind)
}

// describe is an action in a line, for the log.
func describe(a Action, dryRun bool) string {
	would := ""
	if dryRun {
		would = "would "
	}
	switch a.Kind {
	case ActCreateChild:
		assigned := ""
		switch {
		case len(a.Assignees) > 0:
			assigned = ", assigned to " + strings.Join(a.Assignees, ", ")
		case a.AskPerson:
			assigned = ", assigned to the graph's approver"
		}
		return fmt.Sprintf("%screate step %s's child %q, labelled %s%s", would, a.Step, a.Title, strings.Join(a.Labels, ", "), assigned)
	case ActLinkChild:
		return fmt.Sprintf("%slink #%d (step %s) as a sub-issue", would, a.Issue, a.Step)
	case ActCloseDuplicate:
		return fmt.Sprintf("%sclose #%d as a duplicate of #%d (step %s)", would, a.Issue, a.Of, a.Step)
	case ActAddChildLabels:
		return fmt.Sprintf("%slabel #%d (step %s) %s", would, a.Issue, a.Step, strings.Join(a.Labels, ", "))
	case ActAskAssessment:
		if a.Body == "" {
			return fmt.Sprintf("%sask again for step %s's assessment on #%d (its last run gave no grade)", would, a.Step, a.Issue)
		}
		if a.By != "" {
			return fmt.Sprintf("%sask again for step %s's assessment on #%d (@%s asked for its head again)", would, a.Step, a.Issue, a.By)
		}
		return fmt.Sprintf("%sask for step %s's assessment on #%d", would, a.Step, a.Issue)
	case ActRecordGrade:
		if a.From == GradeFromLabel {
			return fmt.Sprintf("%srecord step %s's grade %s on #%d, adopted from its label (the graph's first v1alpha2 pass)", would, a.Step, a.Grade, a.Issue)
		}
		return fmt.Sprintf("%srecord step %s's grade %s on #%d", would, a.Step, a.Grade, a.Issue)
	case ActDropGradeLabels:
		return fmt.Sprintf("%sunlabel PR #%d %s (not the grade recorded for step %s at its head)", would, a.Issue, strings.Join(a.Labels, ", "), a.Step)
	case ActFlagAssessment:
		return fmt.Sprintf("%slabel #%d (step %s) %s: graded %s on #%d", would, a.Issue, a.Step, strings.Join(a.Labels, ", "), a.Grade, a.Of)
	case ActClearAssessment:
		return fmt.Sprintf("%sunlabel #%d (step %s) %s: graded %s on #%d", would, a.Issue, a.Step, strings.Join(a.Labels, ", "), a.Grade, a.Of)
	case ActMarkGroupPRReady:
		as := ""
		if a.As != "" {
			as = ", as " + a.As
		}
		if a.Regrouped {
			return fmt.Sprintf("%smark #%d ready for review (the graph now ends the PR at step %s, which has pushed%s)", would, a.Issue, a.Step, as)
		}
		return fmt.Sprintf("%smark #%d ready for review (its group's last step, %s, closed without a push of its own%s)", would, a.Issue, a.Step, as)
	case ActRemoveChildLabels:
		return fmt.Sprintf("%sunlabel #%d (step %s, in its group's PR) %s", would, a.Issue, a.Step, strings.Join(a.Labels, ", "))
	case ActAddPRLabels:
		return fmt.Sprintf("%slabel PR #%d (step %s's, from the parent: pr-labels-from-parent) %s", would, a.Issue, a.Step, strings.Join(a.Labels, ", "))
	case ActRemovePRLabels:
		return fmt.Sprintf("%sunlabel PR #%d (step %s's, no longer on the parent) %s", would, a.Issue, a.Step, strings.Join(a.Labels, ", "))
	case ActAddChildAssignees:
		return fmt.Sprintf("%sassign #%d (step %s) to %s, from the parent", would, a.Issue, a.Step, strings.Join(a.Assignees, ", "))
	case ActAddParentLabels:
		return fmt.Sprintf("%slabel the parent #%d %s (checkpoint %s)", would, a.Issue, strings.Join(a.Labels, ", "), a.Step)
	case ActCloseChildCompleted:
		return fmt.Sprintf("%sclose #%d (step %s) as completed by #%d", would, a.Issue, a.Step, a.Of)
	case ActReopenParent:
		return fmt.Sprintf("%sreopen the parent #%d", would, a.Issue)
	case ActCloseParent:
		return fmt.Sprintf("%sclose the parent #%d as completed", would, a.Issue)
	}
	return would + a.Kind
}

// isHuman is whether login is a person's: neither the pool's bots, the
// watcher, nor an app.
func isHuman(opts Options, login string) bool {
	return login != "" && !strings.EqualFold(login, opts.BotLogin) && !strings.HasSuffix(login, "[bot]") && !containsFold(opts.Pool, login)
}

// approverAssignees is who an ask step's child goes to when neither its
// step nor the parent names a human: whoever approved the graph - the last
// human to label the parent <trigger>/implement or <trigger>/graph (the
// label takes triage access, so GitHub can assign them). None found, or
// the timeline unreadable, is no one: the label and the body still say it.
func approverAssignees(ctx context.Context, gh GitHub, opts Options, parent Parent) []string {
	human := func(login string) bool { return isHuman(opts, login) }
	events, _, err := gh.ListIssueTimeline(ctx, parent.Number)
	if err != nil {
		opts.logf("reading #%d's timeline for who approved its graph: %v", parent.Number, err)
		return nil
	}
	approvals := []string{opts.Trigger + "/implement", opts.Trigger + "/graph", "overseer/implement", "overseer/graph"}
	approver := ""
	for _, e := range events {
		if e.GetEvent() != "labeled" || !slices.ContainsFunc(approvals, func(l string) bool { return strings.EqualFold(l, e.GetLabel().GetName()) }) {
			continue
		}
		if login := e.GetActor().GetLogin(); human(login) {
			approver = login
		}
	}
	if approver == "" {
		return nil
	}
	return []string{approver}
}

func logins(users []*githubv39.User) []string {
	var out []string
	for _, u := range users {
		out = append(out, u.GetLogin())
	}
	return out
}

func labelNames(labels []*githubv39.Label) []string {
	var out []string
	for _, l := range labels {
		out = append(out, l.GetName())
	}
	return out
}

// Adopt binds an existing issue to a step of the parent's graph: it
// appends the step's marker to the issue's body and links it as a
// sub-issue. The step must be one of the graph's steps.
func Adopt(ctx context.Context, gh GitHub, opts Options, step string, issue int) error {
	p, _, err := Observe(ctx, gh, opts)
	switch {
	case err != nil:
		return err
	case p.NoGraph:
		return fmt.Errorf("#%d has no factory-graph start block: it is no graph's parent", opts.Issue)
	case p.Observed.SpecErr != nil:
		return p.Observed.SpecErr
	case p.Observed.Spec.Step(step) == nil:
		return fmt.Errorf("%s is not a step of #%d's graph", step, opts.Issue)
	}
	ref, err := gh.GetIssueRef(ctx, issue)
	if err != nil {
		return err
	}
	if ref.IsPR {
		return fmt.Errorf("#%d is a pull request; a step's child is an issue", issue)
	}
	if m, ok := ParseChildMarker(ref.Body); ok {
		return fmt.Errorf("#%d is already step %s of #%d", issue, m.Step, m.Parent)
	}
	info := ChildInfo{Parent: opts.Issue, Source: p.Start.SourceName(), Step: step, Depth: p.Observed.Parent.Depth + 1, Params: HashParams(p.Observed.Params)}
	opts.logf("%sadopt #%d as step %s of #%d", map[bool]string{true: "would ", false: ""}[opts.DryRun], issue, step, opts.Issue)
	if opts.DryRun {
		return nil
	}
	if err := gh.EditIssue(ctx, issue, ref.Title, strings.TrimRight(ref.Body, "\n")+"\n\n"+info.Marker()); err != nil {
		return err
	}
	return gh.AddSubIssue(ctx, opts.Issue, issue)
}

// StartGraph makes an issue a graph's parent: it checks the steps the
// start block names (a template and its params, or the issue's plan) and
// posts the block as a keyed comment (key graph). An issue that already has
// a start block is left as it is.
func StartGraph(ctx context.Context, gh GitHub, opts Options, start Start) error {
	if err := start.validate(); err != nil {
		return err
	}
	parent, err := gh.GetIssue(ctx, opts.Issue)
	if err != nil {
		return err
	}
	comments, err := gh.ListIssueComments(ctx, opts.Issue)
	if err != nil {
		return err
	}
	if existing, err := FindStart(parent.GetBody(), comments, opts.env()); err != nil || existing != nil {
		if existing != nil {
			opts.logf("#%d already has a start block (%s): nothing to do", opts.Issue, existing.SourceName())
		}
		return err
	}
	depth := 0
	if m, ok := ParseChildMarker(parent.GetBody()); ok {
		depth = m.Depth
	}
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 3
	}
	if depth >= maxDepth {
		return fmt.Errorf("#%d is at depth %d; graphs nest at most %d deep", opts.Issue, depth, maxDepth)
	}
	spec, _, err := readSteps(ctx, gh, &start, comments, opts)
	if err != nil {
		return err
	}
	if _, err := start.WithGates(spec); err != nil {
		return err
	}
	opts.logf("%sstart #%d's graph from its %s", map[bool]string{true: "would ", false: ""}[opts.DryRun], opts.Issue, start.describe())
	if opts.DryRun {
		return nil
	}
	return gh.AddComment(ctx, opts.Issue, start.StartComment())
}
