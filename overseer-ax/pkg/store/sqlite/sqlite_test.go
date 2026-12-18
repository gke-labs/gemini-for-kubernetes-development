// Copyright 2026 The Gemini For Kubernetes Development Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/store"
)

func openTestStore(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sub", "overseer.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%s): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var mu sync.Mutex
	cur := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	return st, &cur
}

func TestOpenWALAndPragmas(t *testing.T) {
	st, _ := openTestStore(t)

	var mode string
	if err := st.db.QueryRow("PRAGMA journal_mode;").Scan(&mode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}

	var fk int
	if err := st.db.QueryRow("PRAGMA foreign_keys;").Scan(&fk); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys = %d, want 1", fk)
	}
}

func TestTurnsCRUDAndQueries(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	repo := domain.RepoRef{Host: "github.com", Owner: "gke-labs", Name: "demo"}
	baseTime := time.Date(2026, 12, 17, 12, 0, 0, 123456789, time.UTC)

	// Missing turn -> ErrNotFound
	if _, err := st.GetTurn(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetTurn(missing) err = %v, want store.ErrNotFound", err)
	}
	if err := st.UpdateTurn(ctx, domain.Turn{ID: "missing"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("UpdateTurn(missing) err = %v, want store.ErrNotFound", err)
	}

	started := baseTime.Add(5 * time.Second)
	t1 := domain.Turn{
		ID:            "turn-1",
		SessionID:     domain.SessionKey(repo, domain.ItemIssue, "42"),
		Repo:          repo,
		ItemKind:      domain.ItemIssue,
		ItemID:        "42",
		RuleName:      "triage",
		Kind:          domain.TurnTriage,
		Access:        domain.AccessReadOnly,
		ExternalID:    "task-turn-1",
		State:         domain.TurnQueued,
		HeadSHA:       "abc123",
		BaseBranch:    "main",
		HeadBranch:    "overseer/42",
		ItemUpdatedAt: baseTime,
		Attempt:       1,
		CreatedAt:     baseTime,
		StartedAt:     &started,
		OutputJSON:    json.RawMessage(`{"summary":"ok"}`),
		LogTail:       "line1\nline2",
		AckCommentIDs: []domain.CommentID{"ic:1", "rc:2"},
		Summary:       "initial",
	}
	if err := st.CreateTurn(ctx, t1); err != nil {
		t.Fatalf("CreateTurn(t1): %v", err)
	}

	got, err := st.GetTurn(ctx, "turn-1")
	if err != nil {
		t.Fatalf("GetTurn(turn-1): %v", err)
	}
	if got.ID != t1.ID || got.SessionID != t1.SessionID || got.Repo != t1.Repo ||
		got.State != domain.TurnQueued || got.Attempt != 1 ||
		!got.ItemUpdatedAt.Equal(baseTime) || !got.CreatedAt.Equal(baseTime) ||
		got.StartedAt == nil || !got.StartedAt.Equal(started) ||
		got.FinishedAt != nil || got.AppliedAt != nil ||
		string(got.OutputJSON) != `{"summary":"ok"}` ||
		len(got.AckCommentIDs) != 2 || got.AckCommentIDs[0] != "ic:1" || got.AckCommentIDs[1] != "rc:2" {
		t.Fatalf("GetTurn mismatch:\n got=%+v\nwant=%+v", got, t1)
	}

	// Active turn check
	active, err := st.HasActiveTurnForItem(ctx, repo, domain.ItemIssue, "42")
	if err != nil || !active {
		t.Fatalf("HasActiveTurnForItem = (%v, %v), want (true, nil)", active, err)
	}
	activeOther, err := st.HasActiveTurnForItem(ctx, repo, domain.ItemIssue, "99")
	if err != nil || activeOther {
		t.Fatalf("HasActiveTurnForItem(99) = (%v, %v), want (false, nil)", activeOther, err)
	}

	// Update to running, then add a second queued turn on another item.
	t1.State = domain.TurnRunning
	if err := st.UpdateTurn(ctx, t1); err != nil {
		t.Fatalf("UpdateTurn(running): %v", err)
	}
	t2 := domain.Turn{
		ID:            "turn-2",
		SessionID:     domain.SessionKey(repo, domain.ItemProposal, "7"),
		Repo:          repo,
		ItemKind:      domain.ItemProposal,
		ItemID:        "7",
		RuleName:      "ci",
		Kind:          domain.TurnCareCI,
		Access:        domain.AccessReadWrite,
		State:         domain.TurnQueued,
		ItemUpdatedAt: baseTime,
		CreatedAt:     baseTime.Add(time.Minute),
	}
	if err := st.CreateTurn(ctx, t2); err != nil {
		t.Fatalf("CreateTurn(t2): %v", err)
	}

	activeList, err := st.ListActiveTurns(ctx)
	if err != nil {
		t.Fatalf("ListActiveTurns: %v", err)
	}
	if len(activeList) != 2 || activeList[0].ID != "turn-1" || activeList[1].ID != "turn-2" {
		t.Fatalf("ListActiveTurns = %+v, want [turn-1, turn-2]", activeList)
	}

	// Finish t1 and verify it's no longer active.
	fin := baseTime.Add(2 * time.Minute)
	app := fin.Add(time.Second)
	t1.State = domain.TurnSucceeded
	t1.FinishedAt = &fin
	t1.AppliedAt = &app
	t1.Summary = "done"
	if err := st.UpdateTurn(ctx, t1); err != nil {
		t.Fatalf("UpdateTurn(succeeded): %v", err)
	}

	active, err = st.HasActiveTurnForItem(ctx, repo, domain.ItemIssue, "42")
	if err != nil || active {
		t.Fatalf("HasActiveTurnForItem after finish = (%v, %v), want (false, nil)", active, err)
	}
	activeList, err = st.ListActiveTurns(ctx)
	if err != nil || len(activeList) != 1 || activeList[0].ID != "turn-2" {
		t.Fatalf("ListActiveTurns after finish = (%+v, %v), want [turn-2]", activeList, err)
	}

	// Add another turn for the same session as t1 and test ListRecentTurns ordering & limit.
	// Use zero fractional seconds vs sub-second to verify fixed-width RFC3339Nano sorting.
	t3 := t1
	t3.ID = "turn-3"
	t3.CreatedAt = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) // strictly earlier than baseTime (.123456789)
	t3.State = domain.TurnFailed
	t4 := t1
	t4.ID = "turn-4"
	t4.CreatedAt = baseTime.Add(10 * time.Minute)
	if err := st.CreateTurn(ctx, t3); err != nil {
		t.Fatalf("CreateTurn(t3): %v", err)
	}
	if err := st.CreateTurn(ctx, t4); err != nil {
		t.Fatalf("CreateTurn(t4): %v", err)
	}

	recent, err := st.ListRecentTurns(ctx, t1.SessionID, 2)
	if err != nil {
		t.Fatalf("ListRecentTurns: %v", err)
	}
	if len(recent) != 2 || recent[0].ID != "turn-4" || recent[1].ID != "turn-1" {
		t.Fatalf("ListRecentTurns(2) = [%v], want [turn-4, turn-1]", recent)
	}

	allRecent, err := st.ListRecentTurns(ctx, t1.SessionID, 10)
	if err != nil {
		t.Fatalf("ListRecentTurns(10): %v", err)
	}
	if len(allRecent) != 3 || allRecent[2].ID != "turn-3" {
		t.Fatalf("ListRecentTurns(10) = [%v], want turn-3 last", allRecent)
	}
}

