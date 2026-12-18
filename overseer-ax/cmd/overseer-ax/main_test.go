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

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime/ax"
)

func TestNewHTTPHandler(t *testing.T) {
	t.Run("dry run serves healthz only", func(t *testing.T) {
		h := newHTTPHandler(nil, false)
		if h == nil {
			t.Fatal("expected non-nil handler")
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
			t.Fatalf("GET /healthz = %d %q, want 200 %q", rec.Code, rec.Body.String(), "ok\n")
		}

		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/v1/turns/t1/prompt"},
			{http.MethodPost, "/v1/turns/t1/result"},
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", tc.method, tc.path, rec.Code)
			}
		}
	})

	t.Run("dry run once returns nil", func(t *testing.T) {
		if h := newHTTPHandler(nil, true); h != nil {
			t.Fatalf("expected nil handler, got %T", h)
		}
	})

	t.Run("callback server returned when present", func(t *testing.T) {
		cb := ax.NewCallbackServer(ax.CallbackConfig{})
		if h := newHTTPHandler(cb, false); h != cb {
			t.Fatalf("expected callback server instance, got %T", h)
		}
	})
}

func TestValidateRuntimeConfig_RejectsUseActorJWT(t *testing.T) {
	cfg := &config.Config{
		AX: config.AXConfig{
			UseActorJWT: true,
			ServerAddr:  "ax-server:8080",
			CallbackURL: "http://overseer-ax:8090",
		},
		Agent: config.AgentConfig{
			Image: "ghcr.io/example/agent@sha256:deadbeef",
		},
	}
	err := validateRuntimeConfig(cfg)
	if err == nil {
		t.Fatal("expected error when ax.use_actor_jwt is true")
	}
	if err.Error() != "ax.use_actor_jwt is not yet supported" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewHTTPServer_Timeouts(t *testing.T) {
	srv := newHTTPServer(":8090", http.NewServeMux())
	if srv.ReadHeaderTimeout != 15*time.Second {
		t.Errorf("ReadHeaderTimeout = %v, want 15s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 60*time.Second {
		t.Errorf("ReadTimeout = %v, want 60s", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 3*time.Minute {
		t.Errorf("WriteTimeout = %v, want 3m", srv.WriteTimeout)
	}
	if srv.IdleTimeout != 60*time.Second {
		t.Errorf("IdleTimeout = %v, want 60s", srv.IdleTimeout)
	}
}
