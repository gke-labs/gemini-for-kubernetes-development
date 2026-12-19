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

package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/prompts"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/rules"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime/ax"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/store"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
)

const (
	planCommentKey = "plan"
	cleanupTimeout = 30 * time.Second
)

// TurnRegistrar registers per-turn callback payloads and bearer tokens.
// *ax.CallbackServer implements this interface.
type TurnRegistrar interface {
	RegisterTurn(turnID, token string, prompt domain.PromptPayload)
	UnregisterTurn(turnID string)
}

// Options configures an Engine instance.
type Options struct {
	Config    *config.Config
	Providers map[string]map[string]vcs.Provider // keyed by RepoRef.String() -> botLogin -> Provider
	Executor  runtime.Executor                   // may be nil when DryRun is true
	Store     store.Store
	Rules     *rules.Set
	Registrar TurnRegistrar // optional
	Logger    *slog.Logger
	Now       func() time.Time
	// BeforeStart is an optional test hook called right before Redecide.
	BeforeStart func(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID)
}

type turnLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Engine runs the Overseer-on-AX poll, rule evaluation, dispatch, output
// application, and orphan-sweep loops.
type Engine struct {
	cfg         *config.Config
	providers   map[string]map[string]vcs.Provider
	reposByKey  map[string]config.RepoConfig
	exec        runtime.Executor
	store       store.Store
	rules       *rules.Set
	registrar   TurnRegistrar
	logger      *slog.Logger
	nowFn       func() time.Time
	beforeStart func(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID)

	mu     sync.Mutex
	turnMu map[string]*turnLockEntry
}

// New validates opts and returns an Engine.
func New(opts Options) (*Engine, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("engine: config is required")
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("engine: store is required")
	}
	if opts.Rules == nil {
		return nil, fmt.Errorf("engine: rules are required")
	}
	if !opts.Config.Engine.DryRun && opts.Executor == nil {
		return nil, fmt.Errorf("engine: executor is required when dry_run is false")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if len(opts.Config.Roles.Watcher) == 0 {
		return nil, fmt.Errorf("engine: roles.watcher must contain at least one bot")
	}
	if len(opts.Config.Roles.Coder) == 0 {
		return nil, fmt.Errorf("engine: roles.coder must contain at least one bot")
	}
	reposByKey := make(map[string]config.RepoConfig, len(opts.Config.Repos))
	for _, r := range opts.Config.Repos {
		key := r.Repo.String()
		byBot, ok := opts.Providers[key]
		if !ok {
			return nil, fmt.Errorf("engine: missing vcs providers for repo %s", key)
		}
		for _, pool := range [][]string{
			opts.Config.Roles.Watcher,
			opts.Config.Roles.Coder,
			opts.Config.Roles.Reviewer,
			opts.Config.Roles.Agent,
		} {
			for _, login := range pool {
				if _, ok := byBot[login]; !ok {
					return nil, fmt.Errorf("engine: missing vcs provider for repo %s bot %q", key, login)
				}
			}
		}
		reposByKey[key] = r
	}
	return &Engine{
		cfg:         opts.Config,
		providers:   opts.Providers,
		reposByKey:  reposByKey,
		exec:        opts.Executor,
		store:       opts.Store,
		rules:       opts.Rules,
		registrar:   opts.Registrar,
		logger:      logger,
		nowFn:       nowFn,
		beforeStart: opts.BeforeStart,
		turnMu:      make(map[string]*turnLockEntry),
	}, nil
}

func (e *Engine) lockTurn(turnID string) func() {
	e.mu.Lock()
	entry, ok := e.turnMu[turnID]
	if !ok {
		entry = &turnLockEntry{}
		e.turnMu[turnID] = entry
	}
	entry.refs++
	e.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		e.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(e.turnMu, turnID)
		}
		e.mu.Unlock()
	}
}

// Run runs the poll and sweep loops until ctx is canceled.
func (e *Engine) Run(ctx context.Context) error {
	if err := e.PollOnce(ctx); err != nil {
		e.logger.Error("initial poll failed", "err", err)
	}
	if err := e.SweepOnce(ctx); err != nil {
		e.logger.Error("initial sweep failed", "err", err)
	}

	pollTicker := time.NewTicker(e.cfg.Engine.PollInterval)
	defer pollTicker.Stop()
	sweepTicker := time.NewTicker(e.cfg.Engine.SweepInterval)
	defer sweepTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pollTicker.C:
			if err := e.PollOnce(ctx); err != nil {
				e.logger.Error("poll failed", "err", err)
			}
		case <-sweepTicker.C:
			if err := e.SweepOnce(ctx); err != nil {
				e.logger.Error("sweep failed", "err", err)
			}
		}
	}
}

// PollOnce scans every configured repo and processes eligible issues and PRs.
func (e *Engine) PollOnce(ctx context.Context) error {
	for _, rc := range e.cfg.Repos {
		if err := ctx.Err(); err != nil {
			return err
		}
		prov := e.watcherProvider(rc.Repo.String())
		if err := e.pollRepo(ctx, rc, prov); err != nil {
			e.logger.Error("poll repo failed", "repo", rc.Repo, "err", err)
		}
	}
	return nil
}

func (e *Engine) watcherProvider(repoKey string) vcs.Provider {
	return e.providers[repoKey][e.cfg.Roles.Watcher[0]]
}

func (e *Engine) providerForBot(repoKey, botLogin string) (vcs.Provider, error) {
	if strings.TrimSpace(botLogin) == "" {
		return nil, fmt.Errorf("turn is missing bot_login for repo %s", repoKey)
	}
	byBot, ok := e.providers[repoKey]
	if !ok {
		return nil, fmt.Errorf("unknown repo %s", repoKey)
	}
	p, ok := byBot[botLogin]
	if !ok {
		return nil, fmt.Errorf("unknown bot %q for repo %s", botLogin, repoKey)
	}
	return p, nil
}

func (e *Engine) agentPool() []string {
	if len(e.cfg.Roles.Agent) > 0 {
		return e.cfg.Roles.Agent
	}
	return e.cfg.Roles.Watcher
}

