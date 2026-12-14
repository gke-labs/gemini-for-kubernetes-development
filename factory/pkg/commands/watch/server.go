package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/api"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/concurrency"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/dispatcher"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/geminitokens"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/watch/rules"
)

// queueResponse is GET /api/v1/queue: the queue's, the watch rules' summary,
// and the dispatcher's live capacity/backoff/lock state.
type queueResponse struct {
	api.QueueResponse
	Rules      *rules.SummaryView    `json:"rules,omitempty"`
	Dispatcher *api.DispatcherStatus `json:"dispatcher,omitempty"`
}

// queueHTTPServer serves the watch daemon's embedded HTTP inspection and
// control endpoints (:13338).
type queueHTTPServer struct {
	queueMgr *concurrency.TaskQueueManager
	disp     *dispatcher.Dispatcher
	summary  *rules.Summary
}

func newQueueHTTPServer(queueMgr *concurrency.TaskQueueManager, disp *dispatcher.Dispatcher, summary *rules.Summary) *queueHTTPServer {
	return &queueHTTPServer{
		queueMgr: queueMgr,
		disp:     disp,
		summary:  summary,
	}
}

func startQueueHTTPServer(ctx context.Context, queueMgr *concurrency.TaskQueueManager, disp *dispatcher.Dispatcher, addr string, summary *rules.Summary) {
	srv := &http.Server{
		Addr:    addr,
		Handler: newQueueHTTPServer(queueMgr, disp, summary).handler(),
	}
	klog.Infof("Starting embedded Overseer Queue HTTP server on %s", addr)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			klog.Warningf("Overseer Queue HTTP server error: %v", err)
		}
	}()

	<-ctx.Done()
	_ = srv.Close()
}

func (s *queueHTTPServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/queue", s.handleQueue)
	mux.HandleFunc("/api/v1/timeline", s.handleTimeline)
	mux.HandleFunc("/api/v1/github-usage", s.handleGitHubUsage)
	mux.HandleFunc("/api/v1/status", s.handleStatus)
	mux.HandleFunc("/api/v1/queue/", s.handleQueueItem)
	return mux
}

func (s *queueHTTPServer) handleQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	resp := queueResponse{QueueResponse: s.queueMgr.GetQueueResponse()}
	if s.summary != nil {
		v := s.summary.View()
		resp.Rules = &v
	}
	if s.disp != nil {
		st := s.disp.Status(time.Now())
		resp.Dispatcher = &st
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// timelineWindows strictly allow-lists query values for GET /api/v1/timeline.
var timelineWindows = map[string]struct {
	window time.Duration
	bucket time.Duration
}{
	"6h":  {window: 6 * time.Hour, bucket: 15 * time.Minute},
	"24h": {window: 24 * time.Hour, bucket: time.Hour},
	"7d":  {window: 7 * 24 * time.Hour, bucket: 6 * time.Hour},
}

// handleTimeline serves historical active workers, completions, failures,
// engine-unavailable outages, and drops bucketed over window (6h, 24h, 7d).
func (s *queueHTTPServer) handleTimeline(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	winKey := r.URL.Query().Get("window")
	if winKey == "" {
		winKey = "24h"
	}
	spec, ok := timelineWindows[winKey]
	if !ok {
		http.Error(w, "Invalid window parameter: allowed values are 6h, 24h, 7d", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.queueMgr.BuildTimeline(time.Now(), winKey, spec.window, spec.bucket, s.disp.MaxPending()))
}

// handleGitHubUsage serves this watch's GitHub requests since it started, and
// its tasks' child processes' (reported so far), by token, component and
// endpoint, and each token's rate limits GitHub last reported.
func (s *queueHTTPServer) handleGitHubUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	ingestChildUsage()
	_ = json.NewEncoder(w).Encode(github.ProcessUsage())
}

func (s *queueHTTPServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	status, err := geminitokens.GetTokensStatus()
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get tokens status: %v", err), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(status)
}

func (s *queueHTTPServer) handleQueueItem(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/queue/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "Task filename required", http.StatusBadRequest)
		return
	}
	filename := filepath.Base(parts[0])

	if r.Method == http.MethodDelete {
		if err := s.queueMgr.RemoveTask(filename); err != nil && !os.IsNotExist(err) {
			http.Error(w, fmt.Sprintf("Failed to remove task: %v", err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "deleted", "fileName": filename})
		return
	}

	if r.Method == http.MethodPost && len(parts) >= 2 && parts[1] == "priority" {
		var body struct {
			Priority api.TaskPriority `json:"priority"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Priority == "" {
			http.Error(w, "Invalid JSON body, priority required", http.StatusBadRequest)
			return
		}

		if err := s.queueMgr.UpdateTaskPriority(filename, body.Priority); err != nil {
			http.Error(w, fmt.Sprintf("Failed to update priority: %v", err), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "updated", "priority": string(body.Priority), "fileName": filename})
		return
	}

	http.Error(w, "Not found", http.StatusNotFound)
}

// githubUsageEvery is how often the watch logs its GitHub usage.
const githubUsageEvery = 10 * time.Minute

// githubUsageFile is where the watch's tasks' child processes report their
// GitHub requests (github.ReportUsage): the pod's own, this process's.
var githubUsageFile = filepath.Join(os.TempDir(), fmt.Sprintf("factory-github-usage-%d.jsonl", os.Getpid()))

// ingestChildUsage reads what the child processes reported since the last
// read into the watch's counts.
func ingestChildUsage() {
	if err := github.IngestUsage(githubUsageFile); err != nil {
		klog.Warningf("Reading the tasks' GitHub usage: %v", err)
	}
}

// logGitHubUsage logs, every interval, what the watch and its tasks asked
// GitHub in it: the requests charged against the rate limit (reads and
// writes), the free revalidations, each token's charges and core limit
// left, and the components and endpoints that cost the most - where the
// budget goes. A child's requests are seen as it reports them (every
// minute, and at its end).
func logGitHubUsage(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	_ = os.Remove(githubUsageFile) // another process's, by the same pid
	prev := github.ProcessUsage()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ingestChildUsage()
			now := github.ProcessUsage()
			klog.Infof("GitHub usage, last %s: %s", every, now.Minus(prev).Summary(12))
			prev = now
		}
	}
}
