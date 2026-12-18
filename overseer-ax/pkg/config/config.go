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
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"gopkg.in/yaml.v3"
)

// Config is the top-level YAML configuration for overseer-ax.
type Config struct {
	StorePath string               `yaml:"store_path"`
	GitHub    GitHubConfig         `yaml:"github"`
	Bots      map[string]BotConfig `yaml:"bots"`
	Roles     RoleConfig           `yaml:"roles"`
	AX        AXConfig             `yaml:"ax"`
	Agent     AgentConfig          `yaml:"agent"`
	Engine    EngineConfig         `yaml:"engine"`
	Repos     []RepoConfig         `yaml:"repos"`
}

// BotConfig configures a single bot identity (credentials, commit author, and fork).
type BotConfig struct {
	// TokenEnv names the env var holding the bot's PAT (e.g. "GITHUB_TOKEN_WATCHER").
	// Switching to a GitHub App later adds app_id/installation_id/private_key_path
	// behind the same vcs.TokenSource interface.
	TokenEnv  string    `yaml:"token_env"`
	Git       GitConfig `yaml:"git"`
	ForkOwner string    `yaml:"fork_owner"` // optional; defaults to the bot login when repo.use_fork is true
}

// RoleConfig assigns configured bot logins to functional pools (matching upstream Overseer).
type RoleConfig struct {
	Watcher  []string `yaml:"watcher"`  // required (>= 1): polls repos, posts lifecycle comments, manages labels
	Coder    []string `yaml:"coder"`    // required (>= 1): implements fixes, pushes branches, opens PRs, replies to feedback
	Reviewer []string `yaml:"reviewer"` // optional: submits automated PR reviews (omitting skips review turns)
	Agent    []string `yaml:"agent"`    // optional: runs triage/plan (defaults to watcher when omitted)
}

// GitConfig configures commit author/committer identity inside agent sandboxes.
// Both fields are optional; when user_email is set without user_name, user_name
// defaults to the bot's login.
type GitConfig struct {
	UserName  string `yaml:"user_name"`
	UserEmail string `yaml:"user_email"`
}

// GitHubConfig selects shared GitHub client settings across all bots.
type GitHubConfig struct {
	BaseURL        string   `yaml:"base_url"` // optional for GitHub Enterprise / tests
	CacheDir       string   `yaml:"cache_dir"`
	AllowlistedBot []string `yaml:"allowlisted_bots"`
}

// AXConfig configures the AX gRPC control plane and callback server.
type AXConfig struct {
	ServerAddr        string `yaml:"server_addr"`         // e.g. "ax-server.ax-system.svc.cluster.local:8080"
	Atespace          string `yaml:"atespace"`            // default "default"
	CallbackListen    string `yaml:"callback_listen"`     // e.g. ":8090"
	CallbackURL       string `yaml:"callback_url"`        // URL reachable from sandbox via Gateway
	AgentGateway      string `yaml:"agent_gateway"`       // Gateway bound to task turns (RO git + LLM + callback)
	SetupGateway      string `yaml:"setup_gateway"`       // Gateway bound to Workspace pre-warm setup
	UseActorJWT       bool   `yaml:"use_actor_jwt"`       // true on Substrate v1.1+; false uses per-turn bearer token
	ActorJWTIssuer    string `yaml:"actor_jwt_issuer"`    // optional expected issuer
	ActorJWTAudience  string `yaml:"actor_jwt_audience"`  // optional expected audience
	DebugTasks        bool   `yaml:"debug_tasks"`         // enables spec.debug (ax ssh); default false
	MaxResultBytes    int64  `yaml:"max_result_bytes"`    // default 32 MiB
	WorkspaceRotateAt string `yaml:"workspace_rotate_at"` // optional date suffix override; defaults to YYYYMMDD UTC
}

// AgentConfig configures the container image and Antigravity CLI command.
type AgentConfig struct {
	// Image must be pinned by @sha256 digest (AX rejects mutable tags).
	Image string `yaml:"image"`
	// Command is executed by overseer-wrap (e.g. ["antigravity", "--prompt-file", "/workspace/.overseer/prompt.md"]).
	Command []string `yaml:"command"`
	// AllowApprove permits review turns to submit GitHub APPROVE (default false: downgrades to COMMENT).
	AllowApprove bool `yaml:"allow_approve"`
}

