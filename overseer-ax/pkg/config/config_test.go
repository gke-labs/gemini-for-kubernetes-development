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
		Bots: map[string]BotConfig{
			"overseer-bot": {TokenEnv: "GITHUB_TOKEN"},
		},
		Roles: RoleConfig{
			Watcher: []string{"overseer-bot"},
			Coder:   []string{"overseer-bot"},
		},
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
		{"no bots", func(c *Config) { c.Bots = nil }},
		{"empty bot token_env", func(c *Config) { c.Bots["overseer-bot"] = BotConfig{TokenEnv: "  "} }},
		{"duplicate case-insensitive bot", func(c *Config) { c.Bots["OVERSEER-BOT"] = BotConfig{TokenEnv: "GITHUB_TOKEN_2"} }},
		{"no watcher role", func(c *Config) { c.Roles.Watcher = nil }},
		{"no coder role", func(c *Config) { c.Roles.Coder = nil }},
		{"unknown reviewer bot", func(c *Config) { c.Roles.Reviewer = []string{"ghost-bot"} }},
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
		Bots:   map[string]BotConfig{"overseer-bot": {TokenEnv: "GITHUB_TOKEN"}},
		Roles:  RoleConfig{Watcher: []string{"overseer-bot"}, Coder: []string{"overseer-bot"}},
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
	if err := os.WriteFile(badPath, []byte("bots:\n  bot: {token_env: T}\nroles:\n  watcher: [bot]\n  coder: [bot]\nunknown_key: true\nrepos:\n  - repo: {owner: a, name: b}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badPath); err == nil {
		t.Fatal("expected error for unknown YAML field, got nil")
	}

	// Legacy github.bot_login field rejected (clean break).
	legacyPath := filepath.Join(dir, "legacy.yaml")
	if err := os.WriteFile(legacyPath, []byte("github:\n  bot_login: bot\nrepos:\n  - repo: {owner: a, name: b}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(legacyPath); err == nil {
		t.Fatal("expected error for legacy github.bot_login field, got nil")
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
	if err := os.WriteFile(goodPath, []byte("bots:\n  bot: {token_env: T}\nroles:\n  watcher: [bot]\n  coder: [bot]\nrepos:\n  - repo:\n      owner: acme\n      name: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(goodPath); err != nil {
		t.Fatalf("Load(good) = %v, want nil", err)
	}
}

func TestBotGitConfig(t *testing.T) {
	dir := t.TempDir()

	// user_email alone defaults user_name and fork_owner to bot login.
	p1 := filepath.Join(dir, "email-only.yaml")
	if err := os.WriteFile(p1, []byte("bots:\n  my-bot:\n    token_env: T\n    git:\n      user_email: my-bot@example.com\nroles:\n  watcher: [my-bot]\n  coder: [my-bot]\nrepos:\n  - repo:\n      owner: acme\n      name: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p1)
	if err != nil {
		t.Fatalf("Load(email-only) = %v", err)
	}
	bot := cfg.Bots["my-bot"]
	if bot.Git.UserName != "my-bot" || bot.Git.UserEmail != "my-bot@example.com" || bot.ForkOwner != "my-bot" {
		t.Fatalf("got bot=%+v, want user_name=my-bot user_email=my-bot@example.com fork_owner=my-bot", bot)
	}

	// user_name without user_email is rejected.
	p2 := filepath.Join(dir, "name-only.yaml")
	if err := os.WriteFile(p2, []byte("bots:\n  my-bot:\n    token_env: T\n    git:\n      user_name: my-bot\nroles:\n  watcher: [my-bot]\n  coder: [my-bot]\nrepos:\n  - repo:\n      owner: acme\n      name: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p2); err == nil {
		t.Fatal("expected error when git.user_name is set without git.user_email")
	}

	// Control characters (including newline-only) are rejected.
	p3 := filepath.Join(dir, "bad-chars.yaml")
	if err := os.WriteFile(p3, []byte("bots:\n  my-bot:\n    token_env: T\n    git:\n      user_name: \"\\n\"\n      user_email: my-bot@example.com\nroles:\n  watcher: [my-bot]\n  coder: [my-bot]\nrepos:\n  - repo:\n      owner: acme\n      name: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p3); err == nil {
		t.Fatal("expected error for newline in git.user_name")
	}
}
