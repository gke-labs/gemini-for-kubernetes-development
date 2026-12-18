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

package rules

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

// Decision action values returned by (*Set).Decide.
const (
	ActionNone     = "none"
	ActionDispatch = "dispatch"
	ActionLabel    = "label"
	ActionGiveUp   = "give_up"
	ActionDrop     = "drop"
)

// EvalInput contains the complete stateless snapshot evaluated by (*Set).Decide.
type EvalInput struct {
	ItemKind           domain.ItemKind
	Issue              *domain.Issue
	Proposal           *domain.Proposal
	TriggerLabel       string
	BotLogin           string   // legacy single-bot fallback in unit tests
	CoderLogins        []string // all bot logins that own PRs evaluated by the engine
	IgnoreAuthors      []string // bot logins whose comments are ignored as feedback (e.g. watcher/coder/agent)
	MinNumber          int
	Comments           []domain.Comment
	AckedComments      map[domain.CommentID]bool
	Checks             domain.CheckSummary
	ClosingIssueLabels []string
	RunsByRule         map[string][]domain.RunRecord
	PauseResetAt       *time.Time
	Now                time.Time
}

// Decision is the deterministic output of (*Set).Decide.
type Decision struct {
	Action             string // "none" | "dispatch" | "label" | "give_up" | "drop"
	RuleName           string
	Reason             string
	TurnKind           domain.TurnKind
	Access             domain.AccessMode
	AddLabels          []string
	RemoveLabels       []string
	CommentBody        string
	AckCommentIDs      []domain.CommentID
	OnSuccessAddLabels []string
	OnEndRemoveLabels  []string
}

