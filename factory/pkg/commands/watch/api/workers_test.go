package api

import (
	"encoding/json"
	"testing"
)

func TestDispatcherStatusJSONRoundTrip(t *testing.T) {
	t.Run("populated fields round-trip", func(t *testing.T) {
		in := DispatcherStatus{
			MaxPending:               40,
			MaxActions:               10,
			DrainMode:                true,
			EngineBackoffUntil:       "2026-12-12T10:15:00Z",
			EngineBackoffStepSeconds: 300,
			LastDispatchAt:           "2026-12-12T10:10:00Z",
			CycleHaltedReason:        "engine-backoff",
			ActiveLeases:             map[string]string{"fix-kcc-1": "task-issue-1-rule-fix.yaml"},
			BlockedTasks:             map[string]string{"task-pr-2-rule-ci.yaml": "sandbox-busy:fix-kcc-1"},
		}

		data, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var out DispatcherStatus
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}

		if out.MaxPending != 40 || out.MaxActions != 10 || !out.DrainMode {
			t.Fatalf("unexpected caps/drain: %+v", out)
		}
		if out.CycleHaltedReason != "engine-backoff" || out.ActiveLeases["fix-kcc-1"] != "task-issue-1-rule-fix.yaml" {
			t.Fatalf("unexpected leases/reason: %+v", out)
		}
		if out.BlockedTasks["task-pr-2-rule-ci.yaml"] != "sandbox-busy:fix-kcc-1" {
			t.Fatalf("unexpected blockedTasks: %+v", out)
		}
	})

	t.Run("empty optional fields omitted", func(t *testing.T) {
		in := DispatcherStatus{MaxPending: 10, MaxActions: 5}

		data, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}

		for _, key := range []string{"engineBackoffUntil", "cycleHaltedReason", "activeLeases", "blockedTasks"} {
			if _, exists := raw[key]; exists {
				t.Errorf("expected %q to be omitted from %s", key, string(data))
			}
		}
	})
}

func TestWorkerTimelineJSONRoundTrip(t *testing.T) {
	in := WorkerTimeline{
		Window:        "6h",
		BucketSeconds: 900,
		MaxPending:    25,
		Source:        "journal",
		Points: []TimelinePoint{
			{Time: "2026-12-12T09:00:00Z", ActivePeak: 3, QueuedPeak: 2, Completed: 4, Failed: 1, EngineUnavailable: 1, Dropped: 2},
		},
	}

	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out WorkerTimeline
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if out.Window != "6h" || out.BucketSeconds != 900 || out.MaxPending != 25 || out.Source != "journal" {
		t.Fatalf("unexpected timeline header: %+v", out)
	}
	if len(out.Points) != 1 || out.Points[0].ActivePeak != 3 || out.Points[0].EngineUnavailable != 1 || out.Points[0].Dropped != 2 {
		t.Fatalf("unexpected timeline points: %+v", out.Points)
	}
}
