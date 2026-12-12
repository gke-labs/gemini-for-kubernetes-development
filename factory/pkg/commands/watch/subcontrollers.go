package watch

import (
	"context"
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
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/chores"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/concurrency"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/conventions"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/dispatcher"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/fanouts"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/graphs"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/issues"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/prretros"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/prs"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/retros"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/sandbox"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/sandboxrules"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/scan"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/warmworkspace"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/whyclosed"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/diskcare"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/graph"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/k8s"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/recipe"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/retro"
	factorysandbox "github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/sandbox"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/taskapi"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/watch/rules"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// newDispatcher constructs the task dispatcher used by the watcher, wiring it to
// the watcher's queue manager, sandbox leases, cluster clients and GitHub client.
// The runner is passed in so tests can substitute the child process execution.
func (w *Watcher) newDispatcher(runner dispatcher.TaskRunner) *dispatcher.Dispatcher {
	return dispatcher.New(dispatcher.Config{
		Interval:    dispatcher.DefaultInterval,
		MaxActions:  w.MaxActions,
		MaxPending:  w.MaxPending,
		TaskTimeout: w.TaskTimeout,
		DryRun:      w.DryRun,
	}, dispatcher.Deps{
		Queue:        w.queueMgr,
		SandboxLocks: w.sandboxLocks,
		Sandboxes:    w.sandboxes,
		Coordinator:  &watcherTaskCoordinator{w: w},
		Runner:       runner,
		Ephemeral:    func(recipe string) bool { return recipe != "" && w.recipeFacts(recipe).Ephemeral },
	})
}

// newReconciler constructs the sandbox reconciler, which runs as its own
// goroutine and keeps cluster sandbox state in sync without blocking scanning
// or dispatching.
func (w *Watcher) newReconciler() *sandbox.Reconciler {
	var trusted []string
	if w.githubLogin != "" {
		trusted = append(trusted, w.githubLogin)
	}
	if w.cfg != nil {
		trusted = append(trusted, w.cfg.TrustedLogins()...)
	}
	return sandbox.New(sandbox.Config{
		Interval:       sandbox.DefaultInterval,
		GCInterval:     sandbox.DefaultGCInterval,
		EvictionAge:    w.SandboxEvictionAge,
		IdleTimeout:    w.SandboxIdleTimeout,
		DryRun:         w.DryRun,
		TrustedLogins:  trusted,
		ReviewerLogins: w.reviewerLogins(),
	}, sandbox.Deps{
		Sandboxes:  w.sandboxes,
		Locks:      w.sandboxLocks,
		Entities:   w.entityCache,
		Paused:     w.draining,
		LinkedWork: w.newLinkedWork(),
		WhyClosed:  w.whyClosed,
	})
}

// newWhyClosed constructs the why-closed tracker, which prompts for why PRs were
// closed and harvests replies and labels.
func (w *Watcher) newWhyClosed() *whyclosed.Tracker {
	var trustedLogins []string
	if w.cfg != nil {
		trustedLogins = w.cfg.TrustedLogins()
	}
	return whyclosed.New(whyclosed.Config{
		Enabled:       w.cfg.ShouldAskWhyClosed(),
		TriggerLabel:  w.triggerLabel,
		GitHubLogin:   w.githubLogin,
		BotUsers:      w.allBotUsers,
		TrustedLogins: trustedLogins,
		StateDir:      w.QueueDir,
		DryRun:        w.DryRun,
	}, whyclosed.Deps{
		GitHub: w.repoClient,
	})
}

// WhyClosedReason returns the recorded close reason for a pull request, if any.
func (w *Watcher) WhyClosedReason(prNum int) (string, bool) {
	if w.whyClosed == nil {
		return "", false
	}
	return w.whyClosed.CloseReason(prNum)
}

// WhyClosedTracker returns the why-closed tracker, if initialized.
func (w *Watcher) WhyClosedTracker() *whyclosed.Tracker {
	return w.whyClosed
}

// newLinkedWork constructs what the reconciler tells about the issues it finds
// closed: the nudger, which queues the workflows waiting on them, and the
// fan-out controller, which wakes the parent of a closed child. Both start
// issue work, the issue scanner's business, so a watcher that does not scan
// issues gets nil and nudges nothing.
func (w *Watcher) newLinkedWork() sandbox.LinkedWork {
	if !w.issuesEnabled() {
		return nil
	}
	nudger := issues.NewNudger(w.issueScannerConfig(), issues.NudgerDeps{
		GitHub:    w.repoClient,
		Queue:     w.queueMgr,
		Sandboxes: w.sandboxes,
		Users:     watcherUserSelector{w: w},
	})
	works := linkedWorks{nudger, w.fanouts}
	if w.graphs != nil {
		works = append(works, w.graphs)
	}
	return works
}

// linkedWorks tells each of its members about every closed issue, in order.
type linkedWorks []sandbox.LinkedWork

func (l linkedWorks) NudgeLinkedWorkflows(ctx context.Context, closed *githubv39.Issue) {
	for _, lw := range l {
		lw.NudgeLinkedWorkflows(ctx, closed)
	}
}

// newFanoutController constructs the fan-out controller, which runs as its
// own goroutine and keeps every open fan-out parent moving. It is built before
// the reconciler, which wakes it when a child's sandbox is collected.
func (w *Watcher) newFanoutController() *fanouts.Controller {
	return fanouts.New(fanouts.Config{
		Interval:     fanouts.DefaultInterval,
		TriggerLabel: w.triggerLabel,
		GitHubLogin:  w.githubLogin,
		MinNumber:    w.minIssueNumber(),
		DryRun:       w.loopDryRun(w.IssueMode),
	}, fanouts.Deps{
		GitHub:   w.repoClient,
		Paused:   w.draining,
		Propose:  w.proposeFanout,
		CanStart: w.belowMaxPending,
	})
}

// newGraphController constructs the issue graph controller when graphs are
// on (Flags.Graphs), else nil. It is built before the reconciler, which
// wakes it when a child's sandbox is collected.
func (w *Watcher) newGraphController() *graphs.Controller {
	if !w.Graphs {
		return nil
	}
	// The controller is built with the watcher (NewWatcher), before init
	// loads w.cfg: read the factory config here when it is not loaded yet.
	cfg := w.cfg
	if cfg == nil {
		var err error
		if cfg, err = config.LoadConfig(); err != nil {
			klog.Warningf("Reading the factory config for graphsInterval: %v", err)
		}
	}
	interval := graphs.DefaultInterval
	if cfg != nil {
		interval = graphsInterval(cfg.GraphsInterval)
	}
	return graphs.New(graphs.Config{
		Interval:     interval,
		TriggerLabel: w.triggerLabel,
		GitHubLogin:  w.githubLogin,
		Pool:         w.allBotUsers,
		Members:      w.cfg.TrustedLogins(),
		MinNumber:    w.minIssueNumber(),
		DryRun:       w.loopDryRun(w.IssueMode),
	}, graphs.Deps{GitHub: w.repoClient, Paused: w.draining, StepReady: w.groupStepReady, MarkReadyAs: w.markGroupPRReadyAs()})
}

// groupStepReady is whether a grouped graph's PR is ready for the step
// after the one that pushed to it: the ready rule would hand it to people
// were it not a draft. The PR's facts are the PR scanner's (Facts), and the
// rules decide on them as a scan would, so the reviewer and the care rules
// come first: a review not yet at the head, trusted feedback not yet
// answered, checks not green, or a task of the PR still running holds the
// next step back. Without a PR scanner, or with the ready rule off, it
// cannot judge (graph.ErrNoStepReady): the checks decide.
func (w *Watcher) groupStepReady(ctx context.Context, pr int) (bool, error) {
	if w.prScanner == nil || w.rulesControl == nil || w.rulesControl.Off("ready") {
		return false, graph.ErrNoStepReady
	}
	it, env, err := w.prScanner.Facts(ctx, pr)
	if err != nil {
		return false, fmt.Errorf("reading PR #%d's facts: %w", pr, err)
	}
	return readyForNextStep(w.rulesControl, it, env), nil
}

// markGroupPRReadyAs marks a grouped graph's PR ready for review as its
// author (MarkReadyAs): the watcher may not change a PR whose head is on
// a bot's fork. Nil without MarkReadyAs: the graph's own client tries.
func (w *Watcher) markGroupPRReadyAs() func(ctx context.Context, pr int, author string) error {
	if w.MarkReadyAs == nil {
		return nil
	}
	return func(ctx context.Context, pr int, author string) error {
		return w.MarkReadyAs(ctx, w.Repo.Owner, w.Repo.Repo, pr, author)
	}
}

// readyForNextStep is whether the rules would hand a PR to people - the
// ready rule runs on it - were it not a draft.
//
// A PR already handed to people - not a draft, labelled ready-for-human -
// counts as one the ready rule would run on: its graph was grouped once the
// PR was open, and the ready rule, which runs once and skips a PR it
// labelled, would otherwise hold the next step back for good. The step
// that continues the PR makes it a draft again (open-pr, as its author).
func readyForNextStep(control *rules.Control, it rules.Item, env rules.Env) bool {
	it.Draft = false
	it.Labels = slices.DeleteFunc(slices.Clone(it.Labels), func(l string) bool { return strings.HasSuffix(l, "/ready-for-human") })
	for _, d := range control.Decide(it, env) {
		if d.Rule == "ready" && d.Outcome == rules.OutcomeRun {
			return true
		}
	}
	return false
}

// graphsInterval is the factory config's graphsInterval, or
// graphs.DefaultInterval when it is unset or not a positive duration.
func graphsInterval(s string) time.Duration {
	if s == "" {
		return graphs.DefaultInterval
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		klog.Warningf("graphsInterval %q is not a positive duration; sweeping issue graphs every %s", s, graphs.DefaultInterval)
		return graphs.DefaultInterval
	}
	return d
}

// proposeFanout runs ProposeFanout on parent n, if it is set, as the
// account an issue fix of n would run as: the recipe runs in n's fix
// sandbox, which belongs to that account.
func (w *Watcher) proposeFanout(ctx context.Context, n int) error {
	if w.ProposeFanout == nil {
		return fmt.Errorf("this watcher cannot run recipes")
	}
	user, err := w.selectUserForTask(ctx, api.TypeIssueRule, "fanout", n)
	if err != nil {
		return fmt.Errorf("choosing the account for the fanout recipe on #%d: %w", n, err)
	}
	return w.ProposeFanout(ctx, fmt.Sprintf("https://github.com/%s/%s/issues/%d", w.Repo.Owner, w.Repo.Repo, n), user)
}

// newWarmWorkspaceController constructs the warm workspace pass, or nil
// when the config asks for no warming (or asks for it wrongly, which is
// logged: the rest of the watch runs on).
func (w *Watcher) newWarmWorkspaceController() *warmworkspace.Controller {
	if w.cfg == nil || w.cfg.WarmWorkspace == nil || w.WarmWorkspace == nil || w.kubeClient == nil {
		return nil
	}
	cfg := *w.cfg.WarmWorkspace
	interval, err := cfg.Validate()
	if err != nil {
		klog.Errorf("Not warming workspaces: %v", err)
		return nil
	}
	repoURL := fmt.Sprintf("https://github.com/%s/%s", w.Repo.Owner, w.Repo.Repo)
	return warmworkspace.New(warmworkspace.DefaultInterval, warmworkspace.Deps{
		Paused: w.draining,
		Due: func(ctx context.Context) (bool, error) {
			return factorysandbox.WarmDue(ctx, w.kubeClient, w.Namespace, w.Repo.Repo, w.Image, interval, time.Now())
		},
		Warm: func(ctx context.Context) error {
			// The account a fix would clone as: the repository may be
			// private, and the watcher's own may be no coder's.
			user, err := w.selectUserForTask(ctx, api.TypeIssueRule, "warm", 0)
			if err != nil {
				return fmt.Errorf("choosing the account for the warm recipe: %w", err)
			}
			return w.WarmWorkspace(ctx, repoURL, user, cfg)
		},
	})
}

// newRetroController constructs the weekly retro, or nil without a
// schedule (or with a wrong one, which is logged: the rest of the watch
// runs on).
func (w *Watcher) newRetroController() *retros.Controller {
	if w.RetroSchedule == "" || w.Retro == nil || w.QueueDir == "" {
		return nil
	}
	sched, err := retros.ParseSchedule(w.RetroSchedule)
	if err != nil {
		klog.Errorf("No retro: %v", err)
		return nil
	}
	repoURL := fmt.Sprintf("https://github.com/%s/%s", w.Repo.Owner, w.Repo.Repo)
	return retros.New(retros.DefaultInterval, sched, w.QueueDir, retros.Deps{
		Paused: w.draining,
		Run: func(ctx context.Context, since time.Time) error {
			// The account a coder recipe on the repository runs as.
			user, err := w.selectUserForTask(ctx, api.TypeIssueRule, "retro", 0)
			if err != nil {
				return fmt.Errorf("choosing the account for the retro: %w", err)
			}
			return w.Retro(ctx, repoURL, user, since)
		},
	})
}

// newPRRetroController constructs the per-PR retro, or nil when it is off
// (design/retro-per-pr.md). It writes on the PRs as the watcher; each
// retro runs as the account a coder recipe on the repository runs as, in
// a sandbox of its own. Without a collector (COLLECTOR_URL), a closed
// PR's retro runs at once, on what GitHub has.
func (w *Watcher) newPRRetroController() *prretros.Controller {
	if !w.PRRetro || w.RunPRRetro == nil || w.QueueDir == "" {
		return nil
	}
	repoURL := fmt.Sprintf("https://github.com/%s/%s", w.Repo.Owner, w.Repo.Repo)
	var outcome func(ctx context.Context, pr int) (bool, error)
	if collector := os.Getenv("COLLECTOR_URL"); collector != "" {
		outcome = func(ctx context.Context, pr int) (bool, error) {
			rec, err := retro.PROutcome(ctx, collector, nil, w.Repo.Owner, w.Repo.Repo, pr)
			return rec != nil, err
		}
	}
	return prretros.New(prretros.Config{
		TriggerLabel:  w.triggerLabel,
		GitHubLogin:   w.githubLogin,
		Pool:          w.allBotUsers,
		TrustedLogins: w.cfg.TrustedLogins(),
		StateDir:      w.QueueDir,
		DryRun:        w.loopDryRun(w.PRMode),
	}, prretros.Deps{
		GitHub:   w.repoClient,
		Outcome:  outcome,
		Paused:   w.draining,
		CanStart: w.belowMaxPending,
		Run: func(ctx context.Context, run retro.PRRun) (retro.PRResult, error) {
			user := run.User
			if user == "" {
				var err error
				user, err = w.selectUserForTask(ctx, api.TypeIssueRule, "retro-pr", 0)
				if err != nil {
					return retro.PRResult{}, retro.TryAgain(fmt.Errorf("choosing the account for the retro: %w", err))
				}
			}
			run.Owner, run.Repo = w.Repo.Owner, w.Repo.Repo
			return w.RunPRRetro(ctx, repoURL, user, run)
		},
	})
}

// belowMaxPending reports whether fewer sandbox tasks run than --max-pending.
func (w *Watcher) belowMaxPending(ctx context.Context) bool {
	if w.sandboxes == nil || w.MaxPending <= 0 {
		return true
	}
	running, err := w.sandboxes.CountRunningTasks(ctx)
	if err != nil {
		klog.Errorf("Counting running sandbox tasks: %v", err)
		return false
	}
	return running < w.MaxPending
}

// newChoreScheduler constructs the chore scheduler, which runs as its own
// goroutine so that a scheduled agent is queued within one evaluation interval
// of coming due, instead of waiting for the slow PR scan that used to carry it.
func (w *Watcher) newChoreScheduler() *chores.Scheduler {
	return chores.New(w.choresConfig(), chores.Deps{
		Queue:  w.queueMgr,
		Source: w.repoClient,
		Paused: w.draining,
	})
}

// choresConfig is the chore scheduler's configuration.
func (w *Watcher) choresConfig() chores.Config {
	return chores.Config{
		Interval:        chores.DefaultInterval,
		RefreshInterval: chores.DefaultRefreshInterval,
		StateDir:        w.QueueDir,
		Owner:           w.Repo.Owner,
		Repo:            w.Repo.Repo,
		DryRun:          w.loopDryRun(w.ChoresMode),
	}
}

// loopDryRun reports whether a loop running in mode only reports what it
// would do: the watcher's --dryrun, or the loop's own "dryrun" mode.
func (w *Watcher) loopDryRun(mode string) bool {
	return w.DryRun || mode == "dryrun"
}

// newIssueScanner constructs the issue scanner, which runs as its own goroutine
// so that a newly filed or newly assigned issue is queued within one interval,
// instead of waiting behind the pull request evaluation that used to share its
// cycle.
func (w *Watcher) newIssueScanner() *issues.Scanner {
	return issues.New(w.issueScannerConfig(), issues.Deps{
		GitHub:    w.repoClient,
		Queue:     w.queueMgr,
		Entities:  w.entityCache,
		Sandboxes: w.sandboxes,
		Users:     watcherUserSelector{w: w},
		Listings:  w.issueListings(),
		Paused:    w.draining,
		Recorder:  w.rulesRecorder,
		Rules:     w.rulesControl,
	})
}

// newSharedScan constructs the listings both scanners read when SharedScan
// is on, persisted at scanStatePath; nil when it is off.
func (w *Watcher) newSharedScan() *scan.Store {
	if !w.SharedScan {
		return nil
	}
	return scan.New(scan.Config{
		Repo:         w.Repo.Owner + "/" + w.Repo.Repo,
		TriggerLabel: w.triggerLabel,
		BotUsers:     w.allBotUsers,
		GitHubLogin:  w.githubLogin,
		Labels:       w.prListingLabels,
		IssueLabels:  w.issueListingLabels,
		StatePath:    w.scanStatePath(),
	}, w.repoClient)
}

// ruleListingLabels are the labels the listings of kind (rules.OnPR,
// rules.OnIssue) add for the rules on it that the pool, trigger and
// watcher listings do not reach - their overseer-namespaced labels
// (rules.Set.ListingLabels) - logged, with a warning for a rule no listing
// reaches at all.
func (w *Watcher) ruleListingLabels(kind string) []string {
	if w.rulesControl == nil {
		return nil
	}
	set := w.rulesControl.Set()
	env := rules.Env{Trigger: w.triggerLabel, Prefixes: conventions.Prefixes(w.triggerLabel)}
	items := map[string]string{rules.OnPR: "pull requests", rules.OnIssue: "issues"}[kind]
	// The components are built once before the configuration is read
	// (NewWatcher), with no trigger label yet: every rule the trigger label
	// reaches would look unreached. Warn once it is known.
	for _, name := range set.Unlisted(kind, env) {
		if w.triggerLabel == "" {
			break
		}
		klog.Warningf("Watch rules: the rule %s names nothing a listing narrows on (author: pool, assignee: pool, the trigger label, or a label of the overseer's own, %s/...): it sees only %s listed for other rules", name, strings.Join(env.Prefixes, "/..., "), items)
	}
	labels := set.ListingLabels(kind, env)
	if len(labels) > 0 {
		klog.Infof("Watch rules: %s are also listed by %s", items, strings.Join(labels, ", "))
	}
	return labels
}

// paceStatePath is where the scan rules' pace persists: beside the shared
// scan's snapshot (scan_pace.json), on the overseer's volume.
func (w *Watcher) paceStatePath() string {
	switch {
	case w.ScanState != "":
		return filepath.Join(filepath.Dir(w.ScanState), "scan_pace.json")
	case w.QueueDir != "":
		return filepath.Join(w.QueueDir, "scan_pace.json")
	}
	return ""
}

// scanStatePath is where the shared scan's snapshot persists: ScanState,
// else scan_state.json in the queue directory. A snapshot left in the
// queue directory from before ScanState moved it is moved along (or
// dropped, when the new place already has one), so the queue directory,
// which run.sh pushes to the repository, stops carrying it.
func (w *Watcher) scanStatePath() string {
	inQueue := filepath.Join(w.QueueDir, "scan_state.json")
	if w.ScanState == "" || filepath.Clean(w.ScanState) == filepath.Clean(inQueue) {
		return inQueue
	}
	if _, err := os.Stat(inQueue); err == nil {
		if _, err := os.Stat(w.ScanState); errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(w.ScanState), 0o755); err == nil {
				if err := os.Rename(inQueue, w.ScanState); err != nil {
					klog.Warningf("Moving the shared scan's snapshot to %s: %v", w.ScanState, err)
				}
			}
		}
		if err := os.Remove(inQueue); err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.Warningf("Removing the shared scan's old snapshot %s: %v", inQueue, err)
		}
	}
	return w.ScanState
}

