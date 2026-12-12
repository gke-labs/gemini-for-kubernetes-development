package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/common"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/concurrency"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/conventions"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/k8s"
	factorysandbox "github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/sandbox"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/tokenusage"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/usagereport"
	githubv39 "github.com/google/go-github/v39/github"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
)

const (
	// DefaultInterval is how often sandbox state is reconciled against the cluster.
	DefaultInterval = 30 * time.Second
	// DefaultGCInterval is how often sandboxes are garbage collected. Collection
	// consults GitHub for entities missing from the cache, so it runs on a slower
	// cadence than plain state reconciliation.
	DefaultGCInterval = 5 * time.Minute
	// DefaultEvictionAge is how long an idle sandbox is kept before it is evicted.
	DefaultEvictionAge = 7 * 24 * time.Hour
	// DefaultGitHubBudget bounds a sweep's closed-entity passes, which ask
	// GitHub about sandboxes one at a time: past it, their requests are
	// cancelled and the sweep goes on to eviction and suspension, which ask
	// only the cluster. A request that never returned held a sweep, and with
	// it every idle suspension and eviction, for over an hour.
	DefaultGitHubBudget = 10 * time.Minute
	// listTimeout bounds a sweep's listing of the sandboxes.
	listTimeout = 2 * time.Minute

	// gcLeaseHolder is the lease owner the reconciler records while it is
	// collecting a sandbox, in the same namespace of names the dispatcher uses
	// for task files. It cannot collide with one: task leases are file names.
	gcLeaseHolder = "sandbox-gc"
)

// EntityState answers, without any network call, whether a GitHub entity is
// still open. The reconciler uses it as a fast path: sandboxes belonging to
// entities that are known to be open are skipped outright, and only the
// remainder are confirmed against GitHub before being deleted.
//
// Pull request and issue state are published by different scans, so each has
// its own "is this populated yet" question and the reconciler gates the two
// collection passes independently.
type EntityState interface {
	// HasOpenPRs reports whether a pull request scan has populated the cache.
	HasOpenPRs() bool
	// HasOpenIssues reports whether an issue scan has populated the cache.
	HasOpenIssues() bool
	// IsOpenPR reports whether the given pull request is currently open.
	IsOpenPR(num int) bool
	// IsOpenIssue reports whether the given issue is currently open.
	IsOpenIssue(num int) bool
}

// LinkedWork is told about each issue the reconciler confirms closed, so that
// work elsewhere that was waiting on it can be woken.
//
// It is how the reconciler passes on what it learned without being able to
// queue anything itself: the implementation decides what, if anything, the
// closure means.
type LinkedWork interface {
	// NudgeLinkedWorkflows is called with an issue just confirmed closed
	// against GitHub, before the sandbox that worked on it is deleted.
	NudgeLinkedWorkflows(ctx context.Context, closed *githubv39.Issue)
}

// WhyClosed is told about each unmerged closed PR during closed PR sandbox cleanup,
// and polls recent unmerged closed PRs during garbage collection.
type WhyClosed interface {
	OnClosedPR(ctx context.Context, pr *githubv39.PullRequest)
	Poll(ctx context.Context)
	CloseReason(prNum int) (string, bool)
}

// Config holds the tuning knobs of a Reconciler.
type Config struct {
	// Interval is the delay between sandbox state reconcile cycles.
	Interval time.Duration
	// GCInterval is the delay between garbage collection sweeps.
	GCInterval time.Duration
	// EvictionAge is how long a sandbox may live without running a task before
	// it is deleted, expressed as a Go duration or a number of days ("7d").
	// An empty value means DefaultEvictionAge.
	EvictionAge string
	// IdleTimeout is how long a sandbox may sit idle before it is suspended
	// (scaled to zero replicas). Zero disables suspension.
	IdleTimeout time.Duration
	// DryRun reports what would be cleaned up without mutating the cluster.
	DryRun bool
	// TrustedLogins are additional GitHub logins to treat as trusted authors
	// for human feedback capture.
	TrustedLogins []string
	// ReviewerLogins are the accounts configured in the reviewer role.
	ReviewerLogins []string
	// GitHubBudget bounds a sweep's closed-entity passes (DefaultGitHubBudget
	// when zero).
	GitHubBudget time.Duration
}

// Deps holds the collaborators of a Reconciler.
type Deps struct {
	// Sandboxes provides the cluster and GitHub access the reconciler needs.
	Sandboxes *Service
	// Locks records which sandboxes are leased by an in-flight task.
	Locks *concurrency.SandboxLockRegistry
	// Entities is the shared cache of open issues and pull requests. It may be
	// nil, in which case every candidate is confirmed against GitHub.
	Entities EntityState
	// Paused reports whether reclaiming sandboxes must be held off, which is how
	// the watcher propagates drain mode. It is deliberately a plain read-only
	// signal rather than a queue handle: the reconciler must never be able to
	// mutate queue state. A nil Paused never pauses.
	//
	// Shutdown does not arrive through here. Cancelling the context passed to
	// Run is what stops the reconciler, and unlike this signal it also aborts a
	// sweep that has already started.
	Paused func() bool
	// LinkedWork is told about every issue whose sandbox is collected because
	// the issue closed, and every issue closed by a merged PR whose sandbox is
	// collected. A nil LinkedWork is told nothing.
	LinkedWork LinkedWork
	// WhyClosed is told about unmerged closed PRs and polls for reasons.
	WhyClosed WhyClosed
}

// Reconciler keeps cluster sandbox state in sync with reality and reclaims
// sandboxes that are no longer needed.
//
// It runs as an autonomous goroutine so that its cluster and GitHub calls,
// which are the slowest in the daemon, never delay issue scanning or task
// dispatching. It only ever observes queue state through the sandbox lease
// registry, and it takes the lease of any sandbox it is about to reclaim, so a
// sandbox with an in-flight task is never deleted, suspended or evicted.
type Reconciler struct {
	cfg       Config
	sandboxes *Service
	locks     *concurrency.SandboxLockRegistry
	entities  EntityState
	paused    func() bool
	linked    LinkedWork
	whyClosed WhyClosed
	// onReconcile, when set (in tests), is called at the start of each
	// ReconcileOnce.
	onReconcile func()
}

// New constructs a Reconciler from its configuration and dependencies.
func New(cfg Config, deps Deps) *Reconciler {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.GCInterval <= 0 {
		cfg.GCInterval = DefaultGCInterval
	}
	if cfg.GitHubBudget <= 0 {
		cfg.GitHubBudget = DefaultGitHubBudget
	}
	return &Reconciler{
		cfg:       cfg,
		sandboxes: deps.Sandboxes,
		locks:     deps.Locks,
		entities:  deps.Entities,
		paused:    deps.Paused,
		linked:    deps.LinkedWork,
		whyClosed: deps.WhyClosed,
	}
}

// Run reconciles sandbox state until ctx is cancelled, returning nil once it
// has stopped.
//
// Both cycles run once at startup so that a restart reclaims what it can
// without waiting out a full interval, and then on their own tickers.
//
// Each cycle has its own goroutine: a garbage collection sweep can take
// minutes (it asks GitHub about sandboxes one at a time), and must not hold
// up the state reconcile, which clears failed pods and the state of finished
// tasks. Sweeps do not overlap: one still running when its ticker fires is
// not joined by another.
func (r *Reconciler) Run(ctx context.Context) error {
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		gcTicker := time.NewTicker(r.cfg.GCInterval)
		defer gcTicker.Stop()
		r.CollectGarbage(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-gcTicker.C:
				r.CollectGarbage(ctx)
			}
		}
	}()

	ticker := time.NewTicker(r.cfg.Interval)
	defer ticker.Stop()
	r.ReconcileOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			// Cancellation is how this subcontroller is asked to stop, so it is
			// not an error worth propagating to the caller.
			<-gcDone
			return nil
		case <-ticker.C:
			r.ReconcileOnce(ctx)
		}
	}
}

