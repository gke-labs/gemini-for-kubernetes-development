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

package fake

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime"
)

var _ runtime.Executor = (*Executor)(nil)

// Executor is a thread-safe in-memory runtime.Executor for unit and engine tests.
type Executor struct {
	mu sync.Mutex

	Workspaces map[string]runtime.WorkspaceSpec
	Started    []runtime.RunRequest
	Deleted    []string
	Suspended  []string

	// OnStart is invoked (without holding the internal mutex) whenever Start succeeds.
	OnStart func(runtime.RunRequest)

	// Optional error hooks for simulating runtime failures.
	EnsureWorkspaceErr error
	StartErr           error
	StatusErr          error
	ListActiveErr      error
	DeleteErr          error
	SuspendErr         error

	statuses map[string]runtime.RunStatus
	active   map[string]runtime.ActiveRun
	seq      int
}

// New returns an initialized fake Executor.
func New() *Executor {
	return &Executor{
		Workspaces: make(map[string]runtime.WorkspaceSpec),
		statuses:   make(map[string]runtime.RunStatus),
		active:     make(map[string]runtime.ActiveRun),
	}
}

// EnsureWorkspace records the workspace spec and returns a deterministic name.
func (e *Executor) EnsureWorkspace(_ context.Context, spec runtime.WorkspaceSpec) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.EnsureWorkspaceErr != nil {
		return "", e.EnsureWorkspaceErr
	}
	name := "ws-" + spec.Repo.Slug()
	if _, exists := e.Workspaces[name]; !exists {
		e.Workspaces[name] = spec
	}
	return name, nil
}

// Start records req, marks the run as running, and invokes OnStart if configured.
func (e *Executor) Start(_ context.Context, req runtime.RunRequest) (string, error) {
	e.mu.Lock()
	if e.StartErr != nil {
		err := e.StartErr
		e.mu.Unlock()
		return "", err
	}
	e.seq++
	id := "fake-" + req.TurnID
	if req.TurnID == "" {
		id = fmt.Sprintf("fake-%d", e.seq)
	}
	e.Started = append(e.Started, req)
	e.statuses[id] = runtime.RunRunning
	e.active[id] = runtime.ActiveRun{
		ExternalID: id,
		TurnID:     req.TurnID,
		CreatedAt:  time.Now().UTC(),
	}
	onStart := e.OnStart
	e.mu.Unlock()

	if onStart != nil {
		onStart(req)
	}
	return id, nil
}

// Status returns the recorded status for externalID, or RunMissing if unknown.
func (e *Executor) Status(_ context.Context, externalID string) (runtime.RunStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.StatusErr != nil {
		return "", e.StatusErr
	}
	st, ok := e.statuses[externalID]
	if !ok {
		return runtime.RunMissing, nil
	}
	return st, nil
}

// SetStatus overrides the recorded status for id. Setting RunMissing removes it from active runs.
func (e *Executor) SetStatus(id string, status runtime.RunStatus) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if status == runtime.RunMissing {
		delete(e.statuses, id)
		delete(e.active, id)
		return
	}
	e.statuses[id] = status
	if _, ok := e.active[id]; !ok {
		e.active[id] = runtime.ActiveRun{
			ExternalID: id,
			TurnID:     id,
			CreatedAt:  time.Now().UTC(),
		}
	}
}

// ListActive returns currently active runs sorted by ExternalID.
func (e *Executor) ListActive(_ context.Context) ([]runtime.ActiveRun, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ListActiveErr != nil {
		return nil, e.ListActiveErr
	}
	out := make([]runtime.ActiveRun, 0, len(e.active))
	for _, r := range e.active {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ExternalID < out[j].ExternalID
	})
	return out, nil
}

// Delete records the deletion and removes externalID from active runs and statuses.
func (e *Executor) Delete(_ context.Context, externalID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.DeleteErr != nil {
		return e.DeleteErr
	}
	e.Deleted = append(e.Deleted, externalID)
	delete(e.statuses, externalID)
	delete(e.active, externalID)
	return nil
}

// Suspend records the suspension and marks externalID as RunPending.
func (e *Executor) Suspend(_ context.Context, externalID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.SuspendErr != nil {
		return e.SuspendErr
	}
	e.Suspended = append(e.Suspended, externalID)
	if _, ok := e.statuses[externalID]; ok {
		e.statuses[externalID] = runtime.RunPending
	}
	return nil
}
