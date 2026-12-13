package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
)

// OverseerWorkersGraph is the BFF response for GET /api/overseers/:name/workers-graph.
// It aggregates live K8s Sandbox + Pod diagnostics, Overseer CR config, and watch
// daemon state (queue, dispatcher gates, Gemini key counts, GitHub rate limits,
// and worker history timeline) into a single visualization-ready payload.
type OverseerWorkersGraph struct {
	Overseer      string                 `json:"overseer"`
	GeneratedAt   string                 `json:"generatedAt"`
	DaemonSyncing bool                   `json:"daemonSyncing"`
	Warnings      []string               `json:"warnings,omitempty"`
	Capacity      WorkerCapacitySummary  `json:"capacity"`
	FleetBlocks   []FleetBlocker         `json:"fleetBlocks"`
	Resources     OverseerResourceHealth `json:"resources"`
	Workers       []WorkerNode           `json:"workers"`
	Blockers      []BlockerBucket        `json:"blockers"`
	TopReasons    []BlockerReasonSummary `json:"topReasons"`
	RecentDrops   []QueueDropItem        `json:"recentDrops,omitempty"`
	Timeline      OverseerTimeline       `json:"timeline"`
	Rules         *QueueRules            `json:"rules,omitempty"`
}

// WorkerCapacitySummary holds top-level KPI counts for the fleet.
type WorkerCapacitySummary struct {
	ActiveWorkers     int `json:"activeWorkers"`
	StartingWorkers   int `json:"startingWorkers"`
	UnschedulablePods int `json:"unschedulablePods"`
	MaxPending        int `json:"maxPending"`
	MaxActions        int `json:"maxActions"`
	QueuedTasks       int `json:"queuedTasks"`
	CriticalQueued    int `json:"criticalQueued"`
	BlockedItems      int `json:"blockedItems"`
	InfraBlocked      int `json:"infraBlocked"`
	WorkBlocked       int `json:"workBlocked"`
	FleetBlocked      int `json:"fleetBlocked"`
	PausedSandboxes   int `json:"pausedSandboxes"`
	IdleItems         int `json:"idleItems"`
}

// FleetBlocker describes a fleet-wide gate throttling or halting worker dispatch.
type FleetBlocker struct {
	ID            string `json:"id"`
	Category      string `json:"category"`
	Severity      string `json:"severity"` // "critical", "warning", "info"
	Title         string `json:"title"`
	Detail        string `json:"detail"`
	Until         string `json:"until,omitempty"`
	AffectedCount int    `json:"affectedCount,omitempty"`
}

// OverseerResourceHealth reports API headroom and configured worker pools.
// Raw secret material is never included.
type OverseerResourceHealth struct {
	GeminiKeys   *GeminiKeysSummary    `json:"geminiKeys,omitempty"`
	GitHubLimits []GitHubRateLimitItem `json:"githubLimits,omitempty"`
	Roles        map[string][]string   `json:"roles,omitempty"`
	Modes        OverseerModesSummary  `json:"modes"`
}

// GeminiKeysSummary contains aggregate Gemini API key health counts only.
type GeminiKeysSummary struct {
	Total         int `json:"total"`
	Active        int `json:"active"`
	QuotaExceeded int `json:"quotaExceeded"`
	Suspended     int `json:"suspended"`
}

// GitHubRateLimitItem summarizes one GitHub token's rate limit headroom.
type GitHubRateLimitItem struct {
	Token     string `json:"token"`
	Resource  string `json:"resource"`
	Limit     int    `json:"limit"`
	Remaining int    `json:"remaining"`
	Used      int    `json:"used"`
	Reset     string `json:"reset,omitempty"`
	Charged   int    `json:"charged,omitempty"`
	Errors403 int    `json:"errors403,omitempty"`
}

// OverseerModesSummary reports active modes and disabled rules from the Overseer CR.
type OverseerModesSummary struct {
	Issue            string   `json:"issue,omitempty"`
	PR               string   `json:"pr,omitempty"`
	Chores           string   `json:"chores,omitempty"`
	DisabledRules    []string `json:"disabledRules,omitempty"`
	UpgradeMode      bool     `json:"upgradeMode,omitempty"`
	UpgradeTimestamp string   `json:"upgradeTimestamp,omitempty"`
}

// WorkerNode is one work item / worker slot plotted in the live flow graph.
type WorkerNode struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"` // "issue", "pr", "agent", "chore"
	Number        int    `json:"number,omitempty"`
	PR            int    `json:"pr,omitempty"`
	Title         string `json:"title,omitempty"`
	HTMLURL       string `json:"htmlUrl,omitempty"`
	PRURL         string `json:"prUrl,omitempty"`
	Sandbox       string `json:"sandbox,omitempty"`
	Task          string `json:"task,omitempty"`
	Recipe        string `json:"recipe"`
	Group         string `json:"group"`
	Bot           string `json:"bot,omitempty"`
	Role          string `json:"role,omitempty"`
	Engine        string `json:"engine,omitempty"`
	State         string `json:"state"` // "active", "starting", "queued", "blocked", "paused"
	PodState      string `json:"podState,omitempty"`
	PodReason     string `json:"podReason,omitempty"`
	PodMessage    string `json:"podMessage,omitempty"`
	PendingSince  string `json:"pendingSince,omitempty"`
	BlockCategory string `json:"blockCategory,omitempty"`
	BlockLayer    string `json:"blockLayer,omitempty"` // "fleet", "infra", "work"
	BlockDetail   string `json:"blockDetail,omitempty"`
	RequiresHuman bool   `json:"requiresHuman,omitempty"`
	Priority      string `json:"priority,omitempty"`
	Rank          int    `json:"rank,omitempty"`
	StartedAt     string `json:"startedAt,omitempty"`
	UpdatedAt     string `json:"updatedAt,omitempty"`
	CooldownUntil string `json:"cooldownUntil,omitempty"`
}

// BlockerBucket aggregates blocked WorkerNodes by blocker category.
type BlockerBucket struct {
	Category      string   `json:"category"`
	Label         string   `json:"label"`
	Layer         string   `json:"layer"` // "fleet", "infra", "work"
	Severity      string   `json:"severity"`
	Count         int      `json:"count"`
	ItemIDs       []string `json:"itemIds"`
	SampleReasons []string `json:"sampleReasons,omitempty"`
}

// BlockerReasonSummary ranks specific normalized root-cause messages.
type BlockerReasonSummary struct {
	Category string   `json:"category"`
	Layer    string   `json:"layer"`
	Severity string   `json:"severity"`
	Reason   string   `json:"reason"`
	Count    int      `json:"count"`
	ItemIDs  []string `json:"itemIds"`
}

// OverseerTimelinePoint is one time bucket in the workers-over-time chart.
type OverseerTimelinePoint struct {
	Time              string `json:"t"`
	Active            int    `json:"active"`
	Queued            int    `json:"queued,omitempty"`
	Completed         int    `json:"completed"`
	Failed            int    `json:"failed"`
	EngineUnavailable int    `json:"engineUnavailable"`
	Dropped           int    `json:"dropped"`
}

