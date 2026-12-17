package rules

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestBuiltinRulesParseAndValidate(t *testing.T) {
	set, err := Builtin()
	if err != nil {
		t.Fatalf("Builtin: %v", err)
	}
	want := []string{"ci", "comments", "conflict", "fix", "graph-assess", "implement", "implement-graph", "implement-not-ready", "implement-unplanned", "inactive",
		"inherit-labels", "issue-answered", "issue-asking", "plan", "plan-answered", "plan-asking", "ready", "ready-unreview", "review", "workflow", "workflow-missing", "workspace-cleanup"}
	var got []string
	for _, r := range set {
		got = append(got, r.Name)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("rules = %v, want %v", got, want)
	}
	// Each file says what code it mirrors; the plan flow's, which mirror
	// none (they were born rules), say what they do.
	native := []string{"plan.yaml", "implement.yaml", "implement-graph.yaml", "implement-unplanned.yaml", "implement-not-ready.yaml", "plan-asking.yaml", "plan-answered.yaml", "issue-asking.yaml", "issue-answered.yaml", "workspace-cleanup.yaml", "graph-assess.yaml"}
	entries, _ := builtinFS.ReadDir(".")
	for _, e := range entries {
		data, _ := builtinFS.ReadFile(e.Name())
		if slices.Contains(native, e.Name()) {
			if !strings.HasPrefix(string(data), "# ") {
				t.Errorf("%s does not start with a comment", e.Name())
			}
			continue
		}
		if !strings.HasPrefix(string(data), "# Mirrors ") {
			t.Errorf("%s does not start with a # Mirrors comment", e.Name())
		}
	}
}

// The PR rules in order, those that take the item marked: the label
// sync and the pause first, then today's pr-care order.
func TestBuiltinPROrder(t *testing.T) {
	set, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range set.Ordered() {
		if r.On != OnPR {
			continue
		}
		name := r.Name
		if r.IsExclusive() {
			name += "*"
		}
		got = append(got, name)
	}
	if want := "inherit-labels inactive comments* conflict* ci* review* graph-assess* ready* ready-unreview*"; strings.Join(got, " ") != want {
		t.Errorf("PR rules = %v, want %s", got, want)
	}
}

func TestBuiltinDefaults(t *testing.T) {
	set, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*Rule{}
	for _, r := range set {
		byName[r.Name] = r
	}
	fix := byName["fix"]
	if !fix.IsEnabled() || fix.Policy.Cooldown.Success.Duration != 10*time.Minute || fix.Policy.Cooldown.Failure.Duration != 20*time.Minute {
		t.Errorf("fix = %+v", fix.Policy.Cooldown)
	}
	// inactive is on, and a no-op without a timeout.
	if !byName["inactive"].IsEnabled() {
		t.Error("inactive is off")
	}
}

const base = `
name: r
on: pr
order: 1
when:
  labels: {any: [overseer]}
run:
  recipe: care-ci
  apply: post-replies
`

