package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestOverseerWatchClient_EndpointURL(t *testing.T) {
	t.Run("formats IPv4 and IPv6 pod IPs safely", func(t *testing.T) {
		client := newOverseerWatchClient(nil)

		gotV4 := client.endpointURL("10.0.0.5", "/api/v1/timeline", "window=6h")
		gotV6 := client.endpointURL("fd00::1234", "/api/v1/queue", "")

		if gotV4 != "http://10.0.0.5:13338/api/v1/timeline?window=6h" {
			t.Errorf("IPv4 URL = %q", gotV4)
		}
		if gotV6 != "http://[fd00::1234]:13338/api/v1/queue" {
			t.Errorf("IPv6 URL = %q", gotV6)
		}
	})
}

func TestOverseerWatchClient_FetchAll(t *testing.T) {
	t.Run("returns syncing snapshot without network calls when podIP is empty", func(t *testing.T) {
		client := newOverseerWatchClient(nil)

		snap := client.fetchAll(context.Background(), "kcc", "", "24h")

		if !snap.syncing || len(snap.warnings) != 1 {
			t.Fatalf("unexpected empty-podIP snapshot: %+v", snap)
		}
		if snap.queue != nil || snap.tokens != nil || snap.ghUsage != nil || snap.timeline != nil {
			t.Fatalf("expected nil payloads when podIP is empty: %+v", snap)
		}
	})

	t.Run("fetches all four watch endpoints concurrently and degrades gracefully on 404 timeline", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/queue":
				_ = json.NewEncoder(w).Encode(QueueResponse{Dispatcher: &QueueDispatcherStatus{MaxPending: 30}})
			case "/api/v1/status":
				_ = json.NewEncoder(w).Encode(watchTokensStatus{Total: 4, Active: 3, QuotaExceeded: 1})
			case "/api/v1/github-usage":
				_ = json.NewEncoder(w).Encode(watchGitHubUsage{Tokens: []watchGitHubUsageEntry{{Name: "watcher", Charged: 100}}})
			case "/api/v1/timeline":
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		parsed, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		host, port, err := net.SplitHostPort(parsed.Host)
		if err != nil {
			t.Fatal(err)
		}
		client := newOverseerWatchClient(srv.Client())
		client.port = port

		snap := client.fetchAll(context.Background(), "kcc", host, "6h")

		if snap.syncing {
			t.Errorf("expected syncing=false when queue succeeds")
		}
		if snap.queue == nil || snap.queue.Dispatcher == nil || snap.queue.Dispatcher.MaxPending != 30 {
			t.Errorf("unexpected queue payload: %+v", snap.queue)
		}
		if snap.tokens == nil || snap.tokens.Active != 3 {
			t.Errorf("unexpected tokens payload: %+v", snap.tokens)
		}
		if snap.ghUsage == nil || len(snap.ghUsage.Tokens) != 1 {
			t.Errorf("unexpected ghUsage payload: %+v", snap.ghUsage)
		}
		if snap.timeline != nil || len(snap.warnings) != 1 {
			t.Errorf("expected timeline fallback warning, got timeline=%+v warnings=%v", snap.timeline, snap.warnings)
		}
	})
}
