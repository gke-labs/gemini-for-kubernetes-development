package dispatcher

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
)

func TestStatusTracker_Snapshot(t *testing.T) {
	t.Run("records cycle snapshot and defensively copies blocked tasks", func(t *testing.T) {
		tracker := newStatusTracker()
		now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		inputBlocked := map[string]string{"task-1.yaml": "sandbox-busy:sb-1"}

		tracker.recordCycle(now, "max-pending", inputBlocked, 10, 10, 10, true)
		inputBlocked["task-2.yaml"] = "mutated"
		st := tracker.snapshot(now, 10, 5, false, time.Time{}, 0, map[string]string{"sb-1": "task-0.yaml"}, 10, 2)

		if st.LastDispatchAt != "2026-12-12T10:00:00Z" || st.CycleHaltedReason != "max-pending" {
			t.Fatalf("unexpected status: %+v", st)
		}
		if len(st.BlockedTasks) != 1 || st.BlockedTasks["task-1.yaml"] != "sandbox-busy:sb-1" {
			t.Fatalf("unexpected blocked tasks: %+v", st.BlockedTasks)
		}
	})

	t.Run("clears stale engine-backoff and drain-mode once gates lift", func(t *testing.T) {
		tracker := newStatusTracker()
		now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		expired := now.Add(-1 * time.Minute)

		tracker.recordCycle(now.Add(-5*time.Minute), "engine-backoff", nil, 0, 0, 0, false)
		stBackoff := tracker.snapshot(now, 10, 10, false, expired, 5*time.Minute, nil, 0, 3)

		tracker.recordCycle(now.Add(-1*time.Minute), "drain-mode", nil, 0, 0, 0, false)
		stDrain := tracker.snapshot(now, 10, 10, false, time.Time{}, 0, nil, 0, 3)

		if stBackoff.CycleHaltedReason != "" || stBackoff.EngineBackoffUntil != "" {
			t.Errorf("expected expired engine-backoff to clear, got %+v", stBackoff)
		}
		if stDrain.CycleHaltedReason != "" || stDrain.DrainMode {
			t.Errorf("expected cleared drain-mode to clear, got %+v", stDrain)
		}
	})

	t.Run("clears stale max-pending when queue drains or slots free up", func(t *testing.T) {
		tracker := newStatusTracker()
		now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		tracker.recordCycle(now, "max-pending", nil, 10, 10, 10, true)

		stEmptyQueue := tracker.snapshot(now, 10, 10, false, time.Time{}, 0, nil, 10, 0)
		stFreedSlot := tracker.snapshot(now, 10, 10, false, time.Time{}, 0, nil, 7, 2)

		if stEmptyQueue.CycleHaltedReason != "" {
			t.Errorf("expected empty queue to clear max-pending, got %q", stEmptyQueue.CycleHaltedReason)
		}
		if stFreedSlot.CycleHaltedReason != "" {
			t.Errorf("expected freed worker slots to clear max-pending, got %q", stFreedSlot.CycleHaltedReason)
		}
	})
}

