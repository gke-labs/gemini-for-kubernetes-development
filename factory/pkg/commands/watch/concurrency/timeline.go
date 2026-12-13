package concurrency

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
)

const (
	// maxDepthSamples retains roughly 24h of 1-minute samples (or ~12h at 30s
	// dispatch intervals) in memory without unbounded growth.
	maxDepthSamples = 1440
)

type depthSample struct {
	At     time.Time
	Active int
	Queued int
}

// RecordDepthSnapshot appends a live active/queued worker depth observation to
// the bounded in-memory sample buffer used by BuildTimeline.
func (m *TaskQueueManager) RecordDepthSnapshot(active, queued int, at time.Time) {
	if m == nil {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	m.depthMu.Lock()
	defer m.depthMu.Unlock()
	m.depthSamples = append(m.depthSamples, depthSample{
		At:     at.UTC(),
		Active: max(0, active),
		Queued: max(0, queued),
	})
	if len(m.depthSamples) > maxDepthSamples {
		m.depthSamples = m.depthSamples[len(m.depthSamples)-maxDepthSamples:]
	}
}

type taskInterval struct {
	start time.Time
	end   time.Time
}

// BuildTimeline aggregates historical worker concurrency, completions,
// failures, engine-unavailable outages, and drops across [now-window, now]
// into fixed-width buckets. Historical intervals come from journal.jsonl and
// are combined with currently processing tasks and in-memory depth snapshots.
func (m *TaskQueueManager) BuildTimeline(now time.Time, windowLabel string, window, bucket time.Duration, maxPending int) api.WorkerTimeline {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if bucket <= 0 {
		bucket = time.Hour
	}
	if window <= 0 || window < bucket {
		window = 24 * time.Hour
	}

	numBuckets := int(window / bucket)
	if numBuckets < 1 {
		numBuckets = 1
	}
	// Align end to the next bucket boundary containing now so the rightmost
	// bucket always covers up to "now".
	endAligned := now.Truncate(bucket).Add(bucket)
	startAligned := endAligned.Add(-time.Duration(numBuckets) * bucket)

	points := make([]api.TimelinePoint, numBuckets)
	for i := 0; i < numBuckets; i++ {
		points[i] = api.TimelinePoint{
			Time: startAligned.Add(time.Duration(i) * bucket).Format(time.RFC3339),
		}
	}

	bucketIndex := func(t time.Time) int {
		if t.Before(startAligned) || !t.Before(endAligned) {
			return -1
		}
		idx := int(t.Sub(startAligned) / bucket)
		if idx < 0 || idx >= numBuckets {
			return -1
		}
		return idx
	}

	var intervals []taskInterval

	// 1. Stream journal.jsonl for ended & dropped task events.
	if m != nil && m.queueDir != "" {
		journalPath := filepath.Join(m.queueDir, "journal.jsonl")
		if f, err := os.Open(journalPath); err == nil {
			defer f.Close()
			scanner := bufio.NewScanner(f)
			scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
			for scanner.Scan() {
				var je api.JournalEvent
				if json.Unmarshal(scanner.Bytes(), &je) != nil {
					continue
				}
				ts := je.Timestamp.UTC()
				if !je.CompletedAt.IsZero() {
					ts = je.CompletedAt.UTC()
				}
				if ts.IsZero() {
					continue
				}

				switch je.Event {
				case string(api.StatusCompleted):
					if idx := bucketIndex(ts); idx >= 0 {
						points[idx].Completed++
					}
					ivStart := je.StartedAt.UTC()
					if ivStart.IsZero() {
						if je.DurationSecond > 0 {
							ivStart = ts.Add(-time.Duration(je.DurationSecond * float64(time.Second)))
						} else {
							ivStart = ts
						}
					}
					if !ts.Before(startAligned) && ivStart.Before(endAligned) {
						if ivStart.After(ts) {
							ivStart = ts
						}
						intervals = append(intervals, taskInterval{start: ivStart, end: ts})
					}
				case string(api.StatusFailed):
					if idx := bucketIndex(ts); idx >= 0 {
						if je.EngineUnavailable {
							points[idx].EngineUnavailable++
						} else {
							points[idx].Failed++
						}
					}
					ivStart := je.StartedAt.UTC()
					if ivStart.IsZero() {
						if je.DurationSecond > 0 {
							ivStart = ts.Add(-time.Duration(je.DurationSecond * float64(time.Second)))
						} else {
							ivStart = ts
						}
					}
					if !ts.Before(startAligned) && ivStart.Before(endAligned) {
						if ivStart.After(ts) {
							ivStart = ts
						}
						intervals = append(intervals, taskInterval{start: ivStart, end: ts})
					}
				case "Dropped":
					if idx := bucketIndex(ts); idx >= 0 {
						points[idx].Dropped++
					}
				}
			}
		}
	}

	// 2. Overlay currently in-flight processing tasks up to now, and capture live
	// queue depth for the rightmost bucket.
	if m != nil {
		m.mu.RLock()
		currentPending := m.incoming.Len()
		currentProcessing := len(m.processing)
		for _, t := range m.processing {
			ivStart := t.StartedAt.UTC()
			if ivStart.IsZero() {
				ivStart = t.EnqueuedAt.UTC()
			}
			if ivStart.IsZero() {
				ivStart = now
			}
			if ivStart.After(now) {
				ivStart = now
			}
			if !now.Before(startAligned) && ivStart.Before(endAligned) {
				intervals = append(intervals, taskInterval{start: ivStart, end: now})
			}
		}
		m.mu.RUnlock()

		if idx := bucketIndex(now); idx >= 0 {
			if currentProcessing > points[idx].ActivePeak {
				points[idx].ActivePeak = currentProcessing
			}
			if currentPending > points[idx].QueuedPeak {
				points[idx].QueuedPeak = currentPending
			}
		}

		// 3. Merge in-memory depth snapshots (peak active and queued per bucket).
		m.depthMu.Lock()
		samples := make([]depthSample, len(m.depthSamples))
		copy(samples, m.depthSamples)
		m.depthMu.Unlock()

		for _, s := range samples {
			if idx := bucketIndex(s.At); idx >= 0 {
				if s.Active > points[idx].ActivePeak {
					points[idx].ActivePeak = s.Active
				}
				if s.Queued > points[idx].QueuedPeak {
					points[idx].QueuedPeak = s.Queued
				}
			}
		}
	}

	// 4. Compute peak concurrent active workers per bucket using sweep-line over
	// intervals overlapping each bucket [bStart, bEnd).
	if len(intervals) > 0 {
		type edge struct {
			t     time.Time
			delta int
		}
		for i := 0; i < numBuckets; i++ {
			bStart := startAligned.Add(time.Duration(i) * bucket)
			bEnd := bStart.Add(bucket)
			var edges []edge
			base := 0
			for _, iv := range intervals {
				// Interval intersects [bStart, bEnd)?
				if iv.end.Before(bStart) || !iv.start.Before(bEnd) {
					continue
				}
				s := iv.start
				e := iv.end
				if !s.After(bStart) {
					base++
				} else {
					edges = append(edges, edge{t: s, delta: 1})
				}
				if e.After(s) && e.Before(bEnd) {
					edges = append(edges, edge{t: e, delta: -1})
				}
			}
			peak := base
			if len(edges) > 0 {
				sort.Slice(edges, func(a, b int) bool {
					if !edges[a].t.Equal(edges[b].t) {
						return edges[a].t.Before(edges[b].t)
					}
					// Process starts (+1) before ends (-1) at the same instant so
					// zero-duration or touching runs are still counted.
					return edges[a].delta > edges[b].delta
				})
				cur := base
				for _, ed := range edges {
					cur += ed.delta
					if cur > peak {
						peak = cur
					}
				}
			}
			if peak > points[i].ActivePeak {
				points[i].ActivePeak = peak
			}
		}
	}

	return api.WorkerTimeline{
		Window:        windowLabel,
		BucketSeconds: int(bucket.Seconds()),
		MaxPending:    maxPending,
		Source:        "journal",
		Points:        points,
	}
}
