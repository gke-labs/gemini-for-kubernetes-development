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

package ax

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

func TestCallbackServer_BearerTokenFlow(t *testing.T) {
	var calls atomic.Int32
	var gotResult domain.ResultPayload

	srv := NewCallbackServer(CallbackConfig{
		MaxResultBytes: 1024,
		OnResult: func(_ context.Context, payload domain.ResultPayload) error {
			calls.Add(1)
			gotResult = payload
			return nil
		},
	})

	tok, err := NewTurnToken()
	if err != nil || len(tok) < 32 {
		t.Fatalf("NewTurnToken = (%q, %v)", tok, err)
	}
	srv.RegisterTurn("t-1", tok, domain.PromptPayload{
		TurnID: "t-1",
		Prompt: "hello agent",
	})

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Healthz requires no auth.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz = (%v, %v), want 200", resp, err)
	}
	resp.Body.Close()

	// GET prompt with valid bearer token.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/turns/t-1/prompt", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET prompt = (%v, %v), want 200", resp, err)
	}
	var prompt domain.PromptPayload
	if err := json.NewDecoder(resp.Body).Decode(&prompt); err != nil {
		t.Fatalf("decode prompt: %v", err)
	}
	resp.Body.Close()
	if prompt.Prompt != "hello agent" {
		t.Fatalf("prompt = %q, want hello agent", prompt.Prompt)
	}

	// Missing token -> 401.
	resp, err = http.Get(ts.URL + "/v1/turns/t-1/prompt")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %v, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	// Wrong token -> 401.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/turns/t-1/prompt", nil)
	req.Header.Set("X-Turn-Token", "wrong")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %v, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	// Turn ID mismatch -> 400.
	body, _ := json.Marshal(domain.ResultPayload{TurnID: "other", State: domain.TurnSucceeded})
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/v1/turns/t-1/result", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatch status = %v, want 400", resp.StatusCode)
	}
	resp.Body.Close()

	// Oversized payload -> 413.
	big, _ := json.Marshal(domain.ResultPayload{
		TurnID:  "t-1",
		State:   domain.TurnSucceeded,
		LogTail: strings.Repeat("x", 2048),
	})
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/v1/turns/t-1/result", bytes.NewReader(big))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %v, want 413", resp.StatusCode)
	}
	resp.Body.Close()

	// Valid POST result via X-Turn-Token -> 200.
	body, _ = json.Marshal(domain.ResultPayload{TurnID: "t-1", State: domain.TurnSucceeded, ExitCode: 0})
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/v1/turns/t-1/result", bytes.NewReader(body))
	req.Header.Set("X-Turn-Token", tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST result status = %v, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if gotResult.State != domain.TurnSucceeded || calls.Load() != 1 {
		t.Fatalf("gotResult=%+v calls=%d", gotResult, calls.Load())
	}

	// Duplicate POST result -> 200 idempotent (OnResult not called again).
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/v1/turns/t-1/result", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("duplicate POST result status = %v, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if calls.Load() != 1 {
		t.Fatalf("expected OnResult called once, got %d", calls.Load())
	}

	// After UnregisterTurn -> 401.
	srv.UnregisterTurn("t-1")
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/turns/t-1/prompt", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after unregister status = %v, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestCallbackServer_ActorJWTMode(t *testing.T) {
	srv := NewCallbackServer(CallbackConfig{
		ActorJWTVerifier: func(_ context.Context, rawToken, expectedTurnID string) error {
			if rawToken == "jwt-for-"+expectedTurnID {
				return nil
			}
			return errors.New("bad jwt")
		},
	})
	srv.RegisterTurn("t-jwt", "", domain.PromptPayload{TurnID: "t-jwt", Prompt: "via jwt"})

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Valid JWT succeeds.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/turns/t-jwt/prompt", nil)
	req.Header.Set("Authorization", "Bearer jwt-for-t-jwt")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("valid jwt status = %v, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// Wrong-turn JWT rejected.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/turns/t-jwt/prompt", nil)
	req.Header.Set("Authorization", "Bearer jwt-for-other")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid jwt status = %v, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestCallbackServer_OnResultDetachedContext(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	var gotErr error
	var hasDeadline bool

	srv := NewCallbackServer(CallbackConfig{
		OnResult: func(ctx context.Context, _ domain.ResultPayload) error {
			close(entered)
			<-canceled
			gotErr = ctx.Err()
			_, hasDeadline = ctx.Deadline()
			return nil
		},
	})
	srv.RegisterTurn("t-detach", "tok", domain.PromptPayload{TurnID: "t-detach"})

	body, _ := json.Marshal(domain.ResultPayload{TurnID: "t-detach", State: domain.TurnSucceeded})
	reqCtx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/turns/t-detach/result", bytes.NewReader(body)).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ServeHTTP(rec, req)
	}()

	<-entered
	cancel()
	close(canceled)
	<-done

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotErr != nil {
		t.Fatalf("OnResult ctx.Err() = %v, want nil (detached)", gotErr)
	}
	if !hasDeadline {
		t.Fatal("expected OnResult context to have a deadline")
	}
}

