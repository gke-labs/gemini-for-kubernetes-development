// Package dispatcher owns the execution side of the watch daemon: claiming
// queued tasks and running them to completion.
//
// It is deliberately decoupled from repository scanning. The Dispatcher
// coordinates queue state, sandbox leases and concurrency limits, while the
// actual workload execution is delegated to a TaskRunner (see CLIRunner).
package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/klog/v2"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/concurrency"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/k8s"
)

const (
	// DefaultInterval is the interval between dispatch cycles when none is configured.
	DefaultInterval = 30 * time.Second
	// DefaultShutdownGracePeriod is how long Run waits for in-flight tasks to finish
	// after its context is cancelled, when none is configured.
	DefaultShutdownGracePeriod = 5 * time.Minute
)

// TaskRunner executes a single claimed task to completion.
//
// Implementations are responsible only for running the task workload itself;
// queue bookkeeping, sandbox leasing, and GitHub side effects are owned by the
// Dispatcher. This keeps the runner trivially fakeable in unit tests.
type TaskRunner interface {
	// Run executes the task synchronously and returns an error if it did not succeed.
	// The task is executed as the given GitHub user, which may be empty to use the default.
	Run(ctx context.Context, taskFilename string, task *api.QueueTask, selectedUser string) error
}

// SandboxService abstracts the cluster interactions the dispatcher needs to
// decide whether a task may be scheduled, and to clean up after a timeout.
type SandboxService interface {
	// ResolveTaskName returns the name of the sandbox that a task would execute in.
	ResolveTaskName(ctx context.Context, task *api.QueueTask) string
	// IsTaskRunning reports whether the sandbox is currently executing a task.
	IsTaskRunning(ctx context.Context, sandboxName string) (bool, error)
	// RequiresHuman is why the sandbox needs a person before anything runs
	// in it again, or "".
	RequiresHuman(ctx context.Context, sandboxName string) (string, error)
	// CountRunningTasks returns the number of sandboxes currently executing a task.
	CountRunningTasks(ctx context.Context) (int, error)
	// Delete force deletes a sandbox, e.g. after a task times out.
	Delete(ctx context.Context, sandboxName string) error
	// Suspend scales a sandbox down to zero replicas.
	Suspend(ctx context.Context, sandboxName string) error
	// Retire harvests a sandbox's usage data and deletes it: an ephemeral
	// recipe's, once its task completed.
	Retire(ctx context.Context, sandboxName string) error
}

// TaskCoordinator abstracts the GitHub-side interactions that surround the
// execution of a task: validating that the task is still actionable, choosing
// which bot account runs it, and reporting progress back to the issue or PR.
type TaskCoordinator interface {
	// ShouldCancelTask reports whether a claimed task is no longer actionable
	// (e.g. the target issue/PR was closed or carries a stop label) along with
	// a human readable reason.
	ShouldCancelTask(ctx context.Context, task *api.QueueTask) (bool, string)
	// Redecide has the engine decide again, on the item's facts read now,
	// whether it decides the task's rule (filename names it), as if the
	// task were not there; drop is that it does not, and why. A task of a
	// rule the engine does not decide, or whose facts cannot be read, is
	// not dropped.
	Redecide(ctx context.Context, filename string, task *api.QueueTask) (drop bool, reason string)
	// SelectUser returns the GitHub user the task should be executed as.
	SelectUser(ctx context.Context, task *api.QueueTask) (string, error)
	// NotifyTaskStarted reports that execution of the task has begun.
	NotifyTaskStarted(ctx context.Context, task *api.QueueTask)
	// NotifyTaskFinished reports the outcome of the task, where a nil error indicates success.
	NotifyTaskFinished(ctx context.Context, task *api.QueueTask, taskErr error)
}