// issueListings and prListings are the shared scan as each scanner's
// Listings, or nil (not a nil *scan.Store in an interface) when it is off.
func (w *Watcher) issueListings() issues.Listings {
	if w.sharedScan == nil {
		return nil
	}
	return w.sharedScan
}

func (w *Watcher) prListings() prs.Listings {
	if w.sharedScan == nil {
		return nil
	}
	return w.sharedScan
}

// issueScannerConfig is the issue scanner's configuration, which the nudger
// that queues workflow runs on its behalf shares.
func (w *Watcher) issueScannerConfig() issues.Config {
	return issues.Config{
		Interval:        issues.DefaultInterval,
		SweepInterval:   issues.DefaultSweepInterval,
		TriggerLabel:    w.triggerLabel,
		TargetAssignee:  w.targetAssignee,
		GitHubLogin:     w.githubLogin,
		BotUsers:        w.allBotUsers,
		AllowlistedBots: w.allowlistedBots(),
		TrustedLogins:   w.cfg.TrustedLogins(),
		ListingLabels:   w.issueListingLabels,
		ScanLimit:       w.ScanLimit,
		MinNumber:       w.minIssueNumber(),
		PaceState:       w.paceStatePath(),
		PrimeOpenPRs:    !w.prsEnabled(),
		DryRun:          w.loopDryRun(w.IssueMode),
	}
}

