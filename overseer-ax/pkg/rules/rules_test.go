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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
)

func mustLoadDefaults(t *testing.T) *Set {
	t.Helper()
	set, err := LoadDefaults()
	if err != nil {
		t.Fatalf("LoadDefaults: %v", err)
	}
	return set
}

func baseIssue() *domain.Issue {
	return &domain.Issue{
		ID:          "100",
		Title:       "Bug",
		State:       "open",
		Author:      "alice",
		AuthorTrust: domain.TrustMember,
		UpdatedAt:   time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC),
	}
}

func baseProposal() *domain.Proposal {
	return &domain.Proposal{
		ID:          "200",
		Title:       "Fix bug",
		State:       "open",
		Author:      "overseer-bot",
		AuthorTrust: domain.TrustBot,
		HeadSHA:     "sha-1",
		Mergeable:   domain.MergeClean,
		UpdatedAt:   time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC),
	}
}

func TestValidationFloors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "give_up above max",
			yaml: "rules:\n  - name: r\n    order: 1\n    turn_kind: fix\n    access: read_write\n    give_up: 11\n",
		},
		{
			name: "give_up negative",
			yaml: "rules:\n  - name: r\n    order: 1\n    turn_kind: fix\n    access: read_write\n    give_up: -1\n",
		},
		{
			name: "cooldown_success below floor",
			yaml: "rules:\n  - name: r\n    order: 1\n    turn_kind: fix\n    access: read_write\n    cooldown_success: 30s\n",
		},
		{
			name: "cooldown_fail below floor",
			yaml: "rules:\n  - name: r\n    order: 1\n    turn_kind: fix\n    access: read_write\n    cooldown_fail: 59s\n",
		},
		{
			name: "duplicate name",
			yaml: "rules:\n  - name: r\n    order: 1\n    turn_kind: fix\n    access: read_write\n  - name: r\n    order: 2\n    turn_kind: fix\n    access: read_write\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load([]byte(tc.yaml), nil); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestGlobalGates(t *testing.T) {
	set := mustLoadDefaults(t)

	// Stop label
	iss := baseIssue()
	iss.Labels = []string{"overseer", "overseer/stop"}
	d := set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionDrop || d.RuleName != "stop" {
		t.Fatalf("stop gate = %+v, want drop/stop", d)
	}

	// Custom trigger stop label
	iss.Labels = []string{"bot", "bot/stop"}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss, TriggerLabel: "bot"})
	if d.Action != ActionDrop || d.RuleName != "stop" {
		t.Fatalf("custom stop gate = %+v, want drop/stop", d)
	}

	// Closed issue
	iss = baseIssue()
	iss.State = "closed"
	iss.Labels = []string{"overseer"}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionDrop || d.RuleName != "closed" {
		t.Fatalf("closed gate = %+v, want drop/closed", d)
	}

	// Merged PR
	pr := baseProposal()
	pr.State = "merged"
	d = set.Decide(EvalInput{ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot"})
	if d.Action != ActionDrop || d.RuleName != "closed" {
		t.Fatalf("merged gate = %+v, want drop/closed", d)
	}

	// MinNumber
	iss = baseIssue()
	iss.ID = "42"
	iss.Labels = []string{"overseer"}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss, MinNumber: 50})
	if d.Action != ActionDrop || d.RuleName != "min-number" {
		t.Fatalf("min-number gate = %+v, want drop/min-number", d)
	}

	// Non-numeric ID bypasses min-number safely
	iss.ID = "Iabc123"
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss, MinNumber: 50})
	if d.Action != ActionDispatch || d.RuleName != "fix" {
		t.Fatalf("non-numeric ID with min-number = %+v, want dispatch/fix", d)
	}
}

