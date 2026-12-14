package dispatcher

import (
	"sync"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
)

// statusTracker records the latest dispatch cycle outcome and builds live
// api.DispatcherStatus snapshots without leaking stale halt reasons after a
// backoff expires, drain mode clears, or worker slots free up.
type statusTracker struct {
	mu                sync.RWMutex
	lastDispatchAt    time.Time
	cycleHaltedReason string
	cycleActiveCount  int
	cycleProcessing   int
	lastRunningCount  int
	blockedTasks      map[string]string
}

func newStatusTracker() *statusTracker {
	return &statusTracker{}
}

func (s *statusTracker) recordCycle(now time.Time, haltedReason string, blocked map[string]string, activeCount, processingCount, runningCount int, countedRunning bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastDispatchAt = now
	s.cycleHaltedReason = haltedReason
	s.cycleActiveCount = activeCount
	s.cycleProcessing = processingCount
	if countedRunning {
		s.lastRunningCount = runningCount
	}
	if len(blocked) > 0 {
		copied := make(map[string]string, len(blocked))
		for k, v := range blocked {
			copied[k] = v
		}
		s.blockedTasks = copied
	} else {
		s.blockedTasks = nil
	}
}

func (s *statusTracker) lastKnownRunningCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastRunningCount
}

func (s *statusTracker) snapshot(
	now time.Time,
	maxPending, maxActions int,
	drainMode bool,
	backoffUntil time.Time,
	backoffStep time.Duration,
	activeLeases map[string]string,
	liveProcessing, pendingCount int,
) api.DispatcherStatus {
	st := api.DispatcherStatus{
		MaxPending:   maxPending,
		MaxActions:   maxActions,
		DrainMode:    drainMode,
		ActiveLeases: activeLeases,
	}

	backoffActive := now.Before(backoffUntil)
	if backoffActive {
		st.EngineBackoffUntil = backoffUntil.UTC().Format(time.RFC3339)
		st.EngineBackoffStepSeconds = int(backoffStep.Seconds())
	}

	s.mu.RLock()
	lastAt := s.lastDispatchAt
	halted := s.cycleHaltedReason
	cycleActive := s.cycleActiveCount
	cycleProc := s.cycleProcessing
	var blocked map[string]string
	if len(s.blockedTasks) > 0 {
		blocked = make(map[string]string, len(s.blockedTasks))
		for k, v := range s.blockedTasks {
			blocked[k] = v
		}
	}
	s.mu.RUnlock()

	if !lastAt.IsZero() {
		st.LastDispatchAt = lastAt.UTC().Format(time.RFC3339)
	}
	estimatedActive := estimateLiveActive(cycleActive, cycleProc, liveProcessing, len(activeLeases))
	st.CycleHaltedReason = resolveLiveHaltedReason(halted, drainMode, backoffActive, maxPending, estimatedActive, pendingCount)
	st.BlockedTasks = blocked
	return st
}

// estimateLiveActive adjusts the cycle's observed active count downward when
// watch-tracked processing tasks have completed since the last dispatch cycle,
// while preserving out-of-band running sandbox counts observed on that cycle.
func estimateLiveActive(cycleActive, cycleProcessing, liveProcessing, liveLeases int) int {
	estimated := cycleActive
	if liveProcessing < cycleProcessing {
		estimated -= (cycleProcessing - liveProcessing)
	}
	return max(0, max(estimated, max(liveProcessing, liveLeases)))
}

// resolveLiveHaltedReason suppresses halt reasons recorded on the last cycle
// once the underlying gate has already cleared (e.g. backoff expired, drain
// mode disabled, queue drained, or worker slots freed before the next tick).
func resolveLiveHaltedReason(halted string, drainMode, backoffActive bool, maxPending, activeCount, pendingCount int) string {
	switch halted {
	case "engine-backoff":
		if !backoffActive {
			return ""
		}
	case "drain-mode":
		if !drainMode {
			return ""
		}
	case "max-pending":
		if pendingCount == 0 || (maxPending > 0 && activeCount < maxPending) {
			return ""
		}
	case "max-actions":
		if pendingCount == 0 {
			return ""
		}
	}
	return halted
}
