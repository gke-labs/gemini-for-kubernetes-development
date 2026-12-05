package tasks

// TriageSuggestion is the structured triage produced for an issue.
type TriageSuggestion struct {
	// Labels suggested for the issue, drawn from the repo's existing labels.
	Labels []string `yaml:"labels,omitempty" json:"labels,omitempty"`
	// Priority is low, medium, or high.
	Priority string `yaml:"priority,omitempty" json:"priority,omitempty"`
	// Duplicates lists issue numbers that look like duplicates.
	Duplicates []int `yaml:"duplicates,omitempty" json:"duplicates,omitempty"`
	// Assessment is a short summary: what the issue is, the likely cause or
	// affected area, and a suggested next step.
	Assessment string `yaml:"assessment,omitempty" json:"assessment,omitempty"`

	// Outcome is the recommended next step, in the recipe's own words
	// (plan, human, close-duplicate...): recorded and shown, never
	// interpreted. What factory does is in the fields below, each by its
	// own action.
	Outcome string `yaml:"outcome,omitempty" json:"outcome,omitempty"`
	// Close is how the close action closes the issue: completed,
	// not_planned or duplicate (of DuplicateOf). Empty: it stays open.
	Close string `yaml:"close,omitempty" json:"close,omitempty"`
	// DuplicateOf is the issue or PR this one duplicates.
	DuplicateOf int `yaml:"duplicate_of,omitempty" json:"duplicate_of,omitempty"`
	// BlockedBy are the issues that must land first: the block action
	// records each as a GitHub "blocked by" dependency.
	BlockedBy []int `yaml:"blocked_by,omitempty" json:"blocked_by,omitempty"`
	// PartiallyImplementedBy and Related are recorded only: the
	// assessment links them.
	PartiallyImplementedBy []int `yaml:"partially_implemented_by,omitempty" json:"partially_implemented_by,omitempty"`
	Related                []int `yaml:"related,omitempty" json:"related,omitempty"`
}

// TriageAgentOutput defines the structure of the triage agent's YAML output.
type TriageAgentOutput struct {
	Triage *TriageSuggestion `yaml:"triage"`
}
