package dispatcher

import (
	"context"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
)

func TestDispatcherStatus_BlockedAndHaltedReasons(t *testing.T) {
	t.Run("max-pending halts cycle", func(t *testing.T) {
		d, q, sbs, _, _ := testDispatcher(t, t.TempDir(), func(cfg *Config, _ *Deps) {
			cfg.MaxPending = 2
			cfg.MaxActions = 10
		})
		sbs.runningCount = 2
		_ = q.Enqueue("task-issue-1-rule-fix.yaml", &api.QueueTask{Type: api.TypeIssueRule, Number: 1, Priority: api.PriorityMedium})

		d.DispatchOnce(context.Background())

		st := d.Status(time.Now())
		if st.MaxPending != 2 || st.MaxActions != 10 {
			t.Fatalf("unexpected caps: %+v", st)
		}
		if st.CycleHaltedReason != "max-pending" {
			t.Errorf("CycleHaltedReason = %q, want max-pending", st.CycleHaltedReason)
		}
		if st.LastDispatchAt == "" {
			t.Errorf("expected LastDispatchAt to be recorded")
		}
	})

	t.Run("sandbox-busy and pod-busy recorded per task", func(t *testing.T) {
		d, q, sbs, _, _ := testDispatcher(t, t.TempDir(), func(cfg *Config, _ *Deps) {
			cfg.MaxPending = 10
			cfg.MaxActions = 10
		})
		sbs.resolve = func(task *api.QueueTask) string {
			if task.Number == 1 {
				return "fix-repo-1"
			}
			return "fix-repo-2"
		}
		d.sandboxLocks.TryAcquire("fix-repo-1", "task-issue-1-rule-fix.yaml")
		sbs.running["fix-repo-2"] = true

		_ = q.Enqueue("task-pr-1-rule-ci.yaml", &api.QueueTask{Type: api.TypePRRule, Number: 1, Priority: api.PriorityHigh})
		_ = q.Enqueue("task-pr-2-rule-comments.yaml", &api.QueueTask{Type: api.TypePRRule, Number: 2, Priority: api.PriorityMedium})

		d.DispatchOnce(context.Background())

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

	t.Run("engine-backoff halts cycle and reports backoffUntil", func(t *testing.T) {
		d, q, _, _, _ := testDispatcher(t, t.TempDir(), nil)
		now := time.Now()
		d.engineFailed(now)
		_ = q.Enqueue("task-issue-3-rule-fix.yaml", &api.QueueTask{Type: api.TypeIssueRule, Number: 3, Priority: api.PriorityMedium})

		d.DispatchOnce(context.Background())

		st := d.Status(now.Add(10 * time.Second))
		if st.CycleHaltedReason != "engine-backoff" {
			t.Errorf("CycleHaltedReason = %q, want engine-backoff", st.CycleHaltedReason)
		}
		if st.EngineBackoffUntil == "" || st.EngineBackoffStepSeconds != int(engineBackoffFirst.Seconds()) {
			t.Errorf("unexpected backoff fields: %+v", st)
		}
	})
}