// OverseerTimeline is the time-series section of OverseerWorkersGraph.
type OverseerTimeline struct {
	Window        string                  `json:"window"`
	BucketSeconds int                     `json:"bucketSeconds"`
	MaxPending    int                     `json:"maxPending,omitempty"`
	Source        string                  `json:"source"` // "journal" or "sessions-fallback"
	Points        []OverseerTimelinePoint `json:"points"`
}

// PodDiagnosis is the enriched K8s Pod status extracted by diagnosePod.
type PodDiagnosis struct {
	State        string // "paused", "running", "starting", "unschedulable", "evicted", "failed"
	Reason       string
	Message      string
	PendingSince string
}

// Wire structs for decoding watch daemon endpoints (:13338).
type watchTokensStatus struct {
	Total         int `json:"total"`
	Active        int `json:"active"`
	QuotaExceeded int `json:"quotaExceeded"`
	Suspended     int `json:"suspended"`
}

type watchGitHubRateLimit struct {
	Limit     int       `json:"limit"`
	Remaining int       `json:"remaining"`
	Used      int       `json:"used"`
	Reset     time.Time `json:"reset"`
}

type watchGitHubUsageEntry struct {
	Name     string      `json:"name"`
	Charged  int         `json:"charged"`
	Statuses map[int]int `json:"statuses"`
}

type watchGitHubUsage struct {
	Tokens     []watchGitHubUsageEntry                    `json:"tokens"`
	RateLimits map[string]map[string]watchGitHubRateLimit `json:"rateLimits"`
}

// workersGraphWindows strictly allow-lists query window parameters.
var workersGraphWindows = map[string]struct {
	window time.Duration
	bucket time.Duration
}{
	"6h":  {window: 6 * time.Hour, bucket: 15 * time.Minute},
	"24h": {window: 24 * time.Hour, bucket: time.Hour},
	"7d":  {window: 7 * 24 * time.Hour, bucket: 6 * time.Hour},
}