// Config holds the tuning knobs of a Dispatcher.
type Config struct {
	// Interval is the delay between dispatch cycles.
	Interval time.Duration
	// MaxActions caps the number of tasks dispatched within a single cycle.
	MaxActions int
	// MaxPending caps the number of concurrently active sandbox tasks.
	MaxPending int
	// TaskTimeout bounds the execution time of a single task. Zero means no timeout.
	TaskTimeout time.Duration
	// ShutdownGracePeriod bounds how long Run waits for in-flight tasks to finish
	// after its context is cancelled, before cancelling them. Zero means
	// DefaultShutdownGracePeriod.
	ShutdownGracePeriod time.Duration
	// DryRun reports what would be dispatched without executing anything.
	DryRun bool
}

// Deps holds the collaborators of a Dispatcher.
type Deps struct {
	Queue        *concurrency.TaskQueueManager
	SandboxLocks *concurrency.SandboxLockRegistry
	Sandboxes    SandboxService
	Coordinator  TaskCoordinator
	Runner       TaskRunner
	// Ephemeral reports whether the recipe of that name deletes its
	// sandbox once its task completes (recipe.Recipe.Ephemeral). Unset,
	// none does.
	Ephemeral func(recipe string) bool
}

// Dispatcher claims eligible tasks from the queue and executes them via a TaskRunner.
//
// It owns the dispatch loop and the lifecycle of the workers it spawns:
//   - eligibility (drain mode, concurrency limits, sandbox availability)
//   - sandbox lease acquisition and release
//   - queue state transitions (claim, start, complete, fail, release)
//
// It deliberately knows nothing about how a task is actually executed, nor how
// issues and pull requests are scanned.
type Dispatcher struct {
	cfg          Config
	queue        *concurrency.TaskQueueManager
	sandboxLocks *concurrency.SandboxLockRegistry
	sandboxes    SandboxService
	coordinator  TaskCoordinator
	runner       TaskRunner
	ephemeral    func(recipe string) bool

	// wg tracks in-flight task workers spawned by the dispatcher.
	wg sync.WaitGroup

	// taskCtxMu guards taskCtx and cancelTasks.
	taskCtxMu sync.RWMutex
	// taskCtx is the context in-flight task workers run under. Run installs one that
	// is detached from the dispatch loop's context, so that stopping the loop does not
	// abort work already running; it is nil until Run installs it.
	taskCtx context.Context
	// cancelTasks aborts the workers running under taskCtx. It is only invoked once
	// the shutdown grace period is exhausted.
	cancelTasks context.CancelFunc

	// backoffMu guards the engine backoff: after a run its engine could not
	// serve (its model at capacity), no task starts until backoffUntil, so
	// one outage does not fail every queued task in turn. The wait doubles
	// with each such failure, from engineBackoffFirst to engineBackoffLongest, and
	// a run that succeeds ends it.
	backoffMu    sync.Mutex
	backoffUntil time.Time
	backoffStep  time.Duration

	// status records the latest dispatch cycle outcome surfaced via Status.
	status *statusTracker
}

// New constructs a Dispatcher from its configuration and dependencies.
func New(cfg Config, deps Deps) *Dispatcher {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	locks := deps.SandboxLocks
	if locks == nil {
		locks = concurrency.NewSandboxLockRegistry()
	}
	return &Dispatcher{
		cfg:          cfg,
		queue:        deps.Queue,
		sandboxLocks: locks,
		sandboxes:    deps.Sandboxes,
		coordinator:  deps.Coordinator,
		runner:       deps.Runner,
		ephemeral:    deps.Ephemeral,
		status:       newStatusTracker(),
	}
}

