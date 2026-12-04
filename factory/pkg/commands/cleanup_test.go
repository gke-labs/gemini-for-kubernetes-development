package commands

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// cleanup deletes the sandboxes older than --older-than, an overseer's own
// only with --overseer; with --dry-run it deletes none, and lists the ones
// it would.
func TestCleanupSandboxes(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	sandbox := func(name string, age time.Duration, labels map[string]string) unstructured.Unstructured {
		var u unstructured.Unstructured
		u.SetName(name)
		u.SetCreationTimestamp(metav1.NewTime(now.Add(-age)))
		u.SetLabels(labels)
		return u
	}
	items := []unstructured.Unstructured{
		sandbox("fix-repo-1", 48*time.Hour, nil),
		sandbox("rsch-repo-abc", 30*time.Hour, nil),
		sandbox("fix-repo-2", time.Hour, nil),
		sandbox("overseer-repo", 72*time.Hour, nil),
		sandbox("watcher", 72*time.Hour, map[string]string{"overseer.gemini.google.com/overseer": "repo"}),
	}

	for name, tc := range map[string]struct {
		flags       CleanupFlags
		wantDeleted []string
		wantOut     string
	}{
		"older than": {
			flags:       CleanupFlags{OlderThan: 24 * time.Hour},
			wantDeleted: []string{"fix-repo-1", "rsch-repo-abc"},
			wantOut: "Deleting sandbox 'fix-repo-1' (age: 48h0m0s)...\n" +
				"Deleting sandbox 'rsch-repo-abc' (age: 30h0m0s)...\n" +
				"Successfully deleted 2 sandboxes.\n",
		},
		"overseer too": {
			flags:       CleanupFlags{OlderThan: 24 * time.Hour, Overseer: true},
			wantDeleted: []string{"fix-repo-1", "rsch-repo-abc", "overseer-repo", "watcher"},
			wantOut: "Deleting sandbox 'fix-repo-1' (age: 48h0m0s)...\n" +
				"Deleting sandbox 'rsch-repo-abc' (age: 30h0m0s)...\n" +
				"Deleting sandbox 'overseer-repo' (age: 72h0m0s)...\n" +
				"Deleting sandbox 'watcher' (age: 72h0m0s)...\n" +
				"Successfully deleted 4 sandboxes.\n",
		},
		"dry run": {
			flags: CleanupFlags{OlderThan: 24 * time.Hour, DryRun: true},
			wantOut: "Would delete sandbox 'fix-repo-1' (age: 48h0m0s)\n" +
				"Would delete sandbox 'rsch-repo-abc' (age: 30h0m0s)\n" +
				"Would delete 2 sandboxes (dry run).\n",
		},
		"dry run, overseer too": {
			flags: CleanupFlags{OlderThan: 24 * time.Hour, Overseer: true, DryRun: true},
			wantOut: "Would delete sandbox 'fix-repo-1' (age: 48h0m0s)\n" +
				"Would delete sandbox 'rsch-repo-abc' (age: 30h0m0s)\n" +
				"Would delete sandbox 'overseer-repo' (age: 72h0m0s)\n" +
				"Would delete sandbox 'watcher' (age: 72h0m0s)\n" +
				"Would delete 4 sandboxes (dry run).\n",
		},
		"none old enough": {
			flags:   CleanupFlags{OlderThan: 100 * time.Hour, DryRun: true},
			wantOut: "Would delete 0 sandboxes (dry run).\n",
		},
	} {
		var deleted []string
		var out bytes.Buffer
		cleanupSandboxes(&out, items, now, tc.flags, func(name string) error {
			deleted = append(deleted, name)
			return nil
		})
		if !slices.Equal(deleted, tc.wantDeleted) {
			t.Errorf("%s: deleted %q, want %q", name, deleted, tc.wantDeleted)
		}
		if got := out.String(); got != tc.wantOut {
			t.Errorf("%s: printed\n%s\nwant\n%s", name, got, tc.wantOut)
		}
	}
}

// A sandbox that could not be deleted is not counted as deleted.
func TestCleanupSandboxesDeleteFails(t *testing.T) {
	now := time.Now()
	var items []unstructured.Unstructured
	for _, name := range []string{"fix-repo-1", "fix-repo-2"} {
		var u unstructured.Unstructured
		u.SetName(name)
		u.SetCreationTimestamp(metav1.NewTime(now.Add(-48 * time.Hour)))
		items = append(items, u)
	}

	var out bytes.Buffer
	cleanupSandboxes(&out, items, now, CleanupFlags{OlderThan: 24 * time.Hour}, func(name string) error {
		if name == "fix-repo-1" {
			return errors.New("forbidden")
		}
		return nil
	})
	if got := out.String(); !strings.HasSuffix(got, "Successfully deleted 1 sandboxes.\n") {
		t.Errorf("printed\n%s\nwant it to end with the one deleted", got)
	}
}