func TestIssueRules(t *testing.T) {
	set := mustLoadDefaults(t)

	// External author rejected
	iss := baseIssue()
	iss.AuthorTrust = domain.TrustExternal
	iss.Labels = []string{"overseer", "overseer/triage"}
	d := set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionNone {
		t.Fatalf("external author = %+v, want none", d)
	}

	// 10 triage (wins over plan/fix)
	iss = baseIssue()
	iss.Labels = []string{"overseer", "overseer/plan", "overseer/triage"}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionDispatch || d.RuleName != "triage" || d.TurnKind != domain.TurnTriage ||
		d.Access != domain.AccessReadOnly || !slices.Equal(d.OnEndRemoveLabels, []string{"overseer/triage"}) {
		t.Fatalf("triage = %+v", d)
	}

	// 14 plan
	iss = baseIssue()
	iss.Labels = []string{"overseer", "overseer/plan"}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionDispatch || d.RuleName != "plan" || d.TurnKind != domain.TurnPlan ||
		d.Access != domain.AccessReadOnly ||
		!slices.Equal(d.OnSuccessAddLabels, []string{"overseer/planned"}) ||
		!slices.Equal(d.OnEndRemoveLabels, []string{"overseer/plan"}) {
		t.Fatalf("plan = %+v", d)
	}

	// 16 implement requires planned and no linked PR
	iss = baseIssue()
	iss.Labels = []string{"overseer/implement"}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionNone {
		t.Fatalf("implement without planned = %+v, want none", d)
	}
	iss.Labels = []string{"overseer/implement", "overseer/planned"}
	iss.LinkedProposalIDs = []domain.ItemID{"200"}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionNone {
		t.Fatalf("implement with linked PR = %+v, want none", d)
	}
	iss.LinkedProposalIDs = nil
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionDispatch || d.RuleName != "implement" || d.TurnKind != domain.TurnImplement ||
		d.Access != domain.AccessReadWrite || !slices.Equal(d.OnEndRemoveLabels, []string{"overseer/implement"}) {
		t.Fatalf("implement = %+v", d)
	}

	// 20 fix excluded by plan/planned/needs-human/linked PR
	for _, blockedLabel := range []string{"overseer/plan", "overseer/planned", "overseer/needs-human"} {
		if blockedLabel == "overseer/plan" {
			continue // matches plan rule instead
		}
		iss = baseIssue()
		iss.Labels = []string{"overseer", blockedLabel}
		d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
		if d.Action != ActionNone {
			t.Fatalf("fix with %s = %+v, want none", blockedLabel, d)
		}
	}
	iss = baseIssue()
	iss.Labels = []string{"overseer"}
	iss.LinkedProposalIDs = []domain.ItemID{"201"}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionNone {
		t.Fatalf("fix with linked PR = %+v, want none", d)
	}

	// 20 fix matches
	iss.LinkedProposalIDs = nil
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss})
	if d.Action != ActionDispatch || d.RuleName != "fix" || d.TurnKind != domain.TurnFix || d.Access != domain.AccessReadWrite {
		t.Fatalf("fix = %+v", d)
	}
}

