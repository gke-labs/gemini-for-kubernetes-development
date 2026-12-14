package api

import (
	"sort"
	"time"
)

// fallbackTimelineBuilder synthesizes a best-effort timeline from recorded
// sandbox sessions and recent queue drops when an older watch daemon does not
// expose GET /api/v1/timeline.
type fallbackTimelineBuilder struct{}

func newFallbackTimelineBuilder() *fallbackTimelineBuilder {
	return &fallbackTimelineBuilder{}
}

type fallbackInterval struct {
	start time.Time
	end   time.Time
}

func (b *fallbackTimelineBuilder) build(
	now time.Time,
	window string,
	maxPending int,
	workItems []OverseerWorkItem,
	q *QueueResponse,
) OverseerTimeline {
	spec, ok := lookupWorkersGraphWindow(window)
	if !ok {
		window = "24h"
		spec, _ = lookupWorkersGraphWindow(window)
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

	intervals := collectSessionIntervals(workItems, now.UTC(), startAligned, endAligned, spec.bucket, points)
	applyFallbackPeakConcurrency(points, intervals, startAligned, spec.bucket)
	applyFallbackDropsAndQueue(q, now.UTC(), startAligned, endAligned, spec.bucket, points)

	return OverseerTimeline{
		Window:        window,
		BucketSeconds: int(spec.bucket.Seconds()),
		MaxPending:    maxPending,
		Source:        "sessions-fallback",
		Points:        points,
	}
}

func collectSessionIntervals(
	workItems []OverseerWorkItem,
	now, startAligned, endAligned time.Time,
	bucket time.Duration,
	points []OverseerTimelinePoint,
) []fallbackInterval {
	var intervals []fallbackInterval
	for _, it := range workItems {
		for _, s := range it.Sessions {
			st, en, ok := parseSessionBounds(s.Status, s.StartedAt, s.EndedAt, now)
			if !ok || !fallbackIntervalOverlaps(st, en, startAligned, endAligned) {
				continue
			}
			if idx := fallbackBucketIndex(en, startAligned, endAligned, bucket, len(points)); idx >= 0 {
				switch s.Status {
				case "done":
					points[idx].Completed++
				case "failed":
					points[idx].Failed++
				}
			}
			intervals = append(intervals, fallbackInterval{start: st, end: en})
		}
	}
	return intervals
}

// parseSessionBounds parses StartedAt/EndedAt. Only live "running" sessions
// extend to now when EndedAt is empty; ended sessions missing EndedAt collapse
// to a point event at StartedAt, and classic sessions with only EndedAt collapse
// to EndedAt.
func parseSessionBounds(status, startedRaw, endedRaw string, now time.Time) (time.Time, time.Time, bool) {
	st, stErr := time.Parse(time.RFC3339, startedRaw)
	en, enErr := time.Parse(time.RFC3339, endedRaw)

	switch {
	case stErr == nil && enErr == nil:
		st, en = st.UTC(), en.UTC()
	case stErr == nil:
		st = st.UTC()
		if status == "running" {
			en = now
		} else {
			en = st
		}
	case enErr == nil:
		en = en.UTC()
		st = en
	default:
		return time.Time{}, time.Time{}, false
	}
	if en.Before(st) {
		en = st
	}
	return st, en, true
}

func applyFallbackPeakConcurrency(
	points []OverseerTimelinePoint,
	intervals []fallbackInterval,
	startAligned time.Time,
	bucket time.Duration,
) {
	if len(intervals) == 0 {
		return
	}
	for i := range points {
		bStart := startAligned.Add(time.Duration(i) * bucket)
		bEnd := bStart.Add(bucket)
		points[i].Active = fallbackBucketPeak(intervals, bStart, bEnd)
	}
}

const (
	fbOrderIntervalEnd = iota
	fbOrderStart
	fbOrderPointEnd
)

type fbSweepEdge struct {
	t     time.Time
	order int
	delta int
}

func fallbackBucketPeak(intervals []fallbackInterval, bStart, bEnd time.Time) int {
	var edges []fbSweepEdge
	base := 0
	for _, iv := range intervals {
		if !fallbackIntervalOverlaps(iv.start, iv.end, bStart, bEnd) {
			continue
		}
		if iv.start.Equal(iv.end) {
			edges = append(edges,
				fbSweepEdge{t: iv.start, order: fbOrderStart, delta: 1},
				fbSweepEdge{t: iv.end, order: fbOrderPointEnd, delta: -1},
			)
			continue
		}
		if !iv.start.After(bStart) {
			base++
		} else {
			edges = append(edges, fbSweepEdge{t: iv.start, order: fbOrderStart, delta: 1})
		}
		if iv.end.Before(bEnd) {
			edges = append(edges, fbSweepEdge{t: iv.end, order: fbOrderIntervalEnd, delta: -1})
		}
	}
	peak := base
	if len(edges) == 0 {
		return peak
	}
	sort.Slice(edges, func(a, b int) bool {
		if !edges[a].t.Equal(edges[b].t) {
			return edges[a].t.Before(edges[b].t)
		}
		return edges[a].order < edges[b].order
	})
	cur := base
	for _, ed := range edges {
		cur += ed.delta
		if cur > peak {
			peak = cur
		}
	}
	return peak
}

func applyFallbackDropsAndQueue(
	q *QueueResponse,
	now, startAligned, endAligned time.Time,
	bucket time.Duration,
	points []OverseerTimelinePoint,
) {
	if q == nil {
		return
	}
	for _, d := range q.Drops {
		if dt, err := time.Parse(time.RFC3339, d.At); err == nil {
			if idx := fallbackBucketIndex(dt.UTC(), startAligned, endAligned, bucket, len(points)); idx >= 0 {
				points[idx].Dropped++
			}
		}
	}
	if idx := fallbackBucketIndex(now, startAligned, endAligned, bucket, len(points)); idx >= 0 {
		points[idx].Queued = len(q.Incoming)
	}
}

func fallbackIntervalOverlaps(start, end, bStart, bEnd time.Time) bool {
	if start.Equal(end) {
		return !start.Before(bStart) && start.Before(bEnd)
	}
	return end.After(bStart) && start.Before(bEnd)
}

func fallbackBucketIndex(t, startAligned, endAligned time.Time, bucket time.Duration, numBuckets int) int {
	if t.Before(startAligned) || !t.Before(endAligned) {
		return -1
	}
	idx := int(t.Sub(startAligned) / bucket)
	if idx < 0 || idx >= numBuckets {
		return -1
	}
	return idx
}