func (e *Engine) nonReviewerBotLogins(extra ...string) []string {
	reviewers := make(map[string]bool, len(e.cfg.Roles.Reviewer))
	for _, r := range e.cfg.Roles.Reviewer {
		reviewers[strings.ToLower(r)] = true
	}
	seen := make(map[string]bool)
	var out []string
	add := func(list []string, force bool) {
		for _, login := range list {
			ll := strings.ToLower(login)
			if ll == "" || seen[ll] || (!force && reviewers[ll]) {
				continue
			}
			seen[ll] = true
			out = append(out, login)
		}
	}
	add(e.cfg.Roles.Watcher, false)
	add(e.cfg.Roles.Coder, false)
	add(e.cfg.Roles.Agent, false)
	add(extra, true)
	return out
}

func pickLeastLoaded(pool []string, active []domain.Turn, exclude string) string {
	counts := make(map[string]int, len(pool))
	for _, t := range active {
		counts[strings.ToLower(t.BotLogin)]++
	}
	best := ""
	bestCount := 0
	for _, login := range pool {
		if exclude != "" && strings.EqualFold(login, exclude) {
			continue
		}
		c := counts[strings.ToLower(login)]
		if best == "" || c < bestCount {
			best = login
			bestCount = c
		}
	}
	if best == "" && len(pool) > 0 {
		return pool[0]
	}
	return best
}

func (e *Engine) pickBot(kind domain.TurnKind, active []domain.Turn, prAuthor string) (string, bool) {
	switch kind {
	case domain.TurnTriage:
		return pickLeastLoaded(e.agentPool(), active, ""), true
	case domain.TurnPlan:
		// Pin plan turns to a single agent bot so UpsertKeyedComment edits one
		// comment in place instead of creating duplicates across agent bots.
		return e.agentPool()[0], true
	case domain.TurnImplement, domain.TurnFix:
		return pickLeastLoaded(e.cfg.Roles.Coder, active, ""), true
	case domain.TurnCareComments, domain.TurnCareRebase, domain.TurnCareCI:
		for _, c := range e.cfg.Roles.Coder {
			if strings.EqualFold(c, prAuthor) {
				return c, true
			}
		}
		return e.cfg.Roles.Coder[0], true
	case domain.TurnReview:
		if len(e.cfg.Roles.Reviewer) == 0 {
			return "", false
		}
		return pickLeastLoaded(e.cfg.Roles.Reviewer, active, prAuthor), true
	default:
		return e.cfg.Roles.Watcher[0], true
	}
}

func (e *Engine) pollRepo(ctx context.Context, rc config.RepoConfig, prov vcs.Provider) error {
	t := rc.TriggerLabel
	issues, err := prov.ListIssues(ctx, rc.Repo, vcs.ListFilter{
		State:  "open",
		Labels: []string{t, t + "/triage", t + "/plan", t + "/implement"},
	})
	if err != nil {
		return fmt.Errorf("list issues: %w", err)
	}
	for i := range issues {
		iss := issues[i]
		e.trackStopReset(ctx, rc.Repo, domain.ItemIssue, iss.ID, iss.Labels, t)
		if err := e.processIssue(ctx, rc, prov, iss); err != nil {
			e.logger.Error("process issue failed", "repo", rc.Repo, "issue", iss.ID, "err", err)
		}
	}

	seenPRs := make(map[domain.ItemID]bool)
	var prs []domain.Proposal
	for _, coder := range e.cfg.Roles.Coder {
		batch, err := prov.ListProposals(ctx, rc.Repo, vcs.ListFilter{
			State:  "open",
			Author: coder,
		})
		if err != nil {
			return fmt.Errorf("list proposals for %s: %w", coder, err)
		}
		for _, pr := range batch {
			if !seenPRs[pr.ID] {
				seenPRs[pr.ID] = true
				prs = append(prs, pr)
			}
		}
	}
	for i := range prs {
		pr := prs[i]
		// Hydrate full details (mergeable tri-state, review status, closing issues).
		full, err := prov.GetProposal(ctx, rc.Repo, pr.ID)
		if err != nil {
			e.logger.Error("get proposal failed", "repo", rc.Repo, "pr", pr.ID, "err", err)
			continue
		}
		e.trackStopReset(ctx, rc.Repo, domain.ItemProposal, full.ID, full.Labels, t)
		if err := e.processProposal(ctx, rc, prov, full); err != nil {
			e.logger.Error("process proposal failed", "repo", rc.Repo, "pr", full.ID, "err", err)
		}
	}
	return nil
}

func (e *Engine) trackStopReset(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, labels []string, trigger string) {
	hasStop := domain.HasLabel(labels, trigger+"/stop")
	wasStopped, err := e.store.GetStoppedSeen(ctx, repo, kind, id)
	if err != nil {
		e.logger.Warn("failed to read stopped state", "repo", repo, "kind", kind, "id", id, "err", err)
		return
	}
	if hasStop {
		if !wasStopped {
			if err := e.store.SetStoppedSeen(ctx, repo, kind, id, true); err != nil {
				e.logger.Warn("failed to record stopped state", "repo", repo, "kind", kind, "id", id, "err", err)
			}
		}
		return
	}
	if wasStopped {
		if err := e.store.SetPauseResetAt(ctx, repo, kind, id, e.nowFn()); err != nil {
			e.logger.Warn("failed to record pause reset", "repo", repo, "kind", kind, "id", id, "err", err)
			return
		}
		if err := e.store.SetStoppedSeen(ctx, repo, kind, id, false); err != nil {
			e.logger.Warn("failed to clear stopped state", "repo", repo, "kind", kind, "id", id, "err", err)
		}
	}
}