func TestFixDedupeCooldownGiveUp(t *testing.T) {
	set := mustLoadDefaults(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	iss := baseIssue()
	iss.Labels = []string{"overseer"}
	iss.UpdatedAt = now.Add(-time.Hour)

	// Dedupe on update: succeeded at same UpdatedAt
	runs := []domain.RunRecord{
		{RuleName: "fix", State: domain.TurnSucceeded, ItemUpdatedAt: iss.UpdatedAt, FinishedAt: now.Add(-30 * time.Minute)},
	}
	d := set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss, RunsByRule: map[string][]domain.RunRecord{"fix": runs}, Now: now})
	if d.Action != ActionNone || !strings.Contains(d.Reason, "dedupe") {
		t.Fatalf("fix dedupe = %+v, want none/dedupe", d)
	}

	// UpdatedAt changed, within success cooldown (10m)
	iss.UpdatedAt = now.Add(-2 * time.Minute)
	runs[0].FinishedAt = now.Add(-5 * time.Minute)
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss, RunsByRule: map[string][]domain.RunRecord{"fix": runs}, Now: now})
	if d.Action != ActionNone || !strings.Contains(d.Reason, "cooldown") {
		t.Fatalf("fix success cooldown = %+v, want none/cooldown", d)
	}

	// Failed run within fail cooldown (20m)
	runs = []domain.RunRecord{
		{RuleName: "fix", State: domain.TurnFailed, ItemUpdatedAt: iss.UpdatedAt, FinishedAt: now.Add(-15 * time.Minute)},
	}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss, RunsByRule: map[string][]domain.RunRecord{"fix": runs}, Now: now})
	if d.Action != ActionNone || !strings.Contains(d.Reason, "cooldown") {
		t.Fatalf("fix fail cooldown = %+v, want none/cooldown", d)
	}

	// Failed run past fail cooldown (21m) -> retries
	runs[0].FinishedAt = now.Add(-21 * time.Minute)
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss, RunsByRule: map[string][]domain.RunRecord{"fix": runs}, Now: now})
	if d.Action != ActionDispatch || d.RuleName != "fix" {
		t.Fatalf("fix retry after cooldown = %+v, want dispatch/fix", d)
	}

	// 3 attempts -> give up
	runs = []domain.RunRecord{
		{RuleName: "fix", State: domain.TurnFailed, FinishedAt: now.Add(-90 * time.Minute)},
		{RuleName: "fix", State: domain.TurnFailed, FinishedAt: now.Add(-60 * time.Minute)},
		{RuleName: "fix", State: domain.TurnFailed, FinishedAt: now.Add(-30 * time.Minute)},
	}
	d = set.Decide(EvalInput{ItemKind: domain.ItemIssue, Issue: iss, RunsByRule: map[string][]domain.RunRecord{"fix": runs}, Now: now})
	if d.Action != ActionGiveUp || !slices.Equal(d.AddLabels, []string{"overseer/stop"}) || d.CommentBody == "" {
		t.Fatalf("fix give_up = %+v", d)
	}
}

