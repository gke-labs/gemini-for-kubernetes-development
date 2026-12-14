package api

import "time"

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
	Source        string                  `json:"source"` // "journal", "memory", or "sessions-fallback"
	Points        []OverseerTimelinePoint `json:"points"`
}

// PodDiagnosis is the enriched K8s Pod status extracted by podDiagnoser.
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

type workersGraphWindowSpec struct {
	window time.Duration
	bucket time.Duration
}

// lookupWorkersGraphWindow validates the window query parameter against the
// strict allow-list for workers-graph endpoints.
func lookupWorkersGraphWindow(key string) (workersGraphWindowSpec, bool) {
	switch key {
	case "6h":
		return workersGraphWindowSpec{window: 6 * time.Hour, bucket: 15 * time.Minute}, true
	case "24h":
		return workersGraphWindowSpec{window: 24 * time.Hour, bucket: time.Hour}, true
	case "7d":
		return workersGraphWindowSpec{window: 7 * 24 * time.Hour, bucket: 6 * time.Hour}, true
	default:
		return workersGraphWindowSpec{}, false
	}
}
