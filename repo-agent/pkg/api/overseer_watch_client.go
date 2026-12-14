package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"k8s.io/klog/v2"
)

type watchSnapshot struct {
	queue    *QueueResponse
	tokens   *watchTokensStatus
	ghUsage  *watchGitHubUsage
	timeline *OverseerTimeline
	syncing  bool
	warnings []string
}

type overseerWatchFetcher interface {
	fetchAll(ctx context.Context, overseerName, podIP, window string) watchSnapshot
}

// overseerWatchClient fetches queue, token headroom, GitHub usage, and timeline
// telemetry from an Overseer controller pod's embedded watch HTTP server.
type overseerWatchClient struct {
	httpClient *http.Client
	port       string
}

const (
	defaultWatchHTTPTimeout = 5 * time.Second
	defaultWatchHTTPPort    = "13338"
	maxWatchResponseBytes   = 4 << 20 // 4 MiB safety cap per watch response
)

func newOverseerWatchClient(httpClient *http.Client) *overseerWatchClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultWatchHTTPTimeout}
	}
	return &overseerWatchClient{
		httpClient: httpClient,
		port:       defaultWatchHTTPPort,
	}
}

func (c *overseerWatchClient) fetchAll(ctx context.Context, overseerName, podIP, window string) watchSnapshot {
	if podIP == "" {
		return watchSnapshot{
			syncing:  true,
			warnings: []string{"Overseer controller pod is not running or has no pod IP yet."},
		}
	}

	log := klog.FromContext(ctx)
	var (
		snap watchSnapshot
		mu   sync.Mutex
		wg   sync.WaitGroup
	)
	addWarning := func(msg string) {
		mu.Lock()
		snap.warnings = append(snap.warnings, msg)
		mu.Unlock()
	}

	wg.Add(4)
	go func() {
		defer wg.Done()
		q, err := c.fetchQueue(ctx, podIP)
		if err != nil {
			log.V(2).Info("Watch queue unavailable for workers graph", "overseer", overseerName, "err", err)
			mu.Lock()
			snap.syncing = true
			snap.warnings = append(snap.warnings, "Watch daemon queue is temporarily unreachable (may be mid-cycle).")
			mu.Unlock()
			return
		}
		mu.Lock()
		snap.queue = q
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		tokens, err := c.fetchTokensStatus(ctx, podIP)
		if err != nil {
			log.V(2).Info("Watch token status unavailable", "overseer", overseerName, "err", err)
			return
		}
		mu.Lock()
		snap.tokens = tokens
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		usage, err := c.fetchGitHubUsage(ctx, podIP)
		if err != nil {
			log.V(2).Info("Watch GitHub usage unavailable", "overseer", overseerName, "err", err)
			return
		}
		mu.Lock()
		snap.ghUsage = usage
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		tl, err := c.fetchTimeline(ctx, podIP, window)
		if err != nil {
			log.V(2).Info("Watch timeline unavailable; falling back to session history", "overseer", overseerName, "err", err)
			addWarning("Watch daemon timeline endpoint unavailable; showing activity from recorded sessions.")
			return
		}
		mu.Lock()
		snap.timeline = tl
		mu.Unlock()
	}()

	wg.Wait()
	return snap
}

func (c *overseerWatchClient) fetchQueue(ctx context.Context, podIP string) (*QueueResponse, error) {
	var out QueueResponse
	if err := c.getJSON(ctx, c.endpointURL(podIP, "/api/v1/queue", ""), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *overseerWatchClient) fetchTokensStatus(ctx context.Context, podIP string) (*watchTokensStatus, error) {
	var out watchTokensStatus
	if err := c.getJSON(ctx, c.endpointURL(podIP, "/api/v1/status", ""), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *overseerWatchClient) fetchGitHubUsage(ctx context.Context, podIP string) (*watchGitHubUsage, error) {
	var out watchGitHubUsage
	if err := c.getJSON(ctx, c.endpointURL(podIP, "/api/v1/github-usage", ""), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *overseerWatchClient) fetchTimeline(ctx context.Context, podIP, window string) (*OverseerTimeline, error) {
	var out OverseerTimeline
	rawQuery := url.Values{"window": {window}}.Encode()
	if err := c.getJSON(ctx, c.endpointURL(podIP, "/api/v1/timeline", rawQuery), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *overseerWatchClient) endpointURL(podIP, path, rawQuery string) string {
	u := url.URL{
		Scheme:   "http",
		Host:     net.JoinHostPort(podIP, c.port),
		Path:     path,
		RawQuery: rawQuery,
	}
	return u.String()
}

func (c *overseerWatchClient) getJSON(ctx context.Context, targetURL string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxWatchResponseBytes)).Decode(dst)
}
