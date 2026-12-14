package api

// DispatcherStatus describes the watch dispatcher's live capacity, gates,
// active sandbox leases, and why queued tasks were held back on the last cycle.
type DispatcherStatus struct {
	MaxPending               int               `json:"maxPending"`
	MaxActions               int               `json:"maxActions"`
	DrainMode                bool              `json:"drainMode"`
	EngineBackoffUntil       string            `json:"engineBackoffUntil,omitempty"`
	EngineBackoffStepSeconds int               `json:"engineBackoffStepSeconds,omitempty"`
	LastDispatchAt           string            `json:"lastDispatchAt,omitempty"`
	CycleHaltedReason        string            `json:"cycleHaltedReason,omitempty"`
	ActiveLeases             map[string]string `json:"activeLeases,omitempty"`
	// BlockedTasks maps incoming task filenames to the reason they were skipped
	// on the last dispatch cycle (e.g. "sandbox-busy:fix-kcc-123",
	// "pod-busy:fix-kcc-123", "max-pending", "engine-backoff", "drain-mode",
	// "max-actions").
	BlockedTasks map[string]string `json:"blockedTasks,omitempty"`
}

// TimelinePoint is one time bucket in GET /api/v1/timeline.
type TimelinePoint struct {
	Time              string `json:"t"`
	ActivePeak        int    `json:"active"`
	QueuedPeak        int    `json:"queued,omitempty"`
	Completed         int    `json:"completed"`
	Failed            int    `json:"failed"`
	EngineUnavailable int    `json:"engineUnavailable"`
	Dropped           int    `json:"dropped"`
}

// WorkerTimeline is served by GET /api/v1/timeline.
type WorkerTimeline struct {
	Window        string          `json:"window"`
	BucketSeconds int             `json:"bucketSeconds"`
	MaxPending    int             `json:"maxPending,omitempty"`
	Source        string          `json:"source"`
	Points        []TimelinePoint `json:"points"`
}