// newPRScanner constructs the pull request scanner, which runs as its own
// goroutine. It was the slowest thing in the watcher - a dozen GitHub requests
// per pull request - and everything else used to wait behind it; now nothing does.
func (w *Watcher) newPRScanner() *prs.Scanner {
	return prs.New(w.prScannerConfig(), prs.Deps{
		GitHub:    w.repoClient,
		Queue:     w.queueMgr,
		Entities:  w.entityCache,
		Sandboxes: w.sandboxes,
		Listings:  w.prListings(),
		Paused:    w.draining,
		Recorder:  w.rulesRecorder,
		Rules:     w.rulesControl,
		RerunAs:   w.rerunAs(),
	})
}

// rerunAs reruns a run's failed jobs as login (RerunFailedJobsAs), the
// watcher's own client for the watcher's own login; nil without
// RerunFailedJobsAs.
func (w *Watcher) rerunAs() func(ctx context.Context, run int64, login string) error {
	if w.RerunFailedJobsAs == nil {
		return nil
	}
	return func(ctx context.Context, run int64, login string) error {
		if strings.EqualFold(login, w.githubLogin) {
			return w.repoClient.RerunFailedJobs(ctx, run)
		}
		return w.RerunFailedJobsAs(ctx, w.Repo.Owner, w.Repo.Repo, run, login)
	}
}