// EngineConfig controls polling, concurrency, and timeout defaults.
type EngineConfig struct {
	PollInterval       time.Duration `yaml:"poll_interval"`
	SweepInterval      time.Duration `yaml:"sweep_interval"`
	MaxConcurrentTurns int           `yaml:"max_concurrent_turns"`
	TurnTimeout        time.Duration `yaml:"turn_timeout"`
	TurnGracePeriod    time.Duration `yaml:"turn_grace_period"`
	LockTTL            time.Duration `yaml:"lock_ttl"`
	MaxDiffBytes       int           `yaml:"max_diff_bytes"`
	DryRun             bool          `yaml:"dry_run"`
}

// RepoConfig configures one monitored repository.
type RepoConfig struct {
	Repo          domain.RepoRef `yaml:"repo"`
	DefaultBranch string         `yaml:"default_branch"`
	TriggerLabel  string         `yaml:"trigger_label"`
	MinNumber     int            `yaml:"min_number"`
	TrustedUsers  []string       `yaml:"trusted_users"`
	AllowedLabels []string       `yaml:"allowed_labels"` // allowlist for triage label writes
	SetupCommands []string       `yaml:"setup_commands"` // e.g. ["go mod download"]
	BranchPrefix  string         `yaml:"branch_prefix"`  // default "overseer/"
	UseFork       bool           `yaml:"use_fork"`
	GitCacheDir   string         `yaml:"git_cache_dir"` // local bare repo cache for bundle pushes
}

// Load reads, defaults, and validates a YAML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.StorePath == "" {
		c.StorePath = "overseer-ax.db"
	}
	for login, bot := range c.Bots {
		bot.TokenEnv = strings.TrimSpace(bot.TokenEnv)
		bot.ForkOwner = strings.TrimSpace(bot.ForkOwner)
		if strings.TrimSpace(bot.Git.UserEmail) != "" && strings.TrimSpace(bot.Git.UserName) == "" && !strings.ContainsAny(bot.Git.UserName, "\r\n\x00") {
			bot.Git.UserName = strings.TrimSpace(login)
		}
		if bot.ForkOwner == "" {
			bot.ForkOwner = strings.TrimSpace(login)
		}
		c.Bots[login] = bot
	}
	if c.AX.Atespace == "" {
		c.AX.Atespace = "default"
	}
	if c.AX.CallbackListen == "" {
		c.AX.CallbackListen = ":8090"
	}
	if c.AX.MaxResultBytes == 0 {
		c.AX.MaxResultBytes = 32 << 20
	}
	if c.Engine.PollInterval == 0 {
		c.Engine.PollInterval = 2 * time.Minute
	}
	if c.Engine.SweepInterval == 0 {
		c.Engine.SweepInterval = 30 * time.Second
	}
	if c.Engine.MaxConcurrentTurns == 0 {
		c.Engine.MaxConcurrentTurns = 5
	}
	if c.Engine.TurnTimeout == 0 {
		c.Engine.TurnTimeout = 20 * time.Minute
	}
	if c.Engine.TurnGracePeriod == 0 {
		c.Engine.TurnGracePeriod = 5 * time.Minute
	}
	if c.Engine.LockTTL == 0 {
		c.Engine.LockTTL = c.Engine.TurnTimeout + c.Engine.TurnGracePeriod
	}
	if c.Engine.MaxDiffBytes == 0 {
		c.Engine.MaxDiffBytes = 256 << 10
	}
	if len(c.Agent.Command) == 0 {
		c.Agent.Command = []string{"/usr/local/bin/ax-launcher"}
	}
	for i := range c.Repos {
		if c.Repos[i].Repo.Host == "" {
			c.Repos[i].Repo.Host = "github.com"
		}
		if c.Repos[i].DefaultBranch == "" {
			c.Repos[i].DefaultBranch = "main"
		}
		if c.Repos[i].TriggerLabel == "" {
			c.Repos[i].TriggerLabel = "overseer"
		}
		if c.Repos[i].BranchPrefix == "" {
			c.Repos[i].BranchPrefix = "overseer/"
		}
	}
}