// ReconcileOnce executes a single state reconciliation cycle: it clears out
// failed pods and refreshes the recorded task state of sandboxes that still
// claim to be running.
//
// It keeps running while the watcher is draining or shutting down. Nothing it
// does is destructive, and the drain report counts running tasks from exactly
// the annotations this cycle corrects.
func (r *Reconciler) ReconcileOnce(ctx context.Context) {
	if r.sandboxes == nil || r.sandboxes.kube == nil {
		return
	}
	if r.onReconcile != nil {
		r.onReconcile()
	}

	r.deleteFailedPods(ctx)
	r.reconcileRunningSandboxes(ctx)
}

// CollectGarbage executes a single garbage collection sweep, reclaiming
// sandboxes whose issue or pull request is closed, evicting sandboxes that
// outlived the configured eviction age, and suspending idle ones.
func (r *Reconciler) CollectGarbage(ctx context.Context) {
	if r.sandboxes == nil || r.sandboxes.kube == nil {
		return
	}
	if r.paused != nil && r.paused() {
		klog.V(2).Infof("Skipping sandbox garbage collection because the watcher is draining.")
		return
	}

	start := time.Now()
	// One listing serves the whole sweep. The passes below only ever delete or
	// suspend, so a sandbox created after this point is simply handled next time.
	listCtx, cancelList := context.WithTimeout(ctx, listTimeout)
	items, err := r.sandboxes.List(listCtx)
	cancelList()
	if err != nil {
		klog.Errorf("Failed to list sandboxes for garbage collection: %v", err)
		return
	}

	// collected records what this sweep already deleted, so a later pass does
	// not act on the same sandbox again from the stale listing.
	collected := make(map[string]bool)

	// Collecting a closed entity's sandbox means confirming every sandbox the
	// cache cannot vouch for against GitHub, one request at a time. Wait for the
	// scan that populates each cache rather than issuing that storm on a cold
	// start. The two caches are filled by different scans, so they gate
	// separately: an issue scan must not be blocked behind a PR scan.
	// The closed-entity passes ask GitHub, so they run under a budget: past it
	// their requests are cancelled, and the cluster-only passes below run all
	// the same. What they did not reach, the next sweep does.
	ghCtx, cancelGH := context.WithTimeout(ctx, r.cfg.GitHubBudget)
	if r.entities == nil || r.entities.HasOpenPRs() {
		r.cleanupClosedPRSandboxes(ghCtx, items, collected)
	} else {
		klog.V(2).Infof("Skipping closed PR sandbox collection until the open pull request cache is populated.")
	}
	if r.whyClosed != nil {
		r.whyClosed.Poll(ghCtx)
	}
	if r.entities == nil || r.entities.HasOpenIssues() {
		r.cleanupClosedIssueSandboxes(ghCtx, items, collected)
	} else {
		klog.V(2).Infof("Skipping closed issue sandbox collection until the open issue cache is populated.")
	}
	closedPasses := time.Since(start)
	overBudget := errors.Is(ghCtx.Err(), context.DeadlineExceeded)
	cancelGH()
	if overBudget {
		klog.Warningf("Sandbox garbage collection: the closed-entity passes did not finish within %s; going on to eviction and suspension, and the next sweep carries on.", r.cfg.GitHubBudget)
	}
	reclaimed := len(collected)

	// Eviction and suspension decide purely on cluster state, so they need no
	// cache and stay useful even in modes where no scanner ever runs.
	if err := r.cleanupStaleIdleSandboxes(ctx, items, collected); err != nil {
		klog.Errorf("Failed to clean up stale idle sandboxes: %v", err)
	}
	suspended := r.suspendIdleSandboxes(ctx, items, collected)
	klog.Infof("Sandbox garbage collection: %d sandboxes listed; %d collected for closed issues or PRs (in %s), %d evicted, %d suspended; %s in all.",
		len(items), reclaimed, closedPasses.Round(time.Second), len(collected)-reclaimed, suspended, time.Since(start).Round(time.Second))
}

// sandboxPodLabelKeys are the label keys that can carry the sandbox name on a
// sandbox pod. A label selector cannot express "has either key", so each is
// listed in turn and the results are merged.
var sandboxPodLabelKeys = []string{"sandbox", "agents.x-k8s.io/sandbox"}

// deleteFailedPods proactively removes failed sandbox pods (k8s.FailedPod:
// evicted, or refused by their node - OutOfcpu, OutOfmemory, ...) so the
// sandbox controller can recreate them or release their resources.
func (r *Reconciler) deleteFailedPods(ctx context.Context) {
	kube := r.sandboxes.kube
	if kube.Clientset == nil {
		return
	}
	namespace := r.sandboxes.namespace

	seen := make(map[string]bool)
	for _, labelKey := range sandboxPodLabelKeys {
		podList, err := kube.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelKey})
		if err != nil {
			klog.Warningf("Failed to list sandbox pods by label %q for failed pod cleanup: %v", labelKey, err)
			continue
		}
		for i := range podList.Items {
			pod := &podList.Items[i]
			if seen[pod.Name] {
				continue
			}
			seen[pod.Name] = true
			r.deleteFailedPod(ctx, pod, namespace)
		}
	}
}

// deleteFailedPod removes one failed pod and, when it was evicted, records
// the eviction against its sandbox.
//
// The delete is what arbitrates the eviction count. Service.IsTaskRunning
// cleans up failed pods too, and another watcher may be sweeping the same
// namespace, so the counter is incremented only by whoever wins the delete.
// Everyone else sees NotFound and leaves the count alone.
func (r *Reconciler) deleteFailedPod(ctx context.Context, pod *corev1.Pod, namespace string) {
	if !k8s.FailedPod(pod) {
		return
	}

	klog.Infof("Found failed sandbox pod %s in namespace %s (reason: %s). Deleting pod so controller can recreate or clean up.", pod.Name, namespace, pod.Status.Reason)
	kube := r.sandboxes.kube
	if err := kube.Clientset.CoreV1().Pods(namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Warningf("Failed to delete failed sandbox pod %s: %v", pod.Name, err)
		}
		return
	}
	if !k8s.EvictedPod(pod) {
		return
	}

	sbName := pod.Labels["sandbox"]
	if sbName == "" {
		sbName = pod.Labels["agents.x-k8s.io/sandbox"]
	}
	if sbName != "" {
		_ = factorysandbox.IncrementSandboxEvictionCount(ctx, kube, namespace, sbName)
	}
}