// Status returns a snapshot of the dispatcher's live capacity, backoff/drain
// gates, active sandbox leases, and per-task skip reasons from the last cycle.
func (d *Dispatcher) Status(now time.Time) api.DispatcherStatus {
	if d == nil {
		return api.DispatcherStatus{}
	}
	if now.IsZero() {
		now = time.Now()
	}

	drainMode := false
	pendingCount, liveProcessing := 0, 0
	if d.queue != nil {
		drainMode = d.queue.IsDrainMode()
		pendingCount, liveProcessing, _ = d.queue.GetCounts()
	}
	activeLeases := d.sandboxLocks.Snapshot()

	d.backoffMu.Lock()
	backoffUntil, backoffStep := d.backoffUntil, d.backoffStep
	d.backoffMu.Unlock()

	return d.status.snapshot(
		now,
		d.cfg.MaxPending,
		d.cfg.MaxActions,
		drainMode,
		backoffUntil,
		backoffStep,
		activeLeases,
		liveProcessing,
		pendingCount,
	)
}

// The engine backoff's first and longest waits.
const (
	engineBackoffFirst   = 5 * time.Minute
	engineBackoffLongest = 30 * time.Minute
)

// engineFailed starts, or lengthens, the engine backoff after a run its
// engine could not serve.
func (d *Dispatcher) engineFailed(now time.Time) time.Time {
	d.backoffMu.Lock()
	defer d.backoffMu.Unlock()
	switch {
	case d.backoffStep == 0:
		d.backoffStep = engineBackoffFirst
	case d.backoffStep < engineBackoffLongest:
		d.backoffStep = min(2*d.backoffStep, engineBackoffLongest)
	}
	if until := now.Add(d.backoffStep); until.After(d.backoffUntil) {
		d.backoffUntil = until
	}
	return d.backoffUntil
}

// engineServed ends the engine backoff: a run succeeded.
func (d *Dispatcher) engineServed() {
	d.backoffMu.Lock()
	defer d.backoffMu.Unlock()
	d.backoffStep, d.backoffUntil = 0, time.Time{}
}

// engineBackedOff is until when no task starts, if it is later than now.
func (d *Dispatcher) engineBackedOff(now time.Time) (time.Time, bool) {
	d.backoffMu.Lock()
	defer d.backoffMu.Unlock()
	return d.backoffUntil, now.Before(d.backoffUntil)
}

// Run executes the dispatch loop until ctx is cancelled.
// It dispatches immediately, then once per configured interval.
//
// Cancelling ctx stops new tasks being claimed but does not abort tasks already
// running: those are given ShutdownGracePeriod to finish. Run waits for all
// in-flight tasks to settle before returning.
func (d *Dispatcher) Run(ctx context.Context) error {
	// Task workloads run detached inside their sandbox, so a worker that loses its
	// context stops supervising work that carries on regardless. Give workers a
	// context that outlives the dispatch loop and let drain decide when, if ever,
	// to actually cancel them.
	taskCtx, cancelTasks := context.WithCancel(context.WithoutCancel(ctx))
	d.taskCtxMu.Lock()
	d.taskCtx, d.cancelTasks = taskCtx, cancelTasks
	d.taskCtxMu.Unlock()

	defer cancelTasks()
	defer d.wg.Wait()

	d.DispatchOnce(ctx)

	ticker := time.NewTicker(d.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			d.drain()
			return ctx.Err()
		case <-ticker.C:
			d.DispatchOnce(ctx)
			// Reset the ticker after running tasks to ensure we wait the expected interval
			ticker.Reset(d.cfg.Interval)
		}
	}
}

// Wait blocks until all in-flight tasks spawned by the dispatcher have completed.
func (d *Dispatcher) Wait() {
	d.wg.Wait()
}

// drain waits for in-flight tasks to finish once the dispatch loop has stopped.
//
// Tasks that finish within the grace period record their real outcome, which is the
// whole point of draining: the workload is still running in its sandbox whether or
// not this process is watching. Tasks that outlast the grace period are cancelled,
// and executeTask then leaves them in the processing queue for the next run to adopt.
func (d *Dispatcher) drain() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.wg.Wait()
	}()

	grace := d.shutdownGracePeriod()
	select {
	case <-done:
		return
	case <-time.After(grace):
	}

	klog.Warningf("In-flight tasks did not finish within the %s shutdown grace period. Cancelling their supervisors. The tasks continue running detached, stay in the processing queue, and are recovered on the next run.", grace)
	d.cancelInFlightTasks()
	<-done
}