// Injectable fetchers for testing without a live watch pod.
var (
	fetchOverseerTokensStatus = func(ctx context.Context, podIP string) (*watchTokensStatus, error) {
		var out watchTokensStatus
		if err := fetchWatchJSON(ctx, fmt.Sprintf("http://%s:13338/api/v1/status", podIP), &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	fetchOverseerGitHubUsage = func(ctx context.Context, podIP string) (*watchGitHubUsage, error) {
		var out watchGitHubUsage
		if err := fetchWatchJSON(ctx, fmt.Sprintf("http://%s:13338/api/v1/github-usage", podIP), &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	fetchOverseerTimeline = func(ctx context.Context, podIP, window string) (*OverseerTimeline, error) {
		var out OverseerTimeline
		if err := fetchWatchJSON(ctx, fmt.Sprintf("http://%s:13338/api/v1/timeline?window=%s", podIP, window), &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	fetchOverseerQueueFromPod = func(ctx context.Context, s *Server, name, podIP string) (*QueueResponse, error) {
		if podIP != "" {
			var q QueueResponse
			if err := fetchWatchJSON(ctx, fmt.Sprintf("http://%s:13338/api/v1/queue", podIP), &q); err != nil {
				return nil, err
			}
			return &q, nil
		}
		return fetchOverseerQueue(ctx, s, name)
	}
)

func fetchWatchJSON(ctx context.Context, url string, dst interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func findOverseerControllerPodIP(pods []corev1.Pod, overseerName string) string {
	expected := "overseer-" + overseerName
	for i := range pods {
		p := &pods[i]
		if p.Labels["sandbox"] == expected || p.Name == expected {
			if p.Status.PodIP != "" {
				return p.Status.PodIP
			}
		}
	}
	return ""
}

func (s *Server) getOverseerWorkersGraph(c *gin.Context) {
	name := c.Param("name")
	if !safeTaskName.MatchString(name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid overseer name"})
		return
	}
	window := c.DefaultQuery("window", "24h")
	if _, ok := workersGraphWindows[window]; !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid window: expected 6h, 24h, or 7d"})
		return
	}

	c.Header("Cache-Control", "no-store")
	ctx := c.Request.Context()
	log := klog.FromContext(ctx)
	namespace := "overseer-" + name

	ov, err := s.K8sManager.GetOverseer(ctx, name)
	if err != nil {
		log.Error(err, "Failed to get overseer for workers graph", "overseer", name)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load overseer state"})
		return
	}
	sandboxes, err := s.K8sManager.ListSandboxes(ctx, namespace, "")
	if err != nil {
		log.Error(err, "Failed to list sandboxes for workers graph", "overseer", name)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load overseer sandboxes"})
		return
	}
	podList, err := s.K8sManager.Clientset.CoreV1().Pods(namespace).List(ctx, v1.ListOptions{})
	if err != nil {
		log.Error(err, "Failed to list pods for workers graph", "overseer", name)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load overseer pods"})
		return
	}

	podIP := findOverseerControllerPodIP(podList.Items, name)

	var (
		q        *QueueResponse
		tokens   *watchTokensStatus
		ghUsage  *watchGitHubUsage
		timeline *OverseerTimeline
		warnings []string
		warnMu   sync.Mutex
		syncing  bool
	)
	addWarning := func(msg string) {
		warnMu.Lock()
		warnings = append(warnings, msg)
		warnMu.Unlock()
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var qErr error
		q, qErr = fetchOverseerQueueFromPod(ctx, s, name, podIP)
		if qErr != nil {
			log.V(2).Info("Watch queue unavailable for workers graph", "overseer", name, "err", qErr)
			warnMu.Lock()
			syncing = true
			warnings = append(warnings, "Watch daemon queue is temporarily unreachable (may be mid-cycle).")
			warnMu.Unlock()
		}
	}()

	if podIP != "" {
		wg.Add(3)
		go func() {
			defer wg.Done()
			var tErr error
			tokens, tErr = fetchOverseerTokensStatus(ctx, podIP)
			if tErr != nil {
				log.V(2).Info("Watch token status unavailable", "overseer", name, "err", tErr)
			}
		}()
		go func() {
			defer wg.Done()
			var gErr error
			ghUsage, gErr = fetchOverseerGitHubUsage(ctx, podIP)
			if gErr != nil {
				log.V(2).Info("Watch GitHub usage unavailable", "overseer", name, "err", gErr)
			}
		}()
		go func() {
			defer wg.Done()
			var tlErr error
			timeline, tlErr = fetchOverseerTimeline(ctx, podIP, window)
			if tlErr != nil {
				log.V(2).Info("Watch timeline unavailable; falling back to session history", "overseer", name, "err", tlErr)
				addWarning("Watch daemon timeline endpoint unavailable; showing activity from recorded sessions.")
			}
		}()
	} else {
		syncing = true
		addWarning("Overseer controller pod is not running or has no pod IP yet.")
	}
	wg.Wait()

	graph := buildWorkersGraph(time.Now().UTC(), name, ov, sandboxes.Items, podList.Items, q, tokens, ghUsage, timeline, window, syncing, warnings)
	c.JSON(http.StatusOK, graph)
}

// diagnosePod inspects a sandbox CR and its Kubernetes Pod to distinguish
// Unschedulable, ImagePullBackOff, CrashLoopBackOff, OOMKilled, Evicted,
// ContainerCreating, Running, and Paused states.
func diagnosePod(sb *unstructured.Unstructured, pod *corev1.Pod) PodDiagnosis {
	if sb != nil {
		if replicas, found, _ := unstructured.NestedInt64(sb.Object, "spec", "replicas"); found && replicas == 0 {
			return PodDiagnosis{State: "paused"}
		}
	}
	if pod == nil {
		return PodDiagnosis{State: "starting", Reason: "PodCreating", Message: "Waiting for sandbox controller to create pod"}
	}
	if pod.Status.Reason == "Evicted" {
		return PodDiagnosis{State: "evicted", Reason: "Evicted", Message: truncateMsg(pod.Status.Message, 280)}
	}
	if pod.Status.Phase == corev1.PodFailed {
		reason := pod.Status.Reason
		msg := pod.Status.Message
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Terminated != nil && cs.State.Terminated.Reason != "" {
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
		return PodDiagnosis{State: "failed", Reason: reason, Message: truncateMsg(msg, 280)}
	}

	// Check PodScheduled=False (e.g. Unschedulable due to Insufficient cpu/memory).
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			since := ""
			if !cond.LastTransitionTime.IsZero() {
				since = cond.LastTransitionTime.UTC().Format(time.RFC3339)
			} else if !pod.CreationTimestamp.IsZero() {
				since = pod.CreationTimestamp.UTC().Format(time.RFC3339)
			}
			reason := cond.Reason
			if reason == "" {
				reason = "Unschedulable"
			}
			return PodDiagnosis{
				State:        "unschedulable",
				Reason:       reason,
				Message:      truncateMsg(cond.Message, 280),
				PendingSince: since,
			}
		}
	}

	// Check init + regular container failure/waiting states.
	allCS := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	var waitingReason, waitingMsg string
	for _, cs := range allCS {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			r := cs.State.Waiting.Reason
			switch r {
			case "ImagePullBackOff", "ErrImagePull", "CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError", "InvalidImageName":
				return PodDiagnosis{
					State:   "failed",
					Reason:  r,
					Message: truncateMsg(cs.State.Waiting.Message, 280),
				}
			default:
				if waitingReason == "" {
					waitingReason = r
					waitingMsg = cs.State.Waiting.Message
				}
			}
		}
		if cs.LastTerminationState.Terminated != nil && cs.LastTerminationState.Terminated.Reason == "OOMKilled" && !cs.Ready {
			return PodDiagnosis{
				State:   "failed",
				Reason:  "OOMKilled",
				Message: truncateMsg(cs.LastTerminationState.Terminated.Message, 280),
			}
		}
	}

	if pod.Status.Phase == corev1.PodRunning {
		return PodDiagnosis{State: "running"}
	}

	since := ""
	if !pod.CreationTimestamp.IsZero() {
		since = pod.CreationTimestamp.UTC().Format(time.RFC3339)
	}
	if waitingReason == "" {
		waitingReason = "Pending"
	}
	return PodDiagnosis{
		State:        "starting",
		Reason:       waitingReason,
		Message:      truncateMsg(waitingMsg, 280),
		PendingSince: since,
	}
}

func truncateMsg(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-1] + "…"
}

var recipeGroupMap = map[string]string{
	"care":          "care",
	"care-ci":       "care",
	"care-comments": "care",
	"care-rebase":   "care",
	"care-iterate":  "care",
	"fix":           "fix",
	"fix-with-plan": "fix",
	"review":        "review",
	"plan":          "plan",
	"triage":        "triage",
	"fanout":        "fanout",
	"workflow":      "workflow",
	"agent":         "agent",
}

func overseerRecipeGroup(recipe string) string {
	if g, ok := recipeGroupMap[recipe]; ok {
		return g
	}
	if recipe == "" {
		return "task"
	}
	return recipe
}

type blockerMeta struct {
	label    string
	layer    string
	severity string
	order    int
}

var blockerCatalog = map[string]blockerMeta{
	"pod_unschedulable": {label: "Pod Unschedulable (Cluster Capacity)", layer: "infra", severity: "critical", order: 1},
	"pod_evicted":       {label: "Pod Evicted", layer: "infra", severity: "critical", order: 2},
	"pod_failed":        {label: "Pod Failed / CrashLoop / OOM", layer: "infra", severity: "critical", order: 3},
	"requires_human":    {label: "Requires Human Intervention", layer: "work", severity: "critical", order: 4},
	"task_apply_failed": {label: "Task / Apply Failed", layer: "work", severity: "critical", order: 5},
	"run_failed":        {label: "Agent Run Failed", layer: "work", severity: "warning", order: 6},
	"engine_backoff":    {label: "Engine Capacity Backoff (429/503)", layer: "fleet", severity: "critical", order: 7},
	"drain_upgrade":     {label: "Drain / Upgrade Mode", layer: "fleet", severity: "warning", order: 8},
	"capacity_full":     {label: "Worker Capacity Cap Reached", layer: "fleet", severity: "warning", order: 9},
	"sandbox_busy":      {label: "Sandbox Busy (Lease Contention)", layer: "work", severity: "warning", order: 10},
	"cooldown":          {label: "Waiting on Cooldown", layer: "work", severity: "info", order: 11},
	"pod_starting":      {label: "Pod Starting / Waiting for Node", layer: "infra", severity: "info", order: 12},
	"max_actions":       {label: "Per-Cycle Action Cap", layer: "fleet", severity: "info", order: 13},
}

func classifyBlockerReason(category, detail string) string {
	d := strings.TrimSpace(detail)
	low := strings.ToLower(d)
	switch category {
	case "pod_unschedulable":
		switch {
		case strings.Contains(low, "insufficient cpu"):
			return "Pod Unschedulable: Insufficient CPU"
		case strings.Contains(low, "insufficient memory"):
			return "Pod Unschedulable: Insufficient memory"
		case strings.Contains(low, "ephemeral-storage"):
			return "Pod Unschedulable: Insufficient ephemeral storage"
		case strings.Contains(low, "persistentvolumeclaim") || strings.Contains(low, "volume"):
			return "Pod Unschedulable: Volume / PVC binding"
		default:
			if d != "" {
				return "Pod Unschedulable: " + truncateMsg(d, 72)
			}
			return "Pod Unschedulable"
		}
	case "pod_failed":
		if d != "" {
			return "Pod failed: " + truncateMsg(d, 72)
		}
		return "Pod failed"
	case "pod_evicted":
		if d != "" {
			return "Pod evicted: " + truncateMsg(d, 72)
		}
		return "Pod evicted"
	case "requires_human":
		clean := strings.TrimPrefix(d, "requires human: ")
		if clean != "" {
			return "Requires human: " + truncateMsg(clean, 72)
		}
		return "Requires human intervention"
	case "task_apply_failed", "run_failed":
		clean := strings.TrimPrefix(d, "exit status 1: ")
		switch {
		case strings.Contains(low, "push lease"):
			return "Git push lease / branch conflict"
		case strings.Contains(low, "429") || strings.Contains(low, "503") || strings.Contains(low, "capacity") || strings.Contains(low, "quota"):
			return "Model / API capacity (429/503)"
		case strings.Contains(low, "deadline exceeded") || strings.Contains(low, "timed out") || strings.Contains(low, "timeout"):
			return "Task execution timeout"
		case strings.Contains(low, "applying the change"):
			return "Applying agent Change to GitHub failed"
		case strings.Contains(low, "not in the configured bot pool") || strings.Contains(low, "no merger account"):
			return "Bot role / pool configuration mismatch"
		default:
			if clean != "" {
				return truncateMsg(clean, 72)
			}
			return "Run failed"
		}
	case "sandbox_busy":
		return "Queued task waiting on active sandbox lease"
	case "cooldown":
		return "Holding back for cooldown window"
	case "capacity_full":
		return "Waiting for free worker concurrency slot"
	case "engine_backoff":
		return "Paused by global engine capacity backoff"
	case "drain_upgrade":
		return "Paused by Overseer drain / upgrade mode"
	case "pod_starting":
		if d != "" {
			return "Pod starting: " + truncateMsg(d, 72)
		}
		return "Pod starting"
	default:
		if d != "" {
			return truncateMsg(d, 72)
		}
		return category
	}
}

func extractOverseerConfig(ov *unstructured.Unstructured) (roles map[string][]string, botToRole map[string]string, modes OverseerModesSummary) {
	roles = map[string][]string{}
	botToRole = map[string]string{}
	if ov == nil {
		return
	}
	annotations := ov.GetAnnotations()
	if annotations["overseer.gemini.google.com/upgrade-mode"] == "true" {
		modes.UpgradeMode = true
		modes.UpgradeTimestamp = annotations["overseer.gemini.google.com/upgrade-timestamp"]
	}
	if v, ok, _ := unstructured.NestedString(ov.Object, "spec", "repo", "issueMode"); ok {
		modes.Issue = v
	}
	if v, ok, _ := unstructured.NestedString(ov.Object, "spec", "repo", "prMode"); ok {
		modes.PR = v
	}
	if v, ok, _ := unstructured.NestedString(ov.Object, "spec", "chores", "mode"); ok {
		modes.Chores = v
	}
	if v, ok, _ := unstructured.NestedStringSlice(ov.Object, "spec", "rules", "disabled"); ok && len(v) > 0 {
		modes.DisabledRules = v
	}
	if rawRoles, ok, _ := unstructured.NestedMap(ov.Object, "spec", "roles"); ok {
		for roleName, val := range rawRoles {
			roleMap, ok := val.(map[string]interface{})
			if !ok {
				continue
			}
			rawUsers, ok := roleMap["users"].([]interface{})
			if !ok {
				continue
			}
			var users []string
			for _, u := range rawUsers {
				if s, ok := u.(string); ok && s != "" {
					users = append(users, s)
					botToRole[strings.ToLower(s)] = roleName
				}
			}
			if len(users) > 0 {
				roles[roleName] = users
			}
		}
	}
	return
}

func buildWorkersGraph(
	now time.Time,
	name string,
	ov *unstructured.Unstructured,
	sandboxes []unstructured.Unstructured,
	podList []corev1.Pod,
	q *QueueResponse,
	tokens *watchTokensStatus,
	ghUsage *watchGitHubUsage,
	timeline *OverseerTimeline,
	window string,
	syncing bool,
	warnings []string,
) OverseerWorkersGraph {
	namespace := "overseer-" + name
	roles, botToRole, modes := extractOverseerConfig(ov)

	// Index Pods and Sandboxes for rich pod diagnostics.
	podsBySandbox := make(map[string]*corev1.Pod, len(podList))
	for i := range podList {
		if sb := podList[i].Labels["sandbox"]; sb != "" {
			podsBySandbox[sb] = &podList[i]
		}
	}
	sbByName := make(map[string]*unstructured.Unstructured, len(sandboxes))
	podDiagBySandbox := make(map[string]PodDiagnosis, len(sandboxes))
	for i := range sandboxes {
		sb := &sandboxes[i]
		sbByName[sb.GetName()] = sb
		podDiagBySandbox[sb.GetName()] = diagnosePod(sb, podsBySandbox[sb.GetName()])
	}

	workItems := buildOverseerWork(namespace, sandboxes, podList, q)

	// Extract dispatcher telemetry if available (newer watch daemons).
	var disp *QueueDispatcherStatus
	if q != nil {
		disp = q.Dispatcher
	}
	maxPending, maxActions := 0, 0
	drainMode := modes.UpgradeMode
	var backoffUntil time.Time
	backoffActive := false
	cycleHalted := ""
	var blockedTasks map[string]string
	var activeLeases map[string]string
	if disp != nil {
		maxPending = disp.MaxPending
		maxActions = disp.MaxActions
		if disp.DrainMode {
			drainMode = true
		}
		if disp.EngineBackoffUntil != "" {
			if parsed, err := time.Parse(time.RFC3339, disp.EngineBackoffUntil); err == nil && parsed.After(now) {
				backoffUntil = parsed
				backoffActive = true
			}
		}
		cycleHalted = disp.CycleHaltedReason
		blockedTasks = disp.BlockedTasks
		activeLeases = disp.ActiveLeases
	}

	// Pre-count live running workers and pending queue tasks so fleet-gate attribution
	// on queued items knows whether capacity is saturated.
	preActive := 0
	preQueued := 0
	criticalQueued := 0
	if q != nil {
		preQueued = len(q.Incoming)
		for _, t := range q.Incoming {
			if strings.EqualFold(t.Priority, "critical") {
				criticalQueued++
			}
		}
	}
	for _, it := range workItems {
		if it.Section == "working" {
			preActive++
		}
	}
	if q != nil && len(q.Processing) > preActive {
		preActive = len(q.Processing)
	}
	capacityFull := (cycleHalted == "max-pending") || (maxPending > 0 && preActive >= maxPending && preQueued > 0)

	workers := make([]WorkerNode, 0, len(workItems))
	capSummary := WorkerCapacitySummary{
		MaxPending:     maxPending,
		MaxActions:     maxActions,
		QueuedTasks:    preQueued,
		CriticalQueued: criticalQueued,
	}

	// Count total paused sandboxes across non-controller sandboxes.
	for sbName, diag := range podDiagBySandbox {
		if sbName == namespace {
			continue
		}
		if sb := sbByName[sbName]; sb != nil {
			sType := sb.GetLabels()["sandbox.gemini.google.com/type"]
			if sType == "" {
				sType = sb.GetLabels()["sandbox-type"]
			}
			if sType == "overseer" {
				continue
			}
		}
		if diag.State == "paused" {
			capSummary.PausedSandboxes++
		}
	}

	for _, it := range workItems {
		node := buildWorkerNode(it, podDiagBySandbox, botToRole, blockedTasks, activeLeases, drainMode, backoffActive, backoffUntil, capacityFull, cycleHalted)
		workers = append(workers, node)

		switch node.State {
		case "active":
			capSummary.ActiveWorkers++
		case "starting":
			capSummary.StartingWorkers++
		case "blocked":
			capSummary.BlockedItems++
			switch node.BlockLayer {
			case "infra":
				capSummary.InfraBlocked++
			case "work":
				capSummary.WorkBlocked++
			case "fleet":
				capSummary.FleetBlocked++
			}
			if node.BlockCategory == "pod_unschedulable" {
				capSummary.UnschedulablePods++
			}
		case "paused":
			capSummary.IdleItems++
		}
	}

	// Include unattached queued/processing chores (Number == 0, no issue/PR) that
	// buildOverseerWork skips so the graph accounts for every queue item.
	if q != nil {
		for stateName, list := range map[string][]QueueTaskItem{"processing": q.Processing, "incoming": q.Incoming} {
			for _, t := range list {
				if kind, _ := itemNumber(t.URL); kind != "" {
					continue
				}
				rec := queueRecipe(t.Recipe, t.Type)
				if rec == "" {
					rec = "agent"
				}
				wn := WorkerNode{
					ID:        "chore-" + t.FileName,
					Kind:      "chore",
					Title:     firstNonEmpty(t.Rule, t.FileName),
					HTMLURL:   t.URL,
					Recipe:    rec,
					Group:     overseerRecipeGroup(rec),
					Bot:       t.Assignee,
					Role:      botToRole[strings.ToLower(t.Assignee)],
					Engine:    "gemini",
					Priority:  t.Priority,
					Rank:      t.Rank,
					StartedAt: t.StartedAt,
					UpdatedAt: firstNonEmpty(t.StartedAt, t.EnqueuedAt, t.CreatedAt),
				}
				if stateName == "processing" {
					wn.State = "active"
					capSummary.ActiveWorkers++
				} else {
					applyQueuedBlockState(&wn, t.FileName, blockedTasks, drainMode, backoffActive, backoffUntil, capacityFull, cycleHalted)
					if wn.State == "blocked" {
						capSummary.BlockedItems++
						switch wn.BlockLayer {
						case "infra":
							capSummary.InfraBlocked++
						case "work":
							capSummary.WorkBlocked++
						case "fleet":
							capSummary.FleetBlocked++
						}
					}
				}
				workers = append(workers, wn)
			}
		}
	}

	// Build fleet-wide blockers list.
	fleetBlocks := buildFleetBlockers(modes, disp, backoffActive, backoffUntil, capacityFull, capSummary, tokens, ghUsage)

	// Aggregate blockers by category and specific normalized root cause.
	blockers, topReasons := aggregateBlockers(workers)

	// Build resource health section.
	resources := OverseerResourceHealth{
		Roles: roles,
		Modes: modes,
	}
	if tokens != nil {
		resources.GeminiKeys = &GeminiKeysSummary{
			Total:         tokens.Total,
			Active:        tokens.Active,
			QuotaExceeded: tokens.QuotaExceeded,
			Suspended:     tokens.Suspended,
		}
	}
	if ghUsage != nil {
		resources.GitHubLimits = summarizeGitHubLimits(ghUsage)
	}

	// Timeline: prefer watch daemon's journal timeline, else synthesize fallback.
	var tl OverseerTimeline
	if timeline != nil && len(timeline.Points) > 0 {
		tl = *timeline
		if tl.MaxPending == 0 {
			tl.MaxPending = maxPending
		}
	} else {
		tl = synthesizeFallbackTimeline(now, window, maxPending, workItems, q)
	}

	// Sort workers deterministically: blocked first, then active, starting, queued, paused.
	stateOrder := map[string]int{"blocked": 0, "active": 1, "starting": 2, "queued": 3, "paused": 4}
	sort.SliceStable(workers, func(i, j int) bool {
		si, sj := stateOrder[workers[i].State], stateOrder[workers[j].State]
		if si != sj {
			return si < sj
		}
		if workers[i].Rank != workers[j].Rank && (workers[i].Rank > 0 || workers[j].Rank > 0) {
			if workers[i].Rank == 0 {
				return false
			}
			if workers[j].Rank == 0 {
				return true
			}
			return workers[i].Rank < workers[j].Rank
		}
		if workers[i].UpdatedAt != workers[j].UpdatedAt {
			return workers[i].UpdatedAt > workers[j].UpdatedAt
		}
		return workers[i].ID < workers[j].ID
	})

	var recentDrops []QueueDropItem
	var rulesSummary *QueueRules
	if q != nil {
		if len(q.Drops) > 0 {
			limit := min(len(q.Drops), 12)
			recentDrops = append([]QueueDropItem(nil), q.Drops[:limit]...)
		}
		rulesSummary = q.Rules
	}

	return OverseerWorkersGraph{
		Overseer:      name,
		GeneratedAt:   now.Format(time.RFC3339),
		DaemonSyncing: syncing,
		Warnings:      warnings,
		Capacity:      capSummary,
		FleetBlocks:   fleetBlocks,
		Resources:     resources,
		Workers:       workers,
		Blockers:      blockers,
		TopReasons:    topReasons,
		RecentDrops:   recentDrops,
		Timeline:      tl,
		Rules:         rulesSummary,
	}
}

func buildWorkerNode(
	it OverseerWorkItem,
	podDiagBySandbox map[string]PodDiagnosis,
	botToRole map[string]string,
	blockedTasks map[string]string,
	activeLeases map[string]string,
	drainMode bool,
	backoffActive bool,
	backoffUntil time.Time,
	capacityFull bool,
	cycleHalted string,
) WorkerNode {
	node := WorkerNode{
		ID:        it.Key,
		Kind:      it.Kind,
		Number:    it.Number,
		PR:        it.PR,
		Title:     it.Title,
		HTMLURL:   it.HTMLURL,
		PRURL:     it.PRURL,
		UpdatedAt: it.UpdatedAt,
	}
	if it.Cooldown != nil {
		node.CooldownUntil = it.Cooldown.Until
	}

	// Pick primary sandbox (prefer troubled -> running -> starting -> first).
	var primarySB *OverseerWorkSandbox
	var primaryDiag PodDiagnosis
	sbPriority := func(sb OverseerWorkSandbox, d PodDiagnosis) int {
		if sb.RequiresHuman != "" {
			return 0
		}
		switch d.State {
		case "unschedulable", "evicted", "failed":
			return 1
		case "running":
			return 2
		case "starting":
			return 3
		default:
			return 4
		}
	}
	bestPrio := 99
	for i := range it.Sandboxes {
		sb := it.Sandboxes[i]
		diag := podDiagBySandbox[sb.Name]
		if diag.State == "" {
			diag.State = sb.Pod
		}
		p := sbPriority(sb, diag)
		if p < bestPrio {
			bestPrio = p
			sbCopy := sb
			primarySB = &sbCopy
			primaryDiag = diag
		}
	}

	if primarySB != nil {
		node.Sandbox = primarySB.Name
		node.Bot = primarySB.User
		node.Engine = primarySB.Engine
		node.PodState = primaryDiag.State
		node.PodReason = primaryDiag.Reason
		node.PodMessage = primaryDiag.Message
		node.PendingSince = primaryDiag.PendingSince
	}

	// Determine active/latest recipe, session task, and timestamps.
	var activeSession, failedSession, latestSession *int
	for i := range it.Sessions {
		s := &it.Sessions[i]
		if latestSession == nil {
			idx := i
			latestSession = &idx
		}
		if s.Status == "running" && activeSession == nil {
			idx := i
			activeSession = &idx
		}
		if s.Status == "failed" && failedSession == nil {
			idx := i
			failedSession = &idx
		}
	}

	var processingQ, incomingQ *OverseerQueuedTask
	for i := range it.Queued {
		qt := &it.Queued[i]
		if qt.State == "processing" && processingQ == nil {
			processingQ = qt
		}
		if qt.State == "incoming" && incomingQ == nil {
			incomingQ = qt
		}
	}

	switch {
	case activeSession != nil:
		s := it.Sessions[*activeSession]
		node.Recipe = s.Recipe
		node.Task = s.Task
		node.StartedAt = s.StartedAt
		if s.Sandbox != "" {
			node.Sandbox = s.Sandbox
		}
		if s.Engine != "" {
			node.Engine = s.Engine
		}
	case processingQ != nil:
		node.Recipe = firstNonEmpty(processingQ.Recipe, processingQ.Type)
		node.Priority = processingQ.Priority
		if node.Bot == "" {
			node.Bot = processingQ.Assignee
		}
		if node.UpdatedAt == "" {
			node.UpdatedAt = processingQ.EnqueuedAt
		}
	case incomingQ != nil:
		node.Recipe = firstNonEmpty(incomingQ.Recipe, incomingQ.Type)
		node.Priority = incomingQ.Priority
		node.Rank = incomingQ.Rank
		if node.Bot == "" {
			node.Bot = incomingQ.Assignee
		}
		if node.UpdatedAt == "" {
			node.UpdatedAt = incomingQ.EnqueuedAt
		}
	case failedSession != nil:
		s := it.Sessions[*failedSession]
		node.Recipe = s.Recipe
		node.Task = s.Task
		node.StartedAt = s.StartedAt
		if s.Sandbox != "" {
			node.Sandbox = s.Sandbox
		}
		if s.Engine != "" {
			node.Engine = s.Engine
		}
	case it.Failure != nil:
		node.Recipe = firstNonEmpty(it.Failure.Recipe, it.Failure.Type)
		if node.UpdatedAt == "" {
			node.UpdatedAt = it.Failure.At
		}
	case latestSession != nil:
		s := it.Sessions[*latestSession]
		node.Recipe = s.Recipe
		node.Task = s.Task
		node.StartedAt = s.StartedAt
		if s.Engine != "" {
			node.Engine = s.Engine
		}
	case it.Workflow:
		node.Recipe = "workflow"
	default:
		node.Recipe = "task"
	}

	if node.Recipe == "" {
		node.Recipe = "task"
	}
	node.Group = overseerRecipeGroup(node.Recipe)
	if node.Engine == "" {
		node.Engine = "gemini"
	}
	if node.Bot != "" {
		node.Role = botToRole[strings.ToLower(node.Bot)]
	}
	if node.Title == "" {
		switch node.Kind {
		case "agent":
			node.Title = node.Sandbox
		case "pr":
			node.Title = fmt.Sprintf("PR #%d", node.Number)
		default:
			node.Title = fmt.Sprintf("Issue #%d", node.Number)
		}
	}

	// Classify live state & blocker category in strict root-cause priority order.
	// 1. Infrastructure pod failures & scheduling blocks
	if primarySB != nil {
		switch primaryDiag.State {
		case "unschedulable":
			node.State = "blocked"
			node.BlockCategory = "pod_unschedulable"
			node.BlockLayer = "infra"
			node.BlockDetail = firstNonEmpty(primaryDiag.Message, primaryDiag.Reason, "Pod cannot be scheduled")
			return node
		case "evicted":
			node.State = "blocked"
			node.BlockCategory = "pod_evicted"
			node.BlockLayer = "infra"
			node.BlockDetail = firstNonEmpty(primaryDiag.Message, primarySB.Name+"'s pod evicted")
			return node
		case "failed":
			node.State = "blocked"
			node.BlockCategory = "pod_failed"
			node.BlockLayer = "infra"
			node.BlockDetail = firstNonEmpty(primaryDiag.Reason+": "+primaryDiag.Message, primaryDiag.Reason, primarySB.Name+"'s pod failed")
			return node
		}
	}

	// 2. Requires human stop mark
	for _, sb := range it.Sandboxes {
		if sb.RequiresHuman != "" {
			node.State = "blocked"
			node.RequiresHuman = true
			node.Sandbox = sb.Name
			node.BlockCategory = "requires_human"
			node.BlockLayer = "work"
			node.BlockDetail = sb.RequiresHuman
			return node
		}
	}

	// 3. Watch-recorded task/apply failure (unless already re-queued/running)
	if f := it.Failure; f != nil && !slices.ContainsFunc(it.Queued, func(qt OverseerQueuedTask) bool { return qt.Type == f.Type }) {
		node.State = "blocked"
		node.BlockCategory = "task_apply_failed"
		node.BlockLayer = "work"
		node.BlockDetail = firstNonEmpty(f.Error, firstNonEmpty(f.Recipe, f.Type)+" failed")
		return node
	}

	// 4. Latest run of any recipe failed (unless currently working or re-queued)
	if it.Section == "attention" && failedSession != nil {
		node.State = "blocked"
		node.BlockCategory = "run_failed"
		node.BlockLayer = "work"
		node.BlockDetail = firstNonEmpty(it.Reason, it.Sessions[*failedSession].Recipe+" failed")
		return node
	}

	// 5. Actively running or starting pod
	if activeSession != nil || processingQ != nil {
		if primarySB != nil && primaryDiag.State == "starting" {
			node.State = "starting"
			node.BlockCategory = "pod_starting"
			node.BlockLayer = "infra"
			node.BlockDetail = firstNonEmpty(primaryDiag.Reason, "Pod starting")
			return node
		}
		node.State = "active"
		return node
	}

	// 6. Incoming queued task (check sandbox busy, drain, backoff, capacity cap)
	if incomingQ != nil {
		// Check if the row's own sandbox already holds an active lease.
		if node.Sandbox != "" && activeLeases != nil {
			if holder, ok := activeLeases[node.Sandbox]; ok && holder != "" && holder != incomingQ.FileName {
				node.State = "blocked"
				node.BlockCategory = "sandbox_busy"
				node.BlockLayer = "work"
				node.BlockDetail = fmt.Sprintf("Sandbox %s leased by %s", node.Sandbox, holder)
				return node
			}
		}
		applyQueuedBlockState(&node, incomingQ.FileName, blockedTasks, drainMode, backoffActive, backoffUntil, capacityFull, cycleHalted)
		return node
	}

	// 7. Cooldown holdback
	if it.Cooldown != nil {
		node.State = "blocked"
		node.BlockCategory = "cooldown"
		node.BlockLayer = "work"
		what := "fix"
		if it.Cooldown.Workflow != "" {
			what = "workflow " + it.Cooldown.Workflow
		}
		node.BlockDetail = fmt.Sprintf("%s cooldown until %s", what, it.Cooldown.Until)
		return node
	}

	// 8. Resting / paused
	node.State = "paused"
	return node
}

func applyQueuedBlockState(
	node *WorkerNode,
	fileName string,
	blockedTasks map[string]string,
	drainMode bool,
	backoffActive bool,
	backoffUntil time.Time,
	capacityFull bool,
	cycleHalted string,
) {
	if skip := blockedTasks[fileName]; skip != "" {
		switch {
		case strings.HasPrefix(skip, "sandbox-busy:"):
			node.State = "blocked"
			node.BlockCategory = "sandbox_busy"
			node.BlockLayer = "work"
			node.BlockDetail = fmt.Sprintf("Sandbox %s busy with another task", strings.TrimPrefix(skip, "sandbox-busy:"))
			return
		case strings.HasPrefix(skip, "pod-busy:"):
			node.State = "blocked"
			node.BlockCategory = "sandbox_busy"
			node.BlockLayer = "work"
			node.BlockDetail = fmt.Sprintf("Pod %s currently running another task", strings.TrimPrefix(skip, "pod-busy:"))
			return
		}
	}
	if drainMode {
		node.State = "blocked"
		node.BlockCategory = "drain_upgrade"
		node.BlockLayer = "fleet"
		node.BlockDetail = "Overseer is draining / in upgrade mode"
		return
	}
	if backoffActive {
		node.State = "blocked"
		node.BlockCategory = "engine_backoff"
		node.BlockLayer = "fleet"
		node.BlockDetail = fmt.Sprintf("Engine capacity backoff until %s", backoffUntil.UTC().Format(time.TimeOnly)+" UTC")
		return
	}
	if capacityFull {
		node.State = "blocked"
		node.BlockCategory = "capacity_full"
		node.BlockLayer = "fleet"
		node.BlockDetail = "Max concurrent worker slots reached"
		return
	}
	if cycleHalted == "max-actions" {
		node.State = "queued"
		node.BlockCategory = "max_actions"
		node.BlockLayer = "fleet"
		node.BlockDetail = "Deferred by per-cycle max-actions cap"
		return
	}
	node.State = "queued"
}

func buildFleetBlockers(
	modes OverseerModesSummary,
	disp *QueueDispatcherStatus,
	backoffActive bool,
	backoffUntil time.Time,
	capacityFull bool,
	capSummary WorkerCapacitySummary,
	tokens *watchTokensStatus,
	ghUsage *watchGitHubUsage,
) []FleetBlocker {
	blocks := make([]FleetBlocker, 0)
	if modes.UpgradeMode || (disp != nil && disp.DrainMode) {
		detail := "Dispatcher will not claim new tasks until drain / upgrade mode clears."
		if modes.UpgradeTimestamp != "" {
			detail = fmt.Sprintf("Upgrade mode active since %s; draining in-flight tasks.", modes.UpgradeTimestamp)
		}
		blocks = append(blocks, FleetBlocker{
			ID:            "drain-upgrade",
			Category:      "drain_upgrade",
			Severity:      "critical",
			Title:         "Overseer Drain / Upgrade Mode Active",
			Detail:        detail,
			AffectedCount: capSummary.QueuedTasks,
		})
	}
	if backoffActive {
		blocks = append(blocks, FleetBlocker{
			ID:            "engine-backoff",
			Category:      "engine_backoff",
			Severity:      "critical",
			Title:         "Engine Capacity Backoff Active",
			Detail:        fmt.Sprintf("Model returned 429/503 capacity error; new tasks paused until %s UTC.", backoffUntil.UTC().Format(time.TimeOnly)),
			Until:         backoffUntil.UTC().Format(time.RFC3339),
			AffectedCount: capSummary.QueuedTasks,
		})
	}
	if capacityFull {
		blocks = append(blocks, FleetBlocker{
			ID:            "capacity-full",
			Category:      "capacity_full",
			Severity:      "warning",
			Title:         fmt.Sprintf("Worker Concurrency Cap Reached (%d / %d)", capSummary.ActiveWorkers, capSummary.MaxPending),
			Detail:        fmt.Sprintf("%d queued task(s) waiting for an active worker slot to free up.", capSummary.QueuedTasks),
			AffectedCount: capSummary.QueuedTasks,
		})
	}
	if tokens != nil && tokens.Total > 0 {
		if tokens.Active == 0 {
			blocks = append(blocks, FleetBlocker{
				ID:       "gemini-keys-exhausted",
				Category: "gemini_keys_exhausted",
				Severity: "critical",
				Title:    fmt.Sprintf("No Active Gemini API Keys (0 / %d)", tokens.Total),
				Detail:   fmt.Sprintf("%d quota-exceeded, %d suspended.", tokens.QuotaExceeded, tokens.Suspended),
			})
		} else if tokens.QuotaExceeded+tokens.Suspended > 0 {
			blocks = append(blocks, FleetBlocker{
				ID:       "gemini-keys-degraded",
				Category: "gemini_keys_exhausted",
				Severity: "warning",
				Title:    fmt.Sprintf("Gemini Key Pool Degraded (%d / %d active)", tokens.Active, tokens.Total),
				Detail:   fmt.Sprintf("%d quota-exceeded, %d suspended.", tokens.QuotaExceeded, tokens.Suspended),
			})
		}
	}
	if ghUsage != nil {
		for _, rl := range summarizeGitHubLimits(ghUsage) {
			if rl.Limit <= 0 {
				continue
			}
			if rl.Remaining == 0 {
				blocks = append(blocks, FleetBlocker{
					ID:       fmt.Sprintf("github-rl-%s-%s", rl.Token, rl.Resource),
					Category: "github_rate_limit",
					Severity: "critical",
					Title:    fmt.Sprintf("GitHub %s Rate Limit Exhausted (%s)", rl.Resource, rl.Token),
					Detail:   fmt.Sprintf("0 / %d remaining; resets at %s.", rl.Limit, rl.Reset),
					Until:    rl.Reset,
				})
			} else if rl.Remaining*10 < rl.Limit {
				blocks = append(blocks, FleetBlocker{
					ID:       fmt.Sprintf("github-rl-%s-%s", rl.Token, rl.Resource),
					Category: "github_rate_limit",
					Severity: "warning",
					Title:    fmt.Sprintf("GitHub %s Rate Limit Low (%s: %d / %d)", rl.Resource, rl.Token, rl.Remaining, rl.Limit),
					Detail:   fmt.Sprintf("Less than 10%% quota left; resets at %s.", rl.Reset),
					Until:    rl.Reset,
				})
			}
		}
	}
	var disabledParts []string
	if modes.Issue != "" && modes.Issue != "enabled" {
		disabledParts = append(disabledParts, "issues="+modes.Issue)
	}
	if modes.PR != "" && modes.PR != "enabled" {
		disabledParts = append(disabledParts, "prs="+modes.PR)
	}
	if modes.Chores != "" && modes.Chores != "enabled" {
		disabledParts = append(disabledParts, "chores="+modes.Chores)
	}
	if len(modes.DisabledRules) > 0 {
		disabledParts = append(disabledParts, "disabled rules: "+strings.Join(modes.DisabledRules, ", "))
	}
	if len(disabledParts) > 0 {
		blocks = append(blocks, FleetBlocker{
			ID:       "modes-restricted",
			Category: "mode_disabled",
			Severity: "info",
			Title:    "Watch Scope Restricted",
			Detail:   strings.Join(disabledParts, " · "),
		})
	}
	return blocks
}

func summarizeGitHubLimits(gh *watchGitHubUsage) []GitHubRateLimitItem {
	if gh == nil {
		return nil
	}
	chargedByTok := map[string]int{}
	err403ByTok := map[string]int{}
	for _, t := range gh.Tokens {
		chargedByTok[t.Name] = t.Charged
		err403ByTok[t.Name] = t.Statuses[403]
	}
	var out []GitHubRateLimitItem
	for tok, resources := range gh.RateLimits {
		for resName, rl := range resources {
			if resName != "core" && resName != "graphql" {
				continue
			}
			item := GitHubRateLimitItem{
				Token:     tok,
				Resource:  resName,
				Limit:     rl.Limit,
				Remaining: rl.Remaining,
				Used:      rl.Used,
				Charged:   chargedByTok[tok],
				Errors403: err403ByTok[tok],
			}
			if !rl.Reset.IsZero() {
				item.Reset = rl.Reset.UTC().Format(time.RFC3339)
			}
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		// Lowest remaining ratio first so pressured tokens surface at top.
		ri := float64(out[i].Remaining) / float64(max(out[i].Limit, 1))
		rj := float64(out[j].Remaining) / float64(max(out[j].Limit, 1))
		if ri != rj {
			return ri < rj
		}
		if out[i].Token != out[j].Token {
			return out[i].Token < out[j].Token
		}
		return out[i].Resource < out[j].Resource
	})
	return out
}

func aggregateBlockers(workers []WorkerNode) ([]BlockerBucket, []BlockerReasonSummary) {
	byCat := map[string]*BlockerBucket{}
	seenSamples := map[string]map[string]bool{}
	byReason := map[string]*BlockerReasonSummary{}

	for _, w := range workers {
		if w.BlockCategory == "" {
			continue
		}
		meta, ok := blockerCatalog[w.BlockCategory]
		if !ok {
			meta = blockerMeta{label: w.BlockCategory, layer: firstNonEmpty(w.BlockLayer, "work"), severity: "warning", order: 99}
		}
		b := byCat[w.BlockCategory]
		if b == nil {
			b = &BlockerBucket{
				Category: w.BlockCategory,
				Label:    meta.label,
				Layer:    meta.layer,
				Severity: meta.severity,
			}
			byCat[w.BlockCategory] = b
			seenSamples[w.BlockCategory] = map[string]bool{}
		}
		b.Count++
		b.ItemIDs = append(b.ItemIDs, w.ID)
		if w.BlockDetail != "" && len(b.SampleReasons) < 5 && !seenSamples[w.BlockCategory][w.BlockDetail] {
			seenSamples[w.BlockCategory][w.BlockDetail] = true
			b.SampleReasons = append(b.SampleReasons, w.BlockDetail)
		}

		// Only include actual blocked items (not routine pod_starting) in top reasons.
		if w.State == "blocked" {
			reasonText := classifyBlockerReason(w.BlockCategory, w.BlockDetail)
			rk := w.BlockCategory + "\x00" + reasonText
			rs := byReason[rk]
			if rs == nil {
				rs = &BlockerReasonSummary{
					Category: w.BlockCategory,
					Layer:    meta.layer,
					Severity: meta.severity,
					Reason:   reasonText,
				}
				byReason[rk] = rs
			}
			rs.Count++
			rs.ItemIDs = append(rs.ItemIDs, w.ID)
		}
	}

	buckets := make([]BlockerBucket, 0, len(byCat))
	for _, b := range byCat {
		buckets = append(buckets, *b)
	}
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].Count != buckets[j].Count {
			return buckets[i].Count > buckets[j].Count
		}
		return blockerCatalog[buckets[i].Category].order < blockerCatalog[buckets[j].Category].order
	})

	reasons := make([]BlockerReasonSummary, 0, len(byReason))
	for _, r := range byReason {
		reasons = append(reasons, *r)
	}
	sort.Slice(reasons, func(i, j int) bool {
		if reasons[i].Count != reasons[j].Count {
			return reasons[i].Count > reasons[j].Count
		}
		return reasons[i].Reason < reasons[j].Reason
	})
	if len(reasons) > 10 {
		reasons = reasons[:10]
	}
	return buckets, reasons
}

