package api

import (
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestPodDiagnoser_Diagnose(t *testing.T) {
	now := v1.NewTime(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	sbRunning := newDiagTestSandbox("sb-1", 1)
	sbPaused := newDiagTestSandbox("sb-0", 0)
	diagnoser := newPodDiagnoser()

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
			name: "current terminated container while pod phase still Running",
			sb:   sbRunning,
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{
						Ready: false,
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled", Message: "killed"},
						},
					}},
				},
			},
			wantState:  "failed",
			wantReason: "OOMKilled",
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
			name: "init container failure on PodFailed",
			sb:   sbRunning,
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
					InitContainerStatuses: []corev1.ContainerStatus{{
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "InitError", Message: "clone failed"},
						},
					}},
				},
			},
			wantState:  "failed",
			wantReason: "InitError",
		},
		{
			name: "second container creating while pod phase is Running",
			sb:   sbRunning,
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
						{Ready: false, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}},
					},
				},
			},
			wantState:  "starting",
			wantReason: "ContainerCreating",
		},
		{
			name:       "succeeded pod reports paused Completed rather than starting",
			sb:         sbRunning,
			pod:        &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
			wantState:  "paused",
			wantReason: "Completed",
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
			sb := tc.sb

			got := diagnoser.diagnose(&sb, tc.pod)

			if got.State != tc.wantState || (tc.wantReason != "" && got.Reason != tc.wantReason) {
				t.Fatalf("diagnose = %+v, want state=%q reason=%q", got, tc.wantState, tc.wantReason)
			}
		})
	}
}

func TestPodDiagnoser_MultiPodSelection(t *testing.T) {
	t0 := v1.NewTime(time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC))
	t1 := v1.NewTime(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	diagnoser := newPodDiagnoser()

	t.Run("selectControllerPodIP prefers non-terminating Running pod over terminating or failed pod", func(t *testing.T) {
		pods := []corev1.Pod{
			{
				ObjectMeta: v1.ObjectMeta{Name: "overseer-kcc-old", Labels: map[string]string{"sandbox": "overseer-kcc"}, CreationTimestamp: t0, DeletionTimestamp: &t1},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
			},
			{
				ObjectMeta: v1.ObjectMeta{Name: "overseer-kcc-failed", Labels: map[string]string{"sandbox": "overseer-kcc"}, CreationTimestamp: t1},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed, PodIP: "10.0.0.2"},
			},
			{
				ObjectMeta: v1.ObjectMeta{Name: "overseer-kcc-new", Labels: map[string]string{"sandbox": "overseer-kcc"}, CreationTimestamp: t1},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.3"},
			},
		}

		ip, ok := diagnoser.selectControllerPodIP(pods, "kcc")

		if !ok || ip != "10.0.0.3" {
			t.Fatalf("selectControllerPodIP = (%q, %v), want (10.0.0.3, true)", ip, ok)
		}
	})

	t.Run("indexBySandbox prefers healthy replacement pod over older evicted pod regardless of list order", func(t *testing.T) {
		pods := []corev1.Pod{
			{
				ObjectMeta: v1.ObjectMeta{Name: "fix-1-new", Labels: map[string]string{"sandbox": "fix-1"}, CreationTimestamp: t1},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			},
			{
				ObjectMeta: v1.ObjectMeta{Name: "fix-1-old", Labels: map[string]string{"sandbox": "fix-1"}, CreationTimestamp: t0},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
			},
		}

		indexed := diagnoser.indexBySandbox(pods)

		if indexed["fix-1"] == nil || indexed["fix-1"].Name != "fix-1-new" {
			t.Fatalf("expected fix-1-new, got %+v", indexed["fix-1"])
		}
	})
}

func TestTruncateUTF8Line(t *testing.T) {
	t.Run("preserves valid UTF-8 on multi-byte boundaries and handles zero length", func(t *testing.T) {
		input := "head moved a→b→c→d→e\nsecond line"

		got := truncateUTF8Line(input, 15)
		gotZero := truncateUTF8Line(input, 0)

		if !utf8.ValidString(got) {
			t.Fatalf("truncated string is invalid UTF-8: %q", got)
		}
		if len([]rune(got)) != 15 || gotZero != "" {
			t.Fatalf("unexpected truncation results: got=%q (runes=%d) zero=%q", got, len([]rune(got)), gotZero)
		}
	})
}

func newDiagTestSandbox(name string, replicas int64) unstructured.Unstructured {
	return unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{"name": name},
			"spec":     map[string]any{"replicas": replicas},
		},
	}
}