func TestProposalRulesAndStickyReady(t *testing.T) {
	set := mustLoadDefaults(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// Non-bot PR author skipped
	pr := baseProposal()
	pr.Author = "human"
	pr.AuthorTrust = domain.TrustMember
	pr.Mergeable = domain.MergeConflicting
	d := set.Decide(EvalInput{ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now})
	if d.Action != ActionNone {
		t.Fatalf("non-bot PR = %+v, want none", d)
	}

	// IsIgnoredComment checks
	if !IsIgnoredComment("/overseer-ignore thanks", "overseer") {
		t.Fatal("expected /overseer-ignore to be ignored")
	}
	if !IsIgnoredComment("  /MYBOT-IGNORE please", "mybot") {
		t.Fatal("expected /mybot-ignore to be ignored")
	}
	if IsIgnoredComment("please fix this", "mybot") {
		t.Fatal("normal comment should not be ignored")
	}

	// 10 comments: ignores bot, external, acked, and /overseer-ignore comments
	pr = baseProposal()
	comments := []domain.Comment{
		{ID: "ic:1", Author: "overseer-bot", IsBot: true, Trust: domain.TrustBot, Body: "bot"},
		{ID: "ic:2", Author: "stranger", Trust: domain.TrustExternal, Body: "ext"},
		{ID: "ic:3", Author: "alice", Trust: domain.TrustMember, Body: "acked"},
		{ID: "ic:4", Author: "alice", Trust: domain.TrustMember, Body: "/overseer-ignore note"},
		{ID: "rc:5", Author: "bob", Trust: domain.TrustOwner, Body: "rename var"},
	}
	d = set.Decide(EvalInput{
		ItemKind:      domain.ItemProposal,
		Proposal:      pr,
		BotLogin:      "overseer-bot",
		Comments:      comments,
		AckedComments: map[domain.CommentID]bool{"ic:3": true},
		Now:           now,
	})
	if d.Action != ActionDispatch || d.RuleName != "comments" || d.TurnKind != domain.TurnCareComments ||
		!slices.Equal(d.AckCommentIDs, []domain.CommentID{"rc:5"}) {
		t.Fatalf("comments = %+v", d)
	}

	// 20 conflict + dedupe head + give-up 2
	pr = baseProposal()
	pr.Mergeable = domain.MergeConflicting
	d = set.Decide(EvalInput{ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now})
	if d.Action != ActionDispatch || d.RuleName != "conflict" || d.TurnKind != domain.TurnCareRebase {
		t.Fatalf("conflict = %+v", d)
	}
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		RunsByRule: map[string][]domain.RunRecord{
			"conflict": {{RuleName: "conflict", State: domain.TurnSucceeded, HeadSHA: "sha-1", FinishedAt: now.Add(-time.Minute)}},
		},
	})
	if d.Action != ActionNone || !strings.Contains(d.Reason, "dedupe") {
		t.Fatalf("conflict dedupe = %+v", d)
	}
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		RunsByRule: map[string][]domain.RunRecord{
			"conflict": {
				{RuleName: "conflict", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-2 * time.Minute)},
				{RuleName: "conflict", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-time.Minute)},
			},
		},
	})
	if d.Action != ActionGiveUp || d.RuleName != "conflict" {
		t.Fatalf("conflict give_up = %+v", d)
	}

	// Pause reset clears give-up counter
	resetAt := now.Add(-30 * time.Second)
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		PauseResetAt: &resetAt,
		RunsByRule: map[string][]domain.RunRecord{
			"conflict": {
				{RuleName: "conflict", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-2 * time.Minute)},
				{RuleName: "conflict", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-time.Minute)},
			},
		},
	})
	if d.Action != ActionDispatch || d.RuleName != "conflict" {
		t.Fatalf("conflict after pause reset = %+v", d)
	}

	// 30 ci cooldown + reset on head
	pr = baseProposal()
	ciRuns := []domain.RunRecord{
		{RuleName: "ci", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-5 * time.Minute)},
	}
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		Checks:     domain.CheckSummary{State: domain.CheckFailing},
		RunsByRule: map[string][]domain.RunRecord{"ci": ciRuns},
	})
	if d.Action != ActionNone || !strings.Contains(d.Reason, "cooldown") {
		t.Fatalf("ci cooldown = %+v", d)
	}
	pr.HeadSHA = "sha-2"
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		Checks:     domain.CheckSummary{State: domain.CheckFailing},
		RunsByRule: map[string][]domain.RunRecord{"ci": ciRuns},
	})
	if d.Action != ActionDispatch || d.RuleName != "ci" || d.TurnKind != domain.TurnCareCI {
		t.Fatalf("ci after head change = %+v", d)
	}

	// 40 review (via closing issue label)
	pr = baseProposal()
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		Checks:             domain.CheckSummary{State: domain.CheckGreen},
		ClosingIssueLabels: []string{"overseer/review"},
	})
	if d.Action != ActionDispatch || d.RuleName != "review" || d.TurnKind != domain.TurnReview || d.Access != domain.AccessReadOnly {
		t.Fatalf("review via closing issue = %+v", d)
	}

	// 50 ready blocked when wants_review and changes_requested
	pr.ReviewedAtHead = true
	pr.ChangesRequested = true
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		Checks:             domain.CheckSummary{State: domain.CheckGreen},
		ClosingIssueLabels: []string{"overseer/review"},
	})
	if d.Action != ActionNone {
		t.Fatalf("ready while changes_requested = %+v, want none", d)
	}

	// 50 ready applies write-only label when satisfied
	pr.ChangesRequested = false
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		Checks:             domain.CheckSummary{State: domain.CheckGreen},
		ClosingIssueLabels: []string{"overseer/review"},
	})
	if d.Action != ActionLabel || d.RuleName != "ready" || d.TurnKind != "" ||
		!slices.Equal(d.AddLabels, []string{"overseer/ready-for-human"}) ||
		!slices.Equal(d.RemoveLabels, []string{"overseer/review"}) {
		t.Fatalf("ready = %+v", d)
	}

	// Sticky ready-for-human: never auto-removed even when already present
	pr.Labels = []string{"overseer/ready-for-human"}
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot", Now: now,
		Checks: domain.CheckSummary{State: domain.CheckPending},
	})
	if slices.Contains(d.RemoveLabels, "overseer/ready-for-human") || slices.Contains(d.OnEndRemoveLabels, "overseer/ready-for-human") {
		t.Fatalf("ready-for-human must be sticky, got %+v", d)
	}
	if d.Action != ActionNone {
		t.Fatalf("already ready with pending checks = %+v, want none", d)
	}
}