func TestRunsJournal(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	repo := domain.RepoRef{Host: "github.com", Owner: "gke-labs", Name: "demo"}

	last, err := st.LastRunForRule(ctx, repo, domain.ItemProposal, "10", "ci")
	if err != nil || last != nil {
		t.Fatalf("LastRunForRule(empty) = (%v, %v), want (nil, nil)", last, err)
	}

	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	r1 := domain.RunRecord{
		TurnID: "t1", Repo: repo, ItemKind: domain.ItemProposal, ItemID: "10",
		RuleName: "ci", State: domain.TurnFailed, HeadSHA: "aaa",
		ItemUpdatedAt: t0, Summary: "fail1", FinishedAt: t0,
	}
	r2 := domain.RunRecord{
		TurnID: "t2", Repo: repo, ItemKind: domain.ItemProposal, ItemID: "10",
		RuleName: "ci", State: domain.TurnSucceeded, HeadSHA: "bbb",
		ItemUpdatedAt: t0.Add(time.Minute), Summary: "ok", FinishedAt: t0.Add(500 * time.Millisecond),
	}
	// Insert out of chronological order to verify sorting (also tests .000000000Z vs .500000000Z).
	if err := st.RecordRun(ctx, r2); err != nil {
		t.Fatalf("RecordRun(r2): %v", err)
	}
	if err := st.RecordRun(ctx, r1); err != nil {
		t.Fatalf("RecordRun(r1): %v", err)
	}

	runs, err := st.RunsForRule(ctx, repo, domain.ItemProposal, "10", "ci")
	if err != nil {
		t.Fatalf("RunsForRule: %v", err)
	}
	if len(runs) != 2 || runs[0].TurnID != "t1" || runs[1].TurnID != "t2" {
		t.Fatalf("RunsForRule = %+v, want [t1, t2]", runs)
	}

	last, err = st.LastRunForRule(ctx, repo, domain.ItemProposal, "10", "ci")
	if err != nil || last == nil || last.TurnID != "t2" {
		t.Fatalf("LastRunForRule = (%+v, %v), want t2", last, err)
	}

	// Idempotent upsert on same TurnID.
	r2.Summary = "ok-updated"
	if err := st.RecordRun(ctx, r2); err != nil {
		t.Fatalf("RecordRun(r2 upsert): %v", err)
	}
	runs, err = st.RunsForRule(ctx, repo, domain.ItemProposal, "10", "ci")
	if err != nil || len(runs) != 2 || runs[1].Summary != "ok-updated" {
		t.Fatalf("RunsForRule after upsert = (%+v, %v)", runs, err)
	}
}

