package concurrency

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
)

func TestBuildTimeline_JournalAndProcessingAndDepth(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)

	events := []api.JournalEvent{
		// Two overlapping completed runs in 09:00-10:00 -> peak 2, completed 2.
		{
			Timestamp:   now.Add(-65 * time.Minute),
			TaskID:      "task-1",
			Event:       string(api.StatusCompleted),
			StartedAt:   now.Add(-85 * time.Minute), // 09:05
			CompletedAt: now.Add(-65 * time.Minute), // 09:25
		},
		{
			Timestamp:   now.Add(-60 * time.Minute),
			TaskID:      "task-2",
			Event:       string(api.StatusCompleted),
			StartedAt:   now.Add(-75 * time.Minute), // 09:15
			CompletedAt: now.Add(-60 * time.Minute), // 09:30
		},
		// One failed run in 09:00-10:00 after the first two finished -> failed 1.
		{
			Timestamp:   now.Add(-35 * time.Minute),
			TaskID:      "task-3",
			Event:       string(api.StatusFailed),
			StartedAt:   now.Add(-45 * time.Minute), // 09:45
			CompletedAt: now.Add(-35 * time.Minute), // 09:55
		},
		// One engine-unavailable failure in 10:00-11:00 -> engineUnavailable 1.
		{
			Timestamp:         now.Add(-10 * time.Minute),
			TaskID:            "task-4",
			Event:             string(api.StatusFailed),
			EngineUnavailable: true,
			StartedAt:         now.Add(-15 * time.Minute),
			CompletedAt:       now.Add(-10 * time.Minute),
		},
		// One dropped task in 10:00-11:00 -> dropped 1.
		{
			Timestamp: now.Add(-5 * time.Minute),
			TaskID:    "task-5",
			Event:     "Dropped",
			Error:     "the sandbox's pod is not ready yet",
		},
		// Out-of-window event (10h ago for a 6h window) must be ignored.
		{
			Timestamp:   now.Add(-10 * time.Hour),
			TaskID:      "task-old",
			Event:       string(api.StatusCompleted),
			StartedAt:   now.Add(-11 * time.Hour),
			CompletedAt: now.Add(-10 * time.Hour),
		},
	}

	var lines []byte
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, b...)
		lines = append(lines, '\n')
	}
	// Also append a malformed JSON line to verify resilience.
	lines = append(lines, []byte("{broken json\n")...)
	if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), lines, 0644); err != nil {
		t.Fatal(err)
	}

	mgr := NewTaskQueueManager(TaskQueueManagerConfig{QueueDir: dir, DryRun: true})
	// Add one live processing task that started at 09:50 and is still running at 10:30.
	mgr.mu.Lock()
	mgr.processing["task-live.yaml"] = &api.QueueTask{
		Type:      api.TypeIssueRule,
		StartedAt: now.Add(-40 * time.Minute), // 09:50
	}
	mgr.mu.Unlock()
	// Record depth snapshot with queued=7 at 09:20.
	mgr.RecordDepthSnapshot(1, 7, now.Add(-70*time.Minute))

	tl := mgr.BuildTimeline(now, "6h", 6*time.Hour, time.Hour, 40)
	if tl.Window != "6h" || tl.BucketSeconds != 3600 || tl.MaxPending != 40 || tl.Source != "journal" {
		t.Fatalf("unexpected timeline metadata: %+v", tl)
	}
	if len(tl.Points) != 6 {
		t.Fatalf("expected 6 hourly buckets, got %d", len(tl.Points))
	}

	// Buckets align to [05:00..06:00), ..., [09:00..10:00) [idx 4], [10:00..11:00) [idx 5].
	b9 := tl.Points[4]
	if b9.Time != "2026-12-12T09:00:00Z" {
		t.Fatalf("expected bucket 4 at 09:00Z, got %s", b9.Time)
	}
	if b9.ActivePeak != 2 {
		t.Errorf("bucket 09:00 ActivePeak = %d, want 2", b9.ActivePeak)
	}
	if b9.QueuedPeak != 7 {
		t.Errorf("bucket 09:00 QueuedPeak = %d, want 7", b9.QueuedPeak)
	}
	if b9.Completed != 2 || b9.Failed != 1 {
		t.Errorf("bucket 09:00 Completed=%d Failed=%d, want 2 and 1", b9.Completed, b9.Failed)
	}

	b10 := tl.Points[5]
	if b10.Time != "2026-12-12T10:00:00Z" {
		t.Fatalf("expected bucket 5 at 10:00Z, got %s", b10.Time)
	}
	// task-live (09:50..10:30) overlapped task-4 (10:15..10:20) -> ActivePeak 2.
	if b10.ActivePeak != 2 {
		t.Errorf("bucket 10:00 ActivePeak = %d, want 2", b10.ActivePeak)
	}
	if b10.EngineUnavailable != 1 || b10.Dropped != 1 || b10.Failed != 0 {
		t.Errorf("bucket 10:00 EngineUnavailable=%d Dropped=%d Failed=%d, want 1, 1, 0", b10.EngineUnavailable, b10.Dropped, b10.Failed)
	}
}
