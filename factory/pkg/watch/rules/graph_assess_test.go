package rules

import (
	"strings"
	"testing"
	"time"
)

// graph-assess runs the recipe the graph asked for at the PR's head
// ({{graph-assess-recipe}}), on a green PR with nothing waiting, drafts
// included; with none asked it holds, and a red PR is never assessed.
func TestDecideGraphAssess(t *testing.T) {
	set, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	asked := func(mod func(*Item)) Item {
		return pr(func(it *Item) {
			it.Labels = append(it.Labels, "overseer/graph-assess", "overseer/assessment/good")
			it.GraphAssessRecipe = "assess-brownfield-mockgcp"
			it.Draft = true
			if mod != nil {
				mod(it)
			}
		})
	}
	find := func(it Item) *Decision {
		for _, d := range set.Decide(it, testEnv) {
			if d.Rule == "graph-assess" {
				return &d
			}
		}
		return nil
	}

	d := find(asked(nil))
	if d == nil || d.Outcome != OutcomeRun || d.Recipe != "assess-brownfield-mockgcp" || d.Apply != "comment,label" {
		t.Fatalf("asked, green, a draft: %+v", d)
	}
	if got := strings.Join(d.Hooks.OnStart.Unlabel, ","); got != "overseer/assessment/good" {
		t.Errorf("on-start unlabels %q, want the grade the PR has", got)
	}
	if got := strings.Join(d.Hooks.OnEnd.Unlabel, ","); got != "overseer/graph-assess" {
		t.Errorf("on-end unlabels %q", got)
	}
	if len(d.Inputs) != 0 {
		t.Errorf("no inputs asked, got %v", d.Inputs)
	}
	// The step's inputs reach the recipe; an earlier grade's needs-human
	// comes off with the grade.
	d = find(asked(func(it *Item) {
		it.GraphAssessInputs = map[string]string{"mode": "tf-field", "code_paths": "apis/,go.mod"}
		it.Labels = append(it.Labels, "overseer/needs-human")
	}))
	if d == nil || d.Inputs["mode"] != "tf-field" || d.Inputs["code_paths"] != "apis/,go.mod" || len(d.Inputs) != 2 {
		t.Errorf("inputs: %+v", d)
	} else if got := strings.Join(d.Hooks.OnStart.Unlabel, ","); got != "overseer/assessment/good,overseer/needs-human" {
		t.Errorf("on-start unlabels %q, want the grade and needs-human", got)
	}
	// Asked again at a head it already assessed (a person's label): it runs
	// again; the label is the request, not the head.
	again := asked(func(it *Item) {
		it.Runs = []PastRun{{Rule: "graph-assess", StartedAt: time.Now().Add(-2 * time.Hour), EndedAt: time.Now().Add(-time.Hour), Head: it.Head}}
	})
	if d := find(again); d == nil || d.Outcome != OutcomeRun {
		t.Errorf("asked again at an assessed head: %+v", d)
	}
	for name, it := range map[string]Item{
		"nothing asked at the head": asked(func(it *Item) { it.GraphAssessRecipe = "" }),
		"checks failing":            asked(func(it *Item) { it.Checks = "failing" }),
		"feedback waiting":          asked(func(it *Item) { it.NewTrustedFeedback = true }),
		"no trigger label":          asked(func(it *Item) { it.Labels = []string{"overseer"} }),
	} {
		if d := find(it); d != nil {
			t.Errorf("%s: decided %+v", name, d)
		}
	}
	held := ""
	for _, st := range set.Explain(asked(func(it *Item) { it.GraphAssessRecipe = "" }), testEnv).Steps {
		if st.Rule == "graph-assess" {
			held = st.Held
		}
	}
	if held != "no graph assessment asked for at the head" {
		t.Errorf("nothing asked: held %q", held)
	}
}

// The placeholder is a PR rule's recipe only, a repository's rule or
// factory's.
func TestGraphAssessRecipeIsAPRRules(t *testing.T) {
	for _, tc := range []struct {
		on, want string
	}{{"issue", "pull request rule's"}, {"pr", ""}} {
		r, err := Parse([]byte("name: x\non: " + tc.on + "\norder: 3\nwhen: {labels: {all: [a]}}\nrun: {recipe: \"{{graph-assess-recipe}}\"}\n"))
		if err == nil {
			r.Source = SourceRepo
			err = Set{r}.Validate()
		}
		if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
			t.Errorf("on %s: %v, want %q", tc.on, err, tc.want)
		}
	}
}