// synthesizeFallbackTimeline builds a best-effort timeline from recorded sandbox
// sessions and recent queue processed/drop items when the watch daemon does not
// yet expose GET /api/v1/timeline.
func synthesizeFallbackTimeline(now time.Time, window string, maxPending int, workItems []OverseerWorkItem, q *QueueResponse) OverseerTimeline {
	spec, ok := workersGraphWindows[window]
	if !ok {
		window = "24h"
		spec = workersGraphWindows[window]
	}
	numBuckets := int(spec.window / spec.bucket)
	endAligned := now.UTC().Truncate(spec.bucket).Add(spec.bucket)
	startAligned := endAligned.Add(-time.Duration(numBuckets) * spec.bucket)

	points := make([]OverseerTimelinePoint, numBuckets)
	for i := 0; i < numBuckets; i++ {
		points[i] = OverseerTimelinePoint{
			Time: startAligned.Add(time.Duration(i) * spec.bucket).Format(time.RFC3339),
		}
	}
	idxOf := func(t time.Time) int {
		if t.Before(startAligned) || !t.Before(endAligned) {
			return -1
		}
		idx := int(t.Sub(startAligned) / spec.bucket)
		if idx < 0 || idx >= numBuckets {
			return -1
		}
		return idx
	}

	// Count sessions into buckets.
	for _, it := range workItems {
		for _, s := range it.Sessions {
			st, err := time.Parse(time.RFC3339, s.StartedAt)
			if err != nil {
				continue
			}
			en := now
			if s.EndedAt != "" {
				if parsed, err := time.Parse(time.RFC3339, s.EndedAt); err == nil {
					en = parsed
				}
			}
			if en.Before(startAligned) || !st.Before(endAligned) {
				continue
			}
			if idx := idxOf(en); idx >= 0 {
				switch s.Status {
				case "done":
					points[idx].Completed++
				case "failed":
					points[idx].Failed++
				}
			}
			for i := 0; i < numBuckets; i++ {
				bStart := startAligned.Add(time.Duration(i) * spec.bucket)
				bEnd := bStart.Add(spec.bucket)
				if !en.Before(bStart) && st.Before(bEnd) {
					points[i].Active++
				}
			}
		}
	}
	if q != nil {
		for _, d := range q.Drops {
			if dt, err := time.Parse(time.RFC3339, d.At); err == nil {
				if idx := idxOf(dt); idx >= 0 {
					points[idx].Dropped++
				}
			}
		}
		if idx := idxOf(now); idx >= 0 {
			points[idx].Queued = len(q.Incoming)
		}
	}

	return OverseerTimeline{
		Window:        window,
		BucketSeconds: int(spec.bucket.Seconds()),
		MaxPending:    maxPending,
		Source:        "sessions-fallback",
		Points:        points,
	}
}