func (e *Engine) buildIssueEval(ctx context.Context, rc config.RepoConfig, prov vcs.Provider, iss domain.Issue) (rules.EvalInput, error) {
	runsByRule, err := e.loadRunsByRule(ctx, rc.Repo, domain.ItemIssue, iss.ID, e.rules.Issues)
	if err != nil {
		return rules.EvalInput{}, err
	}
	pauseAt, err := e.store.GetPauseResetAt(ctx, rc.Repo, domain.ItemIssue, iss.ID)
	if err != nil {
		return rules.EvalInput{}, err
	}
	return rules.EvalInput{
		ItemKind:     domain.ItemIssue,
		Issue:        &iss,
		TriggerLabel: rc.TriggerLabel,
		BotLogin:     prov.BotIdentity(),
		MinNumber:    rc.MinNumber,
		RunsByRule:   runsByRule,
		PauseResetAt: pauseAt,
		Now:          e.nowFn(),
	}, nil
}

func (e *Engine) buildProposalEval(ctx context.Context, rc config.RepoConfig, prov vcs.Provider, pr domain.Proposal) (rules.EvalInput, error) {
	comments, err := prov.ListComments(ctx, rc.Repo, pr.ID)
	if err != nil {
		return rules.EvalInput{}, fmt.Errorf("list comments: %w", err)
	}
	cids := make([]domain.CommentID, len(comments))
	for i, c := range comments {
		cids[i] = c.ID
	}
	acked, err := e.store.AckedComments(ctx, rc.Repo, cids)
	if err != nil {
		return rules.EvalInput{}, fmt.Errorf("acked comments: %w", err)
	}
	checks, err := prov.GetChecks(ctx, rc.Repo, pr.HeadSHA)
	if err != nil {
		return rules.EvalInput{}, fmt.Errorf("get checks: %w", err)
	}
	var closingLabels []string
	for _, cid := range pr.ClosingIssueIDs {
		ci, err := prov.GetIssue(ctx, rc.Repo, cid)
		if err != nil {
			if errors.Is(err, vcs.ErrNotFound) {
				continue
			}
			return rules.EvalInput{}, fmt.Errorf("get closing issue %s: %w", cid, err)
		}
		closingLabels = append(closingLabels, ci.Labels...)
	}
	runsByRule, err := e.loadRunsByRule(ctx, rc.Repo, domain.ItemProposal, pr.ID, e.rules.PRs)
	if err != nil {
		return rules.EvalInput{}, err
	}
	pauseAt, err := e.store.GetPauseResetAt(ctx, rc.Repo, domain.ItemProposal, pr.ID)
	if err != nil {
		return rules.EvalInput{}, err
	}
	return rules.EvalInput{
		ItemKind:           domain.ItemProposal,
		Proposal:           &pr,
		TriggerLabel:       rc.TriggerLabel,
		BotLogin:           prov.BotIdentity(),
		CoderLogins:        e.cfg.Roles.Coder,
		IgnoreAuthors:      e.nonReviewerBotLogins(pr.Author),
		MinNumber:          rc.MinNumber,
		Comments:           comments,
		AckedComments:      acked,
		Checks:             checks,
		ClosingIssueLabels: closingLabels,
		RunsByRule:         runsByRule,
		PauseResetAt:       pauseAt,
		Now:                e.nowFn(),
	}, nil
}

func (e *Engine) loadRunsByRule(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, rs []rules.Rule) (map[string][]domain.RunRecord, error) {
	out := make(map[string][]domain.RunRecord, len(rs))
	for _, r := range rs {
		recs, err := e.store.RunsForRule(ctx, repo, kind, id, r.Name)
		if err != nil {
			return nil, err
		}
		if len(recs) > 0 {
			out[r.Name] = recs
		}
	}
	return out, nil
}

func (e *Engine) processIssue(ctx context.Context, rc config.RepoConfig, prov vcs.Provider, iss domain.Issue) error {
	in, err := e.buildIssueEval(ctx, rc, prov, iss)
	if err != nil {
		return err
	}
	dec := e.rules.Decide(in)
	return e.executeDecision(ctx, rc, prov, domain.ItemIssue, iss.ID, &iss, nil, in, dec)
}

func (e *Engine) processProposal(ctx context.Context, rc config.RepoConfig, prov vcs.Provider, pr domain.Proposal) error {
	in, err := e.buildProposalEval(ctx, rc, prov, pr)
	if err != nil {
		return err
	}
	dec := e.rules.Decide(in)
	return e.executeDecision(ctx, rc, prov, domain.ItemProposal, pr.ID, nil, &pr, in, dec)
}

func (e *Engine) executeDecision(
	ctx context.Context,
	rc config.RepoConfig,
	prov vcs.Provider,
	kind domain.ItemKind,
	id domain.ItemID,
	iss *domain.Issue,
	pr *domain.Proposal,
	in rules.EvalInput,
	dec rules.Decision,
) error {
	switch dec.Action {
	case rules.ActionNone, rules.ActionDrop:
		return nil

	case rules.ActionLabel:
		e.logger.Info("decision: label", "repo", rc.Repo, "kind", kind, "id", id, "rule", dec.RuleName, "add", dec.AddLabels, "remove", dec.RemoveLabels, "dry_run", e.cfg.Engine.DryRun)
		if e.cfg.Engine.DryRun {
			return nil
		}
		return e.applyLabels(ctx, prov, rc.Repo, id, dec.AddLabels, dec.RemoveLabels)

	case rules.ActionGiveUp:
		e.logger.Info("decision: give_up", "repo", rc.Repo, "kind", kind, "id", id, "rule", dec.RuleName, "reason", dec.Reason, "dry_run", e.cfg.Engine.DryRun)
		if e.cfg.Engine.DryRun {
			return nil
		}
		if err := e.applyLabels(ctx, prov, rc.Repo, id, dec.AddLabels, dec.RemoveLabels); err != nil {
			return err
		}
		if domain.HasLabel(dec.AddLabels, rc.TriggerLabel+"/stop") {
			if err := e.store.SetStoppedSeen(ctx, rc.Repo, kind, id, true); err != nil {
				e.logger.Warn("failed to record stopped state on give_up", "repo", rc.Repo, "kind", kind, "id", id, "err", err)
			}
		}
		body := dec.CommentBody
		if body == "" {
			body = fmt.Sprintf("Stopping automated attempts on rule `%s`: %s. Remove `%s/stop` to retry.", dec.RuleName, dec.Reason, rc.TriggerLabel)
		}
		body += "\n\n<!-- overseer:ignore -->"
		_, err := prov.PostComment(ctx, rc.Repo, id, body)
		return err

	case rules.ActionDispatch:
		e.logger.Info("decision: dispatch", "repo", rc.Repo, "kind", kind, "id", id, "rule", dec.RuleName, "turn_kind", dec.TurnKind, "access", dec.Access, "dry_run", e.cfg.Engine.DryRun)
		if e.cfg.Engine.DryRun {
			return nil
		}
		return e.dispatch(ctx, rc, prov, kind, id, iss, pr, in, dec)

	default:
		return fmt.Errorf("unknown decision action %q", dec.Action)
	}
}