// reconcileRunningSandboxes re-probes every sandbox that still claims to be
// running a task, which corrects the annotation of sandboxes whose task
// finished without the watcher observing it.
func (r *Reconciler) reconcileRunningSandboxes(ctx context.Context) {
	items, err := r.sandboxes.List(ctx)
	if err != nil {
		klog.Warningf("Failed to list sandboxes during reconcile: %v", err)
		return
	}

	for i := range items {
		// Each probe is a network round trip, so give up as soon as the cycle
		// budget is spent instead of running the rest against a dead context.
		if ctx.Err() != nil {
			return
		}

		item := &items[i]
		if isSuspended(item) {
			continue
		}
		state := ""
		if annotations := item.GetAnnotations(); annotations != nil {
			state = annotations[annotationLastTaskState]
		}
		if state != "" && !strings.EqualFold(state, taskStateRunning) {
			continue
		}
		if factorysandbox.IsCurrentSandbox(ctx, r.sandboxes.kube, item, r.sandboxes.namespace) {
			continue
		}

		name := item.GetName()
		running, err := r.sandboxes.RefreshTaskState(ctx, name)
		if err != nil {
			klog.Warningf("Failed to check status of running sandbox %s during reconcile: %v", name, err)
		} else if !running {
			klog.Infof("Sandbox '%s' task completed or stopped running; annotation updated.", name)
		}
	}
}

// collect runs fn while holding the garbage collection lease on sandboxName,
// reporting whether the sandbox was collected.
//
// Taking the lease rather than merely testing it is what makes the "never touch
// a sandbox with an in-flight task" rule hold. Confirming an entity against
// GitHub or probing a sandbox takes long enough that the dispatcher could
// otherwise lease the sandbox and start a task in the gap between the test and
// the delete, and the delete destroys the workspace that task is using. While
// the reconciler holds the lease the dispatcher's TryAcquire fails and it
// simply retries the task on a later cycle.
func (r *Reconciler) collect(sandboxName, operation string, fn func() bool) bool {
	if !r.locks.TryAcquire(sandboxName, gcLeaseHolder) {
		klog.Infof("Skipping %s of sandbox '%s' because it is leased by an in-flight task.", operation, sandboxName)
		return false
	}
	defer r.locks.Release(sandboxName, gcLeaseHolder)

	return fn()
}

// cleanupClosedPRSandboxes deletes sandboxes belonging to pull requests that
// have been merged or closed.
func (r *Reconciler) cleanupClosedPRSandboxes(ctx context.Context, items []unstructured.Unstructured, collected map[string]bool) {
	for i := range items {
		if ctx.Err() != nil {
			return
		}

		item := &items[i]
		name := item.GetName()
		// A PR's own sandbox (review-, fix- with the PR label, factory-pr-)
		// carries the PR's side effects on collection; a sandbox a recipe ran
		// in for the PR (merge-, assess-*-, file-validate-bug-, or any other,
		// built in or the repository's) is known by the PR its htmlURL names,
		// and is only harvested and deleted - a PR may have several, and its
		// own sandbox, or the first of them, reports it closed once.
		num, ok := prNumberFromSandbox(item, r.sandboxes.repo)
		light := false
		if !ok {
			if num, ok = recipePRFromSandbox(item, r.sandboxes.owner, r.sandboxes.repo); !ok {
				continue
			}
			light = true
		}

		// Fast-path: skip PRs that the latest scan reported as open.
		if r.entities != nil && r.entities.IsOpenPR(num) {
			continue
		}

		operation := fmt.Sprintf("collection of closed PR #%d", num)
		if r.collect(name, operation, func() bool { return r.deleteClosedPRSandbox(ctx, item, name, num, light) }) {
			collected[name] = true
		}
	}
}

// deleteClosedPRSandbox confirms against GitHub that a pull request really is
// closed and, if so, harvests its usage data and deletes the sandbox. It
// reports whether the sandbox was deleted, and must be called while holding the
// sandbox's collection lease. light is a sandbox a recipe ran in for the PR
// (recipePRFromSandbox): it is harvested and deleted, without the PR's side
// effects (the issues it closed nudged, why it closed asked, its feedback and
// outcome recorded), which its own sandbox carries.
func (r *Reconciler) deleteClosedPRSandbox(ctx context.Context, item *unstructured.Unstructured, name string, num int, light bool) bool {
	gh := r.sandboxes.gh
	if gh == nil {
		return false
	}
	pr, _, err := gh.PullRequests.Get(ctx, r.sandboxes.owner, r.sandboxes.repo, num)
	if err != nil {
		klog.Warningf("Failed to fetch PR #%d for sandbox cleanup check: %v", num, err)
		return false
	}
	if pr.GetState() != "closed" {
		return false
	}
	if light {
		klog.Infof("Pull Request #%d is closed/merged. Deleting sandbox '%s', which a recipe ran in for it...", num, name)
		if r.cfg.DryRun {
			fmt.Printf("[DRYRUN] Would delete sandbox '%s' for closed PR #%d\n", name, num)
			return false
		}
		meta := common.SandboxUsageMeta(item, r.repoSlug())
		meta.PR = num
		usagereport.HarvestSandbox(ctx, r.sandboxes.namespace, name, meta)
		if err := r.sandboxes.Delete(ctx, name); err != nil {
			klog.Errorf("Failed to delete sandbox '%s' for closed PR #%d: %v", name, num, err)
			return false
		}
		return true
	}

	// Before the delete, and in a dry run too, as for a closed issue.
	r.nudgeIssuesClosedBy(ctx, pr)
	if r.whyClosed != nil && !pr.GetMerged() {
		r.whyClosed.OnClosedPR(ctx, pr)
	}

	klog.Infof("Pull Request #%d is closed/merged. Deleting corresponding sandbox '%s'...", num, name)
	if r.cfg.DryRun {
		fmt.Printf("[DRYRUN] Would delete sandbox '%s' for closed PR #%d\n", name, num)
		return false
	}

	meta := common.SandboxUsageMeta(item, r.repoSlug())
	meta.PR = num
	meta.Issues = common.ReferencedIssueList(pr)
	usagereport.HarvestSandbox(ctx, r.sandboxes.namespace, name, meta)
	usagereport.ReportPRSubject(ctx, r.repoSlug(), pr)
	feedbackItems := r.captureAndUploadFeedback(ctx, pr, name, num)
	r.recordAndUploadOutcome(ctx, pr, name, num, feedbackItems)
	if err := r.sandboxes.Delete(ctx, name); err != nil {
		klog.Errorf("Failed to delete sandbox '%s' for closed PR #%d: %v", name, num, err)
		return false
	}
	return true
}

// nudgeIssuesClosedBy reports to LinkedWork the issues a merged pull request
// closed. A PR often runs in a sandbox of its own, so the issue it closes may
// have no sandbox for the closed issue sweep to find.
func (r *Reconciler) nudgeIssuesClosedBy(ctx context.Context, pr *githubv39.PullRequest) {
	if r.linked == nil || !pr.GetMerged() {
		return
	}
	gh := r.sandboxes.gh
	for _, num := range common.ReferencedIssueList(pr) {
		if ctx.Err() != nil {
			return
		}
		if num == pr.GetNumber() {
			continue
		}
		// The references are loose (title, body and branch name), so each is
		// confirmed to be an issue that is now closed.
		issue, _, err := gh.Issues.Get(ctx, r.sandboxes.owner, r.sandboxes.repo, num)
		if err != nil {
			klog.Warningf("Failed to fetch issue #%d referenced by merged PR #%d: %v", num, pr.GetNumber(), err)
			continue
		}
		if issue.IsPullRequest() || issue.GetState() != "closed" {
			continue
		}
		r.linked.NudgeLinkedWorkflows(ctx, issue)
	}
}