func TestCallbackServer_UnregisterInsideOnResultNoDeadlock(t *testing.T) {
	var srv *CallbackServer
	srv = NewCallbackServer(CallbackConfig{
		OnResult: func(_ context.Context, payload domain.ResultPayload) error {
			srv.UnregisterTurn(payload.TurnID)
			return nil
		},
	})
	srv.RegisterTurn("t-unreg", "tok", domain.PromptPayload{TurnID: "t-unreg"})

	body, _ := json.Marshal(domain.ResultPayload{TurnID: "t-unreg", State: domain.TurnSucceeded})
	req := httptest.NewRequest(http.MethodPost, "/v1/turns/t-unreg/result", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ServeHTTP(rec, req)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock: UnregisterTurn inside OnResult hung")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestCallbackServer_RevokedBeforeTurnLock(t *testing.T) {
	var onResultCalls atomic.Int32
	srv := NewCallbackServer(CallbackConfig{
		OnResult: func(_ context.Context, _ domain.ResultPayload) error {
			onResultCalls.Add(1)
			return nil
		},
	})
	srv.RegisterTurn("t-rev", "tok", domain.PromptPayload{TurnID: "t-rev", Prompt: "secret"})

	// Hold turn.mu while authenticating two requests so they pass authenticate
	// and block waiting for turn.mu.
	srv.mu.RLock()
	turn := srv.turns["t-rev"]
	srv.mu.RUnlock()
	turn.mu.Lock()

	var wg sync.WaitGroup
	wg.Add(2)
	getRec := httptest.NewRecorder()
	postRec := httptest.NewRecorder()

	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/v1/turns/t-rev/prompt", nil)
		req.Header.Set("Authorization", "Bearer tok")
		srv.ServeHTTP(getRec, req)
	}()
	go func() {
		defer wg.Done()
		body, _ := json.Marshal(domain.ResultPayload{TurnID: "t-rev", State: domain.TurnSucceeded})
		req := httptest.NewRequest(http.MethodPost, "/v1/turns/t-rev/result", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		srv.ServeHTTP(postRec, req)
	}()

	// Give goroutines a moment to enter authenticate and block on turn.mu.
	time.Sleep(50 * time.Millisecond)
	srv.UnregisterTurn("t-rev")
	turn.mu.Unlock()
	wg.Wait()

	if getRec.Code != http.StatusUnauthorized {
		t.Errorf("GET status = %d, want 401", getRec.Code)
	}
	if postRec.Code != http.StatusUnauthorized {
		t.Errorf("POST status = %d, want 401", postRec.Code)
	}
	if onResultCalls.Load() != 0 {
		t.Errorf("onResultCalls = %d, want 0", onResultCalls.Load())
	}
}