// cancelInFlightTasks aborts the workers running under the detached task context.
func (d *Dispatcher) cancelInFlightTasks() {
	d.taskCtxMu.RLock()
	cancel := d.cancelTasks
	d.taskCtxMu.RUnlock()

	if cancel != nil {
		cancel()
	}
}

// workerContext returns the context a newly dispatched task worker should run under.
//
// Run installs a context detached from the dispatch loop. Callers that drive
// DispatchOnce directly (one-shot runs and tests) keep the caller's context, so
// cancelling it still aborts their tasks.
func (d *Dispatcher) workerContext(ctx context.Context) context.Context {
	d.taskCtxMu.RLock()
	defer d.taskCtxMu.RUnlock()

	if d.taskCtx != nil {
		return d.taskCtx
	}
	return ctx
}

// shutdownGracePeriod returns the configured drain window, or the default.
func (d *Dispatcher) shutdownGracePeriod() time.Duration {
	if d.cfg.ShutdownGracePeriod > 0 {
		return d.cfg.ShutdownGracePeriod
	}
	return DefaultShutdownGracePeriod
}

// DispatchOnce executes a single task dispatch cycle, claiming and starting as
// many eligible tasks as the configured limits allow.
func (d *Dispatcher) DispatchOnce(ctx context.Context) {
	// sync from disk in case task files were changed out of band (e.g. admin editing files on disk)
	_ = d.queue.SyncIncomingFromDisk()

	var releasedTasks []string
	blockedInCycle := make(map[string]string)
	cycleHalted := ""
	actionsTaken := 0
	activeSandboxesInCycle := make(map[string]bool)
	var runningCount int
	countedRunning := false
	canceled := false

	defer func() {
		d.finishCycle(releasedTasks, cycleHalted, blockedInCycle, runningCount, countedRunning, canceled)
	}()

	for {
		select {
		case <-ctx.Done():
			canceled = true
			return
		default:
		}

		if d.queue.IsDrainMode() {
			cycleHalted = "drain-mode"
			klog.Infof("[DO NOT PROCESS] Drain mode detected during cycle execution. Stopping scheduling of remaining queued tasks.")
			return
		}
		if until, waiting := d.engineBackedOff(time.Now()); waiting {
			cycleHalted = "engine-backoff"
			klog.Infof("Not starting tasks until %s: the engine could not serve a run (its model at capacity)", until.UTC().Format(time.TimeOnly))
			return
		}
		pendingCount, filesInProcessing, _ := d.queue.GetCounts()
		if actionsTaken >= d.cfg.MaxActions {
			if pendingCount > 0 {
				cycleHalted = "max-actions"
			}
			fmt.Printf("Reached maximum actions limit (%d) for this cycle. Stopping execution.\n", d.cfg.MaxActions)
			return
		}

		if !countedRunning {
			var err error
			runningCount, err = d.sandboxes.CountRunningTasks(ctx)
			if err != nil {
				klog.Errorf("Failed to count running sandbox tasks: %v", err)
			}
			countedRunning = true
		}
		activeCount := max(runningCount, filesInProcessing)

		if activeCount >= d.cfg.MaxPending {
			if pendingCount > 0 {
				cycleHalted = "max-pending"
			}
			fmt.Printf("Reached maximum pending sandboxes limit (%d). Skipping remaining queue items.\n", d.cfg.MaxPending)
			return
		}

		// Pop the next candidate: strictly by priority label, then phase,
		// then when it was enqueued (concurrency.IsLessTask). There is no
		// fairness between items, users or task types.
		filename, task, err := d.queue.ClaimNextCandidate()
		if err != nil {
			klog.Errorf("Failed to claim next candidate task: %v", err)
			return
		}
		if task == nil {
			// No more eligible tasks ready in incoming queue
			return
		}

		sandboxName := d.sandboxes.ResolveTaskName(ctx, task)
		dispatched, requeue, skipReason := d.dispatchTask(ctx, filename, task, sandboxName, activeSandboxesInCycle)
		if requeue {
			releasedTasks = append(releasedTasks, filename)
			if skipReason != "" {
				blockedInCycle[filename] = skipReason
			}
		}
		if dispatched {
			if sandboxName != "" {
				activeSandboxesInCycle[sandboxName] = true
			}
			actionsTaken++
			if !d.cfg.DryRun {
				runningCount++
			}
		}
	}
}

