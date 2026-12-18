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

package runtime

import (
	"context"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

// WorkspaceSpec describes a pre-warmed repository workspace in the runtime.
type WorkspaceSpec struct {
	Repo          domain.RepoRef
	CloneURL      string
	DefaultBranch string
	Image         string   // digest-pinned container image (e.g. ghcr.io/...@sha256:...)
	SetupCommands []string // deterministic dep install (e.g. "go mod download")
	SetupGateway  string   // Gateway used ONLY during workspace setup
}

// RunRequest asks the Executor to launch a single isolated agent turn.
type RunRequest struct {
	TurnID        string
	SessionID     string
	Repo          domain.RepoRef
	WorkspaceName string
	GatewayName   string
	Labels        map[string]string
	Access        domain.AccessMode
	CallbackURL   string
	TurnToken     string // optional one-time fallback token when actorJwt is unavailable
	Timeout       time.Duration
	Debug         bool
}

// RunStatus reflects the runtime-level state of a sandbox (not command exit code;
// command exit codes arrive via the overseer-wrap result callback).
type RunStatus string

const (
	RunPending RunStatus = "pending"
	RunRunning RunStatus = "running"
	RunCrashed RunStatus = "crashed"
	RunMissing RunStatus = "missing"
)

// Executor abstracts the agent execution backend (AX on Agent Substrate, or an
// in-memory fake for deterministic testing).
type Executor interface {
	EnsureWorkspace(ctx context.Context, spec WorkspaceSpec) (string, error)
	Start(ctx context.Context, req RunRequest) (externalID string, err error)
	Status(ctx context.Context, externalID string) (RunStatus, error)
	ListActive(ctx context.Context) ([]ActiveRun, error)
	Delete(ctx context.Context, externalID string) error
	Suspend(ctx context.Context, externalID string) error
}

// ActiveRun is returned by ListActive for periodic orphan GC sweeps.
type ActiveRun struct {
	ExternalID string
	TurnID     string
	CreatedAt  time.Time
}