func (e *Engine) dispatch(
	ctx context.Context,
	rc config.RepoConfig,
	prov vcs.Provider,
	kind domain.ItemKind,
	id domain.ItemID,
	iss *domain.Issue,
	pr *domain.Proposal,
	in rules.EvalInput,
	dec rules.Decision,
) error {
	// Check global concurrency cap.
	active, err := e.store.ListActiveTurns(ctx)
	if err != nil {
		return err
	}
	if len(active) >= e.cfg.Engine.MaxConcurrentTurns {
		e.logger.Info("concurrency cap reached, skipping dispatch", "active", len(active), "max", e.cfg.Engine.MaxConcurrentTurns, "id", id)
		return nil
	}

	// Check per-item active turn.
	hasActive, err := e.store.HasActiveTurnForItem(ctx, rc.Repo, kind, id)
	if err != nil {
		return err
	}
	if hasActive {
		return nil
	}

	if dec.TurnKind == domain.TurnReview && len(e.cfg.Roles.Reviewer) == 0 {
		e.logger.Info("skipping dispatch: no reviewer bot configured", "repo", rc.Repo, "kind", kind, "id", id)
		return nil
	}

	turnID := uuid.NewString()[:12]
	acquired, err := e.store.TryAcquireLock(ctx, rc.Repo, kind, id, turnID, e.cfg.Engine.LockTTL)
	if err != nil {
		return err
	}
	if !acquired {
		return nil
	}
	releaseLock := true
	defer func() {
		if releaseLock {
			relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer relCancel()
			_ = e.store.ReleaseLock(relCtx, rc.Repo, kind, id, turnID)
		}
	}()

	if e.beforeStart != nil {
		e.beforeStart(ctx, rc.Repo, kind, id)
	}

	// Pre-dispatch Redecide: re-fetch live state and drop stale work without counting an attempt.
	freshIn, freshIss, freshPR, err := e.refetch(ctx, rc, prov, kind, id)
	if err != nil {
		return fmt.Errorf("redecide refetch: %w", err)
	}
	freshDec := e.rules.Decide(freshIn)
	if freshDec.Action != rules.ActionDispatch || freshDec.RuleName != dec.RuleName {
		e.logger.Info("redecide dropped stale task", "repo", rc.Repo, "kind", kind, "id", id, "old_rule", dec.RuleName, "new_action", freshDec.Action, "new_rule", freshDec.RuleName, "reason", freshDec.Reason)
		return nil
	}
	iss, pr, in, dec = freshIss, freshPR, freshIn, freshDec
	if dec.TurnKind == domain.TurnReview && len(e.cfg.Roles.Reviewer) == 0 {
		e.logger.Info("skipping dispatch: no reviewer bot configured", "repo", rc.Repo, "kind", kind, "id", id)
		return nil
	}

	// Build prompt with prior session summaries and optional plan/diff.
	sessionID := domain.SessionKey(rc.Repo, kind, id)
	recent, err := e.store.ListRecentTurns(ctx, sessionID, 5)
	if err != nil {
		return err
	}
	var summaries []string
	for _, rt := range recent {
		if rt.Summary != "" {
			summaries = append(summaries, fmt.Sprintf("[%s / %s] %s", rt.RuleName, rt.State, rt.Summary))
		}
	}

	renderIn := prompts.RenderInput{
		Kind:           dec.TurnKind,
		Repo:           rc.Repo,
		Issue:          iss,
		Proposal:       pr,
		Comments:       in.Comments,
		Checks:         in.Checks,
		PriorSummaries: summaries,
	}
	if dec.TurnKind == domain.TurnImplement {
		comments, err := prov.ListComments(ctx, rc.Repo, id)
		if err != nil {
			return fmt.Errorf("list comments: %w", err)
		}
		renderIn.Comments = comments
		renderIn.PlanComment = findKeyedComment(comments, planCommentKey, e.agentPool())
	}
	if pr != nil && (dec.TurnKind == domain.TurnReview || dec.TurnKind == domain.TurnCareComments || dec.TurnKind == domain.TurnCareCI) {
		diff, err := prov.GetDiff(ctx, rc.Repo, pr.ID, e.cfg.Engine.MaxDiffBytes)
		if err != nil {
			return fmt.Errorf("get diff: %w", err)
		}
		renderIn.Diff = diff
	}

	promptText, err := prompts.Render(renderIn)
	if err != nil {
		return fmt.Errorf("render prompt: %w", err)
	}

	// Ensure pre-warmed Workspace exists.
	wsName, err := e.exec.EnsureWorkspace(ctx, runtime.WorkspaceSpec{
		Repo:          rc.Repo,
		CloneURL:      prov.CloneURL(rc.Repo),
		DefaultBranch: rc.DefaultBranch,
		Image:         e.cfg.Agent.Image,
		SetupCommands: rc.SetupCommands,
		SetupGateway:  e.cfg.AX.SetupGateway,
	})
	if err != nil {
		return fmt.Errorf("ensure workspace: %w", err)
	}

	var prAuthor string
	if pr != nil {
		prAuthor = pr.Author
	}
	botLogin, ok := e.pickBot(dec.TurnKind, active, prAuthor)
	if !ok {
		e.logger.Info("skipping dispatch: no bot configured for turn kind", "repo", rc.Repo, "kind", kind, "id", id, "turn_kind", dec.TurnKind)
		return nil
	}
	botCfg := e.cfg.Bots[botLogin]

	now := e.nowFn()
	turn := domain.Turn{
		ID:            turnID,
		SessionID:     sessionID,
		Repo:          rc.Repo,
		ItemKind:      kind,
		ItemID:        id,
		RuleName:      dec.RuleName,
		Kind:          dec.TurnKind,
		Access:        dec.Access,
		BotLogin:      botLogin,
		State:         domain.TurnQueued,
		BaseBranch:    rc.DefaultBranch,
		Attempt:       len(in.RunsByRule[dec.RuleName]) + 1,
		CreatedAt:     now,
		AckCommentIDs: dec.AckCommentIDs,
	}
	payload := domain.PromptPayload{
		TurnID:         turnID,
		SessionID:      sessionID,
		Kind:           dec.TurnKind,
		Access:         dec.Access,
		RepoCloneURL:   prov.CloneURL(rc.Repo),
		BaseBranch:     rc.DefaultBranch,
		Prompt:         promptText,
		TimeoutSeconds: int(e.cfg.Engine.TurnTimeout.Seconds()),
		AgentCommand:   e.cfg.Agent.Command,
		GitUserName:    strings.TrimSpace(botCfg.Git.UserName),
		GitUserEmail:   strings.TrimSpace(botCfg.Git.UserEmail),
	}

	if iss != nil {
		turn.ItemUpdatedAt = iss.UpdatedAt
		// Include a UTC timestamp so retrying a fix after a previous PR is closed
		// does not collide with a leftover branch on the fork.
		turn.HeadBranch = fmt.Sprintf("%sissue-%s-%s", rc.BranchPrefix, iss.ID, now.UTC().Format("20060102-150405"))
		payload.WorkBranch = turn.HeadBranch
	} else if pr != nil {
		turn.ItemUpdatedAt = pr.UpdatedAt
		turn.HeadSHA = pr.HeadSHA
		turn.BaseBranch = pr.BaseBranch
		turn.HeadBranch = pr.HeadBranch
		payload.BaseBranch = pr.BaseBranch
		payload.BaseSHA = pr.BaseSHA
		payload.HeadRepoCloneURL = pr.HeadRepoCloneURL
		payload.HeadBranch = pr.HeadBranch
		payload.ExpectedHeadSHA = pr.HeadSHA
		payload.WorkBranch = pr.HeadBranch
	}

	if err := e.store.CreateTurn(ctx, turn); err != nil {
		return fmt.Errorf("create turn: %w", err)
	}

	var turnToken string
	if !e.cfg.AX.UseActorJWT {
		tok, err := ax.NewTurnToken()
		if err != nil {
			return fmt.Errorf("new turn token: %w", err)
		}
		turnToken = tok
	}
	if e.registrar != nil {
		e.registrar.RegisterTurn(turnID, turnToken, payload)
	}

	extID, err := e.exec.Start(ctx, runtime.RunRequest{
		TurnID:        turnID,
		SessionID:     sessionID,
		Repo:          rc.Repo,
		WorkspaceName: wsName,
		GatewayName:   e.cfg.AX.AgentGateway,
		Labels: map[string]string{
			"overseer.dev/repo":      rc.Repo.Slug(),
			"overseer.dev/item-kind": string(kind),
			"overseer.dev/item-id":   string(id),
			"overseer.dev/rule":      dec.RuleName,
		},
		Access:      dec.Access,
		CallbackURL: e.cfg.AX.CallbackURL,
		TurnToken:   turnToken,
		Timeout:     e.cfg.Engine.TurnTimeout,
		Debug:       e.cfg.AX.DebugTasks,
	})
	if err != nil {
		if e.registrar != nil {
			e.registrar.UnregisterTurn(turnID)
		}
		fin := e.nowFn()
		turn.State = domain.TurnFailed
		turn.Error = err.Error()
		turn.FinishedAt = &fin
		_ = e.store.UpdateTurn(ctx, turn)
		_ = e.recordRun(ctx, turn, turn.HeadSHA, fin)
		return fmt.Errorf("start turn %s: %w", turnID, err)
	}

	started := e.nowFn()
	unlock := e.lockTurn(turnID)
	updated, err := e.store.MarkTurnRunningIfQueued(ctx, turnID, extID, started)
	unlock()
	if err != nil {
		if e.registrar != nil {
			e.registrar.UnregisterTurn(turnID)
		}
		delCtx, delCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer delCancel()
		if delErr := e.exec.Delete(delCtx, extID); delErr != nil {
			e.logger.Warn("delete external task after update failure failed", "turn_id", turnID, "external_id", extID, "err", delErr)
		}
		return fmt.Errorf("update started turn: %w", err)
	}
	if !updated {
		// HandleResult already completed the turn before we recorded external_id.
		delCtx, delCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer delCancel()
		if delErr := e.exec.Delete(delCtx, extID); delErr != nil {
			e.logger.Warn("delete external task after concurrent completion failed", "turn_id", turnID, "external_id", extID, "err", delErr)
		}
		releaseLock = false
		return nil
	}
	releaseLock = false
	e.logger.Info("dispatched turn", "turn_id", turnID, "external_id", extID, "repo", rc.Repo, "kind", kind, "id", id, "rule", dec.RuleName)
	return nil
}

