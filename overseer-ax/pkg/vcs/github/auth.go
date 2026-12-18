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
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
)

// ErrNotImplemented is returned for optional auth flows not yet wired.
var ErrNotImplemented = errors.New("github: not implemented")

var _ vcs.TokenSource = (*AppTokenSource)(nil)

// tokenTransport injects a per-request Bearer token from a vcs.TokenSource so
// short-lived credentials (such as GitHub App installation tokens) rotate
// transparently without rebuilding the HTTP client. The token is only attached
// when the request matches allowedScheme and allowedHost so redirects cannot
// leak credentials across origins or downgrade schemes.
type tokenTransport struct {
	source        vcs.TokenSource
	base          http.RoundTripper
	allowedScheme string
	allowedHost   string
}

func (t *tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	allowed := req.URL != nil &&
		t.allowedScheme != "" &&
		t.allowedHost != "" &&
		strings.EqualFold(req.URL.Scheme, t.allowedScheme) &&
		strings.EqualFold(req.URL.Host, t.allowedHost)
	if allowed && t.source != nil {
		tok, err := t.source.Token(req.Context())
		if err != nil {
			return nil, err
		}
		if tok != "" {
			out.Header.Set("Authorization", "Bearer "+tok)
		}
	} else if !allowed {
		out.Header.Del("Authorization")
	}
	if out.Header.Get("Accept") == "" {
		out.Header.Set("Accept", "application/vnd.github+json")
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(out)
}

// AppConfig configures GitHub App installation-token authentication.
type AppConfig struct {
	AppID          int64
	InstallationID int64
	PrivateKeyPath string
	BaseURL        string // optional; defaults to https://api.github.com
}

// AppTokenSource is the vcs.TokenSource swap point for GitHub App auth.
//
// To enable GitHub App authentication, sign a short-lived RS256 JWT (iss=AppID,
// iat=now-60s, exp=now+9m) with the PEM RSA private key at PrivateKeyPath,
// exchange it via POST /app/installations/{InstallationID}/access_tokens, and
// cache the returned installation token with a refresh margin (e.g. 5 minutes)
// before expiry.
type AppTokenSource struct {
	cfg AppConfig
}

// NewAppTokenSource validates cfg and returns ErrNotImplemented until GitHub
// App JWT exchange is wired. Use vcs.StaticTokenSource for PAT authentication.
func NewAppTokenSource(cfg AppConfig) (*AppTokenSource, error) {
	if cfg.AppID <= 0 {
		return nil, errors.New("github app auth: app_id must be > 0")
	}
	if cfg.InstallationID <= 0 {
		return nil, errors.New("github app auth: installation_id must be > 0")
	}
	if cfg.PrivateKeyPath == "" {
		return nil, errors.New("github app auth: private_key_path is required")
	}
	return nil, fmt.Errorf("%w: github app auth is not yet wired; implement RS256 JWT exchange against /app/installations/%d/access_tokens", ErrNotImplemented, cfg.InstallationID)
}

// Token implements vcs.TokenSource.
func (s *AppTokenSource) Token(_ context.Context) (string, error) {
	return "", fmt.Errorf("%w: github app auth is not yet wired (app_id=%d, installation_id=%d)", ErrNotImplemented, s.cfg.AppID, s.cfg.InstallationID)
}