// prScannerConfig is the pull request scanner's configuration.
func (w *Watcher) prScannerConfig() prs.Config {
	return prs.Config{
		Interval:          prs.DefaultInterval,
		SweepInterval:     prs.DefaultSweepInterval,
		ListingLabels:     w.prListingLabels,
		TriggerLabel:      w.triggerLabel,
		GitHubLogin:       w.githubLogin,
		BotUsers:          w.allBotUsers,
		ReviewerLogins:    w.reviewerLogins(),
		AllowlistedBots:   w.allowlistedBots(),
		TrustedLogins:     w.cfg.TrustedLogins(),
		ScanLimit:         w.ScanLimit,
		MinNumber:         w.minIssueNumber(),
		InactivityTimeout: w.PRInactivityTimeout,
		DryRun:            w.loopDryRun(w.PRMode),
		GraphQLPRDetails:  w.GraphQLPRDetails,
	}
}

// minIssueNumber is the issue number below which the repository's history is
// ignored, as configured. Zero scans everything.
func (w *Watcher) minIssueNumber() int {
	if w.cfg == nil {
		return 0
	}
	return w.cfg.MinNumber
}

// reviewerLogins are the accounts configured in the reviewer role, whose
// comments count as review feedback to act on. Resolving the role here is what
// keeps the scanner package free of the factory config shape.
func (w *Watcher) reviewerLogins() []string {
	if w.cfg == nil {
		return nil
	}
	return w.cfg.Roles["reviewer"].Users
}