func (d *Dispatcher) finishCycle(releasedTasks []string, cycleHalted string, blockedInCycle map[string]string, runningCount int, countedRunning, canceled bool) {
	for _, fn := range releasedTasks {
		_ = d.queue.ReleaseTask(fn)
	}
	if canceled {
		// Do not record a partial depth sample or overwrite status when the
		// cycle was aborted mid-flight by context cancellation.
		return
	}
	now := time.Now()
	pendingCount, filesInProcessing, _ := d.queue.GetCounts()
	effectiveRunning := runningCount
	if !countedRunning {
		// Early return (e.g. drain-mode or engine-backoff) before CountRunningTasks:
		// fall back to the last observed running sandbox count rather than zero.
		effectiveRunning = d.status.lastKnownRunningCount()
	}
	activeCount := max(effectiveRunning, filesInProcessing)
	d.status.recordCycle(now, cycleHalted, blockedInCycle, activeCount, filesInProcessing, runningCount, countedRunning)
	d.queue.RecordDepthSnapshot(activeCount, pendingCount, now)
}

// dispatchTask validates a single claimed task and, if it is eligible, starts a
// worker goroutine for it. It reports whether the task counted as an action for
// this cycle, whether the claimed task must be returned to the incoming queue,
// and an optional machine-readable reason when skipped and requeued.
func (d *Dispatcher) dispatchTask(ctx context.Context, filename string, task *api.QueueTask, sandboxName string, activeSandboxesInCycle map[string]bool) (dispatched, requeue bool, skipReason string) {
	if sandboxName != "" && (activeSandboxesInCycle[sandboxName] || d.sandboxLocks.IsBusy(sandboxName)) {
		klog.Infof("Skipping task %s because sandbox %s is already scheduled or busy.", filename, sandboxName)
		return false, true, "sandbox-busy:" + sandboxName
	}

	// Check if target sandbox pod is currently running in Kubernetes
	running, err := d.sandboxes.IsTaskRunning(ctx, sandboxName)
	if err != nil {
		klog.Errorf("Failed to check if sandbox %s is running: %v", sandboxName, err)
		return false, true, "probe-error:" + sandboxName
	}
	if running {
		klog.Infof("Skipping task %s because sandbox %s is currently busy running another task.", filename, sandboxName)
		return false, true, "pod-busy:" + sandboxName
	}

	// Validate GitHub status (stop label or closed)
	if cancel, reason := d.coordinator.ShouldCancelTask(ctx, task); cancel {
		klog.Infof("Skipping task %s and removing from incoming because %s", filename, reason)
		_ = d.queue.RemoveTask(filename)
		return false, false, ""
	}

	// The rules, deciding again on the item's facts now, as if the task
	// were not there, no longer decide it (or, for a rule the scanner
	// still decides, a fact it was decided on no longer holds): dropped,
	// not an attempt. Only before a first start: a recovered task was
	// running, and is followed by its run name.
	if !task.Recovered {
		if drop, reason := d.coordinator.Redecide(ctx, filename, task); drop {
			klog.Infof("Dropping task %s before it starts: %s", filename, reason)
			_ = d.queue.DropTask(filename, task, reason)
			return false, false, ""
		}
	}

	// A sandbox whose last run failed in a way a rerun would repeat waits
	// for a person, whatever the task.
	if reason, err := d.sandboxes.RequiresHuman(ctx, sandboxName); err != nil {
		klog.Warningf("Failed to check whether sandbox %s needs a person: %v", sandboxName, err)
	} else if reason != "" {
		klog.Infof("Skipping task %s and removing from incoming because sandbox %s needs a person: %s", filename, sandboxName, reason)
		_ = d.queue.RemoveTask(filename)
		return false, false, ""
	}

	// Note: whether a task already finished in its sandbox is settled by Recover
	// before the dispatch loop starts, not here. Re-probing at dispatch time reads
	// a sandbox annotation that only records the last task of a given type, so a
	// task that lingers in the queue could be marked completed on the strength of
	// some other task's outcome.

	if !d.sandboxLocks.TryAcquire(sandboxName, filename) {
		klog.Infof("Skipping task %s because lease for sandbox %s could not be acquired.", filename, sandboxName)
		return false, true, "sandbox-busy:" + sandboxName
	}

	if d.cfg.DryRun {
		d.sandboxLocks.Release(sandboxName, filename)
		fmt.Printf("[DRYRUN] Would process task %s (Type: %s, URL: %s)\n", filename, task.Type, task.URL)
		return true, true, ""
	}

	if err := d.queue.StartTask(filename, task); err != nil {
		klog.Errorf("Failed to start task %s: %v", filename, err)
		d.sandboxLocks.Release(sandboxName, filename)
		return false, true, "start-error"
	}

	// The worker outlives the dispatch loop: see Run and drain.
	workerCtx := d.workerContext(ctx)

	d.wg.Add(1)
	go func() {
		defer func() {
			d.sandboxLocks.Release(sandboxName, filename)
			d.wg.Done()
		}()
		d.executeTask(workerCtx, filename, task, sandboxName)
	}()

	return true, false, ""
}

