package graph

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/graph/graphtest"
)

// Migrate: a parent's pass now and with a candidate file, writing nothing.
func TestMigrate(t *testing.T) {
	setup := func() (*graphtest.Fake, Options) {
		f := graphtest.New()
		f.Files[TemplatePath("gf")] = prsGraph
		f.Issues[100] = &graphtest.Issue{Title: "Onboard X", Body: "```factory-graph\ngraph: gf\ngrouped: true\n```\n", Author: "alice", Assoc: "MEMBER", Open: true}
		opts := Options{Issue: 100, Trigger: "overseer", BotLogin: "watcher", Pool: []string{"lovelace-coder-bot", "watcher"}}
		sync(t, f, opts)
		pre := childOf(f, 100, "prepopulate")
		f.Issues[500] = &graphtest.Issue{Title: "Prepopulate X", Body: "Fixes #" + strconv.Itoa(pre), Author: "lovelace-coder-bot", Open: true, IsPR: true, Draft: true, Head: "abc123", Checks: []string{"success"}}
		f.Issues[pre].Refs = []int{500}
		return f, opts
	}
	writes := func(f *graphtest.Fake) int {
		n := len(f.Readied)
		for _, is := range f.Issues {
			n += len(is.Comments)
		}
		return n
	}

	// The same file: nothing changes.
	f, opts := setup()
	before := writes(f)
	m, err := Migrate(context.Background(), f, opts, "gf", []byte(prsGraph))
	if err != nil || m.Changed() || m.Now.Phase != PhaseRunning {
		t.Fatalf("same file: %v %+v", err, m)
	}

	// Split prepopulate into a PR of its own: its PR handed over, and
	// types no longer started in it (it waits for the merge).
	m, err = Migrate(context.Background(), f, opts, "gf", []byte(splitGraph))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(m.Dropped, "; "); got != `would create step types's child "T", labelled overseer` {
		t.Errorf("split, dropped: %s", got)
	}
	if got := strings.Join(m.Added, "; "); !strings.HasPrefix(got, "would mark #500 ready for review (the graph now ends the PR at step prepopulate") {
		t.Errorf("split, added: %s", got)
	}
	if writes(f) != before || f.Files[TemplatePath("gf")] != prsGraph {
		t.Error("Migrate wrote")
	}

	// A step with a child gone from the file: orphaned.
	gone := strings.Replace(prsGraph, "        - {id: prepopulate, title: P, body: p}\n", "", 1)
	if m, err = Migrate(context.Background(), f, opts, "gf", []byte(gone)); err != nil || len(m.Then.Orphans) != 1 || len(m.Now.Orphans) != 0 || !m.Changed() {
		t.Errorf("a step gone: %v %+v", err, m)
	}

	// A param the parent does not give: invalid.
	needs := strings.Replace(prsGraph, "spec:\n", "spec:\n  params: [{name: kind, required: true}]\n", 1)
	if m, err = Migrate(context.Background(), f, opts, "gf", []byte(needs)); err != nil || m.Then.Phase != PhaseInvalid || !strings.Contains(m.Then.Reason, "kind") {
		t.Errorf("a param: %v %+v", err, m)
	}
}
