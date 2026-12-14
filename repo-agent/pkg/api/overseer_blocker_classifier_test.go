package api

import (
	"strings"
	"testing"
	"time"
)

func TestBlockerClassifier_BuildFleetBlockers(t *testing.T) {
	classifier := newBlockerClassifier()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	t.Run("ignores GitHub rate limits whose reset time is already in the past", func(t *testing.T) {
		ghLimits := []GitHubRateLimitItem{
			{Token: "stale-bot", Resource: "core", Limit: 5000, Remaining: 0, Reset: now.Add(-10 * time.Minute).Format(time.RFC3339)},
			{Token: "live-bot", Resource: "core", Limit: 5000, Remaining: 250, Reset: now.Add(15 * time.Minute).Format(time.RFC3339)},
		}

		blocks := classifier.buildFleetBlockers(now, OverseerModesSummary{}, nil, false, time.Time{}, false, 0, WorkerCapacitySummary{}, nil, ghLimits)

		if len(blocks) != 1 || blocks[0].ID != "github-rl-live-bot-core" || blocks[0].Severity != "warning" {
			t.Fatalf("unexpected GitHub rate-limit blockers: %+v", blocks)
		}
		if strings.Contains(blocks[0].Detail, "2026-") || blocks[0].Until == "" {
			t.Errorf("expected timestamp only in Until (not duplicated in Detail): %+v", blocks[0])
		}
	})

	t.Run("suppresses capacity-full banner when zero tasks are queued and prints occupied slots when queued", func(t *testing.T) {
		emptyQueueBlocks := classifier.buildFleetBlockers(now, OverseerModesSummary{}, nil, false, time.Time{}, true, 10, WorkerCapacitySummary{ActiveWorkers: 6, StartingWorkers: 4, MaxPending: 10, QueuedTasks: 0}, nil, nil)
		queuedBlocks := classifier.buildFleetBlockers(now, OverseerModesSummary{}, nil, false, time.Time{}, true, 10, WorkerCapacitySummary{ActiveWorkers: 6, StartingWorkers: 4, MaxPending: 10, QueuedTasks: 3}, nil, nil)

		if len(emptyQueueBlocks) != 0 {
			t.Errorf("expected no capacity banner with 0 queued tasks, got %+v", emptyQueueBlocks)
		}
		if len(queuedBlocks) != 1 || !strings.Contains(queuedBlocks[0].Title, "10 / 10") {
			t.Fatalf("expected occupied slots 10 / 10 in title, got %+v", queuedBlocks)
		}
	})
}

func TestBlockerClassifier_Aggregate(t *testing.T) {
	classifier := newBlockerClassifier()

	t.Run("groups normalized reasons and tiebreaks deterministically by category", func(t *testing.T) {
		workers := []WorkerNode{
			{ID: "i-1", State: "blocked", BlockCategory: "custom_b", BlockLayer: "work", BlockDetail: "same error"},
			{ID: "i-2", State: "blocked", BlockCategory: "custom_a", BlockLayer: "work", BlockDetail: "same error"},
			{ID: "i-3", State: "blocked", BlockCategory: "pod_unschedulable", BlockLayer: "infra", BlockDetail: "0/8 nodes: Insufficient cpu"},
			{ID: "i-4", State: "starting", BlockCategory: "pod_starting", BlockLayer: "infra", BlockDetail: "ContainerCreating"},
		}

		buckets, reasons := classifier.aggregate(workers)

		if len(buckets) != 4 {
			t.Fatalf("expected 4 buckets, got %d", len(buckets))
		}
		if buckets[0].Category != "pod_unschedulable" || buckets[2].Category != "custom_a" || buckets[3].Category != "custom_b" {
			t.Errorf("unexpected bucket order: %+v", buckets)
		}
		// pod_starting is starting (not blocked), so excluded from topReasons.
		if len(reasons) != 3 || reasons[1].Category != "custom_a" || reasons[2].Category != "custom_b" {
			t.Errorf("unexpected top reasons: %+v", reasons)
		}
	})
}