func (e *Engine) refetch(ctx context.Context, rc config.RepoConfig, prov vcs.Provider, kind domain.ItemKind, id domain.ItemID) (rules.EvalInput, *domain.Issue, *domain.Proposal, error) {
	if kind == domain.ItemIssue {
		iss, err := prov.GetIssue(ctx, rc.Repo, id)
		if err != nil {
			return rules.EvalInput{}, nil, nil, err
		}
		in, err := e.buildIssueEval(ctx, rc, prov, iss)
		return in, &iss, nil, err
	}
	pr, err := prov.GetProposal(ctx, rc.Repo, id)
	if err != nil {
		return rules.EvalInput{}, nil, nil, err
	}
	in, err := e.buildProposalEval(ctx, rc, prov, pr)
	return in, nil, &pr, err
}

// HandleResult processes the completion payload posted by overseer-wrap.
// It is idempotent once a turn has been marked applied.
func (e *Engine) HandleResult(ctx context.Context, payload domain.ResultPayload) error {
	unlock := e.lockTurn(payload.TurnID)
	defer unlock()

	turn, err := e.store.GetTurn(ctx, payload.TurnID)
	if err != nil {
		return fmt.Errorf("get turn %s: %w", payload.TurnID, err)
	}
	if turn.AppliedAt != nil {
		return nil
	}

	rc, ok := e.reposByKey[turn.Repo.String()]
	if !ok {
		return fmt.Errorf("unknown repo %s for turn %s", turn.Repo, turn.ID)
	}
	watcherProv := e.watcherProvider(turn.Repo.String())

	inputHeadSHA := turn.HeadSHA
	now := e.nowFn()
	turn.State = payload.State
	if !turn.State.IsTerminal() {
		turn.State = domain.TurnFailed
	}
	turn.OutputJSON = payload.OutputJSON
	turn.LogTail = payload.LogTail
	turn.Error = payload.Error
	turn.FinishedAt = &now

	// Apply structured output on success (enforcing read_only vs read_write privilege boundary).
	if turn.State == domain.TurnSucceeded {
		turnProv, err := e.providerForBot(turn.Repo.String(), turn.BotLogin)
		if err != nil {
			e.logger.Error("resolve bot provider failed", "turn_id", turn.ID, "err", err)
			turn.State = domain.TurnFailed
			turn.Error = err.Error()
		} else if err := e.applyOutput(ctx, rc, turnProv, watcherProv, &turn, payload); err != nil {
			e.logger.Error("apply output failed", "turn_id", turn.ID, "err", err)
			turn.State = domain.TurnFailed
			turn.Error = err.Error()
		}
	}

	// Detach from ctx before terminal persistence and cleanup: when invoked from
	// the callback HTTP handler, client disconnect or sandbox deletion cancels r.Context().
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	// Apply rule lifecycle label hooks (on-success add, on-end remove) using watcher.
	if rule := e.findRule(turn.ItemKind, turn.RuleName); rule != nil {
		var add, remove []string
		if turn.State == domain.TurnSucceeded {
			add = expandLabels(rule.OnSuccessAddLabels, rc.TriggerLabel)
		}
		remove = expandLabels(rule.OnEndRemoveLabels, rc.TriggerLabel)
		if err := e.applyLabels(cleanupCtx, watcherProv, rc.Repo, turn.ItemID, add, remove); err != nil {
			e.logger.Error("apply rule hook labels failed", "turn_id", turn.ID, "err", err)
		}
	}

	applied := e.nowFn()
	turn.AppliedAt = &applied
	updated, err := e.store.UpdateTurnIfUnapplied(cleanupCtx, turn)
	if err != nil {
		return fmt.Errorf("update turn %s: %w", turn.ID, err)
	}
	if !updated {
		return nil
	}
	if err := e.recordRun(cleanupCtx, turn, inputHeadSHA, applied); err != nil {
		e.logger.Error("record run failed", "turn_id", turn.ID, "err", err)
	}

	if e.registrar != nil {
		e.registrar.UnregisterTurn(turn.ID)
	}
	if turn.ExternalID != "" && e.exec != nil && !(e.cfg.AX.DebugTasks && turn.State != domain.TurnSucceeded) {
		if err := e.exec.Delete(cleanupCtx, turn.ExternalID); err != nil {
			e.logger.Warn("delete external task failed", "turn_id", turn.ID, "external_id", turn.ExternalID, "err", err)
		}
	}
	if err := e.store.ReleaseLock(cleanupCtx, turn.Repo, turn.ItemKind, turn.ItemID, turn.ID); err != nil {
		e.logger.Warn("release item lock failed", "turn_id", turn.ID, "err", err)
	}
	return nil
}

