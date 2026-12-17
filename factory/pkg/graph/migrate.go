package graph

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// WithFile is gh reading path as data: a candidate graph file in place of
// the one on the default branch, for a pass to decide on without the file
// being merged (Migrate).
func WithFile(gh GitHub, path string, data []byte) GitHub {
	return fileOverlay{GitHub: gh, path: path, data: data}
}

type fileOverlay struct {
	GitHub
	path string
	data []byte
}

func (f fileOverlay) ReadFile(ctx context.Context, path string) ([]byte, string, error) {
	if path == f.path {
		return f.data, "", nil
	}
	return f.GitHub.ReadFile(ctx, path)
}

// TemplatePath is where the graph named name lives in its repository.
func TemplatePath(name string) string { return ".agents/graphs/" + name + ".yaml" }

// Migration is one parent's dry run against a candidate graph file
// (design/issue-graph-v1alpha2.md §8): a pass as the graph runs now, and
// one as it would with the candidate in place, and what differs.
type Migration struct {
	Parent int
	// Now is the pass with the default branch's file; Then with the
	// candidate.
	Now, Then MigrationPass
	// Dropped are the writes only the pass now makes, Added those only the
	// candidate's makes: what merging the candidate changes on this pass.
	Dropped, Added []string
}

// MigrationPass is one dry-run pass's outcome.
type MigrationPass struct {
	Phase, Reason string
	Orphans       []int
	// Writes are the writes it would make, as its dry run logs them, the
	// status comment's left out (Status).
	Writes []string
	Status string
}

// Changed is whether the candidate changes anything for the parent: its
// writes, its phase, or its orphans. (The status comment alone - a new
// diagram, say - is no change of behaviour.)
func (m *Migration) Changed() bool {
	return len(m.Dropped) > 0 || len(m.Added) > 0 || m.Now.Phase != m.Then.Phase || !slices.Equal(m.Now.Orphans, m.Then.Orphans)
}

// Migrate is the dry run of parent opts.Issue against data as the graph
// named name: one pass reading the default branch, one reading data in
// its place (WithFile). Nothing is written.
func Migrate(ctx context.Context, gh GitHub, opts Options, name string, data []byte) (*Migration, error) {
	run := func(gh GitHub) (MigrationPass, error) {
		var writes []string
		o := opts
		o.DryRun = true
		o.Logf = func(format string, args ...any) {
			w := fmt.Sprintf(format, args...)
			if !strings.HasPrefix(w, "would write the status comment") {
				writes = append(writes, w)
			}
		}
		p, err := Sync(ctx, gh, o)
		if err != nil {
			return MigrationPass{}, err
		}
		if p.NoGraph {
			return MigrationPass{}, fmt.Errorf("#%d is no graph's parent", opts.Issue)
		}
		return MigrationPass{Phase: p.Result.Phase, Reason: p.Result.Reason, Orphans: p.Result.Orphans, Writes: writes, Status: p.Status}, nil
	}
	now, err := run(gh)
	if err != nil {
		return nil, fmt.Errorf("now: %w", err)
	}
	then, err := run(WithFile(gh, TemplatePath(name), data))
	if err != nil {
		return nil, fmt.Errorf("with the candidate: %w", err)
	}
	m := &Migration{Parent: opts.Issue, Now: now, Then: then}
	for _, w := range now.Writes {
		if !slices.Contains(then.Writes, w) {
			m.Dropped = append(m.Dropped, w)
		}
	}
	for _, w := range then.Writes {
		if !slices.Contains(now.Writes, w) {
			m.Added = append(m.Added, w)
		}
	}
	return m, nil
}