// executeTask runs a started task to completion and records the outcome in the queue.
func (d *Dispatcher) executeTask(ctx context.Context, taskFilename string, task *api.QueueTask, sandboxName string) {
	fmt.Printf("Starting task %s (Type: %s, URL: %s)...\n", taskFilename, task.Type, task.URL)
	if task.StartedAt.IsZero() {
		task.StartedAt = time.Now()
	}

	taskCtx := ctx
	if d.cfg.TaskTimeout > 0 {
		var taskCancel context.CancelFunc
		taskCtx, taskCancel = context.WithTimeout(ctx, d.cfg.TaskTimeout)
		defer taskCancel()
	}

	d.coordinator.NotifyTaskStarted(ctx, task)

	selectedUser, err := d.coordinator.SelectUser(ctx, task)
	if err != nil {
		klog.Errorf("Failed to select user for task %s: %v", taskFilename, err)
		_ = d.queue.FailTask(taskFilename, task, err.Error())
		// Failing before the workload starts is still a finished task: the work was
		// acknowledged when it was queued, so the outcome has to be reported.
		d.coordinator.NotifyTaskFinished(ctx, task, err)
		return
	}

	if taskErr := d.runner.Run(taskCtx, taskFilename, task, selectedUser); taskErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			klog.Warningf("Task %s was interrupted by dispatcher shutdown (%v). Leaving it in the processing queue for recovery on the next run.", taskFilename, taskErr)
			return
		}

		// A workflow's step whose sandbox's pod did not start in time (a
		// node still scaling up): not yet rather than a failure. Dropped -
		// no run, so no failure cooldown or on-failure writes - and the
		// sandbox left up for its pod to start; the next scan queues it
		// again. Only a step: its start writes are a claim, made again as
		// is (a fix's start comment, a comments task's acknowledgement are
		// not), and a scheduled chore dropped would wait for its schedule.
		if task.Type == api.TypeAgentChore && task.Number > 0 && strings.Contains(taskErr.Error(), k8s.PodStartTimeout) {
			klog.Infof("Dropping task %s: its sandbox's pod is not ready yet: %v", taskFilename, taskErr)
			_ = d.queue.DropTask(taskFilename, task, "the sandbox's pod is not ready yet")
			return
		}

		klog.Errorf("Task %s failed: %v", taskFilename, taskErr)
		// The engine could not serve it (its model at capacity): no attempt
		// of the task's own - it counts toward no give-up - and no task
		// starts for a while, so the outage does not fail the rest in turn.
		var runErr *RunError
		if errors.As(taskErr, &runErr) && runErr.EngineUnavailable {
			task.EngineUnavailable = true
			until := d.engineFailed(time.Now())
			klog.Warningf("Task %s failed because its engine could not serve it; no task starts until %s", taskFilename, until.UTC().Format(time.TimeOnly))
		}
		_ = d.queue.FailTask(taskFilename, task, taskErr.Error())
		d.coordinator.NotifyTaskFinished(ctx, task, taskErr)

		// Force clean up sandbox if the task timed out
		if taskCtx.Err() == context.DeadlineExceeded && sandboxName != "" {
			klog.Warningf("Task %s timed out after %s! Force cleaning up sandbox '%s'...", taskFilename, d.cfg.TaskTimeout, sandboxName)
			if err := d.sandboxes.Delete(ctx, sandboxName); err != nil {
				klog.Errorf("Failed to delete sandbox '%s' on timeout: %v", sandboxName, err)
			}
		} else if task.Type == api.TypeAgentChore && sandboxName != "" {
			d.suspendChoreSandbox(ctx, taskFilename, sandboxName)
		}
		return
	}

	fmt.Printf("Task %s completed successfully.\n", taskFilename)
	d.engineServed()
	_ = d.queue.CompleteTask(taskFilename, task)
	d.coordinator.NotifyTaskFinished(ctx, task, nil)

	switch {
	case task.Type == api.TypeAgentChore && sandboxName != "":
		d.suspendChoreSandbox(ctx, taskFilename, sandboxName)
	case sandboxName != "" && d.ephemeral != nil && d.ephemeral(task.Recipe):
		d.retireEphemeralSandbox(ctx, taskFilename, task, sandboxName)
	}
}

