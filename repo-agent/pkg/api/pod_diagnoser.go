package api

import (
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// podDiagnoser selects active Kubernetes pods during rollouts/recreates and
// classifies sandbox pod scheduling and container health states.
type podDiagnoser struct{}

func newPodDiagnoser() *podDiagnoser {
	return &podDiagnoser{}
}

// selectControllerPodIP returns the best active controller pod IP for overseerName,
// preferring non-terminating Running pods and newest CreationTimestamp.
func (d *podDiagnoser) selectControllerPodIP(pods []corev1.Pod, overseerName string) (string, bool) {
	expected := "overseer-" + overseerName
	var best *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if p.Labels["sandbox"] != expected && p.Name != expected {
			continue
		}
		if p.Status.PodIP == "" {
			continue
		}
		if best == nil || isPreferredPod(p, best) {
			best = p
		}
	}
	if best == nil {
		return "", false
	}
	return best.Status.PodIP, true
}

// indexBySandbox maps each sandbox label to its most relevant Pod so an older
// terminating or evicted pod never masks a freshly recreated replacement pod.
func (d *podDiagnoser) indexBySandbox(pods []corev1.Pod) map[string]*corev1.Pod {
	bySandbox := make(map[string]*corev1.Pod, len(pods))
	for i := range pods {
		p := &pods[i]
		sb := p.Labels["sandbox"]
		if sb == "" {
			continue
		}
		if existing, ok := bySandbox[sb]; !ok || isPreferredPod(p, existing) {
			bySandbox[sb] = p
		}
	}
	return bySandbox
}

func isPreferredPod(candidate, current *corev1.Pod) bool {
	candTerm := candidate.DeletionTimestamp != nil
	currTerm := current.DeletionTimestamp != nil
	if candTerm != currTerm {
		return !candTerm
	}
	candRank := podPhaseRank(candidate.Status.Phase)
	currRank := podPhaseRank(current.Status.Phase)
	if candRank != currRank {
		return candRank < currRank
	}
	if !candidate.CreationTimestamp.Equal(&current.CreationTimestamp) {
		return candidate.CreationTimestamp.After(current.CreationTimestamp.Time)
	}
	return candidate.Name > current.Name
}

func podPhaseRank(phase corev1.PodPhase) int {
	switch phase {
	case corev1.PodRunning:
		return 0
	case corev1.PodPending:
		return 1
	case corev1.PodFailed:
		return 2
	case corev1.PodSucceeded:
		return 3
	default:
		return 4
	}
}

const maxPodDiagnosisMessageRunes = 280

// diagnose inspects a sandbox CR and its Kubernetes Pod to distinguish
// Unschedulable, ImagePullBackOff, CrashLoopBackOff, OOMKilled, Evicted,
// ContainerCreating, Running, Completed, and Paused states.
func (d *podDiagnoser) diagnose(sb *unstructured.Unstructured, pod *corev1.Pod) PodDiagnosis {
	if sb != nil {
		if replicas, found, _ := unstructured.NestedInt64(sb.Object, "spec", "replicas"); found && replicas == 0 {
			return PodDiagnosis{State: "paused"}
		}
	}
	if pod == nil {
		return PodDiagnosis{State: "starting", Reason: "PodCreating", Message: "Waiting for sandbox controller to create pod"}
	}
	if pod.Status.Reason == "Evicted" {
		return PodDiagnosis{State: "evicted", Reason: "Evicted", Message: truncateUTF8Line(pod.Status.Message, maxPodDiagnosisMessageRunes)}
	}
	if pod.Status.Phase == corev1.PodFailed {
		return diagnoseFailedPod(pod)
	}
	if pod.Status.Phase == corev1.PodSucceeded {
		return PodDiagnosis{State: "paused", Reason: "Completed"}
	}
	if diag, ok := diagnoseUnschedulablePod(pod); ok {
		return diag
	}
	if diag, waitingReason, waitingMsg, failed := diagnoseContainers(pod); failed {
		return diag
	} else if waitingReason != "" {
		return PodDiagnosis{
			State:        "starting",
			Reason:       waitingReason,
			Message:      truncateUTF8Line(waitingMsg, maxPodDiagnosisMessageRunes),
			PendingSince: podCreationRFC3339(pod),
		}
	}
	if pod.Status.Phase == corev1.PodRunning {
		return PodDiagnosis{State: "running"}
	}
	return PodDiagnosis{
		State:        "starting",
		Reason:       "Pending",
		PendingSince: podCreationRFC3339(pod),
	}
}

