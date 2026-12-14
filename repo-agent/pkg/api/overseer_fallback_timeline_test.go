package api

import (
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/repo-agent/pkg/models"
)

func TestFallbackTimelineBuilder_Build(t *testing.T) {
	builder := newFallbackTimelineBuilder()

	t.Run("computes peak concurrency rather than summing sequential sessions", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 10, 45, 0, 0, time.UTC)
		items := []OverseerWorkItem{{
			Key: "issue-1",
			Sessions: []models.RunSession{
				{Status: "done", StartedAt: "2026-12-12T10:05:00Z", EndedAt: "2026-12-12T10:10:00Z"},
				{Status: "done", StartedAt: "2026-12-12T10:10:00Z", EndedAt: "2026-12-12T10:15:00Z"},
				{Status: "failed", StartedAt: "2026-12-12T10:20:00Z", EndedAt: "2026-12-12T10:25:00Z"},
			},
		}}

		tl := builder.build(now, "24h", 40, items, nil)

		last := tl.Points[len(tl.Points)-1]
		if tl.Source != "sessions-fallback" || len(tl.Points) != 24 {
			t.Fatalf("unexpected fallback timeline header: source=%q len=%d", tl.Source, len(tl.Points))
		}
		if last.Active != 1 || last.Completed != 2 || last.Failed != 1 {
			t.Errorf("last bucket = %+v, want Active=1 Completed=2 Failed=1", last)
		}
	})

	t.Run("includes classic sessions with only EndedAt and excludes boundary-ending sessions from next bucket", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)
		items := []OverseerWorkItem{{
			Key: "issue-2",
			Sessions: []models.RunSession{
				// Classic task: EndedAt only, no StartedAt.
				{Status: "done", EndedAt: "2026-12-12T10:10:00Z"},
				// Ended exactly at 10:00:00 -> belongs in 09:00 bucket only.
				{Status: "done", StartedAt: "2026-12-12T09:15:00Z", EndedAt: "2026-12-12T10:00:00Z"},
			},
		}}

		tl := builder.build(now, "24h", 10, items, nil)

		b9 := tl.Points[len(tl.Points)-2]
		b10 := tl.Points[len(tl.Points)-1]
		if b9.Active != 1 {
			t.Errorf("09:00 bucket Active = %d, want 1", b9.Active)
		}
		if b10.Active != 1 || b10.Completed != 2 {
			t.Errorf("10:00 bucket = %+v, want Active=1 Completed=2", b10)
		}
	})

	t.Run("does not extend ended sessions with empty EndedAt into later buckets", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)
		items := []OverseerWorkItem{{
			Key: "issue-3",
			Sessions: []models.RunSession{
				// Completed 2 hours ago with missing EndedAt must NOT show active in 09:00 or 10:00.
				{Status: "done", StartedAt: "2026-12-12T08:10:00Z"},
				// Failed 2 hours ago with missing EndedAt must NOT show active in 09:00 or 10:00.
				{Status: "failed", StartedAt: "2026-12-12T08:20:00Z"},
			},
		}}

		tl := builder.build(now, "24h", 10, items, nil)

		b8 := tl.Points[len(tl.Points)-3]
		b9 := tl.Points[len(tl.Points)-2]
		b10 := tl.Points[len(tl.Points)-1]
		if b8.Active != 1 || b8.Completed != 1 || b8.Failed != 1 {
			t.Errorf("08:00 bucket = %+v, want Active=1 Completed=1 Failed=1", b8)
		}
		if b9.Active != 0 || b10.Active != 0 {
			t.Errorf("later buckets should have Active=0, got b9=%d b10=%d", b9.Active, b10.Active)
		}
	})
}