func TestProposalGuardDetails(t *testing.T) {
	set := mustLoadDefaults(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// comments give_up is failed-only (since head/pause).
	pr := baseProposal()
	comment := []domain.Comment{{ID: "ic:1", Author: "alice", Trust: domain.TrustMember, Body: "please tweak"}}
	runs := []domain.RunRecord{
		{RuleName: "comments", State: domain.TurnSucceeded, HeadSHA: "sha-1", FinishedAt: now.Add(-40 * time.Minute)},
		{RuleName: "comments", State: domain.TurnSucceeded, HeadSHA: "sha-1", FinishedAt: now.Add(-30 * time.Minute)},
		{RuleName: "comments", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-20 * time.Minute)},
		{RuleName: "comments", State: domain.TurnTimedOut, HeadSHA: "sha-1", FinishedAt: now.Add(-10 * time.Minute)},
	}
	d := set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot",
		Comments: comment, RunsByRule: map[string][]domain.RunRecord{"comments": runs}, Now: now,
	})
	if d.Action != ActionDispatch {
		t.Fatalf("comments with 2 succ + 2 fail = %+v, want dispatch", d)
	}
	runs = append(runs, domain.RunRecord{RuleName: "comments", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-5 * time.Minute)})
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot",
		Comments: comment, RunsByRule: map[string][]domain.RunRecord{"comments": runs}, Now: now,
	})
	if d.Action != ActionGiveUp || d.RuleName != "comments" {
		t.Fatalf("comments with 3 fail = %+v, want give_up", d)
	}
	pr.HeadSHA = "sha-2"
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot",
		Comments: comment, RunsByRule: map[string][]domain.RunRecord{"comments": runs}, Now: now,
	})
	if d.Action != ActionDispatch {
		t.Fatalf("comments after head change = %+v, want dispatch", d)
	}

	// ci give_up counts all outcomes (succeeded + failed), and cooldown_success is 30m.
	pr = baseProposal()
	ciRuns := []domain.RunRecord{
		{RuleName: "ci", State: domain.TurnSucceeded, HeadSHA: "sha-1", FinishedAt: now.Add(-20 * time.Minute)},
	}
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot",
		Checks: domain.CheckSummary{State: domain.CheckFailing}, RunsByRule: map[string][]domain.RunRecord{"ci": ciRuns}, Now: now,
	})
	if d.Action != ActionNone || !strings.Contains(d.Reason, "cooldown") {
		t.Fatalf("ci success cooldown = %+v, want none/cooldown", d)
	}
	ciRuns = []domain.RunRecord{
		{RuleName: "ci", State: domain.TurnSucceeded, HeadSHA: "sha-1", FinishedAt: now.Add(-90 * time.Minute)},
		{RuleName: "ci", State: domain.TurnSucceeded, HeadSHA: "sha-1", FinishedAt: now.Add(-60 * time.Minute)},
		{RuleName: "ci", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-30 * time.Minute)},
	}
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot",
		Checks: domain.CheckSummary{State: domain.CheckFailing}, RunsByRule: map[string][]domain.RunRecord{"ci": ciRuns}, Now: now,
	})
	if d.Action != ActionGiveUp || d.RuleName != "ci" {
		t.Fatalf("ci 3 mixed outcomes = %+v, want give_up", d)
	}

	// review cooldown_fail 30m and dedupe head.
	pr = baseProposal()
	pr.Labels = []string{"overseer/review"}
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot",
		Checks: domain.CheckSummary{State: domain.CheckGreen},
		RunsByRule: map[string][]domain.RunRecord{
			"review": {{RuleName: "review", State: domain.TurnFailed, HeadSHA: "sha-1", FinishedAt: now.Add(-10 * time.Minute)}},
		},
		Now: now,
	})
	if d.Action != ActionNone || !strings.Contains(d.Reason, "cooldown") {
		t.Fatalf("review fail cooldown = %+v, want none/cooldown", d)
	}

	// ready skipped for draft, allowed when !wants_review without prior review.
	pr = baseProposal()
	pr.Draft = true
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot",
		Checks: domain.CheckSummary{State: domain.CheckGreen}, Now: now,
	})
	if d.Action != ActionNone {
		t.Fatalf("draft PR = %+v, want none", d)
	}
	pr.Draft = false
	d = set.Decide(EvalInput{
		ItemKind: domain.ItemProposal, Proposal: pr, BotLogin: "overseer-bot",
		Checks: domain.CheckSummary{State: domain.CheckGreen}, Now: now,
	})
	if d.Action != ActionLabel || d.RuleName != "ready" {
		t.Fatalf("ready without review opt-in = %+v, want label/ready", d)
	}
}

