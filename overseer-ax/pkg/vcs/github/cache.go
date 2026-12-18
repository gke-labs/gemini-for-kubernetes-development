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

package github

import (
	"bytes"
	"container/list"
	"io"
	"net/http"
	"strings"
	"sync"
)

const (
	defaultMaxCacheEntries    = 500
	defaultMaxCacheBodyBytes  = 4 << 20  // 4 MiB per cached response
	defaultMaxCacheTotalBytes = 64 << 20 // 64 MiB total cached bodies
)

// etagTransport is a bounded in-memory HTTP ETag cache for GET requests.
// It sends If-None-Match when a cached response exists and replays the cached
// 200 OK body on 304 Not Modified so GitHub polling avoids burning rate limits.
// Non-GET responses, non-200 responses, and responses without an ETag are never
// cached.
type etagTransport struct {
	base          http.RoundTripper
	maxEntries    int
	maxBodyBytes  int
	maxTotalBytes int64

	mu         sync.Mutex
	entries    map[string]*list.Element
	order      *list.List // front = least recently used, back = most recently used
	totalBytes int64
}

type cacheEntry struct {
	key    string
	etag   string
	header http.Header
	body   []byte
}

func newETagTransport(base http.RoundTripper, maxEntries int) *etagTransport {
	if maxEntries <= 0 {
		maxEntries = defaultMaxCacheEntries
	}
	return &etagTransport{
		base:          base,
		maxEntries:    maxEntries,
		maxBodyBytes:  defaultMaxCacheBodyBytes,
		maxTotalBytes: defaultMaxCacheTotalBytes,
		entries:       make(map[string]*list.Element),
		order:         list.New(),
	}
}

func cacheKey(req *http.Request) string {
	return req.URL.String() + "\x00" + req.Header.Get("Accept")
}

func (t *etagTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if req.Method != http.MethodGet || req.Header.Get("If-None-Match") != "" {
		return base.RoundTrip(req)
	}

	key := cacheKey(req)
	cached := t.get(key)

	out := req
	if cached != nil {
		out = req.Clone(req.Context())
		out.Header.Set("If-None-Match", cached.etag)
	}

	resp, err := base.RoundTrip(out)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusNotModified && cached != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		hdr := cached.header.Clone()
		for k, vals := range resp.Header {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "x-ratelimit-") || lk == "etag" || lk == "date" {
				hdr[k] = append([]string(nil), vals...)
			}
		}
		return &http.Response{
			Status:        "200 OK",
			StatusCode:    http.StatusOK,
			Proto:         resp.Proto,
			ProtoMajor:    resp.ProtoMajor,
			ProtoMinor:    resp.ProtoMinor,
			Header:        hdr,
			Body:          io.NopCloser(bytes.NewReader(cached.body)),
			ContentLength: int64(len(cached.body)),
			Request:       req,
		}, nil
	}

	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	etag := resp.Header.Get("ETag")
	if etag == "" || resp.Body == nil {
		return resp, nil
	}

	limit := int64(t.maxBodyBytes) + 1
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
	if readErr != nil {
		_ = resp.Body.Close()
		return nil, readErr
	}
	if len(body) > t.maxBodyBytes {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(body), resp.Body),
			Closer: resp.Body,
		}
		return resp, nil
	}
	_ = resp.Body.Close()

	t.put(&cacheEntry{
		key:    key,
		etag:   etag,
		header: resp.Header.Clone(),
		body:   body,
	})
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

func (t *etagTransport) get(key string) *cacheEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	elem, ok := t.entries[key]
	if !ok {
		return nil
	}
	t.order.MoveToBack(elem)
	return elem.Value.(*cacheEntry)
}

func (t *etagTransport) put(entry *cacheEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entrySize := int64(len(entry.body))
	if t.maxTotalBytes > 0 && entrySize > t.maxTotalBytes {
		if elem, ok := t.entries[entry.key]; ok {
			t.removeElemLocked(elem)
		}
		return
	}
	if elem, ok := t.entries[entry.key]; ok {
		old := elem.Value.(*cacheEntry)
		t.totalBytes -= int64(len(old.body))
		elem.Value = entry
		t.totalBytes += entrySize
		t.order.MoveToBack(elem)
		for t.maxTotalBytes > 0 && t.totalBytes > t.maxTotalBytes && t.order.Len() > 1 {
			if !t.evictOldestLocked() {
				break
			}
		}
		return
	}
	for t.order.Len() >= t.maxEntries || (t.maxTotalBytes > 0 && t.totalBytes+entrySize > t.maxTotalBytes) {
		if !t.evictOldestLocked() {
			break
		}
	}
	t.entries[entry.key] = t.order.PushBack(entry)
	t.totalBytes += entrySize
}

func (t *etagTransport) evictOldestLocked() bool {
	oldest := t.order.Front()
	if oldest == nil {
		return false
	}
	t.removeElemLocked(oldest)
	return true
}

func (t *etagTransport) removeElemLocked(elem *list.Element) {
	t.order.Remove(elem)
	evicted := elem.Value.(*cacheEntry)
	delete(t.entries, evicted.key)
	t.totalBytes -= int64(len(evicted.body))
}
