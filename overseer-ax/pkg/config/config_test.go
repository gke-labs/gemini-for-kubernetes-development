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

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

func validConfig() *Config {
	c := &Config{
		GitHub: GitHubConfig{BotLogin: "overseer-bot"},
		Repos: []RepoConfig{{
			Repo: domain.RepoRef{Owner: "acme", Name: "demo"},
		}},
	}
	c.applyDefaults()
	return c
}

func TestValidate(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("validConfig().Validate() = %v, want nil", err)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"empty bot_login", func(c *Config) { c.GitHub.BotLogin = "" }},
		{"whitespace bot_login", func(c *Config) { c.GitHub.BotLogin = "   " }},
		{"use_actor_jwt enabled", func(c *Config) { c.AX.UseActorJWT = true }},
		{"negative max_result_bytes", func(c *Config) { c.AX.MaxResultBytes = -1 }},
		{"no repos", func(c *Config) { c.Repos = nil }},
		{"duplicate repo", func(c *Config) {
			c.Repos = append(c.Repos, RepoConfig{Repo: domain.RepoRef{Host: "", Owner: "acme", Name: "demo"}})
		}},
		{"poll_interval zero", func(c *Config) { c.Engine.PollInterval = 0 }},
		{"poll_interval negative", func(c *Config) { c.Engine.PollInterval = -time.Second }},
		{"sweep_interval zero", func(c *Config) { c.Engine.SweepInterval = 0 }},
		{"sweep_interval negative", func(c *Config) { c.Engine.SweepInterval = -time.Second }},
		{"turn_grace_period negative", func(c *Config) { c.Engine.TurnGracePeriod = -time.Second }},
		{"lock_ttl zero", func(c *Config) { c.Engine.LockTTL = 0 }},
		{"lock_ttl less than timeout+grace", func(c *Config) {
			c.Engine.TurnTimeout = 10 * time.Minute
			c.Engine.TurnGracePeriod = 5 * time.Minute
			c.Engine.LockTTL = 14 * time.Minute
		}},
		{"negative max_diff_bytes", func(c *Config) { c.Engine.MaxDiffBytes = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.mutate(c)
			if err := c.Validate(); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestApplyDefaultsLockTTL(t *testing.T) {
	c := &Config{
		GitHub: GitHubConfig{BotLogin: "overseer-bot"},
		Engine: EngineConfig{TurnTimeout: 30 * time.Minute},
		Repos:  []RepoConfig{{Repo: domain.RepoRef{Owner: "acme", Name: "demo"}}},
	}
	c.applyDefaults()
	want := 35 * time.Minute
	if c.Engine.LockTTL != want {
		t.Fatalf("LockTTL = %s, want %s", c.Engine.LockTTL, want)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

func TestLoadStrictYAML(t *testing.T) {
	dir := t.TempDir()

	// Unknown field rejected.
	badPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badPath, []byte("github:\n  bot_login: bot\nunknown_key: true\nrepos:\n  - repo: {owner: a, name: b}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badPath); err == nil {
		t.Fatal("expected error for unknown YAML field, got nil")
	}

	// Empty file hits validation (not EOF decode error).
	emptyPath := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(emptyPath); err == nil {
		t.Fatal("expected validation error for empty config, got nil")
	}

	// Valid minimal YAML loads cleanly.
	goodPath := filepath.Join(dir, "good.yaml")
	if err := os.WriteFile(goodPath, []byte("github:\n  bot_login: bot\nrepos:\n  - repo:\n      owner: acme\n      name: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(goodPath); err != nil {
		t.Fatalf("Load(good) = %v, want nil", err)
	}
}