func diagnoseFailedPod(pod *corev1.Pod) PodDiagnosis {
	reason := pod.Status.Reason
	msg := pod.Status.Message
	for _, cs := range allContainerStatuses(pod) {
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 && cs.State.Terminated.Reason != "" {
			reason = cs.State.Terminated.Reason
			if cs.State.Terminated.Message != "" {
				msg = cs.State.Terminated.Message
			}
			break
		}
	}
	if reason == "" {
		reason = "PodFailed"
	}
	return PodDiagnosis{State: "failed", Reason: reason, Message: truncateUTF8Line(msg, maxPodDiagnosisMessageRunes)}
}

func diagnoseUnschedulablePod(pod *corev1.Pod) (PodDiagnosis, bool) {
	for _, cond := range pod.Status.Conditions {
		if cond.Type != corev1.PodScheduled || cond.Status != corev1.ConditionFalse {
			continue
		}
		since := podCreationRFC3339(pod)
		if !cond.LastTransitionTime.IsZero() {
			since = cond.LastTransitionTime.UTC().Format(time.RFC3339)
		}
		reason := cond.Reason
		if reason == "" {
			reason = "Unschedulable"
		}
		return PodDiagnosis{
			State:        "unschedulable",
			Reason:       reason,
			Message:      truncateUTF8Line(cond.Message, maxPodDiagnosisMessageRunes),
			PendingSince: since,
		}, true
	}
	return PodDiagnosis{}, false
}

func diagnoseContainers(pod *corev1.Pod) (failedDiag PodDiagnosis, waitingReason, waitingMsg string, failed bool) {
	for _, cs := range allContainerStatuses(pod) {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			r := cs.State.Waiting.Reason
			switch r {
			case "ImagePullBackOff", "ErrImagePull", "CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError", "InvalidImageName":
				return PodDiagnosis{
					State:   "failed",
					Reason:  r,
					Message: truncateUTF8Line(cs.State.Waiting.Message, maxPodDiagnosisMessageRunes),
				}, "", "", true
			default:
				if waitingReason == "" {
					waitingReason = r
					waitingMsg = cs.State.Waiting.Message
				}
			}
		}
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 && !cs.Ready {
			reason := cs.State.Terminated.Reason
			if reason == "" {
				reason = "Error"
			}
			return PodDiagnosis{
				State:   "failed",
				Reason:  reason,
				Message: truncateUTF8Line(cs.State.Terminated.Message, maxPodDiagnosisMessageRunes),
			}, "", "", true
		}
		if cs.LastTerminationState.Terminated != nil && cs.LastTerminationState.Terminated.Reason == "OOMKilled" && !cs.Ready {
			return PodDiagnosis{
				State:   "failed",
				Reason:  "OOMKilled",
				Message: truncateUTF8Line(cs.LastTerminationState.Terminated.Message, maxPodDiagnosisMessageRunes),
			}, "", "", true
		}
	}
	return PodDiagnosis{}, waitingReason, waitingMsg, false
}

func allContainerStatuses(pod *corev1.Pod) []corev1.ContainerStatus {
	out := make([]corev1.ContainerStatus, 0, len(pod.Status.InitContainerStatuses)+len(pod.Status.ContainerStatuses))
	out = append(out, pod.Status.InitContainerStatuses...)
	out = append(out, pod.Status.ContainerStatuses...)
	return out
}

func podCreationRFC3339(pod *corev1.Pod) string {
	if pod.CreationTimestamp.IsZero() {
		return ""
	}
	return pod.CreationTimestamp.UTC().Format(time.RFC3339)
}

func truncateUTF8Line(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}