// IsIgnoredComment reports whether a comment body starts with /overseer-ignore
// or /<trigger>-ignore (ignoring leading whitespace and case).
func IsIgnoredComment(body, trigger string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(body))
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "/overseer-ignore") || strings.Contains(trimmed, "<!-- overseer:ignore -->") {
		return true
	}
	if trigger != "" && !strings.EqualFold(trigger, "overseer") {
		prefix := "/" + strings.ToLower(trigger) + "-ignore"
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// Decide evaluates global gates first, then the ordered rules for the item kind.
// The first matching rule wins (exclusive semantics).
func (s *Set) Decide(in EvalInput) Decision {
	trigger := in.TriggerLabel
	if trigger == "" {
		trigger = "overseer"
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var (
		itemID        domain.ItemID
		state         string
		labels        []string
		headSHA       string
		itemUpdatedAt time.Time
	)

	switch in.ItemKind {
	case domain.ItemIssue:
		if in.Issue == nil {
			return Decision{Action: ActionNone, Reason: "missing issue"}
		}
		itemID = in.Issue.ID
		state = in.Issue.State
		labels = in.Issue.Labels
		itemUpdatedAt = in.Issue.UpdatedAt
	case domain.ItemProposal:
		if in.Proposal == nil {
			return Decision{Action: ActionNone, Reason: "missing proposal"}
		}
		itemID = in.Proposal.ID
		state = in.Proposal.State
		labels = in.Proposal.Labels
		headSHA = in.Proposal.HeadSHA
		itemUpdatedAt = in.Proposal.UpdatedAt
	default:
		return Decision{Action: ActionNone, Reason: fmt.Sprintf("unknown item kind %q", in.ItemKind)}
	}

	// Global gates (cannot be overridden).
	if domain.HasLabel(labels, trigger+"/stop") {
		return Decision{
			Action:   ActionDrop,
			RuleName: "stop",
			Reason:   fmt.Sprintf("item has %s/stop label", trigger),
		}
	}
	if !strings.EqualFold(state, "open") {
		return Decision{
			Action:   ActionDrop,
			RuleName: "closed",
			Reason:   fmt.Sprintf("item state is %q (not open)", state),
		}
	}
	if in.MinNumber > 0 {
		if n, err := strconv.Atoi(string(itemID)); err == nil && n < in.MinNumber {
			return Decision{
				Action:   ActionDrop,
				RuleName: "min-number",
				Reason:   fmt.Sprintf("item number %d is below min_number %d", n, in.MinNumber),
			}
		}
	}

	if in.ItemKind == domain.ItemIssue {
		return s.decideIssue(in, trigger, now, itemUpdatedAt)
	}
	return s.decideProposal(in, trigger, now, headSHA, itemUpdatedAt)
}

func (s *Set) decideIssue(in EvalInput, trigger string, now, itemUpdatedAt time.Time) Decision {
	iss := in.Issue
	skippedUntrusted := false

	for i := range s.Issues {
		r := &s.Issues[i]
		if !hasAllLabels(iss.Labels, r.HasLabels, trigger) {
			continue
		}
		if hasAnyLabel(iss.Labels, r.LacksLabels, trigger) {
			continue
		}
		if r.HasLinkedProposal != nil && (len(iss.LinkedProposalIDs) > 0) != *r.HasLinkedProposal {
			continue
		}
		if r.TrustedAuthor != nil && *r.TrustedAuthor && !iss.AuthorTrust.IsTrusted() {
			skippedUntrusted = true
			continue
		}
		return applyRule(r, trigger, now, "", itemUpdatedAt, in.RunsByRule[r.Name], in.PauseResetAt, nil)
	}

	if skippedUntrusted {
		return Decision{Action: ActionNone, Reason: "author is not trusted"}
	}
	return Decision{Action: ActionNone, Reason: "no matching issue rule"}
}

func (s *Set) decideProposal(in EvalInput, trigger string, now time.Time, headSHA string, itemUpdatedAt time.Time) Decision {
	pr := in.Proposal
	if !isBotAuthor(pr, in.BotLogin, in.CoderLogins) {
		return Decision{Action: ActionNone, Reason: "proposal author is not bot"}
	}

	unacked := unackedFeedback(in, trigger)
	wantsReview := domain.HasLabel(pr.Labels, trigger+"/review") || domain.HasLabel(in.ClosingIssueLabels, trigger+"/review")
	reviewSatisfied := !wantsReview || (pr.ReviewedAtHead && !pr.ChangesRequested)

	for i := range s.PRs {
		r := &s.PRs[i]
		if !hasAllLabels(pr.Labels, r.HasLabels, trigger) {
			continue
		}
		if hasAnyLabel(pr.Labels, r.LacksLabels, trigger) {
			continue
		}
		if r.HasUnackedComments != nil && (len(unacked) > 0) != *r.HasUnackedComments {
			continue
		}
		if r.Mergeable != "" && pr.Mergeable != r.Mergeable {
			continue
		}
		if r.Checks != "" && in.Checks.State != r.Checks {
			continue
		}
		if r.Draft != nil && pr.Draft != *r.Draft {
			continue
		}
		if r.Approved != nil && pr.Approved != *r.Approved {
			continue
		}
		if r.ReviewedAtHead != nil && pr.ReviewedAtHead != *r.ReviewedAtHead {
			continue
		}
		if r.WantsReview != nil && wantsReview != *r.WantsReview {
			continue
		}
		if r.ReviewSatisfied != nil && reviewSatisfied != *r.ReviewSatisfied {
			continue
		}
		var ackIDs []domain.CommentID
		if r.HasUnackedComments != nil && *r.HasUnackedComments {
			ackIDs = slices.Clone(unacked)
		}
		return applyRule(r, trigger, now, headSHA, itemUpdatedAt, in.RunsByRule[r.Name], in.PauseResetAt, ackIDs)
	}

	return Decision{Action: ActionNone, Reason: "no matching proposal rule"}
}

func applyRule(
	r *Rule,
	trigger string,
	now time.Time,
	headSHA string,
	itemUpdatedAt time.Time,
	runs []domain.RunRecord,
	pauseResetAt *time.Time,
	ackIDs []domain.CommentID,
) Decision {
	// Write-only rule (no agent dispatched).
	if r.TurnKind == "" {
		return Decision{
			Action:       ActionLabel,
			RuleName:     r.Name,
			Reason:       fmt.Sprintf("matched write-only rule %s", r.Name),
			AddLabels:    expandLabels(r.AddLabels, trigger),
			RemoveLabels: expandLabels(r.RemoveLabels, trigger),
		}
	}

	// Keep only terminal, non-dropped runs for guard evaluation.
	var completed []domain.RunRecord
	for _, run := range runs {
		if run.State.IsTerminal() && run.State != domain.TurnDropped {
			completed = append(completed, run)
		}
	}

	// 1. Dedupe against successful runs so retries after failure still work.
	if r.Dedupe != "" {
		for _, run := range completed {
			if run.State != domain.TurnSucceeded {
				continue
			}
			if r.Dedupe == "head" && headSHA != "" && run.HeadSHA == headSHA {
				return Decision{
					Action:   ActionNone,
					RuleName: r.Name,
					Reason:   fmt.Sprintf("dedupe: rule %s already succeeded at head %s", r.Name, headSHA),
				}
			}
			if r.Dedupe == "update" && !itemUpdatedAt.IsZero() && run.ItemUpdatedAt.Equal(itemUpdatedAt) {
				return Decision{
					Action:   ActionNone,
					RuleName: r.Name,
					Reason:   fmt.Sprintf("dedupe: rule %s already succeeded at updated_at %s", r.Name, itemUpdatedAt.UTC().Format(time.RFC3339)),
				}
			}
		}
	}

	// 2. Give-up guard.
	if r.GiveUp > 0 {
		scoped := filterByScopes(completed, r.GiveUpReset, headSHA, pauseResetAt)
		attempts := 0
		for _, run := range scoped {
			if r.GiveUpFailedOnly && run.State == domain.TurnSucceeded {
				continue
			}
			attempts++
		}
		if attempts >= r.GiveUp {
			stopLabel := trigger + "/stop"
			return Decision{
				Action:    ActionGiveUp,
				RuleName:  r.Name,
				Reason:    fmt.Sprintf("rule %s reached %d/%d attempts", r.Name, attempts, r.GiveUp),
				AddLabels: []string{stopLabel},
				CommentBody: fmt.Sprintf(
					"Pausing automated handling after `%s` reached %d/%d attempts. Remove the `%s` label to reset and retry.",
					r.Name, attempts, r.GiveUp, stopLabel,
				),
			}
		}
	}

	// 3. Cooldown guard.
	if r.CooldownSuccess > 0 || r.CooldownFail > 0 {
		scoped := filterByScopes(completed, r.CooldownReset, headSHA, pauseResetAt)
		if last, ok := latestRun(scoped); ok {
			var cd time.Duration
			if last.State == domain.TurnSucceeded {
				cd = r.CooldownSuccess
			} else {
				cd = r.CooldownFail
			}
			if cd > 0 {
				elapsed := now.Sub(last.FinishedAt)
				if elapsed < cd {
					remaining := (cd - elapsed).Round(time.Second)
					return Decision{
						Action:   ActionNone,
						RuleName: r.Name,
						Reason:   fmt.Sprintf("cooldown: rule %s waiting %s after %s", r.Name, remaining, last.State),
					}
				}
			}
		}
	}

	return Decision{
		Action:             ActionDispatch,
		RuleName:           r.Name,
		Reason:             fmt.Sprintf("matched rule %s", r.Name),
		TurnKind:           r.TurnKind,
		Access:             r.Access,
		AckCommentIDs:      ackIDs,
		OnSuccessAddLabels: expandLabels(r.OnSuccessAddLabels, trigger),
		OnEndRemoveLabels:  expandLabels(r.OnEndRemoveLabels, trigger),
	}
}

func filterByScopes(runs []domain.RunRecord, scopes []string, headSHA string, pauseResetAt *time.Time) []domain.RunRecord {
	if len(scopes) == 0 {
		return runs
	}
	resetHead := slices.Contains(scopes, "head")
	resetPause := slices.Contains(scopes, "pause")

	var out []domain.RunRecord
	for _, run := range runs {
		if resetHead && headSHA != "" && run.HeadSHA != headSHA {
			continue
		}
		if resetPause && pauseResetAt != nil && !run.FinishedAt.After(*pauseResetAt) {
			continue
		}
		out = append(out, run)
	}
	return out
}

func latestRun(runs []domain.RunRecord) (domain.RunRecord, bool) {
	if len(runs) == 0 {
		return domain.RunRecord{}, false
	}
	best := runs[0]
	for _, r := range runs[1:] {
		if !r.FinishedAt.Before(best.FinishedAt) {
			best = r
		}
	}
	return best, true
}

func isBotAuthor(pr *domain.Proposal, botLogin string, coderLogins []string) bool {
	if len(coderLogins) > 0 {
		for _, c := range coderLogins {
			if strings.EqualFold(pr.Author, c) {
				return true
			}
		}
		return false
	}
	if botLogin != "" {
		return strings.EqualFold(pr.Author, botLogin)
	}
	return pr.AuthorTrust == domain.TrustBot
}

func matchesAnyLogin(login string, list []string) bool {
	for _, item := range list {
		if strings.EqualFold(login, item) {
			return true
		}
	}
	return false
}

func unackedFeedback(in EvalInput, trigger string) []domain.CommentID {
	var ids []domain.CommentID
	for _, c := range in.Comments {
		if c.Trust == domain.TrustBot {
			continue
		}
		if len(in.IgnoreAuthors) > 0 {
			if matchesAnyLogin(c.Author, in.IgnoreAuthors) {
				continue
			}
		} else if in.BotLogin != "" && strings.EqualFold(c.Author, in.BotLogin) {
			continue
		}
		if !c.Trust.IsTrusted() {
			continue
		}
		if in.AckedComments[c.ID] {
			continue
		}
		if IsIgnoredComment(c.Body, trigger) {
			continue
		}
		ids = append(ids, c.ID)
	}
	return ids
}

func expandLabel(tpl, trigger string) string {
	return strings.ReplaceAll(tpl, "<t>", trigger)
}

func expandLabels(tpls []string, trigger string) []string {
	if len(tpls) == 0 {
		return nil
	}
	out := make([]string, len(tpls))
	for i, tpl := range tpls {
		out[i] = expandLabel(tpl, trigger)
	}
	return out
}

func hasAllLabels(labels, required []string, trigger string) bool {
	for _, req := range required {
		if !domain.HasLabel(labels, expandLabel(req, trigger)) {
			return false
		}
	}
	return true
}

func hasAnyLabel(labels, forbidden []string, trigger string) bool {
	for _, f := range forbidden {
		if domain.HasLabel(labels, expandLabel(f, trigger)) {
			return true
		}
	}
	return false
}