func TestDispatcherStatus_BlockedAndHaltedReasons(t *testing.T) {
	t.Run("max-pending halts cycle only when incoming queue is non-empty", func(t *testing.T) {
		d, q, sbs, _, _ := testDispatcher(t, t.TempDir(), func(cfg *Config, _ *Deps) {
			cfg.MaxPending = 2
			cfg.MaxActions = 10
		})
		sbs.runningCount = 2

		// With an empty queue, max-pending should not emit a false halt reason.
		d.DispatchOnce(context.Background())
		stEmpty := d.Status(time.Now())

		_ = q.Enqueue("task-issue-1-rule-fix.yaml", &api.QueueTask{Type: api.TypeIssueRule, Number: 1, Priority: api.PriorityMedium})
		d.DispatchOnce(context.Background())
		stQueued := d.Status(time.Now())

		if stEmpty.CycleHaltedReason != "" {
			t.Errorf("empty queue CycleHaltedReason = %q, want empty", stEmpty.CycleHaltedReason)
		}
		if stQueued.MaxPending != 2 || stQueued.MaxActions != 10 || d.MaxPending() != 2 {
			t.Fatalf("unexpected caps: %+v", stQueued)
		}
		if stQueued.CycleHaltedReason != "max-pending" || stQueued.LastDispatchAt == "" {
			t.Errorf("queued CycleHaltedReason = %q, LastDispatchAt = %q", stQueued.CycleHaltedReason, stQueued.LastDispatchAt)
		}
	})

	t.Run("records sandbox-busy and pod-busy per task", func(t *testing.T) {
		d, q, sbs, _, runner := testDispatcher(t, t.TempDir(), func(cfg *Config, _ *Deps) {
			cfg.MaxPending = 10
			cfg.MaxActions = 10
		})
		sbs.resolve = func(task *api.QueueTask) string {
			if task.Number == 1 {
				return "fix-repo-1"
			}
			return "fix-repo-2"
		}
		block := make(chan struct{})
		defer d.Wait()
		defer close(block)
		started := make(chan struct{}, 1)
		runner.run = func(_ context.Context, _ string, _ *api.QueueTask, _ string) error {
			started <- struct{}{}
			<-block
			return nil
		}
		sbs.running["fix-repo-2"] = true
		_ = q.Enqueue("task-issue-1-rule-fix.yaml", &api.QueueTask{Type: api.TypeIssueRule, Number: 1, Priority: api.PriorityHigh})
		_ = q.Enqueue("task-pr-1-rule-ci.yaml", &api.QueueTask{Type: api.TypePRRule, Number: 1, Priority: api.PriorityMedium})
		_ = q.Enqueue("task-pr-2-rule-comments.yaml", &api.QueueTask{Type: api.TypePRRule, Number: 2, Priority: api.PriorityLow})

		d.DispatchOnce(context.Background())
		<-started
		st := d.Status(time.Now())

		if st.CycleHaltedReason != "" {
			t.Errorf("unexpected CycleHaltedReason = %q", st.CycleHaltedReason)
		}
		if got := st.ActiveLeases["fix-repo-1"]; got != "task-issue-1-rule-fix.yaml" {
			t.Errorf("ActiveLeases[fix-repo-1] = %q, want task-issue-1-rule-fix.yaml", got)
		}
		if got := st.BlockedTasks["task-pr-1-rule-ci.yaml"]; got != "sandbox-busy:fix-repo-1" {
			t.Errorf("BlockedTasks[task-pr-1] = %q, want sandbox-busy:fix-repo-1", got)
		}
		if got := st.BlockedTasks["task-pr-2-rule-comments.yaml"]; got != "pod-busy:fix-repo-2" {
			t.Errorf("BlockedTasks[task-pr-2] = %q, want pod-busy:fix-repo-2", got)
		}
	})

	t.Run("engine-unavailable failure activates backoff and reports backoffUntil", func(t *testing.T) {
		d, q, _, _, runner := testDispatcher(t, t.TempDir(), nil)
		runner.run = func(_ context.Context, _ string, _ *api.QueueTask, _ string) error {
			return &RunError{Err: errors.New("429 capacity"), EngineUnavailable: true}
		}
		_ = q.Enqueue("task-issue-3-rule-fix.yaml", &api.QueueTask{Type: api.TypeIssueRule, Number: 3, Priority: api.PriorityMedium})
		d.DispatchOnce(context.Background())
		d.Wait()
		_ = q.Enqueue("task-issue-4-rule-fix.yaml", &api.QueueTask{Type: api.TypeIssueRule, Number: 4, Priority: api.PriorityMedium})

		d.DispatchOnce(context.Background())
		st := d.Status(time.Now())

		if st.CycleHaltedReason != "engine-backoff" {
			t.Errorf("CycleHaltedReason = %q, want engine-backoff", st.CycleHaltedReason)
		}
		if st.EngineBackoffUntil == "" || st.EngineBackoffStepSeconds != int(engineBackoffFirst.Seconds()) {
			t.Errorf("unexpected backoff fields: %+v", st)
		}
	})

	t.Run("skips depth snapshot on canceled context and preserves last running count on drain-mode", func(t *testing.T) {
		d, q, sbs, _, _ := testDispatcher(t, t.TempDir(), func(cfg *Config, _ *Deps) {
			cfg.MaxPending = 10
			cfg.MaxActions = 10
		})
		sbs.runningCount = 4
		d.DispatchOnce(context.Background())

		// Cancelled cycle must not record a depth sample or overwrite LastDispatchAt.
		beforeCancel := d.Status(time.Now()).LastDispatchAt
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		d.DispatchOnce(canceledCtx)
		afterCancel := d.Status(time.Now()).LastDispatchAt

		// Drain mode returns before CountRunningTasks; snapshot should preserve lastRunningCount (4).
		t.Setenv("FACTORY_DRAIN", "true")
		d.DispatchOnce(context.Background())
		tl := q.BuildTimeline(time.Now(), "1h", time.Hour, time.Hour, 10)

		if afterCancel != beforeCancel {
			t.Errorf("canceled cycle overwrote LastDispatchAt: before=%q after=%q", beforeCancel, afterCancel)
		}
		if len(tl.Points) != 1 || tl.Points[0].ActivePeak != 4 {
			t.Errorf("expected preserved ActivePeak=4 during drain-mode, got %+v", tl.Points)
		}
	})
}
