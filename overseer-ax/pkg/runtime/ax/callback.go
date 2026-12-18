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
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

const defaultMaxResultBytes int64 = 32 << 20

// CallbackConfig configures a CallbackServer.
type CallbackConfig struct {
	MaxResultBytes   int64
	ActorJWTVerifier func(ctx context.Context, rawToken string, expectedTurnID string) error
	OnResult         func(ctx context.Context, payload domain.ResultPayload) error
}

type registeredTurn struct {
	mu        sync.Mutex
	token     string
	prompt    domain.PromptPayload
	processed bool
	// revoked uses atomic.Bool rather than guarding under mu because OnResult
	// (e.g. Engine.HandleResult) may call UnregisterTurn synchronously while
	// handlePostResult holds turn.mu.
	revoked atomic.Bool
}

// CallbackServer serves prompt fetches and result uploads for overseer-wrap.
type CallbackServer struct {
	MaxResultBytes   int64
	ActorJWTVerifier func(ctx context.Context, rawToken string, expectedTurnID string) error
	OnResult         func(ctx context.Context, payload domain.ResultPayload) error

	mu    sync.RWMutex
	turns map[string]*registeredTurn
	mux   *http.ServeMux
}

// NewCallbackServer returns a CallbackServer handling:
//   - GET /v1/turns/{id}/prompt
//   - POST /v1/turns/{id}/result
//   - GET /healthz
func NewCallbackServer(cfg CallbackConfig) *CallbackServer {
	maxBytes := cfg.MaxResultBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxResultBytes
	}
	s := &CallbackServer{
		MaxResultBytes:   maxBytes,
		ActorJWTVerifier: cfg.ActorJWTVerifier,
		OnResult:         cfg.OnResult,
		turns:            make(map[string]*registeredTurn),
		mux:              http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /v1/turns/{id}/prompt", s.handleGetPrompt)
	s.mux.HandleFunc("POST /v1/turns/{id}/result", s.handlePostResult)
	return s
}

// ServeHTTP implements http.Handler.
func (s *CallbackServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// RegisterTurn authorizes turnID (with an optional per-turn bearer token) and stores its prompt.
func (s *CallbackServer) RegisterTurn(turnID, token string, prompt domain.PromptPayload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns[turnID] = &registeredTurn{
		token:  token,
		prompt: prompt,
	}
}

// UnregisterTurn revokes credentials and removes cached prompt/state for turnID.
func (s *CallbackServer) UnregisterTurn(turnID string) {
	s.mu.Lock()
	turn := s.turns[turnID]
	delete(s.turns, turnID)
	if turn != nil {
		turn.revoked.Store(true)
	}
	s.mu.Unlock()
}

// NewTurnToken generates a cryptographically random 32-byte base64url token.
func NewTurnToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func (s *CallbackServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *CallbackServer) handleGetPrompt(w http.ResponseWriter, r *http.Request) {
	turnID := r.PathValue("id")
	turn, code, msg := s.authenticate(r, turnID)
	if code != http.StatusOK {
		http.Error(w, msg, code)
		return
	}
	turn.mu.Lock()
	if turn.revoked.Load() {
		turn.mu.Unlock()
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}
	prompt := turn.prompt
	turn.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(prompt)
}

func (s *CallbackServer) handlePostResult(w http.ResponseWriter, r *http.Request) {
	turnID := r.PathValue("id")
	turn, code, msg := s.authenticate(r, turnID)
	if code != http.StatusOK {
		http.Error(w, msg, code)
		return
	}

	turn.mu.Lock()
	defer turn.mu.Unlock()

	if turn.revoked.Load() {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	if turn.processed {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"already_processed"}`))
		return
	}

	maxBytes := s.MaxResultBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxResultBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)

	var payload domain.ResultPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "result payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}

	if payload.TurnID != turnID {
		http.Error(w, "payload turn_id does not match path id", http.StatusBadRequest)
		return
	}

	if s.OnResult != nil {
		onResultCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
		defer cancel()
		if err := s.OnResult(onResultCtx, payload); err != nil {
			http.Error(w, "failed to process result", http.StatusInternalServerError)
			return
		}
	}

	turn.processed = true
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *CallbackServer) authenticate(r *http.Request, turnID string) (*registeredTurn, int, string) {
	rawToken := extractToken(r)
	if rawToken == "" {
		return nil, http.StatusUnauthorized, "missing credentials"
	}

	s.mu.RLock()
	turn := s.turns[turnID]
	s.mu.RUnlock()

	if s.ActorJWTVerifier != nil {
		if err := s.ActorJWTVerifier(r.Context(), rawToken, turnID); err == nil {
			if turn == nil {
				return nil, http.StatusNotFound, "unknown turn"
			}
			return turn, http.StatusOK, ""
		}
		if turn != nil && turn.token != "" && constantTimeEqual(rawToken, turn.token) {
			return turn, http.StatusOK, ""
		}
		return nil, http.StatusUnauthorized, "invalid credentials"
	}

	if turn == nil || turn.token == "" || !constantTimeEqual(rawToken, turn.token) {
		return nil, http.StatusUnauthorized, "invalid credentials"
	}
	return turn, http.StatusOK, ""
}

func extractToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get("X-Turn-Token"))
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
