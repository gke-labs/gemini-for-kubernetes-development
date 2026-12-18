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

// Package rules implements the pure, stateless YAML rule engine for overseer-ax.
// It has zero VCS, Kubernetes, or AX imports.
package rules

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"gopkg.in/yaml.v3"
)

// Hard validation floors enforced when loading rules.
const (
	MaxAttempts = 10
	MinCooldown = time.Minute
)

//go:embed defaults/issues.yaml
var defaultIssuesYAML []byte

//go:embed defaults/prs.yaml
var defaultPRsYAML []byte

// Rule defines a single issue or proposal rule loaded from YAML.
type Rule struct {
	Name  string `yaml:"name"`
	Order int    `yaml:"order"`

	// Predicates
	TrustedAuthor      *bool             `yaml:"trusted_author,omitempty"`
	HasLabels          []string          `yaml:"has_labels,omitempty"`
	LacksLabels        []string          `yaml:"lacks_labels,omitempty"`
	HasLinkedProposal  *bool             `yaml:"has_linked_proposal,omitempty"`
	HasUnackedComments *bool             `yaml:"has_unacked_comments,omitempty"`
	Mergeable          domain.MergeState `yaml:"mergeable,omitempty"`
	Checks             domain.CheckState `yaml:"checks,omitempty"`
	Draft              *bool             `yaml:"draft,omitempty"`
	Approved           *bool             `yaml:"approved,omitempty"`
	ReviewedAtHead     *bool             `yaml:"reviewed_at_head,omitempty"`
	WantsReview        *bool             `yaml:"wants_review,omitempty"`
	ReviewSatisfied    *bool             `yaml:"review_satisfied,omitempty"`

	// Action: agent turn (when TurnKind != "") or write-only label mutation.
	TurnKind           domain.TurnKind   `yaml:"turn_kind,omitempty"`
	Access             domain.AccessMode `yaml:"access,omitempty"`
	AddLabels          []string          `yaml:"add_labels,omitempty"`
	RemoveLabels       []string          `yaml:"remove_labels,omitempty"`
	OnSuccessAddLabels []string          `yaml:"on_success_add_labels,omitempty"`
	OnEndRemoveLabels  []string          `yaml:"on_end_remove_labels,omitempty"`

	// Guards
	Dedupe           string        `yaml:"dedupe,omitempty"` // "" | "head" | "update"
	CooldownSuccess  time.Duration `yaml:"cooldown_success,omitempty"`
	CooldownFail     time.Duration `yaml:"cooldown_fail,omitempty"`
	CooldownReset    []string      `yaml:"cooldown_reset,omitempty"` // "head", "pause"
	GiveUp           int           `yaml:"give_up,omitempty"`
	GiveUpFailedOnly bool          `yaml:"give_up_failed_only,omitempty"`
	GiveUpReset      []string      `yaml:"give_up_reset,omitempty"` // "head", "pause"
}

type ruleFile struct {
	Rules []Rule `yaml:"rules"`
}

// Set holds validated issue and proposal rules sorted by ascending Order.
type Set struct {
	Issues []Rule
	PRs    []Rule
}

// LoadDefaults parses and validates the embedded default issue and PR rules.
func LoadDefaults() (*Set, error) {
	return Load(defaultIssuesYAML, defaultPRsYAML)
}

// Load parses, validates, and sorts issue and PR rule YAML documents.
func Load(issuesYAML, prsYAML []byte) (*Set, error) {
	issues, err := parseRuleFile(issuesYAML, "issues")
	if err != nil {
		return nil, err
	}
	prs, err := parseRuleFile(prsYAML, "prs")
	if err != nil {
		return nil, err
	}
	return &Set{
		Issues: issues,
		PRs:    prs,
	}, nil
}

func parseRuleFile(data []byte, kind string) ([]Rule, error) {
	var rf ruleFile
	if len(data) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&rf); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parse %s rules: %w", kind, err)
		}
	}
	seen := make(map[string]bool, len(rf.Rules))
	for i := range rf.Rules {
		r := &rf.Rules[i]
		if err := validateRule(r); err != nil {
			return nil, fmt.Errorf("%s rule[%d] (%q): %w", kind, i, r.Name, err)
		}
		if seen[r.Name] {
			return nil, fmt.Errorf("%s rules: duplicate rule name %q", kind, r.Name)
		}
		seen[r.Name] = true
	}
	sort.SliceStable(rf.Rules, func(i, j int) bool {
		if rf.Rules[i].Order != rf.Rules[j].Order {
			return rf.Rules[i].Order < rf.Rules[j].Order
		}
		return rf.Rules[i].Name < rf.Rules[j].Name
	})
	return rf.Rules, nil
}

func validateRule(r *Rule) error {
	if r.Name == "" {
		return fmt.Errorf("name is required")
	}
	if r.GiveUp < 0 || r.GiveUp > MaxAttempts {
		return fmt.Errorf("give_up %d must be between 0 and %d", r.GiveUp, MaxAttempts)
	}
	if r.CooldownSuccess < 0 || (r.CooldownSuccess > 0 && r.CooldownSuccess < MinCooldown) {
		return fmt.Errorf("cooldown_success %s must be 0 or >= %s", r.CooldownSuccess, MinCooldown)
	}
	if r.CooldownFail < 0 || (r.CooldownFail > 0 && r.CooldownFail < MinCooldown) {
		return fmt.Errorf("cooldown_fail %s must be 0 or >= %s", r.CooldownFail, MinCooldown)
	}
	switch r.Dedupe {
	case "", "head", "update":
	default:
		return fmt.Errorf("invalid dedupe %q (want empty, head, or update)", r.Dedupe)
	}
	for _, scope := range r.CooldownReset {
		if scope != "head" && scope != "pause" {
			return fmt.Errorf("invalid cooldown_reset scope %q", scope)
		}
	}
	for _, scope := range r.GiveUpReset {
		if scope != "head" && scope != "pause" {
			return fmt.Errorf("invalid give_up_reset scope %q", scope)
		}
	}
	if r.TurnKind != "" {
		switch r.Access {
		case domain.AccessReadOnly, domain.AccessReadWrite:
		default:
			return fmt.Errorf("invalid access %q for turn_kind %q", r.Access, r.TurnKind)
		}
	} else if len(r.AddLabels) == 0 && len(r.RemoveLabels) == 0 {
		return fmt.Errorf("rule must specify turn_kind or label mutations")
	}
	return nil
}