func (c *Config) Validate() error {
	if err := validateBotsAndRoles(c.Bots, c.Roles); err != nil {
		return err
	}
	if c.AX.UseActorJWT {
		return fmt.Errorf("ax.use_actor_jwt is not yet supported until ActorJWTVerifier is wired")
	}
	if c.AX.MaxResultBytes < 0 {
		return fmt.Errorf("ax.max_result_bytes must be >= 0")
	}
	if len(c.Repos) == 0 {
		return fmt.Errorf("at least one repo is required")
	}
	seenRepos := make(map[string]bool, len(c.Repos))
	for _, r := range c.Repos {
		if r.Repo.Owner == "" || r.Repo.Name == "" {
			return fmt.Errorf("repo owner and name are required")
		}
		key := r.Repo.String()
		if seenRepos[key] {
			return fmt.Errorf("duplicate repo %s", key)
		}
		seenRepos[key] = true
	}
	if c.Engine.PollInterval <= 0 {
		return fmt.Errorf("engine.poll_interval must be > 0")
	}
	if c.Engine.SweepInterval <= 0 {
		return fmt.Errorf("engine.sweep_interval must be > 0")
	}
	if c.Engine.MaxConcurrentTurns < 1 {
		return fmt.Errorf("engine.max_concurrent_turns must be >= 1")
	}
	if c.Engine.TurnTimeout <= 0 {
		return fmt.Errorf("engine.turn_timeout must be > 0")
	}
	if c.Engine.TurnGracePeriod < 0 {
		return fmt.Errorf("engine.turn_grace_period must be >= 0")
	}
	if c.Engine.LockTTL <= 0 {
		return fmt.Errorf("engine.lock_ttl must be > 0")
	}
	if c.Engine.LockTTL < c.Engine.TurnTimeout+c.Engine.TurnGracePeriod {
		return fmt.Errorf("engine.lock_ttl (%s) must be >= engine.turn_timeout + engine.turn_grace_period (%s)", c.Engine.LockTTL, c.Engine.TurnTimeout+c.Engine.TurnGracePeriod)
	}
	if c.Engine.MaxDiffBytes < 0 {
		return fmt.Errorf("engine.max_diff_bytes must be >= 0")
	}
	return nil
}

func validateBotsAndRoles(bots map[string]BotConfig, roles RoleConfig) error {
	if len(bots) == 0 {
		return fmt.Errorf("bots: at least one bot is required")
	}
	seenLower := make(map[string]string, len(bots))
	for login, bot := range bots {
		if strings.TrimSpace(login) == "" {
			return fmt.Errorf("bots: bot login must not be empty")
		}
		ll := strings.ToLower(login)
		if prev, dup := seenLower[ll]; dup {
			return fmt.Errorf("bots: duplicate bot login %q and %q", prev, login)
		}
		seenLower[ll] = login
		if strings.TrimSpace(bot.TokenEnv) == "" {
			return fmt.Errorf("bots.%s.token_env is required", login)
		}
		if err := validateGitConfig(login, bot.Git); err != nil {
			return err
		}
	}
	if len(roles.Watcher) == 0 {
		return fmt.Errorf("roles.watcher: at least one bot is required")
	}
	if len(roles.Coder) == 0 {
		return fmt.Errorf("roles.coder: at least one bot is required")
	}
	for roleName, pool := range map[string][]string{
		"watcher":  roles.Watcher,
		"coder":    roles.Coder,
		"reviewer": roles.Reviewer,
		"agent":    roles.Agent,
	} {
		for _, login := range pool {
			if _, ok := bots[login]; !ok {
				return fmt.Errorf("roles.%s references unknown bot %q (must be defined under bots)", roleName, login)
			}
		}
	}
	return nil
}

func validateGitConfig(login string, g GitConfig) error {
	if strings.ContainsAny(g.UserName, "\r\n\x00") {
		return fmt.Errorf("bots.%s.git.user_name must not contain control characters", login)
	}
	if strings.ContainsAny(g.UserEmail, "\r\n\x00") {
		return fmt.Errorf("bots.%s.git.user_email must not contain control characters", login)
	}
	if strings.TrimSpace(g.UserName) != "" && strings.TrimSpace(g.UserEmail) == "" {
		return fmt.Errorf("bots.%s.git.user_email is required when git.user_name is set", login)
	}
	return nil
}
