package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/gke-labs/gemini-for-kubernetes-development/repo-agent/pkg/factorycli"
)

func TestWorkersGraphBuilder_Build(t *testing.T) {
	builder := newWorkersGraphBuilder(nil, nil, nil)
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	repoURL := "https://github.com/GoogleCloudPlatform/k8s-config-connector"

	t.Run("classifies blockers, capacity, and fleet gates across all layers", func(t *testing.T) {
		ov := newGraphTestOverseer("kcc")
		sandboxes := []unstructured.Unstructured{
			newGraphTestSandbox("fix-kcc-101", map[string]string{factorycli.LabelIssue: "101", "factory.gemini.google.com/user": "hopper-coder-bot"}, map[string]string{
				"htmlURL": repoURL + "/issues/101", "title": "Implement AlloyDB backup",
				factorycli.AnnotationFixRun: encodeTestRun("fix", "recipe-fix-1", "Running", "2026-12-12T09:40:00Z"),
			}, 1),
			newGraphTestSandbox("fix-kcc-102", map[string]string{factorycli.LabelIssue: "102", "factory.gemini.google.com/user": "ada-coder-bot"}, map[string]string{
				"htmlURL": repoURL + "/issues/102", "title": "Implement Spanner backup",
				factorycli.AnnotationFixRun: encodeTestRun("fix", "recipe-fix-2", "Running", "2026-12-12T09:50:00Z"),
			}, 1),
			newGraphTestSandbox("fix-kcc-103", map[string]string{factorycli.LabelIssue: "103", "factory.gemini.google.com/user": "hopper-coder-bot"}, map[string]string{
				"htmlURL": repoURL + "/issues/103", "title": "Fix PubSub mapper",
				"factory.gemini.google.com/requires-human": "push lease conflict on branch fix-103",
				factorycli.AnnotationFixRun:                encodeTestRun("fix", "recipe-fix-3", "Failed", "2026-12-12T09:30:00Z"),
			}, 0),
		}
		pods := []corev1.Pod{
			{ObjectMeta: v1.ObjectMeta{Name: "fix-kcc-101", Labels: map[string]string{"sandbox": "fix-kcc-101"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
			{
				ObjectMeta: v1.ObjectMeta{Name: "fix-kcc-102", Labels: map[string]string{"sandbox": "fix-kcc-102"}},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					Conditions: []corev1.PodCondition{{
						Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/8 nodes are available: 8 Insufficient cpu.",
					}},
				},
			},
		}
		watch := watchSnapshot{
			queue: &QueueResponse{
				Incoming: []QueueTaskItem{
					{FileName: "task-pr-201-rule-ci.yaml", Type: "pr-rule", Recipe: "care-ci", URL: repoURL + "/pull/201", Number: 201, Priority: "critical", Rank: 1},
					{FileName: "task-issue-104-rule-fix.yaml", Type: "issue-rule", Recipe: "fix", URL: repoURL + "/issues/104", Number: 104, Priority: "high", Rank: 2},
				},
				Cooldowns: []QueueCooldownItem{
					{FileName: "task-workflow-greenfield-issue-105.yaml", Number: 105, URL: repoURL + "/issues/105", Workflow: "greenfield", Until: "2026-12-12T10:20:00Z"},
				},
				Dispatcher: &QueueDispatcherStatus{
					MaxPending: 40, MaxActions: 40,
					EngineBackoffUntil: now.Add(10 * time.Minute).Format(time.RFC3339),
					CycleHaltedReason:  "engine-backoff",
					BlockedTasks:       map[string]string{"task-pr-201-rule-ci.yaml": "sandbox-busy:fix-kcc-101"},
				},
			},
			tokens: &watchTokensStatus{Total: 4, Active: 3, QuotaExceeded: 1},
			ghUsage: &watchGitHubUsage{
				Tokens:     []watchGitHubUsageEntry{{Name: "watcher", Charged: 4800}},
				RateLimits: map[string]map[string]watchGitHubRateLimit{"watcher": {"core": {Limit: 5000, Remaining: 200, Used: 4800, Reset: now.Add(20 * time.Minute)}}},
			},
		}

		g := builder.build(workersGraphInput{now: now, name: "kcc", overseer: ov, sandboxes: sandboxes, pods: pods, watch: watch, window: "24h"})

		if g.Capacity.ActiveWorkers != 1 || g.Capacity.MaxPending != 40 || g.Capacity.UnschedulablePods != 1 || g.Capacity.CriticalQueued != 1 || g.Capacity.BlockedItems != 5 {
			t.Fatalf("unexpected capacity summary: %+v", g.Capacity)
		}
		if g.Timeline.Source != "sessions-fallback" || len(g.Timeline.Points) != 24 {
			t.Fatalf("expected 24-bucket fallback timeline, got source=%q len=%d", g.Timeline.Source, len(g.Timeline.Points))
		}
		byID := indexWorkersByID(g.Workers)
		if w := byID["issue-101"]; w.State != "active" || w.Role != "coder" || w.Bot != "hopper-coder-bot" {
			t.Errorf("issue-101 = %+v", w)
		}
		if w := byID["issue-102"]; w.State != "blocked" || w.BlockCategory != "pod_unschedulable" || w.BlockLayer != "infra" {
			t.Errorf("issue-102 = %+v", w)
		}
		if w := byID["issue-103"]; w.State != "blocked" || w.BlockCategory != "requires_human" || !w.RequiresHuman {
			t.Errorf("issue-103 = %+v", w)
		}
		if w := byID["pr-201"]; w.State != "blocked" || w.BlockCategory != "sandbox_busy" || w.Group != "care" {
			t.Errorf("pr-201 = %+v", w)
		}
		if w := byID["issue-104"]; w.State != "blocked" || w.BlockCategory != "engine_backoff" || w.BlockLayer != "fleet" {
			t.Errorf("issue-104 = %+v", w)
		}
		if w := byID["issue-105"]; w.State != "blocked" || w.BlockCategory != "cooldown" {
			t.Errorf("issue-105 = %+v", w)
		}
		fleetCats := map[string]bool{}
		for _, fb := range g.FleetBlocks {
			fleetCats[fb.Category] = true
		}
		for _, want := range []string{"engine_backoff", "gemini_keys_exhausted", "github_rate_limit"} {
			if !fleetCats[want] {
				t.Errorf("missing expected fleet blocker %q in %+v", want, g.FleetBlocks)
			}
		}
	})

	t.Run("surfaces queued sandbox-busy task alongside active worker on the same issue", func(t *testing.T) {
		ov := newGraphTestOverseer("kcc")
		sandboxes := []unstructured.Unstructured{
			newGraphTestSandbox("fix-kcc-101", map[string]string{factorycli.LabelIssue: "101", "factory.gemini.google.com/user": "hopper-coder-bot"}, map[string]string{
				"htmlURL": repoURL + "/issues/101", "title": "Busy issue",
				factorycli.AnnotationFixRun: encodeTestRun("fix", "recipe-fix-1", "Running", "2026-12-12T09:50:00Z"),
			}, 1),
		}
		pods := []corev1.Pod{
			{ObjectMeta: v1.ObjectMeta{Name: "fix-kcc-101", Labels: map[string]string{"sandbox": "fix-kcc-101"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		}
		watch := watchSnapshot{
			queue: &QueueResponse{
				Incoming: []QueueTaskItem{
					{FileName: "task-issue-101-rule-comments.yaml", Type: "issue-rule", Recipe: "care-comments", URL: repoURL + "/issues/101", Number: 101, Priority: "high", Rank: 1},
				},
				Dispatcher: &QueueDispatcherStatus{
					MaxPending:   10,
					ActiveLeases: map[string]string{"fix-kcc-101": "task-issue-101-rule-fix.yaml"},
				},
			},
		}

		g := builder.build(workersGraphInput{now: now, name: "kcc", overseer: ov, sandboxes: sandboxes, pods: pods, watch: watch, window: "24h"})

		byID := indexWorkersByID(g.Workers)
		if byID["issue-101"].State != "active" {
			t.Errorf("expected primary node active, got %+v", byID["issue-101"])
		}
		queuedNode := byID["issue-101:queued:task-issue-101-rule-comments.yaml"]
		if queuedNode.State != "blocked" || queuedNode.BlockCategory != "sandbox_busy" {
			t.Errorf("expected secondary queued node blocked on sandbox_busy, got %+v", queuedNode)
		}
	})

	t.Run("formats pod_failed without trailing colon, handles dispatcher errors, and preserves distinct rule failures", func(t *testing.T) {
		ov := newGraphTestOverseer("kcc")
		sandboxes := []unstructured.Unstructured{
			newGraphTestSandbox("fix-kcc-301", map[string]string{factorycli.LabelIssue: "301"}, map[string]string{
				"htmlURL": repoURL + "/issues/301", "title": "OOM pod",
			}, 1),
		}
		pods := []corev1.Pod{
			{
				ObjectMeta: v1.ObjectMeta{Name: "fix-kcc-301", Labels: map[string]string{"sandbox": "fix-kcc-301"}},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{
						Ready: false,
						LastTerminationState: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"},
						},
					}},
				},
			},
		}
		watch := watchSnapshot{
			queue: &QueueResponse{
				Incoming: []QueueTaskItem{
					{FileName: "task-pr-401-rule-comments.yaml", Type: "pr-rule", Recipe: "care-comments", URL: repoURL + "/pull/401", Number: 401},
					{FileName: "task-pr-402-rule-ci.yaml", Type: "pr-rule", Recipe: "care-ci", URL: repoURL + "/pull/402", Number: 402},
				},
				Failures: []QueueFailureItem{
					{FileName: "task-pr-401-rule-ci.yaml", Type: "pr-rule", Recipe: "care-ci", URL: repoURL + "/pull/401", Number: 401, Error: "CI apply failed", At: "2026-12-12T09:55:00Z"},
				},
				Dispatcher: &QueueDispatcherStatus{
					MaxPending: 10,
					BlockedTasks: map[string]string{
						"task-pr-402-rule-ci.yaml": "probe-error:fix-kcc-402",
					},
				},
			},
		}

		g := builder.build(workersGraphInput{now: now, name: "kcc", overseer: ov, sandboxes: sandboxes, pods: pods, watch: watch, window: "24h"})

		byID := indexWorkersByID(g.Workers)
		if detail := byID["issue-301"].BlockDetail; detail != "OOMKilled" || strings.HasSuffix(detail, ": ") {
			t.Errorf("issue-301 BlockDetail = %q, want OOMKilled", detail)
		}
		// care-comments queued must NOT suppress care-ci failure on pr-401.
		if byID["pr-401"].BlockCategory != "task_apply_failed" {
			t.Errorf("pr-401 BlockCategory = %q, want task_apply_failed", byID["pr-401"].BlockCategory)
		}
		if byID["pr-402"].State != "blocked" || byID["pr-402"].BlockCategory != "dispatcher_error" || byID["pr-402"].BlockLayer != "infra" {
			t.Errorf("pr-402 = %+v, want blocked/dispatcher_error/infra", byID["pr-402"])
		}
	})

	t.Run("does not double-count active agent chores that already have a running agent sandbox", func(t *testing.T) {
		ov := newGraphTestOverseer("kcc")
		sandboxes := []unstructured.Unstructured{
			newGraphTestSandbox("chore-nightly-sync", map[string]string{"sandbox-type": "agent"}, map[string]string{
				"title": "nightly-sync",
			}, 1),
		}
		pods := []corev1.Pod{
			{ObjectMeta: v1.ObjectMeta{Name: "chore-nightly-sync", Labels: map[string]string{"sandbox": "chore-nightly-sync"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		}
		watch := watchSnapshot{
			queue: &QueueResponse{
				Processing: []QueueTaskItem{
					{FileName: "task-chore-nightly-sync.yaml", Type: "agent-chore", Rule: "nightly-sync", Recipe: "agent"},
				},
			},
		}

		g := builder.build(workersGraphInput{now: now, name: "kcc", overseer: ov, sandboxes: sandboxes, pods: pods, watch: watch, window: "24h"})

		if _, dup := indexWorkersByID(g.Workers)["chore-task-chore-nightly-sync.yaml"]; dup {
			t.Errorf("expected active agent chore not to be double-counted alongside sandbox-chore-nightly-sync")
		}
	})
}

func newGraphTestOverseer(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": name},
		"spec": map[string]any{
			"repo": map[string]any{"issueMode": "enabled", "prMode": "enabled"},
			"roles": map[string]any{
				"coder":    map[string]any{"users": []any{"hopper-coder-bot", "ada-coder-bot"}},
				"reviewer": map[string]any{"users": []any{"reviewbot-robot"}},
			},
		},
	}}
}

func newGraphTestSandbox(name string, labels, annotations map[string]string, replicas int64) unstructured.Unstructured {
	meta := map[string]any{"name": name}
	if len(labels) > 0 {
		l := make(map[string]any, len(labels))
		for k, v := range labels {
			l[k] = v
		}
		meta["labels"] = l
	}
	if len(annotations) > 0 {
		a := make(map[string]any, len(annotations))
		for k, v := range annotations {
			a[k] = v
		}
		meta["annotations"] = a
	}
	return unstructured.Unstructured{
		Object: map[string]any{
			"metadata": meta,
			"spec":     map[string]any{"replicas": replicas},
		},
	}
}

func encodeTestRun(recipe, task, state, startedAt string) string {
	b, _ := json.Marshal(map[string]string{
		"name":      recipe + "-run",
		"task":      task,
		"recipe":    recipe,
		"state":     state,
		"startedAt": startedAt,
	})
	return string(b)
}

func indexWorkersByID(workers []WorkerNode) map[string]WorkerNode {
	out := make(map[string]WorkerNode, len(workers))
	for _, w := range workers {
		out[w.ID] = w
	}
	return out
}