func TestValidateErrors(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, want string
	}{
		{"unknown field", base + "colour: red\n", "field colour not found"},
		{"as", base + "as: author\n", "field as not found"},
		{"unknown predicate field", strings.Replace(base, "labels:", "labelz:", 1), "field labelz not found"},
		{"valid", base, ""},
		{"issue predicate on pr", strings.Replace(base, "when:\n", "when:\n  linked-pr: none\n", 1), "when.linked-pr is not a predicate of a rule on pr"},
		{"pr predicate on issue rule", strings.Replace(strings.Replace(base, "on: pr", "on: issue", 1), "when:\n", "when:\n  checks: failing\n", 1), "when.checks is not a predicate of a rule on issue"},
		{"bad on", strings.Replace(base, "on: pr", "on: tuesday", 1), `on: "tuesday"`},
		{"bad enum", strings.Replace(base, "when:\n", "when:\n  checks: red\n", 1), `checks: "red" is not one of`},
		{"unknown recipe", strings.Replace(base, "care-ci", "care-nope", 1), `run.recipe "care-nope" is not one of factory's recipes`},
		{"recipe and writes", base + "  label: [x]\n", "not both"},
		{"no action", "name: r\non: pr\nwhen: {labels: {any: [x]}}\nrun: {}\n", "run needs a recipe or a GitHub write"},
		{"give-up over the floor", base + "policy:\n  give-up: {attempts: 11}\n", "give-up.attempts 11: want 1 to 10"},
		{"attempts in when", strings.Replace(base, "when:\n", "when:\n  attempts: {max: 3}\n", 1), "field attempts not found"},
		{"updated-since-run in when", strings.Replace(base, "when:\n", "when:\n  updated-since-run: true\n", 1), "field updated-since-run not found"},
		{"stopped", strings.Replace(base, "when:\n", "when:\n  stopped: false\n", 1), "field stopped not found"},
		{"merge-queue", strings.Replace(base, "when:\n", "when:\n  merge-queue: false\n", 1), "field merge-queue not found"},
		{"author trusted", strings.Replace(base, "when:\n", "when:\n  author: trusted\n", 1), `author: "trusted" is not one of`},
		{"assignee owner", strings.Replace(base, "when:\n", "when:\n  assignee: owner\n", 1), `assignee: "owner" is not one of`},
		{"give-up then", base + "policy:\n  give-up: {attempts: 3, then: stop}\n", "field then not found"},
		{"dedupe update", base + "policy:\n  dedupe: update\n", ""},
		{"dedupe item", base + "policy:\n  dedupe: item\n", `dedupe: "item" is not one of`},
		{"identity-pin", base + "policy:\n  identity-pin: false\n", "field identity-pin not found"},
		{"skip-cooldown", base + "policy:\n  skip-cooldown: true\n", "field skip-cooldown not found"},
		{"cooldown under the floor", base + "policy:\n  cooldown: {failure: 30s}\n", "policy.cooldown 30s is under the floor of 1m"},
		{"bad duration", base + "policy:\n  cooldown: {success: soon}\n", `"soon" is not a duration`},
		{"expect", base + "expect: [head]\n", "field expect not found"},
		{"group", base + "group: {name: g, order: 1}\n", "field group not found"},
		{"exclusive without order", strings.Replace(base, "order: 1\n", "", 1), "a rule that takes the item needs an order"},
		{"writes without order", "name: r\non: pr\nwhen: {labels: {any: [x]}}\nrun: {label: [y]}\n", ""},
		{"exclusive writes without order", "name: r\non: pr\nexclusive: true\nwhen: {labels: {any: [x]}}\nrun: {label: [y]}\n", "needs an order"},
		{"negative order", strings.Replace(base, "order: 1", "order: -1", 1), "want above 0"},
		{"a rule on events", "name: r\non: event\nwhen: {}\nrun: {recipe: workflow}\n", `on: "event" is not one of issue, pr`},

		// from: gone; on and when say which items a rule takes.
		{"from", strings.Replace(base, "when:", "from: [labelled, assigned]\nwhen:", 1), "field from not found"},

		// any-of: one level, two sets or more.
		{"any-of", strings.Replace(base, "labels: {any: [overseer]}", "any-of:\n    - labels: {any: [a]}\n    - assignee: pool", 1), ""},
		{"any-of of one", strings.Replace(base, "labels: {any: [overseer]}", "any-of:\n    - labels: {any: [a]}", 1), "give two sets or more"},
		{"any-of nested", strings.Replace(base, "when:\n", "when:\n  any-of:\n    - {checks: failing}\n    - any-of: [{checks: pending}, {checks: green}]\n", 1), "has no any-of of its own"},
		{"any-of predicate of another kind", strings.Replace(base, "when:\n", "when:\n  any-of: [{checks: failing}, {linked-pr: none}]\n", 1), "when.any-of[1].linked-pr is not a predicate of a rule on pr"},
		{"closes without labels", strings.Replace(base, "when:\n", "when:\n  closes: {}\n", 1), "closes needs labels"},

		// A scan rule: on issues, labels only, a pace; a pace a scan's alone.
		{"scan", scanRule, ""},
		{"scan on pr", strings.Replace(scanRule, "on: issue", "on: pr", 1), "the rule needs on: issue"},
		{"scan without order", strings.Replace(scanRule, "scan: {order: oldest}", "scan: {}", 1), "scan.order: want oldest or newest"},
		{"scan newest", strings.Replace(scanRule, "order: oldest", "order: newest", 1), ""},
		{"scan by priority", strings.Replace(scanRule, "order: oldest", "order: priority", 1), `scan.order: "priority" is not one of oldest, newest`},
		{"scan without pace", strings.Replace(scanRule, "policy: {pace: {in-flight: 2, per-day: 12}}\n", "", 1), "a scan needs policy.pace"},
		{"pace without scan", strings.Replace(scanRule, "scan: {order: oldest}\n", "", 1), "policy.pace paces a scan"},
		{"scan with a recipe", strings.Replace(scanRule, "run: {label: [overseer/triage]}", "run: {recipe: triage}", 1), "a scan only labels"},
		{"scan that comments", strings.Replace(scanRule, "run: {label: [overseer/triage]}", "run: {label: [overseer/triage], comment: hi}", 1), "a scan only labels"},
		{"scan with a placeholder label", strings.Replace(scanRule, "[overseer/triage]}", "[\"{{trigger}}/triage\"]}", 1), "a scan's labels are spelled out"},
		{"scan on a read fact", strings.Replace(scanRule, "when: {", "when: {linked-pr: none, ", 1), "when.linked-pr: a scan decides on what its listing carries"},
		{"scan in-flight 0", strings.Replace(scanRule, "in-flight: 2", "in-flight: 0", 1), "in-flight 0: want 1 to 50"},
		{"scan paused", strings.Replace(scanRule, "per-day: 12", "per-day: 0", 1), ""},
		{"scan per-day too high", strings.Replace(scanRule, "per-day: 12", "per-day: 501", 1), "per-day 501: want 0 (paused) to 500"},

		// The counts' resets, the cooldown's reset and skip.
		{"since a list", base + "policy:\n  give-up: {attempts: 3, since: [head, human, pause]}\n", ""},
		{"since unknown", base + "policy:\n  give-up: {attempts: 3, since: [head, moon]}\n", `since: "moon"`},
		{"reset-on head on issue", strings.Replace(base, "on: pr", "on: issue", 1) + "policy:\n  cooldown: {success: 1h, reset-on: [head]}\n", "reset-on: head is a PR's"},
		{"skip-when beyond assignee", base + "policy:\n  cooldown: {success: 1h, skip-when: {checks: failing}}\n", "skip-when says assignee, and only that"},

		// Placeholders and named durations are the engine's closed set.
		{"unknown placeholder", strings.Replace(base, "[overseer]", `["{{nope}}"]`, 1), "{{nope}} is not one of {{trigger}}"},
		{"pr placeholder on issue", "name: r\non: issue\nwhen: {labels: {any: [x]}}\nrun: {label: [\"{{closing-issue-labels}}\"]}\n", "{{closing-issue-labels}} is not one of"},
		{"give-up assigns closing issues' humans", base + "policy:\n  give-up: {attempts: 3, assign: \"{{closing-issue-assignees}}\"}\n", ""},
		{"give-up assign pr placeholder on issue", strings.Replace(strings.Replace(base, "on: pr", "on: issue", 1), "care-ci", "fix", 1) + "policy:\n  give-up: {attempts: 3, assign: \"{{closing-issue-assignees}}\"}\n", "policy.give-up.assign: {{closing-issue-assignees}} is not one of"},
		{"unknown duration name", base + "policy:\n  cooldown: {success: \"{{soon}}\"}\n", "is not a duration factory reads"},
		{"named duration", base + "policy:\n  cooldown: {success: \"{{workflow-cooldown}}\"}\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Parse([]byte(tc.yaml))
			if err == nil {
				err = r.Validate()
			}
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func mustParse(t *testing.T, s string) *Rule {
	t.Helper()
	r, err := Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSetValidate(t *testing.T) {
	member := func(name string, order int) *Rule {
		return mustParse(t, strings.Replace(strings.Replace(base, "name: r", "name: "+name, 1), "order: 1", fmt.Sprintf("order: %d", order), 1))
	}
	for _, tc := range []struct {
		name string
		set  Set
		want string
	}{
		{"ok", Set{member("a", 1), member("b", 2)}, ""},
		{"duplicate name", Set{member("a", 1), member("a", 2)}, "two rules are named a"},
		{"duplicate order", Set{member("a", 1), member("b", 1)}, "rules a and b on pr share order 1"},
		{"same order, other kind", Set{member("a", 1), mustParse(t, "name: b\non: issue\norder: 1\nwhen: {labels: {any: [x]}}\nrun: {label: [y]}\n")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.set.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestOrdered(t *testing.T) {
	r := func(name string, order int) *Rule {
		x := mustParse(t, strings.Replace(base, "name: r", "name: "+name, 1))
		x.Order = order
		return x
	}
	set := Set{r("none-b", 0), r("thirty", 30), r("none-a", 0), r("ten", 10)}
	var got []string
	for _, x := range set.Ordered() {
		got = append(got, x.Name)
	}
	if want := "ten thirty none-a none-b"; strings.Join(got, " ") != want {
		t.Errorf("order = %v, want %s", got, want)
	}
}

func TestParseEmpty(t *testing.T) {
	if _, err := Parse(nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("err = %v", err)
	}
}

// A repository's rules lie over factory's: a toggle turns a factory rule
// on or off and keeps the rest of it, a whole rule replaces factory's or
// adds one, and each rule says whose it is.
func TestOverlay(t *testing.T) {
	base, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := Load(fstest.MapFS{
		"review.yaml":   {Data: []byte("name: review\nenabled: false\n")},
		"inactive.yaml": {Data: []byte("name: inactive\nenabled: true\n")},
		"ci.yaml": {Data: []byte("name: ci\non: pr\norder: 30\n" +
			"when: {labels: {any: [\"{{trigger}}\"]}, checks: failing}\nrun: {recipe: care-ci}\n" +
			"policy: {give-up: {attempts: 5}}\n")},
		"docs.yaml": {Data: []byte("name: docs\non: issue\norder: 30\nwhen: {labels: {any: [docs]}}\nrun: {recipe: fix}\n")},
		"README.md": {Data: []byte("not a rule")},
	})
	if err != nil {
		t.Fatal(err)
	}
	set, err := Overlay(base, repo)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*Rule{}
	for _, r := range set {
		byName[r.Name] = r
	}
	if r := byName["review"]; r.IsEnabled() || r.Source != SourceFactory || r.EnabledBy != SourceRepo || r.Run.Recipe != "review" {
		t.Errorf("review = enabled %v, source %s, enabledBy %s, run %+v; want factory's, off by the repository", r.IsEnabled(), r.Source, r.EnabledBy, r.Run)
	}
	if r := byName["inactive"]; !r.IsEnabled() || r.EnabledBy != SourceRepo {
		t.Errorf("inactive: enabled %v by %s; want on by the repository", r.IsEnabled(), r.EnabledBy)
	}
	if r := byName["ci"]; r.Source != SourceRepo || r.Policy.GiveUp.Attempts != 5 {
		t.Errorf("ci = %+v; want the repository's", r)
	}
	if r := byName["docs"]; r == nil || r.Source != SourceRepo {
		t.Errorf("docs = %+v; want the repository's new rule", r)
	}
	if r := byName["fix"]; r.Source != SourceFactory || r.EnabledBy != "" || !r.IsEnabled() {
		t.Errorf("fix = %+v; want factory's, untouched", r)
	}
	// base is not changed.
	for _, r := range base {
		if r.Name == "review" && (!r.IsEnabled() || r.EnabledBy != "") {
			t.Errorf("Overlay changed factory's review: %+v", r)
		}
	}

	for name, files := range map[string]fstest.MapFS{
		"toggle of a rule factory lacks": {"nope.yaml": {Data: []byte("name: nope\nenabled: false\n")}},
		"a replacement under the floor": {"ci.yaml": {Data: []byte("name: ci\non: pr\norder: 30\n" +
			"when: {labels: {any: [x]}}\nrun: {recipe: care-ci}\npolicy: {give-up: {attempts: 50}}\n")}},
		"a name only, no enabled": {"review.yaml": {Data: []byte("name: review\n")}},
	} {
		repo, err := Load(files)
		if err == nil {
			_, err = Overlay(base, repo)
		}
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := Load(fstest.MapFS{"a.yaml": {Data: []byte("name: b\nenabled: false\n")}}); err == nil {
		t.Error("a file not named after its rule loaded")
	}
}

// Compose: off is factory's alone, augment adds new names only, replace
// lays the repository's rules over by name; an unknown mode is refused.
func TestCompose(t *testing.T) {
	base, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := LoadFiles(map[string][]byte{
		"review.yaml": []byte("name: review\nenabled: false\n"),
		"extra.yaml":  []byte("name: extra\non: pr\norder: 99\nwhen: {checks: green}\nrun: {recipe: summarize}\n"),
		"notes.txt":   []byte("ignored"),
	})
	if err != nil || len(repo) != 2 {
		t.Fatalf("LoadFiles = %v, %v", repo, err)
	}
	if set, _, err := Compose(base, repo, "off"); err != nil || len(set) != len(base) {
		t.Errorf("off = %d rules, %v", len(set), err)
	}
	set, skipped, err := Compose(base, repo, "augment")
	if err != nil || set.Named("extra") == nil || !set.Named("review").IsEnabled() || len(skipped) != 1 {
		t.Errorf("augment: extra %v, review on %v, skipped %v, %v", set.Named("extra"), set.Named("review").IsEnabled(), skipped, err)
	}
	set, _, err = Compose(base, repo, "replace")
	if err != nil || set.Named("extra") == nil || set.Named("review").IsEnabled() {
		t.Errorf("replace: %v", err)
	}
	if _, _, err := Compose(base, repo, "sometimes"); err == nil {
		t.Error("an unknown mode was taken")
	}
}

// policy.revisit is every-scan or nothing; {{review-instructions}} is an
// input of a rule on pull requests, which Asks reports.
func TestRevisitAndReviewInstructions(t *testing.T) {
	ok := "name: r\non: pr\norder: 99\nwhen: {checks: green}\nrun: {recipe: review, inputs: {instructions: \"{{review-instructions}}\"}}\npolicy: {revisit: every-scan}\n"
	r, err := Parse([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if !r.Run.Asks(ReviewInstructions) || r.Policy.Revisit != "every-scan" {
		t.Errorf("run %+v, policy %+v", r.Run, r.Policy)
	}
	for name, y := range map[string]string{
		"bad revisit":           strings.Replace(ok, "every-scan", "sometimes", 1),
		"instructions on issue": "name: r\non: issue\norder: 99\nwhen: {labels: {all: [x]}}\nrun: {recipe: review, inputs: {instructions: \"{{review-instructions}}\"}}\n",
	} {
		r, err := Parse([]byte(y))
		if err == nil {
			err = r.Validate()
		}
		if err == nil {
			t.Errorf("%s: valid", name)
		}
	}
	set, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	if !set.Named("review").Run.Asks(ReviewInstructions) || set.Named("conflict").Policy.Revisit != "every-scan" {
		t.Error("the prebaked review does not ask for instructions, or conflict is not revisited")
	}
}

// Facts read on demand: Needs asks for an unknown fact only for a rule
// that could decide on what is known - fix needs the connected PR, a
// workflow's step its definition's cooldown (after a success) then the
// definition - and nothing for an item no rule can decide (a task of it
// active); deciding, a condition on a fact not read fails, so nothing is
// decided on it.
func TestNeedsAndUnknownFacts(t *testing.T) {
	set, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	env := Env{Trigger: "overseer", Prefixes: []string{"overseer"}, Now: now}
	issue := Item{Kind: OnIssue, Number: 7, Labels: []string{"overseer"}, AuthorAssociation: "MEMBER", UpdatedAt: now.Add(-time.Hour),
		Unknown: []string{FactConnectedPR}}
	if got := strings.Join(set.Needs(issue, env), ","); got != FactConnectedPR {
		t.Errorf("fix needs %q, want %s", got, FactConnectedPR)
	}
	if d := set.Decide(issue, env); len(d) != 0 {
		t.Errorf("decided %v on a connected PR not read", d)
	}
	known := issue
	known.Unknown = nil
	if d := set.Decide(known, env); len(d) != 1 || d[0].Rule != "fix" {
		t.Errorf("read, none connected: decided %v, want fix", d)
	}
	connected := known
	connected.ConnectedPR = "open"
	if d := set.Decide(connected, env); len(d) != 0 {
		t.Errorf("a connected PR: decided %v, want nothing", d)
	}
	active := issue
	active.TaskActive = true
	if got := set.Needs(active, env); len(got) != 0 {
		t.Errorf("a task of the issue active: needs %v, want nothing read", got)
	}

	// The scanner asks without workflow-missing, whose fact it reads for
	// the workflow rule alone (its handler is its own).
	set = slices.DeleteFunc(slices.Clone(set), func(r *Rule) bool { return r.Name == "workflow-missing" })
	ended := now.Add(-54 * time.Minute)
	wf := Item{Kind: OnIssue, Number: 8, Labels: []string{"overseer"}, AuthorAssociation: "MEMBER", UpdatedAt: now.Add(-time.Hour), Workflow: "greenfield",
		Runs:    []PastRun{{Rule: "workflow", StartedAt: ended.Add(-time.Minute), EndedAt: ended}},
		Unknown: []string{FactWorkflowCooldown, FactWorkflowDefinition, FactConnectedPR}}
	if got := strings.Join(set.Needs(wf, env), ","); got != FactWorkflowCooldown+","+FactWorkflowDefinition {
		t.Errorf("a workflow's step needs %q, want its cooldown then its definition (not the connected PR)", got)
	}
	held := wf
	held.WorkflowCooldown = 2 * time.Hour
	held.Unknown = []string{FactWorkflowDefinition, FactConnectedPR}
	if got := set.Needs(held, env); len(got) != 0 {
		t.Errorf("cooling down: needs %v, want nothing more read", got)
	}
}

const scanRule = "name: backlog\non: issue\norder: 7\nscan: {order: oldest}\nwhen: {labels: {none: [overseer/triaged, overseer/triage]}}\nrun: {label: [overseer/triage]}\npolicy: {pace: {in-flight: 2, per-day: 12}}\n"

// A scan rule is decided by its scan alone: skipped on any other walk,
// and on its scan's walk the only rule decided.
func TestScanRuleWalk(t *testing.T) {
	r, err := Parse([]byte(scanRule))
	if err != nil {
		t.Fatal(err)
	}
	other, err := Parse([]byte("name: tag\non: issue\nwhen: {labels: {none: [seen]}}\nrun: {label: [seen]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	set := Set{r, other}
	it := Item{Kind: OnIssue, Number: 5}
	names := func(ds []Decision) []string {
		var out []string
		for _, d := range ds {
			out = append(out, d.Rule)
		}
		return out
	}
	if got := names(set.Decide(it, Env{})); len(got) != 1 || got[0] != "tag" {
		t.Errorf("an ordinary walk decided %v, want [tag]", got)
	}
	if got := names(set.Decide(it, Env{Scan: "backlog"})); len(got) != 1 || got[0] != "backlog" {
		t.Errorf("the scan's walk decided %v, want [backlog]", got)
	}
	if got := set.ListingLabels(OnIssue, Env{}); len(got) != 0 {
		t.Errorf("a scan rule's labels are listed: %v", got)
	}
	if got := set.Unlisted(OnIssue, Env{}); slices.Contains(got, "backlog") {
		t.Errorf("a scan rule counted as unlisted: %v", got)
	}
}