// cleanupClosedIssueSandboxes deletes sandboxes belonging to closed issues,
// covering both workflow sandboxes ("wf-issue-N") and issue fix sandboxes ("fix-<repo>-N").
func (r *Reconciler) cleanupClosedIssueSandboxes(ctx context.Context, items []unstructured.Unstructured, collected map[string]bool) {
	for i := range items {
		if ctx.Err() != nil {
			return
		}

		item := &items[i]
		name := item.GetName()
		if collected[name] {
			continue // an earlier pass of this sweep deleted it
		}
		// An issue's fix sandbox carries the issue's side effects on
		// collection; a sandbox a recipe ran in for the issue (a triage's,
		// own-sandbox: true) is known by the issue its htmlURL names, and is
		// only harvested and deleted.
		num, ok := issueNumberFromSandboxName(name)
		light := false
		if !ok {
			if num, ok = recipeIssueFromSandbox(item, r.sandboxes.owner, r.sandboxes.repo); !ok {
				continue
			}
			light = true
		}
		// A PR's fix sandbox goes with the PR.
		if _, isPR := prNumberFromSandbox(item, r.sandboxes.repo); isPR && !light {
			continue
		}

		// Fast-path: skip issues that the latest sweep reported as open, unless
		// the sandbox also served a pull request that has since left the open
		// set. The issue set is only republished every sweep, so the PR check
		// notices a merge that closed the issue sooner.
		if r.entities != nil && r.entities.IsOpenIssue(num) && !r.servedClosedPR(item) {
			continue
		}

		operation := fmt.Sprintf("collection of closed issue #%d", num)
		if r.collect(name, operation, func() bool { return r.deleteClosedIssueSandbox(ctx, item, name, num, light) }) {
			collected[name] = true
		}
	}
}

// deleteClosedIssueSandbox confirms against GitHub that an issue really is
// closed and, if so, harvests its usage data and deletes the sandbox. It
// reports whether the sandbox was deleted, and must be called while holding the
// sandbox's collection lease. light is a sandbox a recipe ran in for the
// issue (recipeIssueFromSandbox): it is harvested and deleted, without the
// issue's side effects (its linked workflows nudged, its subject and its
// PR's recorded), which its fix sandbox carries.
func (r *Reconciler) deleteClosedIssueSandbox(ctx context.Context, item *unstructured.Unstructured, name string, num int, light bool) bool {
	gh := r.sandboxes.gh
	if gh == nil {
		return false
	}
	issue, _, err := gh.Issues.Get(ctx, r.sandboxes.owner, r.sandboxes.repo, num)
	if err != nil {
		klog.Warningf("Failed to fetch issue #%d for sandbox cleanup check: %v", num, err)
		return false
	}
	if issue.GetState() != "closed" {
		return false
	}
	if light {
		klog.Infof("Issue #%d is closed. Deleting sandbox '%s', which a recipe ran in for it...", num, name)
		if r.cfg.DryRun {
			fmt.Printf("[DRYRUN] Would delete sandbox '%s' for closed issue #%d\n", name, num)
			return false
		}
		meta := common.SandboxUsageMeta(item, r.repoSlug())
		meta.Issue = num
		usagereport.HarvestSandbox(ctx, r.sandboxes.namespace, name, meta)
		if err := r.sandboxes.Delete(ctx, name); err != nil {
			klog.Errorf("Failed to delete sandbox '%s' for closed issue #%d: %v", name, num, err)
			return false
		}
		return true
	}

	// Before the delete, and in a dry run too: the nudge is independent of
	// the sandbox, and a dry-run implementation reports rather than queues.
	if r.linked != nil {
		r.linked.NudgeLinkedWorkflows(ctx, issue)
	}

	klog.Infof("Issue #%d is closed. Deleting corresponding sandbox '%s'...", num, name)
	if r.cfg.DryRun {
		fmt.Printf("[DRYRUN] Would delete sandbox '%s' for closed issue #%d\n", name, num)
		return false
	}

	meta := common.SandboxUsageMeta(item, r.repoSlug())
	meta.Issue = num
	pr := r.closedPRServed(ctx, item)
	if pr != nil {
		meta.PR = pr.GetNumber()
	}
	usagereport.HarvestSandbox(ctx, r.sandboxes.namespace, name, meta)
	usagereport.ReportIssueSubject(ctx, r.repoSlug(), issue)
	// The fix sandbox of an issue whose PR is closed is that PR's only
	// sandbox when no review ran: the PR's feedback and outcome are recorded
	// here, as the PR's own collection does, or not at all.
	if pr != nil {
		usagereport.ReportPRSubject(ctx, r.repoSlug(), pr)
		feedbackItems := r.captureAndUploadFeedback(ctx, pr, name, pr.GetNumber())
		r.recordAndUploadOutcome(ctx, pr, name, pr.GetNumber(), feedbackItems)
	}
	if strings.HasPrefix(name, "wf-issue-") {
		usagereport.PostWorkflowSummaryIfNeeded(ctx, gh, r.sandboxes.owner, r.sandboxes.repo, num)
	}
	if err := r.sandboxes.Delete(ctx, name); err != nil {
		klog.Errorf("Failed to delete sandbox '%s' for closed issue #%d: %v", name, num, err)
		return false
	}
	return true
}

// cleanupStaleIdleSandboxes evicts sandboxes that have outlived the configured
// eviction age without running a task.
func (r *Reconciler) cleanupStaleIdleSandboxes(ctx context.Context, items []unstructured.Unstructured, collected map[string]bool) error {
	evictionAge, err := ParseEvictionAge(r.cfg.EvictionAge)
	if err != nil {
		return fmt.Errorf("parsing sandbox eviction age: %w", err)
	}

	now := time.Now()
	for i := range items {
		if ctx.Err() != nil {
			return nil
		}

		item := &items[i]
		name := item.GetName()
		if collected[name] {
			continue
		}
		creationTime := item.GetCreationTimestamp().Time
		if creationTime.IsZero() || now.Sub(creationTime) <= evictionAge {
			continue
		}
		if factorysandbox.IsCurrentSandbox(ctx, r.sandboxes.kube, item, r.sandboxes.namespace) {
			continue
		}

		operation := "eviction"
		if r.collect(name, operation, func() bool { return r.evictStaleSandbox(ctx, item, name, evictionAge, creationTime) }) {
			collected[name] = true
		}
	}

	return nil
}

// evictStaleSandbox probes a sandbox that is past its eviction age and deletes
// it if no task is running inside. It reports whether the sandbox was deleted,
// and must be called while holding the sandbox's collection lease.
func (r *Reconciler) evictStaleSandbox(ctx context.Context, item *unstructured.Unstructured, name string, evictionAge time.Duration, creationTime time.Time) bool {
	running, err := r.sandboxes.IsTaskRunning(ctx, name)
	if err != nil {
		klog.Errorf("Failed to check if sandbox %s is running: %v", name, err)
		return false
	}
	if running {
		return false
	}

	klog.Infof("Sandbox '%s' has been idle and is older than configured eviction age %s (created: %v). Evicting...", name, evictionAge, creationTime)
	if r.cfg.DryRun {
		fmt.Printf("[DRYRUN] Would evict stale/idle sandbox '%s'\n", name)
		return false
	}

	usagereport.HarvestSandbox(ctx, r.sandboxes.namespace, name, common.SandboxUsageMeta(item, r.repoSlug()))
	if err := r.sandboxes.Delete(ctx, name); err != nil {
		klog.Errorf("Failed to delete stale/idle sandbox '%s': %v", name, err)
		return false
	}
	return true
}