func TestStrictYAMLAndAllowlistedBotsAndCIGiveUp(t *testing.T) {
	// Unknown field rejected; comment-only YAML accepted.
	if _, err := Load([]byte("rules:\n  - name: r\n    bogus: 1\n    turn_kind: fix\n    access: read_write\n"), nil); err == nil {
		t.Fatal("expected error for unknown YAML field in rules")
	}
	if _, err := Load([]byte("# comment only\n"), []byte("")); err != nil {
		t.Fatalf("empty/comment-only rules returned error: %v", err)
	}

	set := mustLoadDefaults(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// Allowlisted bot (IsBot=true, Trust=TrustCollaborator) triggers comments;
	// non-allowlisted bot (TrustExternal), TrustBot, and BotLogin are skipped.
	pr := baseProposal()
	d := set.Decide(EvalInput{
		ItemKind: domain.ItemProposal,
		Proposal: pr,
		BotLogin: "overseer-bot",
		Comments: []domain.Comment{
			{ID: "c1", Author: "overseer-bot", IsBot: true, Trust: domain.TrustCollaborator, Body: "self"},
			{ID: "c2", Author: "other-bot", IsBot: true, Trust: domain.TrustBot, Body: "trust-bot"},
			{ID: "c3", Author: "random-bot", IsBot: true, Trust: domain.TrustExternal, Body: "untrusted"},
			{ID: "c4", Author: "allowed-bot", IsBot: true, Trust: domain.TrustCollaborator, Body: "please fix"},
		},
		Now: now,
	})
	if d.Action != ActionDispatch || d.RuleName != "comments" || !slices.Equal(d.AckCommentIDs, []domain.CommentID{"c4"}) {
		t.Fatalf("allowlisted bot comments = %+v, want dispatch ack=[c4]", d)
	}

	// ci give_up does NOT reset on head change (only on pause).
	pr = baseProposal()
	pr.HeadSHA = "sha-4"
	ciRuns := []domain.RunRecord{
		{RuleName: "ci", State: domain.TurnSucceeded, HeadSHA: "sha-1", FinishedAt: now.Add(-3 * time.Hour)},
		{RuleName: "ci", State: domain.TurnSucceeded, HeadSHA: "sha-2", FinishedAt: now.Add(-2 * time.Hour)},
		{RuleName: "ci", State: domain.TurnSucceeded, HeadSHA: "sha-3", FinishedAt: now.Add(-1 * time.Hour)},
	}
	d = set.Decide(EvalInput{
		ItemKind:   domain.ItemProposal,
		Proposal:   pr,
		BotLogin:   "overseer-bot",
		Checks:     domain.CheckSummary{State: domain.CheckFailing},
		RunsByRule: map[string][]domain.RunRecord{"ci": ciRuns},
		Now:        now,
	})
	if d.Action != ActionGiveUp || d.RuleName != "ci" {
		t.Fatalf("ci across heads = %+v, want give_up/ci", d)
	}

	// One-shot issue rules have guardrails configured.
	for _, name := range []string{"triage", "plan", "implement"} {
		var found *Rule
		for i := range set.Issues {
			if set.Issues[i].Name == name {
				found = &set.Issues[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("missing default issue rule %q", name)
		}
		if found.CooldownSuccess != 10*time.Minute || found.CooldownFail != 15*time.Minute ||
			found.GiveUp != 3 || !slices.Equal(found.GiveUpReset, []string{"pause"}) {
			t.Fatalf("rule %q guardrails = (%s, %s, %d, %v)", name, found.CooldownSuccess, found.CooldownFail, found.GiveUp, found.GiveUpReset)
		}
	}
}