func (e *Engine) applyOutput(ctx context.Context, rc config.RepoConfig, prov, labelProv vcs.Provider, turn *domain.Turn, payload domain.ResultPayload) error {
	// Strict privilege boundary: read-only turns may NEVER push code changes.
	if turn.Access != domain.AccessReadWrite && (payload.HasChanges || payload.BundleBase64 != "") {
		return fmt.Errorf("privilege violation: read-only turn %s (%s) returned git changes", turn.ID, turn.Kind)
	}
	if payload.HasChanges != (payload.BundleBase64 != "") {
		return fmt.Errorf("turn %s: inconsistent changes payload (has_changes=%v, bundle_present=%v)", turn.ID, payload.HasChanges, payload.BundleBase64 != "")
	}

	switch turn.Kind {
	case domain.TurnTriage:
		var out domain.TriageOutput
		if err := json.Unmarshal(payload.OutputJSON, &out); err != nil {
			return fmt.Errorf("decode triage output: %w", err)
		}
		turn.Summary = out.Summary
		if out.Comment != "" {
			if _, err := prov.PostComment(ctx, rc.Repo, turn.ItemID, out.Comment); err != nil {
				return err
			}
		}
		var labels []string
		for _, rec := range out.RecommendedLabels {
			if domain.HasLabel(rc.AllowedLabels, rec) {
				labels = append(labels, rec)
			}
		}
		if out.NeedsHuman {
			labels = append(labels, rc.TriggerLabel+"/needs-human")
		}
		return e.applyLabels(ctx, labelProv, rc.Repo, turn.ItemID, labels, nil)

	case domain.TurnPlan:
		var out domain.PlanOutput
		if err := json.Unmarshal(payload.OutputJSON, &out); err != nil {
			return fmt.Errorf("decode plan output: %w", err)
		}
		turn.Summary = out.Summary
		body := out.BodyMarkdown
		if len(out.Questions) > 0 {
			var b strings.Builder
			b.WriteString(body)
			b.WriteString("\n\n## Questions\n")
			for _, q := range out.Questions {
				b.WriteString("- [ ] ")
				b.WriteString(q)
				b.WriteByte('\n')
			}
			body = b.String()
		}
		if _, err := prov.UpsertKeyedComment(ctx, rc.Repo, turn.ItemID, planCommentKey, body); err != nil {
			return err
		}
		if len(out.Questions) > 0 {
			return e.applyLabels(ctx, labelProv, rc.Repo, turn.ItemID, []string{rc.TriggerLabel + "/needs-human"}, nil)
		}
		return nil

	case domain.TurnImplement, domain.TurnFix, domain.TurnCareComments, domain.TurnCareRebase, domain.TurnCareCI:
		var out domain.ChangeOutput
		if len(payload.OutputJSON) > 0 {
			if err := json.Unmarshal(payload.OutputJSON, &out); err != nil {
				return fmt.Errorf("decode change output: %w", err)
			}
		}
		turn.Summary = out.Summary
		if strings.TrimSpace(out.BlockedReason) != "" {
			if _, err := prov.PostComment(ctx, rc.Repo, turn.ItemID, fmt.Sprintf("Blocked while running `%s`: %s", turn.RuleName, out.BlockedReason)); err != nil {
				return err
			}
			if err := e.applyLabels(ctx, labelProv, rc.Repo, turn.ItemID, []string{rc.TriggerLabel + "/needs-human", rc.TriggerLabel + "/stop"}, nil); err != nil {
				return err
			}
			if err := e.store.SetStoppedSeen(ctx, rc.Repo, turn.ItemKind, turn.ItemID, true); err != nil {
				e.logger.Warn("failed to record stopped state on blocked", "repo", rc.Repo, "kind", turn.ItemKind, "id", turn.ItemID, "err", err)
			}
			return nil
		}

		pushed := false
		if payload.HasChanges && payload.BundleBase64 != "" {
			bundleBytes, err := base64.StdEncoding.DecodeString(payload.BundleBase64)
			if err != nil {
				return fmt.Errorf("decode git bundle: %w", err)
			}
			remoteURL := prov.CloneURL(rc.Repo)
			if rc.UseFork {
				forkOwner := strings.TrimSpace(e.cfg.Bots[turn.BotLogin].ForkOwner)
				if forkOwner == "" {
					forkOwner = strings.TrimSpace(turn.BotLogin)
				}
				if forkOwner == "" {
					return fmt.Errorf("use_fork is true but fork_owner is empty for turn %s", turn.ID)
				}
				remoteURL = prov.CloneURL(domain.RepoRef{Host: rc.Repo.Host, Owner: forkOwner, Name: rc.Repo.Name})
			}
			newSHA, err := prov.PushBundle(ctx, vcs.PushBundleReq{
				Repo:            rc.Repo,
				RemoteURL:       remoteURL,
				BaseBranch:      turn.BaseBranch,
				TargetBranch:    turn.HeadBranch,
				ExpectedHeadSHA: turn.HeadSHA,
				BundleBytes:     bundleBytes,
			})
			if err != nil {
				return fmt.Errorf("push bundle: %w", err)
			}
			turn.HeadSHA = newSHA
			pushed = true
		}

		if turn.Kind == domain.TurnImplement || turn.Kind == domain.TurnFix {
			if !pushed {
				return fmt.Errorf("%s turn %s produced no changes and no blocked_reason", turn.Kind, turn.ID)
			}
			title := out.PRTitle
			if title == "" {
				title = fmt.Sprintf("Fix #%s", turn.ItemID)
			}
			body := out.PRBody
			if body == "" {
				body = fmt.Sprintf("%s\n\nFixes #%s", out.Summary, turn.ItemID)
			}
			pr, err := prov.CreateProposal(ctx, rc.Repo, vcs.CreateProposalReq{
				Title:      title,
				Body:       body,
				BaseBranch: turn.BaseBranch,
				HeadBranch: turn.HeadBranch,
				Draft:      false,
			})
			if err != nil {
				return fmt.Errorf("create proposal: %w", err)
			}
			if turn.Summary == "" {
				turn.Summary = fmt.Sprintf("Opened PR #%s", pr.ID)
			}
		}

		if len(out.Replies) > 0 {
			if turn.Kind != domain.TurnCareComments {
				return fmt.Errorf("%s turn %s may not post comment replies", turn.Kind, turn.ID)
			}
			allowedAcks := make(map[domain.CommentID]bool, len(turn.AckCommentIDs))
			for _, id := range turn.AckCommentIDs {
				allowedAcks[id] = true
			}
			for _, reply := range out.Replies {
				if !allowedAcks[reply.CommentID] {
					return fmt.Errorf("reply targets comment %s not in turn ack list", reply.CommentID)
				}
			}
			acked := make(map[domain.CommentID]bool, len(out.Replies))
			for _, reply := range out.Replies {
				if _, err := prov.ReplyToComment(ctx, rc.Repo, turn.ItemID, reply.CommentID, reply.Body); err != nil {
					return fmt.Errorf("reply to %s: %w", reply.CommentID, err)
				}
				if !acked[reply.CommentID] {
					if err := e.store.MarkCommentsAcked(ctx, rc.Repo, []domain.CommentID{reply.CommentID}); err != nil {
						return fmt.Errorf("mark comment %s acked: %w", reply.CommentID, err)
					}
					acked[reply.CommentID] = true
				}
			}
			var remaining []domain.CommentID
			for _, id := range turn.AckCommentIDs {
				if !acked[id] {
					remaining = append(remaining, id)
				}
			}
			if len(remaining) > 0 {
				if err := e.store.MarkCommentsAcked(ctx, rc.Repo, remaining); err != nil {
					return fmt.Errorf("mark comments acked: %w", err)
				}
			}
		} else if len(turn.AckCommentIDs) > 0 {
			if err := e.store.MarkCommentsAcked(ctx, rc.Repo, turn.AckCommentIDs); err != nil {
				return fmt.Errorf("mark comments acked: %w", err)
			}
		}
		return nil

	case domain.TurnReview:
		var out domain.ReviewOutput
		if err := json.Unmarshal(payload.OutputJSON, &out); err != nil {
			return fmt.Errorf("decode review output: %w", err)
		}
		verdict := domain.ReviewVerdict(strings.ToLower(strings.TrimSpace(string(out.Verdict))))
		switch verdict {
		case domain.VerdictApprove, domain.VerdictRequestChanges, domain.VerdictComment:
		default:
			return fmt.Errorf("invalid review verdict %q", out.Verdict)
		}
		origVerdict := verdict
		if verdict == domain.VerdictApprove && !e.cfg.Agent.AllowApprove {
			verdict = domain.VerdictComment
		}
		if verdict == domain.VerdictRequestChanges || verdict == domain.VerdictApprove {
			pr, err := prov.GetProposal(ctx, rc.Repo, turn.ItemID)
			if err != nil {
				return fmt.Errorf("get proposal for self-review check: %w", err)
			}
			if botLogin := prov.BotIdentity(); botLogin != "" && strings.EqualFold(pr.Author, botLogin) {
				e.logger.Info("downgrading self-authored PR review verdict to comment", "turn_id", turn.ID, "repo", rc.Repo, "pr", turn.ItemID, "author", pr.Author, "verdict", verdict)
				verdict = domain.VerdictComment
			}
		}
		summary := out.Summary
		if origVerdict == domain.VerdictApprove && verdict == domain.VerdictComment && len(out.InlineComments) == 0 && strings.TrimSpace(summary) != "" {
			summary += "\n\n<!-- overseer:ignore -->"
		}
		turn.Summary = out.Summary
		return prov.SubmitReview(ctx, rc.Repo, turn.ItemID, vcs.ReviewSubmission{
			HeadSHA:        turn.HeadSHA,
			Verdict:        verdict,
			Summary:        summary,
			InlineComments: out.InlineComments,
		})

	default:
		return fmt.Errorf("unsupported turn kind %q", turn.Kind)
	}
}