// preSuspendHarvestTimeout bounds the harvest before a suspension. It runs
// only on a sandbox with a ready pod, so it is quick; the bound is for a
// pod that stops answering mid-harvest.
const preSuspendHarvestTimeout = 3 * time.Minute

// suspendIdleSandboxes scales idle sandboxes down to zero replicas, skipping
// any sandbox leased by an in-flight task.
//
// Each sandbox is handled on its own so that it can be bracketed by the same
// lease the other passes take, which means a sandbox is only ever held for as
// long as its own suspension takes.
func (r *Reconciler) suspendIdleSandboxes(ctx context.Context, items []unstructured.Unstructured, collected map[string]bool) int {
	if r.cfg.IdleTimeout <= 0 {
		return 0
	}

	n := 0
	for i := range items {
		if ctx.Err() != nil {
			return n
		}

		item := &items[i]
		name := item.GetName()
		if collected[name] {
			continue
		}

		if r.collect(name, "suspension", func() bool {
			suspended, err := factorysandbox.SuspendSandboxIfIdle(ctx, r.sandboxes.kube, r.sandboxes.namespace, item, r.cfg.IdleTimeout, r.cfg.DryRun,
				func(ctx context.Context) {
					// Its pod is up now: harvesting later, before a delete,
					// would have to wake it. A pod not ready (still
					// scheduling on a full cluster) is not waited for: the
					// harvest would stall the sweep for its whole timeout,
					// and one that never ran a task has nothing to harvest.
					if !k8s.HasReadyPod(ctx, r.sandboxes.kube, r.sandboxes.namespace, name) {
						klog.V(2).Infof("Sandbox '%s' has no ready pod; suspending it without a harvest", name)
						return
					}
					ctx, cancel := context.WithTimeout(ctx, preSuspendHarvestTimeout)
					defer cancel()
					usagereport.HarvestSandbox(ctx, r.sandboxes.namespace, name, common.SandboxUsageMeta(item, r.repoSlug()))
				})
			if err != nil {
				klog.Errorf("Failed to suspend idle sandbox '%s': %v", name, err)
			}
			return suspended
		}) {
			n++
		}
	}
	return n
}

// repoSlug returns the "owner/repo" identifier of the watched repository.
func (r *Reconciler) repoSlug() string {
	return r.sandboxes.owner + "/" + r.sandboxes.repo
}

// servedClosedPR reports whether an issue sandbox was also serving a pull
// request - the PR tasks reuse the sandbox of the issue the PR closes, and
// label it with the PR - which the open pull request cache no longer lists.
func (r *Reconciler) servedClosedPR(item *unstructured.Unstructured) bool {
	if r.entities == nil || !r.entities.HasOpenPRs() {
		return false
	}
	pr, err := strconv.Atoi(item.GetLabels()[labelPR])
	if err != nil || pr <= 0 {
		return false
	}
	return !r.entities.IsOpenPR(pr)
}

// closedPRServed is the closed pull request an issue's sandbox served
// (its PR label: the PR its fix opened), nil for none, one still open, or
// one GitHub would not read.
func (r *Reconciler) closedPRServed(ctx context.Context, item *unstructured.Unstructured) *githubv39.PullRequest {
	num, err := strconv.Atoi(item.GetLabels()[labelPR])
	if err != nil || num <= 0 || r.sandboxes.gh == nil {
		return nil
	}
	pr, _, err := r.sandboxes.gh.PullRequests.Get(ctx, r.sandboxes.owner, r.sandboxes.repo, num)
	if err != nil {
		klog.Warningf("Failed to fetch PR #%d served by sandbox '%s': %v", num, item.GetName(), err)
		return nil
	}
	if pr.GetState() != "closed" {
		return nil
	}
	return pr
}

// prNumberFromSandbox returns the pull request a PR sandbox
// ("factory-pr-<repo>-N", or "factory-pr-N" before review sandboxes were
// scoped by repo) belongs to, preferring its PR label over the name, or
// the one repo's review recipe sandbox ("review-<repo>-N") is for, or
// the one a PR's recipes made (EnsurePRSandbox: "fix-<repo>-N" labelled
// with PR N; issues and PRs share their numbers, so it is no issue's).
func prNumberFromSandbox(item *unstructured.Unstructured, repo string) (int, bool) {
	name := item.GetName()
	if prefix := "review-" + repo + "-"; repo != "" && strings.HasPrefix(name, prefix) {
		num, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		return num, err == nil && num > 0
	}
	if pr := item.GetLabels()[labelPR]; repo != "" && pr != "" && name == "fix-"+repo+"-"+pr {
		num, err := strconv.Atoi(pr)
		return num, err == nil && num > 0
	}
	if !strings.HasPrefix(name, "factory-pr-") {
		return 0, false
	}
	if num, err := strconv.Atoi(item.GetLabels()[labelPR]); err == nil && num > 0 {
		return num, true
	}
	num, err := strconv.Atoi(name[strings.LastIndex(name, "-")+1:])
	if err != nil || num <= 0 {
		return 0, false
	}
	return num, true
}

// recipePRFromSandbox is the pull request a recipe's sandbox was made for:
// the number its htmlURL annotation names, when that is a pull request of
// owner/repo (https://github.com/<owner>/<repo>/pull/<N>). Every recipe
// sandbox records its item there (recipe_sandbox.go), whatever its name, so
// this finds the sandboxes of recipes prNumberFromSandbox does not know by
// name - merge, assess-*, file-validate-bug, a repository's own.
//
// Only a recipe sandbox (type=recipe, as EnsureRecipeSandbox labels it): an
// issue's fix sandbox (type=fix) aliased to its PR (AliasSandboxToPR) has the
// PR's htmlURL too, but goes with its issue (cleanupClosedIssueSandboxes) -
// it may outlive a PR closed unmerged, and its collection reports the issue.
// A sandbox named as an issue's is left to that pass even if relabelled. The
// overseer's sandbox, and one whose htmlURL is an issue or the repository, are
// not a PR's either.
func recipePRFromSandbox(item *unstructured.Unstructured, owner, repo string) (int, bool) {
	name := item.GetName()
	if owner == "" || repo == "" || strings.HasPrefix(name, "overseer-") || item.GetLabels()[factorysandbox.LabelType] != "recipe" {
		return 0, false
	}
	if _, issue := issueNumberFromSandboxName(name); issue {
		return 0, false
	}
	return recipeItemNumber(item, owner, repo, "pull")
}

// recipeIssueFromSandbox is the issue a recipe's sandbox was made for (an
// issue recipe of its own sandbox: a triage's), as recipePRFromSandbox
// finds a PR's: its htmlURL, https://github.com/<owner>/<repo>/issues/<N>.
// Only a recipe sandbox, and not one named as an issue's fix sandbox.
func recipeIssueFromSandbox(item *unstructured.Unstructured, owner, repo string) (int, bool) {
	name := item.GetName()
	if owner == "" || repo == "" || strings.HasPrefix(name, "overseer-") || item.GetLabels()[factorysandbox.LabelType] != "recipe" {
		return 0, false
	}
	if _, issue := issueNumberFromSandboxName(name); issue {
		return 0, false
	}
	return recipeItemNumber(item, owner, repo, "issues")
}

