package concurrency

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
)

func TestTimelineStore_BuildTimeline(t *testing.T) {
	t.Run("combines journal events, live tasks, and depth snapshots", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)
		writeJournalFixture(t, dir, []api.JournalEvent{
			// Two overlapping completed runs in 09:00-10:00 -> peak 2, completed 2.
			{Timestamp: now.Add(-65 * time.Minute), TaskID: "task-1", Event: string(api.StatusCompleted), StartedAt: now.Add(-85 * time.Minute), CompletedAt: now.Add(-65 * time.Minute)},
			{Timestamp: now.Add(-60 * time.Minute), TaskID: "task-2", Event: string(api.StatusCompleted), StartedAt: now.Add(-75 * time.Minute), CompletedAt: now.Add(-60 * time.Minute)},
			// Failed run after first two finished -> failed 1.
			{Timestamp: now.Add(-35 * time.Minute), TaskID: "task-3", Event: string(api.StatusFailed), StartedAt: now.Add(-45 * time.Minute), CompletedAt: now.Add(-35 * time.Minute)},
			// Engine-unavailable failure in 10:00-11:00 -> engineUnavailable 1.
			{Timestamp: now.Add(-10 * time.Minute), TaskID: "task-4", Event: string(api.StatusFailed), EngineUnavailable: true, StartedAt: now.Add(-15 * time.Minute), CompletedAt: now.Add(-10 * time.Minute)},
			// Dropped task in 10:00-11:00 -> dropped 1.
			{Timestamp: now.Add(-5 * time.Minute), TaskID: "task-5", Event: "Dropped", Error: "the sandbox's pod is not ready yet"},
			// Out-of-window event ignored.
			{Timestamp: now.Add(-10 * time.Hour), TaskID: "task-old", Event: string(api.StatusCompleted), StartedAt: now.Add(-11 * time.Hour), CompletedAt: now.Add(-10 * time.Hour)},
		}, "{broken json\n")
		store := NewTimelineStore(dir)
		store.RecordDepth(1, 7, now.Add(-70*time.Minute))
		live := []LiveTask{{TaskID: "task-live", StartedAt: now.Add(-40 * time.Minute)}}

		tl := store.BuildTimeline(now, "6h", 6*time.Hour, time.Hour, 40, live, 3)

		if tl.Window != "6h" || tl.BucketSeconds != 3600 || tl.MaxPending != 40 || tl.Source != "journal" {
			t.Fatalf("unexpected timeline metadata: %+v", tl)
		}
		if len(tl.Points) != 6 {
			t.Fatalf("expected 6 hourly buckets, got %d", len(tl.Points))
		}
		b9 := tl.Points[4]
		if b9.Time != "2026-12-12T09:00:00Z" || b9.ActivePeak != 2 || b9.QueuedPeak != 7 || b9.Completed != 2 || b9.Failed != 1 {
			t.Errorf("bucket 09:00 = %+v, want peak=2 queued=7 completed=2 failed=1", b9)
		}
		b10 := tl.Points[5]
		if b10.Time != "2026-12-12T10:00:00Z" || b10.ActivePeak != 2 || b10.QueuedPeak != 3 || b10.EngineUnavailable != 1 || b10.Dropped != 1 || b10.Failed != 0 {
			t.Errorf("bucket 10:00 = %+v, want peak=2 queued=3 engineUnavailable=1 dropped=1 failed=0", b10)
		}
	})

	t.Run("zero-duration events do not leak concurrency into later runs", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 12, 10, 45, 0, 0, time.UTC)
		writeJournalFixture(t, dir, []api.JournalEvent{
			// Zero-duration event at exact bucket start 10:00 and another at 10:15.
			{Timestamp: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC), TaskID: "z0", Event: string(api.StatusCompleted)},
			{Timestamp: time.Date(2026, 12, 12, 10, 15, 0, 0, time.UTC), TaskID: "z1", Event: string(api.StatusCompleted)},
			// Later single task [10:20, 10:30] must see concurrency 1, not 3.
			{
				Timestamp:   time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC),
				TaskID:      "later",
				Event:       string(api.StatusCompleted),
				StartedAt:   time.Date(2026, 12, 12, 10, 20, 0, 0, time.UTC),
				CompletedAt: time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC),
			},
		}, "")
		store := NewTimelineStore(dir)

		tl := store.BuildTimeline(now, "1h", time.Hour, time.Hour, 10, nil, 0)

		if len(tl.Points) != 1 || tl.Points[0].ActivePeak != 1 || tl.Points[0].Completed != 3 {
			t.Fatalf("bucket 10:00 = %+v, want ActivePeak=1 Completed=3", tl.Points)
		}
	})

	t.Run("interval ending at exact bucket start is excluded from next bucket", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)
		writeJournalFixture(t, dir, []api.JournalEvent{
			{
				Timestamp:   time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
				TaskID:      "boundary",
				Event:       string(api.StatusCompleted),
				StartedAt:   time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC),
				CompletedAt: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
			},
		}, "")
		store := NewTimelineStore(dir)

		tl := store.BuildTimeline(now, "2h", 2*time.Hour, time.Hour, 10, nil, 0)

		if tl.Points[0].ActivePeak != 1 {
			t.Errorf("bucket 09:00 ActivePeak = %d, want 1", tl.Points[0].ActivePeak)
		}
		if tl.Points[1].ActivePeak != 0 {
			t.Errorf("bucket 10:00 ActivePeak = %d, want 0", tl.Points[1].ActivePeak)
		}
	})

	t.Run("touching sequential runs do not double-count concurrency", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 12, 10, 45, 0, 0, time.UTC)
		t1015 := time.Date(2026, 12, 12, 10, 15, 0, 0, time.UTC)
		writeJournalFixture(t, dir, []api.JournalEvent{
			{Timestamp: t1015, TaskID: "seq-1", Event: string(api.StatusCompleted), StartedAt: t1015.Add(-10 * time.Minute), CompletedAt: t1015},
			{Timestamp: t1015.Add(10 * time.Minute), TaskID: "seq-2", Event: string(api.StatusCompleted), StartedAt: t1015, CompletedAt: t1015.Add(10 * time.Minute)},
		}, "")
		store := NewTimelineStore(dir)

		tl := store.BuildTimeline(now, "1h", time.Hour, time.Hour, 10, nil, 0)

		if tl.Points[0].ActivePeak != 1 {
			t.Fatalf("touching sequential runs ActivePeak = %d, want 1", tl.Points[0].ActivePeak)
		}
	})

	t.Run("deduplicates live task that already finished in journal", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)
		started := time.Date(2026, 12, 12, 10, 5, 0, 0, time.UTC)
		writeJournalFixture(t, dir, []api.JournalEvent{
			{Timestamp: now.Add(-1 * time.Minute), TaskID: "task-1", Event: string(api.StatusCompleted), StartedAt: started, CompletedAt: now.Add(-1 * time.Minute)},
		}, "")
		store := NewTimelineStore(dir)
		live := []LiveTask{{TaskID: "task-1", StartedAt: started}}

		tl := store.BuildTimeline(now, "1h", time.Hour, time.Hour, 10, live, 0)

		if tl.Points[0].ActivePeak != 1 {
			t.Fatalf("duplicate live+journal task ActivePeak = %d, want 1", tl.Points[0].ActivePeak)
		}
	})

	t.Run("reads journal incrementally by byte offset, prunes expired events, and recovers after truncation", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)
		journalPath := filepath.Join(dir, "journal.jsonl")
		writeJournalFixture(t, dir, []api.JournalEvent{
			// Older than 7d retention -> skipped on ingest.
			{Timestamp: now.Add(-10 * 24 * time.Hour), TaskID: "ancient", Event: string(api.StatusCompleted), StartedAt: now.Add(-10*24*time.Hour - time.Minute), CompletedAt: now.Add(-10 * 24 * time.Hour)},
			{Timestamp: now.Add(-15 * time.Minute), TaskID: "task-1", Event: string(api.StatusCompleted), StartedAt: now.Add(-20 * time.Minute), CompletedAt: now.Add(-15 * time.Minute)},
		}, "")
		store := NewTimelineStore(dir)

		tl1 := store.BuildTimeline(now, "1h", time.Hour, time.Hour, 10, nil, 0)
		offsetAfterFirst := store.journalOffset

		// Append a partial line (no trailing newline yet) -> offset must not advance past it.
		b2, _ := json.Marshal(api.JournalEvent{
			Timestamp: now.Add(-5 * time.Minute), TaskID: "task-2", Event: string(api.StatusCompleted),
			StartedAt: now.Add(-10 * time.Minute), CompletedAt: now.Add(-5 * time.Minute),
		})
		f, err := os.OpenFile(journalPath, os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(b2[:len(b2)/2])
		_ = f.Close()
		tlPartial := store.BuildTimeline(now, "1h", time.Hour, time.Hour, 10, nil, 0)

		// Finish writing the line with '\n' -> next poll picks it up without duplicating task-1.
		f, err = os.OpenFile(journalPath, os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(append(b2[len(b2)/2:], '\n'))
		_ = f.Close()
		tl2 := store.BuildTimeline(now, "1h", time.Hour, time.Hour, 10, nil, 0)

		// Truncate/replace journal with a smaller file -> offset resets cleanly.
		writeJournalFixture(t, dir, []api.JournalEvent{
			{Timestamp: now.Add(-2 * time.Minute), TaskID: "task-reset", Event: "Dropped"},
		}, "")
		tlReset := store.BuildTimeline(now, "1h", time.Hour, time.Hour, 10, nil, 0)

		if tl1.Points[0].Completed != 1 || offsetAfterFirst <= 0 || len(store.journalEvents) == 0 {
			t.Fatalf("unexpected first read: tl1=%+v offset=%d", tl1.Points[0], offsetAfterFirst)
		}
		if tlPartial.Points[0].Completed != 1 {
			t.Errorf("partial line should wait until newline: got %+v", tlPartial.Points[0])
		}
		if tl2.Points[0].Completed != 2 {
			t.Errorf("incremental second read Completed = %d, want 2", tl2.Points[0].Completed)
		}
		if tlReset.Points[0].Completed != 0 || tlReset.Points[0].Dropped != 1 {
			t.Errorf("post-truncation read = %+v, want Completed=0 Dropped=1", tlReset.Points[0])
		}
	})

	t.Run("reports memory source and caps depth ring buffer when journal is absent", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)
		store := NewTimelineStore("")
		for i := 0; i < maxDepthSamples+25; i++ {
			store.RecordDepth(2, 4, now.Add(-time.Duration(maxDepthSamples+25-i)*time.Second))
		}

		tl := store.BuildTimeline(now, "1h", time.Hour, time.Hour, 10, nil, 0)

		if tl.Source != "memory" {
			t.Errorf("Source = %q, want memory", tl.Source)
		}
		if len(store.samples) != maxDepthSamples {
			t.Errorf("ring buffer len = %d, want %d", len(store.samples), maxDepthSamples)
		}
		if tl.Points[0].ActivePeak != 2 || tl.Points[0].QueuedPeak != 4 {
			t.Errorf("bucket = %+v, want ActivePeak=2 QueuedPeak=4", tl.Points[0])
		}
	})
}

