package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/gke-labs/gemini-for-kubernetes-development/repo-agent/pkg/factorycli"
)

func TestDiagnosePod(t *testing.T) {
	now := v1.NewTime(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	sbRunning := overseerWorkSandbox("sb-1", nil, nil, 1)
	sbPaused := overseerWorkSandbox("sb-0", nil, nil, 0)

	cases := []struct {
		name       string
		sb         unstructured.Unstructured
		pod        *corev1.Pod
		wantState  string
		wantReason string
	}{
		{
			name:      "paused when replicas=0",
			sb:        sbPaused,
			pod:       nil,
			wantState: "paused",
		},
		{
			name:       "starting when pod not yet created",
			sb:         sbRunning,
			pod:        nil,
			wantState:  "starting",
			wantReason: "PodCreating",
		},
		{
			name: "unschedulable pod condition",
			sb:   sbRunning,
			pod: &corev1.Pod{
				ObjectMeta: v1.ObjectMeta{Name: "sb-1", CreationTimestamp: now},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					Conditions: []corev1.PodCondition{{
						Type:               corev1.PodScheduled,
						Status:             corev1.ConditionFalse,
						Reason:             "Unschedulable",
						Message:            "0/12 nodes are available: 12 Insufficient cpu.",
						LastTransitionTime: now,
					}},
				},
			},
			wantState:  "unschedulable",
			wantReason: "Unschedulable",
		},
		{
			name: "image pull backoff",
			sb:   sbRunning,
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{
						State: corev1.ContainerState{
							Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"},
						},
					}},
				},
			},
			wantState:  "failed",
			wantReason: "ImagePullBackOff",
		},
		{
			name: "oomkilled last termination",
			sb:   sbRunning,
			pod: &corev1.Pod{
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
			wantState:  "failed",
			wantReason: "OOMKilled",
		},
		{
			name:       "evicted pod",
			sb:         sbRunning,
			pod:        &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted", Message: "ephemeral storage exceeded"}},
			wantState:  "evicted",
			wantReason: "Evicted",
		},
		{
			name:      "running healthy pod",
			sb:        sbRunning,
			pod:       &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}},
			wantState: "running",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := diagnosePod(&tc.sb, tc.pod)
			if got.State != tc.wantState || (tc.wantReason != "" && got.Reason != tc.wantReason) {
				t.Fatalf("diagnosePod = %+v, want state=%q reason=%q", got, tc.wantState, tc.wantReason)
			}
		})
	}
}

