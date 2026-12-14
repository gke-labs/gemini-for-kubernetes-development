package concurrency

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"k8s.io/klog/v2"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
)

// LiveTask is a point-in-time snapshot of one in-flight task passed into
// TimelineStore.BuildTimeline without coupling to TaskQueueManager internals.
type LiveTask struct {
	TaskID     string
	StartedAt  time.Time
	EnqueuedAt time.Time
}

type depthSample struct {
	At     time.Time
	Active int
	Queued int
}

type cachedJournalEvent struct {
	taskID            string
	event             string
	ts                time.Time
	start             time.Time
	end               time.Time
	engineUnavailable bool
}

type taskInterval struct {
	start time.Time
	end   time.Time
}

// TimelineStore retains bounded live depth snapshots and an incremental 7-day
// cache of journal.jsonl events so polling GET /api/v1/timeline never rescans
// the entire append-only journal from byte 0.
type TimelineStore struct {
	queueDir string

	mu            sync.Mutex
	samples       []depthSample
	journalOffset int64
	journalRead   bool
	journalEvents []cachedJournalEvent
}

// NewTimelineStore creates a TimelineStore reading journal.jsonl from queueDir.
func NewTimelineStore(queueDir string) *TimelineStore {
	return &TimelineStore{
		queueDir: queueDir,
	}
}

// maxDepthSamples retains roughly 24h of 1-minute samples (or ~12h at 30s
// dispatch intervals) in memory without unbounded growth.
const maxDepthSamples = 1440

// RecordDepth appends a live active/queued worker observation to the bounded
// in-memory sample buffer.
func (s *TimelineStore) RecordDepth(active, queued int, at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.samples = append(s.samples, depthSample{
		At:     at.UTC(),
		Active: max(0, active),
		Queued: max(0, queued),
	})
	if len(s.samples) > maxDepthSamples {
		trimmed := make([]depthSample, maxDepthSamples)
		copy(trimmed, s.samples[len(s.samples)-maxDepthSamples:])
		s.samples = trimmed
	}
}

// BuildTimeline aggregates historical worker concurrency, completions,
// failures, engine-unavailable outages, and drops across [now-window, now]
// into fixed-width buckets.
func (s *TimelineStore) BuildTimeline(
	now time.Time,
	windowLabel string,
	window, bucket time.Duration,
	maxPending int,
	liveTasks []LiveTask,
	pendingCount int,
) api.WorkerTimeline {
	now, bucket, startAligned, endAligned, points := initTimelineBuckets(now, window, bucket)

	events, samples, hasJournal := s.snapshotState(now)
	intervals, endedKeys := applyJournalEvents(events, startAligned, endAligned, bucket, points)
	intervals = appendLiveTaskIntervals(intervals, liveTasks, endedKeys, now, startAligned, endAligned)
	applyCurrentDepth(points, now, startAligned, endAligned, bucket, len(liveTasks), pendingCount)
	mergeDepthSamples(samples, points, startAligned, endAligned, bucket)
	applyPeakConcurrency(points, intervals, startAligned, bucket)

	source := "memory"
	if hasJournal {
		source = "journal"
	}
	return api.WorkerTimeline{
		Window:        windowLabel,
		BucketSeconds: int(bucket.Seconds()),
		MaxPending:    maxPending,
		Source:        source,
		Points:        points,
	}
}

func initTimelineBuckets(now time.Time, window, bucket time.Duration) (time.Time, time.Duration, time.Time, time.Time, []api.TimelinePoint) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if bucket <= 0 {
		bucket = time.Hour
	}
	if window <= 0 || window < bucket {
		window = max(24*time.Hour, bucket)
	}

	numBuckets := max(1, int(window/bucket))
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
	return now, bucket, startAligned, endAligned, points
}

// maxJournalRetention bounds the in-memory journal cache to the largest
// supported timeline window (7d) plus one 6h bucket margin for alignment.
const maxJournalRetention = 7*24*time.Hour + 6*time.Hour

func (s *TimelineStore) snapshotState(now time.Time) ([]cachedJournalEvent, []depthSample, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	hasJournal := s.syncJournalLocked(now)
	events := make([]cachedJournalEvent, len(s.journalEvents))
	copy(events, s.journalEvents)
	samples := make([]depthSample, len(s.samples))
	copy(samples, s.samples)
	return events, samples, hasJournal
}

