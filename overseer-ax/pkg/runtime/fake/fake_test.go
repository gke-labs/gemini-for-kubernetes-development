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
	"sync"
	"testing"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime"
)

func TestExecutorLifecycle(t *testing.T) {
	ctx := context.Background()
	ex := New()

	repo := domain.RepoRef{Owner: "gke-labs", Name: "demo"}
	wsName, err := ex.EnsureWorkspace(ctx, runtime.WorkspaceSpec{
		Repo: repo,
	})
	if err != nil {
		t.Fatalf("EnsureWorkspace: %v", err)
	}
	wantWS := "ws-" + repo.Slug()
	if wsName != wantWS {
		t.Fatalf("wsName = %q, want %s", wsName, wantWS)
	}

	var callbackTurn string
	ex.OnStart = func(req runtime.RunRequest) {
		callbackTurn = req.TurnID
		// Verify OnStart does not hold the lock (re-entrant call succeeds).
		ex.SetStatus("fake-"+req.TurnID, runtime.RunRunning)
	}

	id, err := ex.Start(ctx, runtime.RunRequest{TurnID: "t1", WorkspaceName: wsName})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if id != "fake-t1" {
		t.Fatalf("id = %q, want fake-t1", id)
	}
	if callbackTurn != "t1" {
		t.Fatalf("callbackTurn = %q, want t1", callbackTurn)
	}

	st, err := ex.Status(ctx, id)
	if err != nil || st != runtime.RunRunning {
		t.Fatalf("Status = (%q, %v), want (running, nil)", st, err)
	}

	ex.SetStatus(id, runtime.RunCrashed)
	st, _ = ex.Status(ctx, id)
	if st != runtime.RunCrashed {
		t.Fatalf("Status after SetStatus = %q, want crashed", st)
	}

	active, err := ex.ListActive(ctx)
	if err != nil || len(active) != 1 || active[0].TurnID != "t1" {
		t.Fatalf("ListActive = (%+v, %v), want 1 entry for t1", active, err)
	}

	if err := ex.Suspend(ctx, id); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if len(ex.Suspended) != 1 || ex.Suspended[0] != id {
		t.Fatalf("Suspended = %v, want [%s]", ex.Suspended, id)
	}
	st, _ = ex.Status(ctx, id)
	if st != runtime.RunPending {
		t.Fatalf("Status after Suspend = %q, want pending", st)
	}

	if err := ex.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(ex.Deleted) != 1 || ex.Deleted[0] != id {
		t.Fatalf("Deleted = %v, want [%s]", ex.Deleted, id)
	}
	st, _ = ex.Status(ctx, id)
	if st != runtime.RunMissing {
		t.Fatalf("Status after Delete = %q, want missing", st)
	}
	active, _ = ex.ListActive(ctx)
	if len(active) != 0 {
		t.Fatalf("ListActive after Delete = %+v, want empty", active)
	}
}

func TestExecutorConcurrent(t *testing.T) {
	ctx := context.Background()
	ex := New()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			turnID := fmt.Sprintf("turn-%d", n)
			id, err := ex.Start(ctx, runtime.RunRequest{TurnID: turnID})
			if err != nil {
				t.Errorf("Start %s: %v", turnID, err)
				return
			}
			_, _ = ex.Status(ctx, id)
			_, _ = ex.ListActive(ctx)
			_ = ex.Suspend(ctx, id)
			_ = ex.Delete(ctx, id)
		}(i)
	}
	wg.Wait()
	if len(ex.Started) != 20 || len(ex.Deleted) != 20 || len(ex.Suspended) != 20 {
		t.Fatalf("counts: started=%d deleted=%d suspended=%d, want 20 each",
			len(ex.Started), len(ex.Deleted), len(ex.Suspended))
	}
}