// recipeItemNumber is the number a sandbox's htmlURL names under
// https://github.com/<owner>/<repo>/<kind>/.
func recipeItemNumber(item *unstructured.Unstructured, owner, repo, kind string) (int, bool) {
	u := strings.TrimSuffix(item.GetAnnotations()["htmlURL"], "/")
	prefix := "https://github.com/" + owner + "/" + repo + "/" + kind + "/"
	if len(u) <= len(prefix) || !strings.EqualFold(u[:len(prefix)], prefix) {
		return 0, false
	}
	num, err := strconv.Atoi(u[len(prefix):])
	return num, err == nil && num > 0
}

// issueNumberFromSandboxName extracts the issue number encoded in a workflow
// ("wf-issue-N") or issue fix ("fix-<repo>-N") sandbox name.
func issueNumberFromSandboxName(name string) (int, bool) {
	var numStr string
	switch {
	case strings.HasPrefix(name, "wf-issue-"):
		numStr = strings.TrimPrefix(name, "wf-issue-")
	case strings.HasPrefix(name, "fix-"):
		idx := strings.LastIndex(name, "-")
		if idx == -1 {
			return 0, false
		}
		numStr = name[idx+1:]
	default:
		return 0, false
	}

	num, err := strconv.Atoi(numStr)
	if err != nil || num <= 0 {
		return 0, false
	}
	return num, true
}

// ParseEvictionAge parses a sandbox eviction age, which is either a Go duration
// ("12h") or a number of days ("7d"). An empty value yields DefaultEvictionAge.
func ParseEvictionAge(ageStr string) (time.Duration, error) {
	ageStr = strings.TrimSpace(ageStr)
	if ageStr == "" {
		return DefaultEvictionAge, nil
	}

	if strings.HasSuffix(ageStr, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(ageStr, "d"))
		if err != nil {
			return 0, fmt.Errorf("invalid days format %q: %w", ageStr, err)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}

	return time.ParseDuration(ageStr)
}

var sessionHintRE = regexp.MustCompile(`<sub>🤖 \[Agent session\]\([^)\s]*\)</sub>`)