func TestAckedComments(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	repo := domain.RepoRef{Host: "github.com", Owner: "gke-labs", Name: "demo"}
	otherRepo := domain.RepoRef{Host: "github.com", Owner: "gke-labs", Name: "other"}

	got, err := st.AckedComments(ctx, repo, nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("AckedComments(nil) = (%v, %v)", got, err)
	}

	ids := []domain.CommentID{"ic:1", "rc:2", "rv:3"}
	if err := st.MarkCommentsAcked(ctx, repo, ids[:2]); err != nil {
		t.Fatalf("MarkCommentsAcked: %v", err)
	}
	// Duplicate call should be idempotent.
	if err := st.MarkCommentsAcked(ctx, repo, ids[:2]); err != nil {
		t.Fatalf("MarkCommentsAcked(dup): %v", err)
	}

	got, err = st.AckedComments(ctx, repo, ids)
	if err != nil {
		t.Fatalf("AckedComments: %v", err)
	}
	if !got["ic:1"] || !got["rc:2"] || got["rv:3"] {
		t.Fatalf("AckedComments = %v, want ic:1 and rc:2 only", got)
	}

	// Repo isolation.
	gotOther, err := st.AckedComments(ctx, otherRepo, ids)
	if err != nil || len(gotOther) != 0 {
		t.Fatalf("AckedComments(otherRepo) = (%v, %v), want empty", gotOther, err)
	}
}