func TestTaskQueueManager_BuildTimelineViaPublicAPI(t *testing.T) {
	dir := t.TempDir()
	mgr := NewTaskQueueManager(TaskQueueManagerConfig{QueueDir: dir, DryRun: true})
	now := time.Now().UTC()
	task := &api.QueueTask{Type: api.TypeIssueRule, StartedAt: now.Add(-10 * time.Minute)}
	if err := mgr.Enqueue("task-live.yaml", task); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartTask("task-live.yaml", task); err != nil {
		t.Fatal(err)
	}
	mgr.RecordDepthSnapshot(1, 5, now.Add(-5*time.Minute))

	tl := mgr.BuildTimeline(now, "1h", time.Hour, time.Hour, 20)

	if len(tl.Points) != 1 || tl.Points[0].ActivePeak != 1 || tl.Points[0].QueuedPeak != 5 || tl.MaxPending != 20 {
		t.Fatalf("unexpected timeline: %+v", tl)
	}
}

func writeJournalFixture(t *testing.T, dir string, events []api.JournalEvent, trailingRaw string) {
	t.Helper()
	var lines []byte
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, b...)
		lines = append(lines, '\n')
	}
	lines = append(lines, []byte(trailingRaw)...)
	if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), lines, 0644); err != nil {
		t.Fatal(err)
	}
}