func (r *Reconciler) captureAndUploadFeedback(ctx context.Context, pr *githubv39.PullRequest, sandboxName string, num int) []tokenusage.FeedbackItem {
	items := r.captureFeedback(ctx, pr, sandboxName, num)
	if len(items) == 0 {
		return nil
	}

	var buf bytes.Buffer
	for _, item := range items {
		data, err := json.Marshal(item)
		if err != nil {
			continue
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}

	if err := usagereport.ReportPRFeedback(ctx, r.sandboxes.owner, r.sandboxes.repo, num, buf.Bytes()); err != nil {
		klog.Warningf("reconciler: uploading feedback for PR #%d: %v", num, err)
	}
	return items
}

func (r *Reconciler) recordAndUploadOutcome(ctx context.Context, pr *githubv39.PullRequest, sandboxName string, num int, feedbackItems []tokenusage.FeedbackItem) {
	gh := r.sandboxes.gh
	client := github.ForRepo(gh, r.sandboxes.owner, r.sandboxes.repo)

	var outcomeTasks []tokenusage.TaskOutcomeRef
	var agentHead string
	var carePasses int

	// The agent's head is its last push: the pushing task that started
	// last. The first one listed was often an early push a later care
	// pass replaced, and what changed since read as human edits.
	var agentHeadAt time.Time
	// First try to list tasks from the collector
	if collectorTasks, err := usagereport.ListTasksForPR(ctx, r.sandboxes.owner, r.sandboxes.repo, num); err == nil && len(collectorTasks) > 0 {
		for _, t := range collectorTasks {
			outcomeTasks = append(outcomeTasks, tokenusage.TaskOutcomeRef{
				Sandbox:      t.Sandbox,
				Task:         t.Task,
				Folder:       t.Folder,
				Instructions: t.Instructions,
			})
			if strings.Contains(t.Task, "care") || strings.Contains(t.Recipe, "care") {
				carePasses++
			}
			if t.PushedHead != "" {
				at, _ := time.Parse(time.RFC3339, t.StartedAt)
				if agentHead == "" || at.After(agentHeadAt) {
					agentHead, agentHeadAt = t.PushedHead, at
				}
			}
		}
	}

	// Also read from sandbox task server directly
	sb, err := connectTasks(ctx, r.sandboxes.namespace, sandboxName)
	if err == nil {
		defer sb.Close()
		entries, err := sb.List(ctx)
		if err == nil {
			if len(outcomeTasks) == 0 {
				for _, entry := range entries {
					outcomeTasks = append(outcomeTasks, tokenusage.TaskOutcomeRef{
						Sandbox: sandboxName,
						Task:    entry.ID,
						Folder:  fmt.Sprintf("tasks/%s/%s/%s", r.repoSlug(), sandboxName, entry.ID),
					})
				}
			}
			if carePasses == 0 {
				for _, entry := range entries {
					if strings.Contains(entry.ID, "care") {
						carePasses++
					}
				}
			}
			if agentHead == "" {
				// The task server lists tasks by ID, not by when they ran.
				sort.SliceStable(entries, func(i, j int) bool { return entries[i].Started.After(entries[j].Started) })
				for _, entry := range entries {
					data, err := sb.ReadFile(ctx, entry.ID, "push.json")
					if err == nil && len(data) > 0 {
						var push struct {
							Head string `json:"head"`
						}
						if err := json.Unmarshal(data, &push); err == nil && push.Head != "" {
							agentHead = push.Head
							break
						}
					}
				}
			}
		}
	}

	var reviewComments int
	var changesRequested int
	if client != nil {
		if reviews, err := client.ListReviews(ctx, num); err == nil {
			for _, rev := range reviews {
				if rev.GetState() == "CHANGES_REQUESTED" {
					changesRequested++
				}
			}
		}
		if inlineComments, err := client.ListAllReviewComments(ctx, num); err == nil {
			reviewComments = len(inlineComments)
		}
	}

	var fb *tokenusage.FeedbackSummary
	if len(feedbackItems) > 0 {
		authors := make(map[string]bool)
		afterBotReview := 0
		for _, it := range feedbackItems {
			if it.Author != "" {
				authors[it.Author] = true
			}
			if it.AfterBotReview {
				afterBotReview++
			}
		}
		fb = &tokenusage.FeedbackSummary{
			Items:          len(feedbackItems),
			Humans:         len(authors),
			AfterBotReview: afterBotReview,
			Folder:         fmt.Sprintf("prs/%s/%d", r.repoSlug(), num),
		}
	}

	finalHead := pr.GetHead().GetSHA()
	// Both heads are compared with the base commit, not the base branch:
	// once the PR is merged its head is on the branch, the branch's
	// compare with it is empty, and every file the agent changed read as
	// deleted by a human ("+0 -N").
	base := pr.GetBase().GetSHA()
	if base == "" {
		base = pr.GetBase().GetRef()
	}
	humanEdit := r.computeHumanEdit(ctx, base, agentHead, finalHead)

	prState := "closed"
	if pr.GetMerged() {
		prState = "merged"
	}

	var closedBy string
	if pr.GetMerged() && pr.GetMergedBy() != nil {
		closedBy = pr.GetMergedBy().GetLogin()
	}

	var closeReason string
	if r.whyClosed != nil {
		if reason, ok := r.whyClosed.CloseReason(num); ok {
			closeReason = reason
		}
	}

	isBot := isBotUser(pr.GetUser(), r.sandboxes.owner, r.cfg.ReviewerLogins)
	hasSessionLink := sessionHintRE.MatchString(pr.GetBody()) ||
		strings.Contains(pr.GetBody(), "task-session") ||
		strings.Contains(pr.GetBody(), "[Agent session]")

	outcome := &tokenusage.OutcomeRecord{
		Key:              tokenusage.OutcomeKey(r.repoSlug(), num),
		Repo:             r.repoSlug(),
		PR:               num,
		Issues:           common.ReferencedIssueList(pr),
		State:            prState,
		ClosedBy:         closedBy,
		Tasks:            outcomeTasks,
		CarePasses:       carePasses,
		ReviewComments:   reviewComments,
		ChangesRequested: changesRequested,
		Feedback:         fb,
		AgentHead:        agentHead,
		HumanEdit:        humanEdit,
		CloseReason:      closeReason,
		OpenedByBot:      isBot || hasSessionLink,
		HasSessionLink:   hasSessionLink,
	}
	if t := pr.GetCreatedAt(); !t.IsZero() {
		outcome.OpenedAt = t.UTC().Format(time.RFC3339)
	}
	if t := pr.GetClosedAt(); !t.IsZero() {
		outcome.ClosedAt = t.UTC().Format(time.RFC3339)
	}

	if err := usagereport.ReportPROutcome(ctx, outcome); err != nil {
		klog.Warningf("reconciler: uploading outcome for PR #%d: %v", num, err)
	}
}

// computeHumanEdit is what changed between the agent's last push and the
// PR's final head, each compared with base: the PR's base commit (its
// branch only when the commit is unknown).
func (r *Reconciler) computeHumanEdit(ctx context.Context, base, agentHead, finalHead string) *tokenusage.HumanEdit {
	if agentHead == "" || finalHead == "" || agentHead == finalHead {
		return &tokenusage.HumanEdit{Files: 0, Added: 0, Deleted: 0, Paths: nil}
	}
	gh := r.sandboxes.gh
	if gh == nil {
		return &tokenusage.HumanEdit{Files: 0, Added: 0, Deleted: 0, Paths: nil}
	}
	if base == "" {
		base = "main"
	}

	cmpAgent, _, err := gh.Repositories.CompareCommits(ctx, r.sandboxes.owner, r.sandboxes.repo, base, agentHead, nil)
	if err != nil {
		klog.V(2).Infof("reconciler: compare commits for agent head %s against %s: %v", agentHead, base, err)
		return nil
	}
	cmpFinal, _, err := gh.Repositories.CompareCommits(ctx, r.sandboxes.owner, r.sandboxes.repo, base, finalHead, nil)
	if err != nil {
		klog.V(2).Infof("reconciler: compare commits for final head %s against %s: %v", finalHead, base, err)
		return nil
	}

	type fileInfo struct {
		sha       string
		additions int
		deletions int
	}
	agentFiles := make(map[string]fileInfo)
	for _, f := range cmpAgent.Files {
		agentFiles[f.GetFilename()] = fileInfo{
			sha:       f.GetSHA(),
			additions: f.GetAdditions(),
			deletions: f.GetDeletions(),
		}
	}

	var paths []string
	added := 0
	deleted := 0
	finalSeen := make(map[string]bool)

	for _, f := range cmpFinal.Files {
		p := f.GetFilename()
		finalSeen[p] = true
		af, existed := agentFiles[p]
		if !existed {
			paths = append(paths, p)
			added += f.GetAdditions()
			deleted += f.GetDeletions()
		} else if f.GetSHA() != af.sha {
			paths = append(paths, p)
			diffAdd := f.GetAdditions() - af.additions
			if diffAdd > 0 {
				added += diffAdd
			}
			diffDel := f.GetDeletions() - af.deletions
			if diffDel > 0 {
				deleted += diffDel
			}
		}
	}
	for p, af := range agentFiles {
		if !finalSeen[p] {
			paths = append(paths, p)
			deleted += af.additions
		}
	}
	sort.Strings(paths)
	return &tokenusage.HumanEdit{
		Files:   len(paths),
		Added:   added,
		Deleted: deleted,
		Paths:   paths,
	}
}

func isBotUser(user *githubv39.User, owner string, reviewerLogins []string) bool {
	if user == nil {
		return false
	}
	login := user.GetLogin()
	if strings.EqualFold(login, owner) {
		return true
	}
	if conventions.IsReviewerBot(user, reviewerLogins) {
		return true
	}
	loginLower := strings.ToLower(login)
	if strings.EqualFold(user.GetType(), "Bot") ||
		strings.HasSuffix(loginLower, "[bot]") ||
		strings.HasSuffix(loginLower, "-bot") ||
		strings.HasSuffix(loginLower, "-robot") ||
		strings.Contains(loginLower, "bot") ||
		strings.Contains(loginLower, "prow") {
		return true
	}
	return false
}

func (r *Reconciler) captureFeedback(ctx context.Context, pr *githubv39.PullRequest, sandboxName string, num int) []tokenusage.FeedbackItem {
	gh := r.sandboxes.gh
	if gh == nil {
		return nil
	}
	client := github.ForRepo(gh, r.sandboxes.owner, r.sandboxes.repo)

	reviews, err := client.ListReviews(ctx, num)
	if err != nil {
		klog.Warningf("reconciler: listing reviews for PR #%d feedback: %v", num, err)
	}
	inlineComments, err := client.ListAllReviewComments(ctx, num)
	if err != nil {
		klog.Warningf("reconciler: listing review comments for PR #%d feedback: %v", num, err)
	}
	issueComments, err := client.ListIssueComments(ctx, num)
	if err != nil {
		klog.Warningf("reconciler: listing issue comments for PR #%d feedback: %v", num, err)
	}
	commits, err := client.ListCommits(ctx, num)
	if err != nil {
		klog.V(2).Infof("reconciler: listing commits for PR #%d feedback: %v", num, err)
	}

	type botReviewInfo struct {
		head        string
		submittedAt time.Time
		raised      map[string]bool
	}
	var botReviews []botReviewInfo
	for _, rev := range reviews {
		if !conventions.IsReviewerBot(rev.GetUser(), r.cfg.ReviewerLogins) {
			continue
		}
		subAt := rev.GetSubmittedAt()
		bHead := rev.GetCommitID()
		if bHead == "" {
			bHead = headAt(commits, subAt, pr.GetHead().GetSHA())
		}
		info := botReviewInfo{
			head:        bHead,
			submittedAt: subAt,
			raised:      make(map[string]bool),
		}
		for _, ic := range inlineComments {
			if conventions.IsReviewerBot(ic.GetUser(), r.cfg.ReviewerLogins) &&
				(ic.GetCommitID() == bHead || ic.GetPullRequestReviewID() == rev.GetID()) {
				p := ic.GetPath()
				l := ic.GetLine()
				if l == 0 {
					l = ic.GetOriginalLine()
				}
				info.raised[p] = true
				if l > 0 {
					info.raised[fmt.Sprintf("%s:%d", p, l)] = true
				}
			}
		}
		botReviews = append(botReviews, info)
	}

	isAfterBotReview := func(head, path string, line int, at time.Time, isInline bool) bool {
		var reviewed bool
		for _, br := range botReviews {
			if br.head == head && !br.submittedAt.After(at) {
				reviewed = true
				if isInline && path != "" {
					key := fmt.Sprintf("%s:%d", path, line)
					if br.raised[key] || (line == 0 && br.raised[path]) {
						return false
					}
				}
			}
		}
		return reviewed
	}

	var items []tokenusage.FeedbackItem

	for _, rev := range reviews {
		if !isTrustedHuman(rev.GetUser(), rev.GetAuthorAssociation(), r.cfg.TrustedLogins) {
			continue
		}
		if rev.GetBody() == "" && rev.GetState() == "COMMENTED" {
			continue
		}
		t := rev.GetSubmittedAt()
		head := rev.GetCommitID()
		if head == "" {
			head = headAt(commits, t, pr.GetHead().GetSHA())
		}
		items = append(items, tokenusage.FeedbackItem{
			Author:         rev.GetUser().GetLogin(),
			Kind:           "review",
			State:          rev.GetState(),
			Body:           rev.GetBody(),
			At:             t.UTC().Format(time.RFC3339),
			Head:           head,
			AfterBotReview: isAfterBotReview(head, "", 0, t, false),
		})
	}

	for _, ic := range inlineComments {
		if !isTrustedHuman(ic.GetUser(), ic.GetAuthorAssociation(), r.cfg.TrustedLogins) {
			continue
		}
		t := ic.GetCreatedAt()
		head := ic.GetCommitID()
		if head == "" {
			head = headAt(commits, t, pr.GetHead().GetSHA())
		}
		line := ic.GetLine()
		if line == 0 {
			line = ic.GetOriginalLine()
		}
		items = append(items, tokenusage.FeedbackItem{
			Author:         ic.GetUser().GetLogin(),
			Kind:           "inline",
			Path:           ic.GetPath(),
			Line:           line,
			InReplyTo:      ic.GetInReplyTo(),
			Body:           ic.GetBody(),
			At:             t.UTC().Format(time.RFC3339),
			Head:           head,
			AfterBotReview: isAfterBotReview(head, ic.GetPath(), line, t, true),
		})
	}

	for _, ic := range issueComments {
		if !isTrustedHuman(ic.GetUser(), ic.GetAuthorAssociation(), r.cfg.TrustedLogins) {
			continue
		}
		t := ic.GetCreatedAt()
		head := headAt(commits, t, pr.GetHead().GetSHA())
		items = append(items, tokenusage.FeedbackItem{
			Author:         ic.GetUser().GetLogin(),
			Kind:           "comment",
			Body:           ic.GetBody(),
			At:             t.UTC().Format(time.RFC3339),
			Head:           head,
			AfterBotReview: isAfterBotReview(head, "", 0, t, false),
		})
	}

	r.determineAnsweredBy(ctx, sandboxName, items)

	sort.Slice(items, func(i, j int) bool {
		return items[i].At < items[j].At
	})

	return items
}

func (r *Reconciler) determineAnsweredBy(ctx context.Context, sandboxName string, items []tokenusage.FeedbackItem) {
	if len(items) == 0 {
		return
	}
	sb, err := connectTasks(ctx, r.sandboxes.namespace, sandboxName)
	if err != nil {
		klog.V(2).Infof("reconciler: cannot reach task server for sandbox %s: %v", sandboxName, err)
		return
	}
	defer sb.Close()

	entries, err := sb.List(ctx)
	if err != nil {
		klog.V(2).Infof("reconciler: listing tasks for sandbox %s: %v", sandboxName, err)
		return
	}

	type careTaskInfo struct {
		id      string
		outcome string
		bodies  map[string]bool
	}
	var careTasks []careTaskInfo

	for _, entry := range entries {
		taskID := entry.ID
		if !strings.Contains(taskID, "care") {
			continue
		}
		outcome := "nothing"
		pushData, err := sb.ReadFile(ctx, taskID, "push.json")
		if err == nil && len(pushData) > 0 {
			var push struct {
				Unchanged bool   `json:"unchanged"`
				Head      string `json:"head"`
			}
			if err := json.Unmarshal(pushData, &push); err == nil && !push.Unchanged && push.Head != "" {
				outcome = "fixed"
			}
		}
		if outcome != "fixed" {
			if hasReply(ctx, sb, taskID) {
				outcome = "replied"
			}
		}

		bodies := make(map[string]bool)
		for _, fname := range []string{
			"comments.jsonl",
			"comments/comments.jsonl",
			"comments/review-comments.jsonl",
			"comments/reviews.jsonl",
		} {
			data, err := sb.ReadFile(ctx, taskID, fname)
			if err != nil || len(data) == 0 {
				continue
			}
			scanner := bufio.NewScanner(bytes.NewReader(data))
			for scanner.Scan() {
				line := scanner.Bytes()
				var c struct {
					Body string `json:"body"`
				}
				if err := json.Unmarshal(line, &c); err == nil {
					if b := strings.TrimSpace(c.Body); b != "" {
						bodies[b] = true
					}
				}
			}
		}

		if len(bodies) > 0 {
			careTasks = append(careTasks, careTaskInfo{
				id:      taskID,
				outcome: outcome,
				bodies:  bodies,
			})
		}
	}

	for i := range items {
		b := strings.TrimSpace(items[i].Body)
		if b == "" {
			continue
		}
		for _, ct := range careTasks {
			if ct.bodies[b] {
				items[i].AnsweredBy = &tokenusage.AnsweredBy{
					Task:    ct.id,
					Outcome: ct.outcome,
				}
				break
			}
		}
	}
}

func hasReply(ctx context.Context, sb taskServer, taskID string) bool {
	for _, f := range []string{"execution.log", "session/stream.ndjson", "comments/reply.json"} {
		data, err := sb.ReadFile(ctx, taskID, f)
		if err == nil && len(data) > 0 {
			s := string(data)
			if strings.Contains(s, "/replies") || strings.Contains(s, "CreateComment") || strings.Contains(s, "reply") {
				return true
			}
		}
	}
	return false
}

func isTrustedHuman(user *githubv39.User, association string, trustedLogins []string) bool {
	if user == nil {
		return false
	}
	login := user.GetLogin()
	if login == "" {
		return false
	}
	if strings.EqualFold(user.GetType(), "Bot") {
		return false
	}
	loginLower := strings.ToLower(login)
	if strings.HasSuffix(loginLower, "[bot]") ||
		strings.HasSuffix(loginLower, "-bot") ||
		strings.HasSuffix(loginLower, "-robot") ||
		strings.Contains(loginLower, "prow") {
		return false
	}

	assoc := strings.ToUpper(association)
	if assoc == "OWNER" || assoc == "MEMBER" || assoc == "COLLABORATOR" {
		return true
	}
	for _, t := range trustedLogins {
		if strings.EqualFold(login, t) {
			return true
		}
	}
	return false
}

func headAt(commits []*githubv39.RepositoryCommit, t time.Time, fallbackHead string) string {
	if len(commits) == 0 {
		return fallbackHead
	}
	var active string
	for _, c := range commits {
		cTime := commitTime(c)
		if !cTime.After(t) || active == "" {
			active = c.GetSHA()
		}
	}
	if active != "" {
		return active
	}
	return fallbackHead
}

func commitTime(c *githubv39.RepositoryCommit) time.Time {
	if c == nil || c.GetCommit() == nil {
		return time.Time{}
	}
	if committer := c.GetCommit().GetCommitter(); committer != nil && !committer.GetDate().IsZero() {
		return committer.GetDate()
	}
	if author := c.GetCommit().GetAuthor(); author != nil && !author.GetDate().IsZero() {
		return author.GetDate()
	}
	return time.Time{}
}
