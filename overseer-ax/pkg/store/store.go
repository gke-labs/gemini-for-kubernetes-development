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

package store

import (
	"context"
	"errors"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

// ErrNotFound is returned when a requested record does not exist.
var ErrNotFound = errors.New("store: not found")

// Store persists overseer-ax state (turns, run journal, acknowledged comments,
// pause-reset timestamps, and per-item leases). Backed by SQLite WAL in PoC.
type Store interface {
	// Turns
	CreateTurn(ctx context.Context, t domain.Turn) error
	GetTurn(ctx context.Context, id string) (domain.Turn, error)
	UpdateTurn(ctx context.Context, t domain.Turn) error
	MarkTurnRunningIfQueued(ctx context.Context, id, externalID string, startedAt time.Time) (bool, error)
	UpdateTurnIfUnapplied(ctx context.Context, t domain.Turn) (bool, error)
	ListActiveTurns(ctx context.Context) ([]domain.Turn, error)
	ListRecentTurns(ctx context.Context, sessionID string, limit int) ([]domain.Turn, error)
	HasActiveTurnForItem(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID) (bool, error)

	// Run journal (for cooldown, dedupe, and give-up)
	RecordRun(ctx context.Context, r domain.RunRecord) error
	RunsForRule(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, ruleName string) ([]domain.RunRecord, error)
	LastRunForRule(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, ruleName string) (*domain.RunRecord, error)

	// Comment acknowledgments (replaces GitHub emoji reactions)
	MarkCommentsAcked(ctx context.Context, repo domain.RepoRef, ids []domain.CommentID) error
	AckedComments(ctx context.Context, repo domain.RepoRef, ids []domain.CommentID) (map[domain.CommentID]bool, error)

	// Pause reset tracking (removing <trigger>/stop resets give-up counters)
	GetPauseResetAt(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID) (*time.Time, error)
	SetPauseResetAt(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, at time.Time) error
	GetStoppedSeen(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID) (bool, error)
	SetStoppedSeen(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, seen bool) error

	// Per-item exclusivity leases
	TryAcquireLock(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, holder string, ttl time.Duration) (bool, error)
	RenewLock(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, holder string, ttl time.Duration) error
	ReleaseLock(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, holder string) error

	Close() error
}
