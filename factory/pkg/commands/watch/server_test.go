package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/concurrency"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/dispatcher"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/watch/rules"
)

func TestStartQueueHTTPServer(t *testing.T) {
	tempDir := t.TempDir()
	incomingDir := filepath.Join(tempDir, "incoming")
	if err := os.MkdirAll(incomingDir, 0755); err != nil {
		t.Fatal(err)
	}

	taskFile := filepath.Join(incomingDir, "task-1.yaml")
	if err := os.WriteFile(taskFile, []byte("type: issue-rule\npriority: low\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Pick a random available port
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr := concurrency.NewTaskQueueManager(concurrency.TaskQueueManagerConfig{
		QueueDir: tempDir,
	})
	if err := mgr.LoadFromDisk(); err != nil {
		t.Fatal(err)
	}

	go startQueueHTTPServer(ctx, mgr, nil, addr, nil)

	// Wait for server to start
	time.Sleep(100 * time.Millisecond)

	// Test GET /api/v1/queue
	getResp, err := http.Get(fmt.Sprintf("http://%s/api/v1/queue", addr))
	if err != nil {
		t.Fatalf("GET /api/v1/queue failed: %v", err)
	}
	if getResp.StatusCode != http.StatusOK {
		t.Errorf("expected status OK, got %v", getResp.StatusCode)
	}
	var qResp api.QueueResponse
	if err := json.NewDecoder(getResp.Body).Decode(&qResp); err != nil {
		t.Fatalf("failed to decode JSON response: %v", err)
	}
	_ = getResp.Body.Close()
	if qResp.Summary.TotalPending != 1 {
		t.Errorf("expected 1 pending task, got %d", qResp.Summary.TotalPending)
	}

	// Test POST /api/v1/queue/task-1.yaml/priority
	postBody := strings.NewReader(`{"priority":"urgent"}`)
	postResp, err := http.Post(fmt.Sprintf("http://%s/api/v1/queue/task-1.yaml/priority", addr), "application/json", postBody)
	if err != nil {
		t.Fatalf("POST priority failed: %v", err)
	}
	if postResp.StatusCode != http.StatusOK {
		t.Errorf("expected status OK for update priority, got %v", postResp.StatusCode)
	}
	_ = postResp.Body.Close()

	// Verify file content updated
	updatedContent, err := os.ReadFile(taskFile)
	if err != nil {
		t.Fatalf("failed to read updated task file: %v", err)
	}
	if !strings.Contains(string(updatedContent), "priority: urgent") {
		t.Errorf("expected priority: urgent in task file, got %s", string(updatedContent))
	}

	// Test DELETE /api/v1/queue/task-1.yaml
	req, err := http.NewRequest(http.MethodDelete, fmt.Sprintf("http://%s/api/v1/queue/task-1.yaml", addr), nil)
	if err != nil {
		t.Fatalf("failed to create DELETE request: %v", err)
	}
	delResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE task failed: %v", err)
	}
	if delResp.StatusCode != http.StatusOK {
		t.Errorf("expected status OK for DELETE, got %v", delResp.StatusCode)
	}
	_ = delResp.Body.Close()

	if _, err := os.Stat(taskFile); !os.IsNotExist(err) {
		t.Errorf("expected task-1.yaml to be deleted")
	}
}

// GET /api/v1/queue serves the rules' summary beside the queue; without
// one, none.
func TestQueueHTTPServerServesTheRulesSummary(t *testing.T) {
	set, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	summary := rules.NewSummary(set)
	summary.Observe(rules.Record{
		At:      time.Now(),
		Env:     rules.Env{Trigger: "overseer", Prefixes: []string{"overseer"}, Now: time.Now()},
		Item:    rules.Item{Kind: rules.OnIssue, Number: 7, Labels: []string{"overseer"}, AuthorAssociation: "MEMBER", UpdatedAt: time.Now()},
		Decided: []string{"fix run"},
	})
	for _, tc := range []struct {
		name    string
		summary *rules.Summary
		want    bool
	}{{"summary", summary, true}, {"none", nil, false}} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := listener.Addr().String()
			_ = listener.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			mgr := concurrency.NewTaskQueueManager(concurrency.TaskQueueManagerConfig{QueueDir: t.TempDir()})
			go startQueueHTTPServer(ctx, mgr, nil, addr, tc.summary)
			time.Sleep(100 * time.Millisecond)
			resp, err := http.Get(fmt.Sprintf("http://%s/api/v1/queue", addr))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var got struct {
				Summary api.QueueSummary   `json:"summary"`
				Rules   *rules.SummaryView `json:"rules"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if (got.Rules != nil) != tc.want {
				t.Fatalf("rules = %+v, want served %v", got.Rules, tc.want)
			}
			if tc.want && (got.Rules.Records != 1 || got.Rules.Consistent != 1 || got.Rules.ByRule["fix"].Run != 1) {
				t.Errorf("rules = %+v", got.Rules)
			}
		})
	}
}

func TestQueueHTTPServerServesDispatcherAndTimeline(t *testing.T) {
	newHandler := func(t *testing.T) http.Handler {
		t.Helper()
		mgr := concurrency.NewTaskQueueManager(concurrency.TaskQueueManagerConfig{QueueDir: t.TempDir()})
		locks := concurrency.NewSandboxLockRegistry()
		locks.TryAcquire("fix-kcc-42", "task-issue-42-rule-fix.yaml")
		disp := dispatcher.New(dispatcher.Config{MaxPending: 25, MaxActions: 10}, dispatcher.Deps{
			Queue:        mgr,
			SandboxLocks: locks,
		})
		return newQueueHTTPServer(mgr, disp, nil).handler()
	}

	t.Run("GET /api/v1/queue includes dispatcher status", func(t *testing.T) {
		h := newHandler(t)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/queue", nil)

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var got struct {
			Dispatcher *api.DispatcherStatus `json:"dispatcher"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Dispatcher == nil || got.Dispatcher.MaxPending != 25 || got.Dispatcher.ActiveLeases["fix-kcc-42"] != "task-issue-42-rule-fix.yaml" {
			t.Fatalf("unexpected dispatcher status: %+v", got.Dispatcher)
		}
	})

	t.Run("GET /api/v1/timeline?window=6h returns 24 15-minute buckets", func(t *testing.T) {
		h := newHandler(t)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/timeline?window=6h", nil)

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var got api.WorkerTimeline
		if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Window != "6h" || got.BucketSeconds != 900 || len(got.Points) != 24 || got.MaxPending != 25 {
			t.Fatalf("unexpected timeline: window=%s bucket=%d len=%d maxPending=%d", got.Window, got.BucketSeconds, len(got.Points), got.MaxPending)
		}
	})

	t.Run("GET /api/v1/timeline rejects invalid window with 400", func(t *testing.T) {
		h := newHandler(t)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/timeline?window=999h", nil)

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})
}