// SweepOnce checks active turns for timeouts/crashes and deletes orphaned runtime tasks.
func (e *Engine) SweepOnce(ctx context.Context) error {
	if e.cfg.Engine.DryRun || e.exec == nil {
		return nil
	}
	active, err := e.store.ListActiveTurns(ctx)
	if err != nil {
		return err
	}
	maxAge := e.cfg.Engine.TurnTimeout + e.cfg.Engine.TurnGracePeriod
	now := e.nowFn()
	activeByID := make(map[string]bool, len(active))
	for _, t := range active {
		activeByID[t.ID] = true
		refTime := t.CreatedAt
		if t.StartedAt != nil {
			refTime = *t.StartedAt
		}
		if now.Sub(refTime) > maxAge {
			e.logger.Warn("turn timed out during sweep", "turn_id", t.ID, "external_id", t.ExternalID)
			_ = e.HandleResult(ctx, domain.ResultPayload{
				TurnID: t.ID,
				State:  domain.TurnTimedOut,
				Error:  fmt.Sprintf("exceeded max age %s", maxAge),
			})
			continue
		}
		if t.ExternalID != "" {
			st, err := e.exec.Status(ctx, t.ExternalID)
			if err != nil {
				e.logger.Warn("status check failed", "turn_id", t.ID, "err", err)
				continue
			}
			if st == runtime.RunCrashed || st == runtime.RunMissing {
				e.logger.Warn("turn sandbox lost", "turn_id", t.ID, "status", st)
				_ = e.HandleResult(ctx, domain.ResultPayload{
					TurnID: t.ID,
					State:  domain.TurnCrashed,
					Error:  fmt.Sprintf("runtime status: %s", st),
				})
			}
		}
	}

	runs, err := e.exec.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("list active runtime runs: %w", err)
	}
	for _, r := range runs {
		if activeByID[r.TurnID] {
			continue
		}
		if !r.CreatedAt.IsZero() && now.Sub(r.CreatedAt) > maxAge {
			e.logger.Warn("deleting orphaned runtime run", "external_id", r.ExternalID, "turn_id", r.TurnID)
			if err := e.exec.Delete(ctx, r.ExternalID); err != nil {
				e.logger.Warn("delete orphan failed", "external_id", r.ExternalID, "err", err)
			}
		}
	}
	return nil
}