// allowlistedBots are the automated accounts whose comments are acted on rather
// than ignored as machine noise.
func (w *Watcher) allowlistedBots() []string {
	if w.cfg == nil {
		return nil
	}
	return w.cfg.AllowlistedBots
}

// draining reports whether the queue is in drain mode, in which case the
// subcontrollers that create work hold off: the sandbox reconciler stops
// reclaiming sandboxes, and the chore scheduler and the issue and pull request
// scanners stop queueing work.
//
// This is their only view of queue state besides the lease registry, and it is
// deliberately a one-way read: they can observe that the queue is draining but
// have no way to alter it.
//
// Shutdown is deliberately not reported here. All of them run under the daemon
// context, so cancelling it already stops them, and it stops a cycle that is
// already in flight - which this signal, read once at the top of a cycle,
// cannot. Drain cannot be expressed that way in turn: it is a marker file that
// an operator removes to resume, and a cancelled context never comes back.
func (w *Watcher) draining() bool {
	return w.queueMgr != nil && w.queueMgr.IsDrainMode()
}

// newCLIRunner builds the runner that executes tasks as child factory CLI processes.
func (w *Watcher) newCLIRunner() *dispatcher.CLIRunner {
	return dispatcher.NewCLIRunner(dispatcher.CLIRunnerConfig{
		Namespace:        w.Namespace,
		Image:            w.Image,
		DiskSize:         w.DiskSize,
		StorageClass:     w.StorageClass,
		EphemeralStorage: w.EphemeralStorage,
		CPURequest:       w.CPURequest,
		CPULimit:         w.CPULimit,
		MemoryRequest:    w.MemoryRequest,
		MemoryLimit:      w.MemoryLimit,
		TaskTimeout:      w.TaskTimeout,
		ProcessingLogDir: w.processingLogDir,
		GitHubUsageFile:  githubUsageFile,
	})
}