func TestBuildWorkersGraph_ClassifiesBlockersAndCapacity(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	ov := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "kcc"},
		"spec": map[string]interface{}{
			"repo": map[string]interface{}{"issueMode": "enabled", "prMode": "enabled"},
			"roles": map[string]interface{}{
				"coder":    map[string]interface{}{"users": []interface{}{"hopper-coder-bot", "ada-coder-bot"}},
				"reviewer": map[string]interface{}{"users": []interface{}{"reviewbot-robot"}},
			},
		},
	}}

	sandboxes := []unstructured.Unstructured{
		// 1. Active running worker
		overseerWorkSandbox("fix-kcc-101", map[string]string{factorycli.LabelIssue: "101", labelFactoryUser: "hopper-coder-bot"}, map[string]string{
			"htmlURL": kccURL + "/issues/101", "title": "Implement AlloyDB backup",
			factorycli.AnnotationFixRun: runAnno("fix", "recipe-fix-1", "Running", "2026-12-12T09:40:00Z"),
		}, 1),
		// 2. Unschedulable pod (infra block)
		overseerWorkSandbox("fix-kcc-102", map[string]string{factorycli.LabelIssue: "102", labelFactoryUser: "ada-coder-bot"}, map[string]string{
			"htmlURL": kccURL + "/issues/102", "title": "Implement Spanner backup",
			factorycli.AnnotationFixRun: runAnno("fix", "recipe-fix-2", "Running", "2026-12-12T09:50:00Z"),
		}, 1),
		// 3. Requires human (work block)
		overseerWorkSandbox("fix-kcc-103", map[string]string{factorycli.LabelIssue: "103", labelFactoryUser: "hopper-coder-bot"}, map[string]string{
			"htmlURL": kccURL + "/issues/103", "title": "Fix PubSub mapper",
			annoRequiresHuman:           "push lease conflict on branch fix-103",
			factorycli.AnnotationFixRun: runAnno("fix", "recipe-fix-3", "Failed", "2026-12-12T09:30:00Z"),
		}, 0),
	}

	pods := []corev1.Pod{
		overseerWorkPod("fix-kcc-101", corev1.PodRunning, ""),
		{
			ObjectMeta: v1.ObjectMeta{Name: "fix-kcc-102", Namespace: "overseer-kcc", Labels: map[string]string{"sandbox": "fix-kcc-102"}},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{{
					Type:    corev1.PodScheduled,
					Status:  corev1.ConditionFalse,
					Reason:  "Unschedulable",
					Message: "0/8 nodes are available: 8 Insufficient cpu.",
				}},
			},
		},
	}

	q := &QueueResponse{
		Incoming: []QueueTaskItem{
			// Blocked by sandbox-busy
			{FileName: "task-pr-201-rule-ci.yaml", Type: "pr-rule", Recipe: "care-ci", URL: kccURL + "/pull/201", Number: 201, Priority: "critical", Rank: 1},
			// Blocked by engine backoff
			{FileName: "task-issue-104-rule-fix.yaml", Type: "issue-rule", Recipe: "fix", URL: kccURL + "/issues/104", Number: 104, Priority: "high", Rank: 2},
		},
		Cooldowns: []QueueCooldownItem{
			{FileName: "task-workflow-greenfield-issue-105.yaml", Number: 105, URL: kccURL + "/issues/105", Workflow: "greenfield", Until: "2026-12-12T10:20:00Z"},
		},
		Dispatcher: &QueueDispatcherStatus{
			MaxPending:         40,
			MaxActions:         40,
			EngineBackoffUntil: now.Add(10 * time.Minute).Format(time.RFC3339),
			CycleHaltedReason:  "engine-backoff",
			BlockedTasks: map[string]string{
				"task-pr-201-rule-ci.yaml": "sandbox-busy:fix-kcc-101",
			},
		},
	}
	tokens := &watchTokensStatus{Total: 4, Active: 3, QuotaExceeded: 1, Suspended: 0}
	ghUsage := &watchGitHubUsage{
		Tokens: []watchGitHubUsageEntry{{Name: "watcher", Charged: 4800}},
		RateLimits: map[string]map[string]watchGitHubRateLimit{
			"watcher": {"core": {Limit: 5000, Remaining: 200, Used: 4800, Reset: now.Add(20 * time.Minute)}},
		},
	}

	g := buildWorkersGraph(now, "kcc", ov, sandboxes, pods, q, tokens, ghUsage, nil, "24h", false, nil)

	if g.Capacity.ActiveWorkers != 1 || g.Capacity.MaxPending != 40 || g.Capacity.UnschedulablePods != 1 || g.Capacity.CriticalQueued != 1 {
		t.Fatalf("unexpected capacity summary: %+v", g.Capacity)
	}
	if g.Capacity.BlockedItems != 5 {
		t.Fatalf("expected 5 blocked items (unschedulable, requires_human, sandbox_busy, engine_backoff, cooldown), got %d", g.Capacity.BlockedItems)
	}
	if g.Timeline.Source != "sessions-fallback" || len(g.Timeline.Points) != 24 {
		t.Fatalf("expected 24-bucket fallback timeline, got source=%q len=%d", g.Timeline.Source, len(g.Timeline.Points))
	}

	byID := map[string]WorkerNode{}
	for _, w := range g.Workers {
		byID[w.ID] = w
	}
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

	// Fleet blockers must contain engine_backoff, gemini_keys_exhausted (degraded), and github_rate_limit (low).
	fleetCats := map[string]bool{}
	for _, fb := range g.FleetBlocks {
		fleetCats[fb.Category] = true
	}
	for _, want := range []string{"engine_backoff", "gemini_keys_exhausted", "github_rate_limit"} {
		if !fleetCats[want] {
			t.Errorf("missing expected fleet blocker %q in %+v", want, g.FleetBlocks)
		}
	}
}

func TestGetOverseerWorkersGraph_AuthValidationAndFallback(t *testing.T) {
	prevQ := fetchOverseerQueueFromPod
	fetchOverseerQueueFromPod = func(context.Context, *Server, string, string) (*QueueResponse, error) {
		return nil, errors.New("watch mid-cycle")
	}
	t.Cleanup(func() { fetchOverseerQueueFromPod = prevQ })

	r := overseerSessionServer(t, &fakeSessions{})

	// Non-authorized user is rejected with 403.
	if w := doAs(t, r, "alice", http.MethodGet, "/api/overseers/kcc/workers-graph", ""); w.Code != http.StatusForbidden {
		t.Fatalf("alice: status %d, want 403", w.Code)
	}

	// Invalid window query parameter rejected with 400.
	if w := doAs(t, r, "root", http.MethodGet, "/api/overseers/kcc/workers-graph?window=99d", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid window: status %d, want 400", w.Code)
	}

	// Authorized admin succeeds with Cache-Control: no-store and graceful syncing warning.
	w := doAs(t, r, "root", http.MethodGet, "/api/overseers/kcc/workers-graph?window=6h", "")
	if w.Code != http.StatusOK {
		t.Fatalf("root: status %d: %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var got OverseerWorkersGraph
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.DaemonSyncing || got.Overseer != "kcc" || got.Timeline.Window != "6h" || len(got.Timeline.Points) != 24 {
		t.Fatalf("unexpected graph response: %+v", got)
	}
}