func (e *Engine) applyLabels(ctx context.Context, prov vcs.Provider, repo domain.RepoRef, id domain.ItemID, add, remove []string) error {
	if len(add) > 0 {
		if err := prov.AddLabels(ctx, repo, id, add...); err != nil {
			return err
		}
	}
	if len(remove) > 0 {
		if err := prov.RemoveLabels(ctx, repo, id, remove...); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) findRule(kind domain.ItemKind, name string) *rules.Rule {
	list := e.rules.Issues
	if kind == domain.ItemProposal {
		list = e.rules.PRs
	}
	for i := range list {
		if list[i].Name == name {
			return &list[i]
		}
	}
	return nil
}

func (e *Engine) recordRun(ctx context.Context, t domain.Turn, headSHA string, finishedAt time.Time) error {
	return e.store.RecordRun(ctx, domain.RunRecord{
		TurnID:        t.ID,
		Repo:          t.Repo,
		ItemKind:      t.ItemKind,
		ItemID:        t.ItemID,
		RuleName:      t.RuleName,
		State:         t.State,
		HeadSHA:       headSHA,
		ItemUpdatedAt: t.ItemUpdatedAt,
		Summary:       t.Summary,
		FinishedAt:    finishedAt,
	})
}

func expandLabels(labels []string, trigger string) []string {
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, len(labels))
	for i, l := range labels {
		s := strings.ReplaceAll(l, "<t>", trigger)
		out[i] = strings.ReplaceAll(s, "{{trigger}}", trigger)
	}
	return out
}

func findKeyedComment(comments []domain.Comment, key string, allowedAuthors []string) string {
	if len(allowedAuthors) == 0 {
		return ""
	}
	marker := fmt.Sprintf("<!-- overseer:key=%s -->", key)
	for i := len(comments) - 1; i >= 0; i-- {
		for _, author := range allowedAuthors {
			if author != "" && strings.EqualFold(comments[i].Author, author) && strings.Contains(comments[i].Body, marker) {
				return comments[i].Body
			}
		}
	}
	return ""
}