// syncJournalLocked incrementally reads only new newline-terminated records
// appended to journal.jsonl since s.journalOffset and prunes events older than
// maxJournalRetention relative to now.
func (s *TimelineStore) syncJournalLocked(now time.Time) bool {
	if s.queueDir == "" {
		return false
	}
	journalPath := filepath.Join(s.queueDir, "journal.jsonl")
	info, err := os.Stat(journalPath)
	if err != nil {
		if os.IsNotExist(err) {
			s.journalOffset = 0
			s.journalRead = false
			s.journalEvents = nil
			return false
		}
		klog.Warningf("Stat timeline journal %s: %v", journalPath, err)
		return s.journalRead
	}

	if info.Size() < s.journalOffset {
		// Journal was truncated or replaced; re-read from byte 0.
		s.journalOffset = 0
		s.journalEvents = nil
	}

	cutoff := now.Add(-maxJournalRetention)
	if info.Size() > s.journalOffset || !s.journalRead {
		if err := s.readNewJournalBytesLocked(journalPath, cutoff); err != nil {
			klog.Warningf("Reading timeline journal %s: %v", journalPath, err)
		} else {
			s.journalRead = true
		}
	}

	s.pruneJournalEventsLocked(cutoff)
	return s.journalRead
}

func (s *TimelineStore) readNewJournalBytesLocked(journalPath string, cutoff time.Time) error {
	f, err := os.Open(journalPath)
	if err != nil {
		return err
	}
	defer f.Close()

	if s.journalOffset > 0 {
		if _, err := f.Seek(s.journalOffset, io.SeekStart); err != nil {
			return err
		}
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		// Only advance past complete newline-terminated lines so a line
		// mid-write without a trailing '\n' is picked up cleanly next poll.
		if errors.Is(err, io.EOF) && (len(line) == 0 || line[len(line)-1] != '\n') {
			break
		}
		s.journalOffset += int64(len(line))
		if ev, ok := parseJournalLine(line, cutoff); ok {
			s.journalEvents = append(s.journalEvents, ev)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return nil
}

func parseJournalLine(line []byte, cutoff time.Time) (cachedJournalEvent, bool) {
	var je api.JournalEvent
	if json.Unmarshal(line, &je) != nil {
		return cachedJournalEvent{}, false
	}
	if je.Event != string(api.StatusCompleted) && je.Event != string(api.StatusFailed) && je.Event != "Dropped" {
		return cachedJournalEvent{}, false
	}
	ts := je.Timestamp.UTC()
	if !je.CompletedAt.IsZero() {
		ts = je.CompletedAt.UTC()
	}
	if ts.IsZero() || ts.Before(cutoff) {
		return cachedJournalEvent{}, false
	}
	ev := cachedJournalEvent{
		taskID:            je.TaskID,
		event:             je.Event,
		ts:                ts,
		engineUnavailable: je.EngineUnavailable,
	}
	if je.Event == string(api.StatusCompleted) || je.Event == string(api.StatusFailed) {
		start := je.StartedAt.UTC()
		if start.IsZero() {
			if je.DurationSecond > 0 {
				start = ts.Add(-time.Duration(je.DurationSecond * float64(time.Second)))
			} else {
				start = ts
			}
		}
		if start.After(ts) {
			start = ts
		}
		ev.start = start
		ev.end = ts
	}
	return ev, true
}

func (s *TimelineStore) pruneJournalEventsLocked(cutoff time.Time) {
	if len(s.journalEvents) == 0 {
		return
	}
	firstKeep := 0
	for firstKeep < len(s.journalEvents) && s.journalEvents[firstKeep].ts.Before(cutoff) {
		firstKeep++
	}
	if firstKeep == 0 {
		return
	}
	kept := make([]cachedJournalEvent, len(s.journalEvents)-firstKeep)
	copy(kept, s.journalEvents[firstKeep:])
	s.journalEvents = kept
}

func applyJournalEvents(
	events []cachedJournalEvent,
	startAligned, endAligned time.Time,
	bucket time.Duration,
	points []api.TimelinePoint,
) ([]taskInterval, map[string]bool) {
	var intervals []taskInterval
	endedKeys := make(map[string]bool)
	for _, ev := range events {
		idx := timelineBucketIndex(ev.ts, startAligned, endAligned, bucket, len(points))
		switch ev.event {
		case string(api.StatusCompleted):
			if idx >= 0 {
				points[idx].Completed++
			}
			if !ev.start.IsZero() && ev.taskID != "" {
				endedKeys[liveTaskKey(ev.taskID, ev.start)] = true
			}
			if intervalOverlaps(ev.start, ev.end, startAligned, endAligned) {
				intervals = append(intervals, taskInterval{start: ev.start, end: ev.end})
			}
		case string(api.StatusFailed):
			if idx >= 0 {
				if ev.engineUnavailable {
					points[idx].EngineUnavailable++
				} else {
					points[idx].Failed++
				}
			}
			if !ev.start.IsZero() && ev.taskID != "" {
				endedKeys[liveTaskKey(ev.taskID, ev.start)] = true
			}
			if intervalOverlaps(ev.start, ev.end, startAligned, endAligned) {
				intervals = append(intervals, taskInterval{start: ev.start, end: ev.end})
			}
		case "Dropped":
			if idx >= 0 {
				points[idx].Dropped++
			}
		}
	}
	return intervals, endedKeys
}

func appendLiveTaskIntervals(
	intervals []taskInterval,
	liveTasks []LiveTask,
	endedKeys map[string]bool,
	now, startAligned, endAligned time.Time,
) []taskInterval {
	for _, t := range liveTasks {
		start := t.StartedAt.UTC()
		if !start.IsZero() && endedKeys[liveTaskKey(t.TaskID, start)] {
			// Already recorded as completed/failed in journal.jsonl during this read.
			continue
		}
		if start.IsZero() {
			start = t.EnqueuedAt.UTC()
		}
		if start.IsZero() || start.After(now) {
			start = now
		}
		if intervalOverlaps(start, now, startAligned, endAligned) {
			intervals = append(intervals, taskInterval{start: start, end: now})
		}
	}
	return intervals
}

func applyCurrentDepth(
	points []api.TimelinePoint,
	now, startAligned, endAligned time.Time,
	bucket time.Duration,
	activeCount, pendingCount int,
) {
	idx := timelineBucketIndex(now, startAligned, endAligned, bucket, len(points))
	if idx < 0 {
		return
	}
	if activeCount > points[idx].ActivePeak {
		points[idx].ActivePeak = activeCount
	}
	if pendingCount > points[idx].QueuedPeak {
		points[idx].QueuedPeak = pendingCount
	}
}

func mergeDepthSamples(
	samples []depthSample,
	points []api.TimelinePoint,
	startAligned, endAligned time.Time,
	bucket time.Duration,
) {
	for _, sample := range samples {
		idx := timelineBucketIndex(sample.At, startAligned, endAligned, bucket, len(points))
		if idx < 0 {
			continue
		}
		if sample.Active > points[idx].ActivePeak {
			points[idx].ActivePeak = sample.Active
		}
		if sample.Queued > points[idx].QueuedPeak {
			points[idx].QueuedPeak = sample.Queued
		}
	}
}

func applyPeakConcurrency(
	points []api.TimelinePoint,
	intervals []taskInterval,
	startAligned time.Time,
	bucket time.Duration,
) {
	if len(intervals) == 0 {
		return
	}
	for i := range points {
		bStart := startAligned.Add(time.Duration(i) * bucket)
		bEnd := bStart.Add(bucket)
		if peak := bucketPeakConcurrency(intervals, bStart, bEnd); peak > points[i].ActivePeak {
			points[i].ActivePeak = peak
		}
	}
}

// Sweep-line edge ordering at identical timestamps:
//  1. intervalEnd (-1): positive-duration intervals finish first so touching
//     sequential runs [a, t) and [t, b) never double-count at t.
//  2. intervalStart / pointStart (+1): new runs and zero-duration points enter.
//  3. pointEnd (-1): zero-duration points leave immediately without leaking
//     concurrency into later timestamps in the same bucket.
const (
	sweepOrderIntervalEnd = iota
	sweepOrderStart
	sweepOrderPointEnd
)

type sweepEdge struct {
	t     time.Time
	order int
	delta int
}

func bucketPeakConcurrency(intervals []taskInterval, bStart, bEnd time.Time) int {
	var edges []sweepEdge
	base := 0
	for _, iv := range intervals {
		if !intervalOverlaps(iv.start, iv.end, bStart, bEnd) {
			continue
		}
		if iv.start.Equal(iv.end) {
			edges = append(edges,
				sweepEdge{t: iv.start, order: sweepOrderStart, delta: 1},
				sweepEdge{t: iv.end, order: sweepOrderPointEnd, delta: -1},
			)
			continue
		}
		if !iv.start.After(bStart) {
			base++
		} else {
			edges = append(edges, sweepEdge{t: iv.start, order: sweepOrderStart, delta: 1})
		}
		if iv.end.Before(bEnd) {
			edges = append(edges, sweepEdge{t: iv.end, order: sweepOrderIntervalEnd, delta: -1})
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

func intervalOverlaps(start, end, bStart, bEnd time.Time) bool {
	if start.Equal(end) {
		return !start.Before(bStart) && start.Before(bEnd)
	}
	return end.After(bStart) && start.Before(bEnd)
}

func timelineBucketIndex(t, startAligned, endAligned time.Time, bucket time.Duration, numBuckets int) int {
	if t.Before(startAligned) || !t.Before(endAligned) {
		return -1
	}
	idx := int(t.Sub(startAligned) / bucket)
	if idx < 0 || idx >= numBuckets {
		return -1
	}
	return idx
}

func liveTaskKey(taskID string, startedAt time.Time) string {
	return taskID + "\x00" + startedAt.UTC().Format(time.RFC3339Nano)
}