func TestPauseResets(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	repo := domain.RepoRef{Host: "github.com", Owner: "gke-labs", Name: "demo"}

	got, err := st.GetPauseResetAt(ctx, repo, domain.ItemIssue, "5")
	if err != nil || got != nil {
		t.Fatalf("GetPauseResetAt(unset) = (%v, %v), want (nil, nil)", got, err)
	}

	ts1 := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	if err := st.SetPauseResetAt(ctx, repo, domain.ItemIssue, "5", ts1); err != nil {
		t.Fatalf("SetPauseResetAt(ts1): %v", err)
	}
	got, err = st.GetPauseResetAt(ctx, repo, domain.ItemIssue, "5")
	if err != nil || got == nil || !got.Equal(ts1) {
		t.Fatalf("GetPauseResetAt = (%v, %v), want %v", got, err, ts1)
	}

	ts2 := ts1.Add(time.Hour)
	if err := st.SetPauseResetAt(ctx, repo, domain.ItemIssue, "5", ts2); err != nil {
		t.Fatalf("SetPauseResetAt(ts2): %v", err)
	}
	got, err = st.GetPauseResetAt(ctx, repo, domain.ItemIssue, "5")
	if err != nil || got == nil || !got.Equal(ts2) {
		t.Fatalf("GetPauseResetAt after update = (%v, %v), want %v", got, err, ts2)
	}
}

func TestLocksContentionExpiryRenewRelease(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "locks.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var nowMu sync.Mutex
	cur := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		cur = cur.Add(d)
		nowMu.Unlock()
	}

	ctx := context.Background()
	repo := domain.RepoRef{Host: "github.com", Owner: "gke-labs", Name: "demo"}

	// Acquire by holder-a.
	ok, err := st.TryAcquireLock(ctx, repo, domain.ItemProposal, "1", "holder-a", 10*time.Minute)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLock(a) = (%v, %v), want (true, nil)", ok, err)
	}

	// Re-acquire by same holder succeeds.
	ok, err = st.TryAcquireLock(ctx, repo, domain.ItemProposal, "1", "holder-a", 10*time.Minute)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLock(a re-acquire) = (%v, %v), want (true, nil)", ok, err)
	}

	// Acquire by holder-b fails while valid.
	ok, err = st.TryAcquireLock(ctx, repo, domain.ItemProposal, "1", "holder-b", 10*time.Minute)
	if err != nil || ok {
		t.Fatalf("TryAcquireLock(b while held) = (%v, %v), want (false, nil)", ok, err)
	}

	// Renew by wrong holder fails.
	if err := st.RenewLock(ctx, repo, domain.ItemProposal, "1", "holder-b", 10*time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("RenewLock(b) = %v, want store.ErrNotFound", err)
	}

	// Renew by holder-a succeeds.
	advance(5 * time.Minute)
	if err := st.RenewLock(ctx, repo, domain.ItemProposal, "1", "holder-a", 10*time.Minute); err != nil {
		t.Fatalf("RenewLock(a): %v", err)
	}

	// Release by wrong holder does NOT release the lock.
	if err := st.ReleaseLock(ctx, repo, domain.ItemProposal, "1", "holder-b"); err != nil {
		t.Fatalf("ReleaseLock(b): %v", err)
	}
	ok, err = st.TryAcquireLock(ctx, repo, domain.ItemProposal, "1", "holder-b", 10*time.Minute)
	if err != nil || ok {
		t.Fatalf("TryAcquireLock(b after wrong release) = (%v, %v), want (false, nil)", ok, err)
	}

	// Advance past renewed expiry (10m) -> holder-b can acquire.
	advance(10 * time.Minute)
	ok, err = st.TryAcquireLock(ctx, repo, domain.ItemProposal, "1", "holder-b", 10*time.Minute)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLock(b after expiry) = (%v, %v), want (true, nil)", ok, err)
	}

	// Release by holder-b frees lock immediately for concurrent contenders.
	if err := st.ReleaseLock(ctx, repo, domain.ItemProposal, "1", "holder-b"); err != nil {
		t.Fatalf("ReleaseLock(b): %v", err)
	}

	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		holder := "worker-" + string(rune('a'+i))
		go func(h string) {
			defer wg.Done()
			got, err := st.TryAcquireLock(ctx, repo, domain.ItemProposal, "1", h, time.Minute)
			if err != nil {
				t.Errorf("concurrent TryAcquireLock(%s): %v", h, err)
				return
			}
			if got {
				winners.Add(1)
			}
		}(holder)
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("concurrent lock winners = %d, want 1", winners.Load())
	}
}