// retireEphemeralSandbox deletes the sandbox of an ephemeral recipe's task
// that completed (recipe.Recipe.Ephemeral), its usage harvested first: its
// result is on GitHub, and its disk would otherwise be held until its item
// closes. Still under the task's lease, so nothing else starts in it.
func (d *Dispatcher) retireEphemeralSandbox(ctx context.Context, taskFilename string, task *api.QueueTask, sandboxName string) {
	if d.sandboxes == nil || d.cfg.DryRun {
		return
	}
	klog.Infof("Deleting sandbox '%s' after task %s: recipe %s is ephemeral", sandboxName, taskFilename, task.Recipe)
	if err := d.sandboxes.Retire(ctx, sandboxName); err != nil {
		klog.Warningf("Failed to delete sandbox '%s' after task %s: %v", sandboxName, taskFilename, err)
	}
}

func (d *Dispatcher) suspendChoreSandbox(ctx context.Context, taskFilename, sandboxName string) {
	if d.sandboxes == nil {
		return
	}
	klog.Infof("Suspending sandbox '%s' after agent chore task %s...", sandboxName, taskFilename)
	if err := d.sandboxes.Suspend(ctx, sandboxName); err != nil {
		klog.Warningf("Failed to suspend sandbox '%s' after agent chore task %s: %v", sandboxName, taskFilename, err)
	}
}

// MaxPending returns the configured concurrent worker cap without acquiring
// runtime status locks.
func (d *Dispatcher) MaxPending() int {
	if d == nil {
		return 0
	}
	return d.cfg.MaxPending
}