// The watcher's sandbox service satisfies the dispatcher's interface directly,
// so no adapter is needed.
var _ dispatcher.SandboxService = (*sandbox.Service)(nil)

// The repository-bound GitHub client is the per-PR retro's.
var _ prretros.GitHub = (*github.Client)(nil)

// The watcher's queue manager satisfies the chore scheduler's interface directly.
var _ chores.Queue = (*concurrency.TaskQueueManager)(nil)

// A repository-bound GitHub client is the chore scheduler's definition source,
// so no adapter is needed on this side either.
var _ chores.Source = (*github.Client)(nil)

// The shared primitives satisfy the scanners' collaborators directly. Each
// scanner declares the narrow subset it uses; these assertions are what keep
// those subsets honest as the primitives evolve.
var (
	_ issues.Queue     = (*concurrency.TaskQueueManager)(nil)
	_ issues.Entities  = (*concurrency.EntityStateCache)(nil)
	_ issues.Sandboxes = (*sandbox.Service)(nil)

	_ prs.Queue     = (*concurrency.TaskQueueManager)(nil)
	_ prs.Entities  = (*concurrency.EntityStateCache)(nil)
	_ prs.Sandboxes = (*sandbox.Service)(nil)
)

// watcherUserSelector adapts the watcher's role-based bot selection to the
// issue scanner's UserSelector. Selection reads the factory config and can pin
// a task to the account an existing sandbox already belongs to, both of which
// are the watcher's to own.
type watcherUserSelector struct {
	w *Watcher
}

var _ issues.UserSelector = watcherUserSelector{}

// SelectUser returns the bot account a task for the given entity should run as.
func (s watcherUserSelector) SelectUser(ctx context.Context, taskType api.TaskType, recipeName string, number int) (string, error) {
	return s.w.selectUserForTask(ctx, taskType, recipeName, number)
}

// watcherTaskCoordinator adapts the watcher's GitHub interactions to the TaskCoordinator interface.
type watcherTaskCoordinator struct {
	w *Watcher
}

var _ dispatcher.TaskCoordinator = (*watcherTaskCoordinator)(nil)