func TestConditionalTurnUpdates(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	repo := domain.RepoRef{Host: "github.com", Owner: "gke-labs", Name: "demo"}
	baseTime := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	turn := domain.Turn{
		ID:            "turn-cond",
		SessionID:     domain.SessionKey(repo, domain.ItemIssue, "1"),
		Repo:          repo,
		ItemKind:      domain.ItemIssue,
		ItemID:        "1",
		RuleName:      "triage",
		Kind:          domain.TurnTriage,
		Access:        domain.AccessReadOnly,
		State:         domain.TurnQueued,
		ItemUpdatedAt: baseTime,
		CreatedAt:     baseTime,
	}
	if err := st.CreateTurn(ctx, turn); err != nil {
		t.Fatalf("CreateTurn: %v", err)
	}

	started := baseTime.Add(time.Second)
	ok, err := st.MarkTurnRunningIfQueued(ctx, "turn-cond", "ext-1", started)
	if err != nil || !ok {
		t.Fatalf("MarkTurnRunningIfQueued(1st) = (%v, %v), want (true, nil)", ok, err)
	}
	// Second transition fails because state is now running.
	ok, err = st.MarkTurnRunningIfQueued(ctx, "turn-cond", "ext-2", started.Add(time.Second))
	if err != nil || ok {
		t.Fatalf("MarkTurnRunningIfQueued(2nd) = (%v, %v), want (false, nil)", ok, err)
	}

	got, err := st.GetTurn(ctx, "turn-cond")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != domain.TurnRunning || got.ExternalID != "ext-1" || got.StartedAt == nil || !got.StartedAt.Equal(started) {
		t.Fatalf("unexpected turn after MarkTurnRunningIfQueued: %+v", got)
	}

	applied := baseTime.Add(2 * time.Second)
	got.State = domain.TurnSucceeded
	got.AppliedAt = &applied
	ok, err = st.UpdateTurnIfUnapplied(ctx, got)
	if err != nil || !ok {
		t.Fatalf("UpdateTurnIfUnapplied(1st) = (%v, %v), want (true, nil)", ok, err)
	}
	got.State = domain.TurnFailed
	ok, err = st.UpdateTurnIfUnapplied(ctx, got)
	if err != nil || ok {
		t.Fatalf("UpdateTurnIfUnapplied(2nd) = (%v, %v), want (false, nil)", ok, err)
	}

	after, err := st.GetTurn(ctx, "turn-cond")
	if err != nil {
		t.Fatal(err)
	}
	if after.State != domain.TurnSucceeded {
		t.Fatalf("turn state = %s, want succeeded", after.State)
	}
}

func TestStoppedSeenPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stopped.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	repo := domain.RepoRef{Host: "github.com", Owner: "gke-labs", Name: "demo"}

	seen, err := st.GetStoppedSeen(ctx, repo, domain.ItemIssue, "9")
	if err != nil || seen {
		t.Fatalf("initial GetStoppedSeen = (%v, %v), want (false, nil)", seen, err)
	}
	if err := st.SetStoppedSeen(ctx, repo, domain.ItemIssue, "9", true); err != nil {
		t.Fatalf("SetStoppedSeen(true): %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()

	seen, err = st2.GetStoppedSeen(ctx, repo, domain.ItemIssue, "9")
	if err != nil || !seen {
		t.Fatalf("after reopen GetStoppedSeen = (%v, %v), want (true, nil)", seen, err)
	}
	if err := st2.SetStoppedSeen(ctx, repo, domain.ItemIssue, "9", false); err != nil {
		t.Fatalf("SetStoppedSeen(false): %v", err)
	}
	seen, err = st2.GetStoppedSeen(ctx, repo, domain.ItemIssue, "9")
	if err != nil || seen {
		t.Fatalf("after clear GetStoppedSeen = (%v, %v), want (false, nil)", seen, err)
	}
}