// ShouldCancelTask reports whether the target issue or pull request carries a
// stop label or has been closed since the task was queued.
func (c *watcherTaskCoordinator) ShouldCancelTask(ctx context.Context, task *api.QueueTask) (bool, string) {
	w := c.w
	if task.Number <= 0 || w.DryRun || w.ghClient == nil {
		return false, ""
	}

	issueOrPR, err := w.repoClient.GetIssue(ctx, task.Number)
	if err != nil || issueOrPR == nil {
		return false, ""
	}
	if conventions.HasStopLabel(issueOrPR.Labels, w.triggerLabel) {
		return true, fmt.Sprintf("target #%d has the stop label ('overseer/stop' or '%s/stop')", task.Number, w.triggerLabel)
	}
	if issueOrPR.GetState() == "closed" {
		return true, fmt.Sprintf("target #%d is closed", task.Number)
	}
	return false, ""
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// SelectUser returns the bot account the task should run as, preferring the
// assignee recorded on the task and otherwise falling back to role selection.
func (c *watcherTaskCoordinator) SelectUser(ctx context.Context, task *api.QueueTask) (string, error) {
	w := c.w
	if api.IsPRTask(task.Type) && w.recipeAs(task.Recipe) == recipe.AsAuthor {
		// It pushes to the PR's branch, which only the PR's author can: the
		// author, never the bot the PR is assigned to (a reviewer can be).
		return w.selectUserForTask(ctx, task.Type, task.Recipe, task.Number)
	}
	if w.recipeAs(task.Recipe) == recipe.AsMerger {
		// It merges: a merger from its pool or nobody, never the bot the PR
		// is assigned to (selectUserForTask refuses an empty pool).
		return w.selectUserForTask(ctx, task.Type, task.Recipe, task.Number)
	}
	selectedUser := task.Assignee
	if selectedUser == "" || (api.IsPRTask(task.Type) && strings.EqualFold(selectedUser, w.targetAssignee)) || !w.inPool(w.recipeAs(task.Recipe), selectedUser) {
		return w.selectUserForTask(ctx, task.Type, task.Recipe, task.Number)
	}
	return selectedUser, nil
}

// inPool reports whether user may run a task that runs as as: any user
// for a task no rule decided, else a member of that pool - a review the
// PR's author was put on runs as a reviewer.
func (w *Watcher) inPool(as, user string) bool {
	if as == "" || w.cfg == nil {
		return true
	}
	role, ok := w.cfg.Roles[as]
	if !ok || len(role.Users) == 0 {
		// No such pool: selection falls back as it would (agent to coder).
		return true
	}
	for _, u := range role.Users {
		if strings.EqualFold(u, user) {
			return true
		}
	}
	return false
}

// endWrites makes the writes the task's rule declares for its end: on
// success when it completed, on failure when it failed, then on end
// either way.
func (c *watcherTaskCoordinator) endWrites(ctx context.Context, task *api.QueueTask, taskErr error) {
	outcome, hook := "on-success", task.OnSuccess
	if taskErr != nil {
		outcome, hook = "on-failure", task.OnFailure
	}
	c.hookWrites(ctx, task, outcome, hook)
	c.hookWrites(ctx, task, "on-end", task.OnEnd)
}

// hookWrites makes a lifecycle hook's writes on the task's item - as the
// watcher, which may label and assign where the task's bot may only
// comment - {{bot}} being the bot the task runs as. A stop withdraws the
// item's pending tasks, as a rule's does.
func (c *watcherTaskCoordinator) hookWrites(ctx context.Context, task *api.QueueTask, name string, tw *api.TaskWrites) {
	w := c.w
	if tw == nil || task.Number <= 0 || w.repoClient == nil {
		return
	}
	writes := act.HookWrites(tw)
	bot := func(logins []string) []string {
		var out []string
		for _, l := range logins {
			if l == rules.Bot {
				l = task.Assignee
			}
			if l != "" {
				out = append(out, l)
			}
		}
		return out
	}
	writes.Assign, writes.Unassign = bot(writes.Assign), bot(writes.Unassign)
	// Never unassign whom the hook assigns: a task run as the watcher
	// itself keeps it.
	writes.Unassign = slices.DeleteFunc(writes.Unassign, func(u string) bool {
		return slices.ContainsFunc(writes.Assign, func(a string) bool { return strings.EqualFold(a, u) })
	})
	mode := w.IssueMode
	if api.IsPRTask(task.Type) {
		mode = w.PRMode
	}
	dry := w.loopDryRun(mode)
	done := act.ApplyWrites(ctx, w.repoClient, task.Number, writes, w.triggerLabel, dry)
	klog.Infof("#%d: %s's task %s: %+v (%+v)", task.Number, task.Rule, name, writes, done)
	if writes.Stop && !dry && w.queueMgr != nil {
		if err := w.queueMgr.RemovePendingTasksForNumber(task.Number); err != nil {
			klog.Warningf("Withdrawing the pending tasks of #%d after %s's stop: %v", task.Number, name, err)
		}
	}
}

// NotifyTaskStarted does on GitHub what the task's rule declares for its
// start (act.Declare): claims the issue for its bot, acknowledges the
// feedback it answers, posts its start comment.
func (c *watcherTaskCoordinator) NotifyTaskStarted(ctx context.Context, task *api.QueueTask) {
	w := c.w
	if task.Number <= 0 || w.ghClient == nil {
		return
	}

	// The rule's on-start hook: claiming the item ({{bot}}), its start
	// comment.
	c.hookWrites(ctx, task, "on-start", task.OnStart)

	// A comments task acknowledges the feedback it answers now that it
	// starts, not when it was queued: one dropped before it starts leaves
	// the feedback for the next scan.
	if task.Acknowledge == rules.AcknowledgeFeedback && w.cfg != nil {
		conventions.AcknowledgeCommentReactions(ctx, w.repoClient, conventions.ResolveOptions{
			PRNumber:        task.Number,
			SelfLogin:       w.githubLogin,
			AllowlistedBots: w.cfg.AllowlistedBots,
			ReviewerLogins:  w.reviewerLogins(),
			TrustedLogins:   w.cfg.TrustedLogins(),
			Since:           task.TriggerEventTime,
			TriggerLabel:    w.triggerLabel,
		})
		if w.prScanner != nil {
			w.prScanner.MarkCommentsAddressed(task.Number, task.EnqueuedAt)
		}
	}
}

// NotifyTaskFinished resolves the acknowledgement reactions on PR feedback -
// conversation comments, review bodies, and inline review comments - of a
// task whose rule acknowledges feedback.
func (c *watcherTaskCoordinator) NotifyTaskFinished(ctx context.Context, task *api.QueueTask, taskErr error) {
	w := c.w
	c.endWrites(ctx, task, taskErr)
	// The sandbox the task ran in is checked against the rules on
	// sandboxes now, while it is awake and idle: its disk may need
	// cleaning after the run.
	if w.sandboxRules != nil && w.sandboxes != nil {
		w.sandboxRules.Wake(w.sandboxes.ResolveTaskName(ctx, task))
	}
	if task.Acknowledge != rules.AcknowledgeFeedback || w.cfg == nil {
		return
	}
	resolution := conventions.ReactionResolved
	if taskErr != nil {
		resolution = conventions.ReactionFailed
	}
	conventions.ResolveCommentReactions(ctx, w.repoClient, conventions.ResolveOptions{
		PRNumber:        task.Number,
		Resolution:      resolution,
		SelfLogin:       w.githubLogin,
		AllowlistedBots: w.cfg.AllowlistedBots,
		ReviewerLogins:  w.reviewerLogins(),
		TrustedLogins:   w.cfg.TrustedLogins(),
		// The scanner times an address-comments task from the oldest
		// feedback it picked up, so nothing older can be this task's.
		Since: task.TriggerEventTime,
	})
}

// newSandboxRulesController is the rules on sandboxes' controller: it
// checks the namespace's awake sandboxes - their daemon's disk measurement,
// whether a task runs - and queues what a rule on sandboxes decides.
func (w *Watcher) newSandboxRulesController() *sandboxrules.Controller {
	if w.kubeClient == nil || w.sandboxes == nil {
		return nil
	}
	toSandbox := func(ctx context.Context, sb *unstructured.Unstructured) (sandboxrules.Sandbox, bool) {
		if replicas, found, _ := unstructured.NestedInt64(sb.Object, "spec", "replicas"); found && replicas == 0 {
			return sandboxrules.Sandbox{}, false // paused: no daemon to ask
		}
		if sb.GetDeletionTimestamp() != nil || sb.GetLabels()["sandbox.gemini.google.com/type"] == "warm" ||
			factorysandbox.IsCurrentSandbox(ctx, w.kubeClient, sb, w.Namespace) {
			return sandboxrules.Sandbox{}, false
		}
		es, err := factorysandbox.GetExistingSandbox(ctx, w.kubeClient, w.Namespace, sb.GetName())
		if err != nil {
			return sandboxrules.Sandbox{}, false // no repository: not a task's sandbox
		}
		return sandboxrules.Sandbox{Name: es.Name, RepoURL: es.RepoURL, User: es.User}, true
	}
	return sandboxrules.New(sandboxrules.DefaultInterval, sandboxrules.Deps{
		Awake: func(ctx context.Context) ([]sandboxrules.Sandbox, error) {
			list, err := w.sandboxes.List(ctx)
			if err != nil {
				return nil, err
			}
			var out []sandboxrules.Sandbox
			for i := range list {
				if sb, ok := toSandbox(ctx, &list[i]); ok {
					out = append(out, sb)
				}
			}
			return out, nil
		},
		Get: func(ctx context.Context, name string) (sandboxrules.Sandbox, bool) {
			obj, err := w.kubeClient.DynamicClient.Resource(k8s.SandboxGVR).Namespace(w.Namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return sandboxrules.Sandbox{}, false
			}
			return toSandbox(ctx, obj)
		},
		Busy: func(ctx context.Context, name string) bool {
			if w.sandboxLocks != nil && w.sandboxLocks.IsBusy(name) {
				return true
			}
			running, err := w.sandboxes.IsTaskRunning(ctx, name)
			return err != nil || running
		},
		Disk: func(ctx context.Context, name string) (diskcare.Usage, error) {
			sb, err := taskapi.ConnectServer(ctx, w.Namespace, name)
			if err != nil {
				return diskcare.Usage{}, err
			}
			defer sb.Close()
			return sb.Disk(ctx)
		},
		Annotate: func(ctx context.Context, name string, annotations map[string]string) error {
			return factorysandbox.AnnotateSandbox(ctx, w.kubeClient, w.Namespace, name, annotations)
		},
		Control: func() *rules.Control { return w.rulesControl },
		Env: func() rules.Env {
			return rules.Env{Trigger: w.triggerLabel, Prefixes: conventions.Prefixes(w.triggerLabel), Watcher: w.githubLogin, Now: time.Now()}
		},
		Queue:  w.queueMgr,
		Paused: w.draining,
	})
}
