package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	githubv39 "github.com/google/go-github/v39/github"
	"github.com/spf13/cobra"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/conventions"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/graph"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/watch/rules"
)

func newGraphMigrateCommand(ctx context.Context) *cobra.Command {
	var (
		repo, file, trigger, bot string
		urls, pool               []string
		openParents, verbose     bool
	)
	cmd := &cobra.Command{
		Use:   "migrate --repo <owner/name> [--file <graph.yaml>] (--open-parents | --url <parent>...)",
		Short: "Dry-run a candidate graph file against the parents running on it",
		Long: `Dry-run a candidate graph file - a graph rewritten as v1alpha2, say -
against the open parents running on it, before it is merged
(design/issue-graph-v1alpha2.md §8).

For each parent of the graph the file names (metadata.name), it runs the
reconciler twice without writing anything: once with the file on the
default branch, once with the candidate in its place, and prints what the
candidate changes: writes only the pass now would make (-), writes only
the candidate's would (+) - PRs handed over early, steps started, grade
labels taken off, assessments asked for - its phase, and children
orphaned (a step id the candidate lacks) or a parent made invalid (a
param it lacks). A parent nothing changes for says so.

Each pass reads the parent as the watcher does: as the author of its
status comment (else --bot, else you), with the factory config's pool
(or --pool). A PR's readiness for the next step is its checks being
green, not the watch's ready rule.

Without --file, it lists the open parents and the graph and version each
runs on: what still uses v1alpha1.`,
		Example: `  # What rewriting tf-field as v1alpha2 changes on its open parents
  factory graph migrate --repo GoogleCloudPlatform/k8s-config-connector --file tf-field.yaml --open-parents

  # One parent
  factory graph migrate --file tf-field.yaml --url https://github.com/owner/repo/issues/123

  # What every open parent runs on
  factory graph migrate --repo GoogleCloudPlatform/k8s-config-connector --open-parents`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			out := c.OutOrStdout()
			if openParents == (len(urls) > 0) {
				return errors.New("give --open-parents or --url, not both")
			}
			owner, name, numbers, err := migrateTargets(repo, urls)
			if err != nil {
				return err
			}
			var candidate []byte
			var tmpl *graph.Template
			if file != "" {
				if candidate, err = os.ReadFile(file); err != nil {
					return err
				}
				if tmpl, err = graph.ParseTemplate(candidate); err == nil {
					err = tmpl.Validate()
				}
				if err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
				for _, w := range tmpl.Spec.Warnings() {
					fmt.Fprintf(out, "%s: warning: %s\n", file, w)
				}
			}
			gh, err := github.NewClient(ctx)
			if err != nil {
				return err
			}
			client := github.ForRepo(gh, owner, name)
			if trigger == "" {
				trigger = watchTriggerLabel()
			}
			if bot == "" {
				if bot, err = client.AuthenticatedLogin(ctx); err != nil {
					return err
				}
			}
			cfg, _ := config.LoadConfig()
			if len(pool) == 0 {
				pool = poolLogins(cfg)
			}
			if len(pool) == 0 {
				fmt.Fprintln(out, "warning: no pool (--pool, or the factory config's): no bot PR is seen, so steps look as though they had none")
			}
			fmt.Fprintf(out, "reading as the parents' status comment authors (else %s), pool %s\n\n", bot, strings.Join(pool, ", "))
			if openParents {
				if numbers, err = openGraphParents(ctx, client, trigger); err != nil {
					return err
				}
			}
			m := migrator{out: out, verbose: verbose, gh: client, trigger: trigger, bot: bot, pool: pool, members: cfg.TrustedLogins()}
			if tmpl == nil {
				return m.inventory(ctx, numbers)
			}
			return m.migrate(ctx, numbers, tmpl.Metadata.Name, candidate)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "owner/name: the repository whose parents to read (else the --url's)")
	cmd.Flags().StringVar(&file, "file", "", "the candidate graph file; its metadata.name says which graph it replaces")
	cmd.Flags().StringArrayVar(&urls, "url", nil, "a parent issue (repeatable)")
	cmd.Flags().BoolVar(&openParents, "open-parents", false, "every open parent labelled <trigger>/graph (stopped ones included)")
	cmd.Flags().StringVar(&trigger, "trigger-label", "", "the label namespace (default: the factory config's triggerLabel, as watch uses)")
	cmd.Flags().StringVar(&bot, "bot", "", "the watcher's login, for a parent with no status comment (default: you)")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "also print every write of both passes, and the status with the candidate")
	cmd.Flags().StringArrayVar(&pool, "pool", nil, "a pool bot's login (repeatable; default: the factory config's pool)")
	return cmd
}

// migrateTargets is the repository and the parents the flags name: --url
// issues, all in one repository, which --repo (when given) must match.
func migrateTargets(repo string, urls []string) (owner, name string, numbers []int, err error) {
	if repo != "" {
		var ok bool
		if owner, name, ok = strings.Cut(repo, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			return "", "", nil, fmt.Errorf("--repo %q is not owner/name", repo)
		}
	}
	for _, u := range urls {
		item, err := parseGitHubItemURL(u)
		if err != nil {
			return "", "", nil, err
		}
		if item.IsPR {
			return "", "", nil, fmt.Errorf("%s is a pull request; a graph's parent is an issue", u)
		}
		if owner == "" {
			owner, name = item.Owner, item.Repo
		}
		if !strings.EqualFold(item.Owner, owner) || !strings.EqualFold(item.Repo, name) {
			return "", "", nil, fmt.Errorf("%s is not in %s/%s", u, owner, name)
		}
		numbers = append(numbers, item.Number)
	}
	if owner == "" {
		return "", "", nil, errors.New("give --repo (or a --url)")
	}
	return owner, name, numbers, nil
}

// openGraphParents are the repository's open issues labelled a graph's
// parent, in each spelling of the label, stopped ones included: a file
// merged reaches them too once they go on.
func openGraphParents(ctx context.Context, gh *github.Client, trigger string) ([]int, error) {
	seen := map[int]bool{}
	var out []int
	for _, label := range conventions.GraphLabels(trigger) {
		opts := &githubv39.IssueListByRepoOptions{Labels: []string{label}, State: "open", ListOptions: githubv39.ListOptions{PerPage: 100}}
		for {
			page, resp, err := gh.ListIssues(ctx, opts)
			if err != nil {
				return nil, err
			}
			for _, is := range page {
				if is.PullRequestLinks == nil && !seen[is.GetNumber()] {
					seen[is.GetNumber()] = true
					out = append(out, is.GetNumber())
				}
			}
			if resp == nil || resp.NextPage == 0 {
				break
			}
			opts.Page = resp.NextPage
		}
	}
	sort.Ints(out)
	return out, nil
}

type migrator struct {
	out           io.Writer
	verbose       bool
	gh            *github.Client
	trigger, bot  string
	pool, members []string
}

// parent reads a parent's start block, and the options a pass over it
// reads it with: as its status comment's author, the watcher.
func (m migrator) parent(ctx context.Context, n int) (*githubv39.Issue, *graph.Start, graph.Options, error) {
	opts := graph.Options{Issue: n, Trigger: m.trigger, BotLogin: m.bot, Pool: m.pool, Members: m.members}
	issue, err := m.gh.GetIssue(ctx, n)
	if err != nil {
		return nil, nil, opts, err
	}
	comments, err := m.gh.ListIssueComments(ctx, n)
	if err != nil {
		return nil, nil, opts, err
	}
	for _, c := range comments {
		if graph.IsStatusComment(c.GetBody()) {
			opts.BotLogin = c.GetUser().GetLogin()
		}
	}
	start, err := graph.FindStart(issue.GetBody(), comments, rules.Env{Pool: opts.Pool, Members: opts.Members})
	return issue, start, opts, err
}

func (m migrator) migrate(ctx context.Context, numbers []int, name string, candidate []byte) error {
	var parents, changed, invalid, orphaned, failed int
	for _, n := range numbers {
		issue, start, opts, err := m.parent(ctx, n)
		switch {
		case err != nil:
			fmt.Fprintf(m.out, "#%d: %v\n", n, err)
			failed++
			continue
		case start == nil || start.Graph != name:
			continue // another graph's parent, or a plan's
		}
		parents++
		mg, err := graph.Migrate(ctx, m.gh, opts, name, candidate)
		if err != nil {
			fmt.Fprintf(m.out, "#%d %s: %v\n", n, issue.GetTitle(), err)
			failed++
			continue
		}
		if m.verbose {
			fmt.Fprintf(m.out, "#%d now (%s):\n", n, mg.Now.Phase)
			for _, w := range mg.Now.Writes {
				fmt.Fprintf(m.out, "    %s\n", w)
			}
			fmt.Fprintf(m.out, "#%d with the candidate (%s):\n", n, mg.Then.Phase)
			for _, w := range mg.Then.Writes {
				fmt.Fprintf(m.out, "    %s\n", w)
			}
			fmt.Fprintf(m.out, "%s\n\n", mg.Then.Status)
		}
		if !mg.Changed() {
			fmt.Fprintf(m.out, "#%d %s: %s, no change\n", n, issue.GetTitle(), mg.Now.Phase)
			continue
		}
		changed++
		fmt.Fprintf(m.out, "#%d %s: %s → %s\n", n, issue.GetTitle(), mg.Now.Phase, mg.Then.Phase)
		for _, w := range mg.Dropped {
			fmt.Fprintf(m.out, "  - %s\n", w)
		}
		for _, w := range mg.Added {
			fmt.Fprintf(m.out, "  + %s\n", w)
		}
		if mg.Then.Phase == graph.PhaseInvalid {
			invalid++
			fmt.Fprintf(m.out, "  ! invalid with the candidate: %s\n", mg.Then.Reason)
		}
		if len(mg.Then.Orphans) > len(mg.Now.Orphans) {
			orphaned++
			fmt.Fprintf(m.out, "  ! orphaned with the candidate: %s\n", refs(mg.Then.Orphans))
		}
	}
	fmt.Fprintf(m.out, "\n%d parents of %s: %d change, %d invalid, %d with orphans", parents, name, changed, invalid, orphaned)
	if failed > 0 {
		fmt.Fprintf(m.out, ", %d not read", failed)
	}
	fmt.Fprintln(m.out)
	return nil
}

// inventory lists each parent's graph and the version of its file.
func (m migrator) inventory(ctx context.Context, numbers []int) error {
	versions := map[string]string{}
	counts := map[string]int{}
	for _, n := range numbers {
		issue, start, _, err := m.parent(ctx, n)
		var what string
		switch {
		case err != nil:
			what = "error: " + err.Error()
		case start == nil:
			what = "no start block"
		case start.Graph == "":
			what = "plan"
		default:
			v, ok := versions[start.Graph]
			if !ok {
				v = m.version(ctx, start.Graph)
				versions[start.Graph] = v
			}
			what = start.Graph + " " + v
			if start.Grouped || start.Gates != nil {
				what += fmt.Sprintf(" (block: grouped %v, gates %v)", start.Grouped, start.Gates)
			}
		}
		key, _, _ := strings.Cut(what, " (")
		counts[key]++
		fmt.Fprintf(m.out, "#%d %s: %s\n", n, issue.GetTitle(), what)
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintln(m.out)
	for _, k := range keys {
		fmt.Fprintf(m.out, "%4d  %s\n", counts[k], k)
	}
	return nil
}

// version is the apiVersion of the graph named name on the default branch.
func (m migrator) version(ctx context.Context, name string) string {
	data, _, err := m.gh.ReadFile(ctx, graph.TemplatePath(name))
	if err != nil {
		return "(unreadable)"
	}
	t, err := graph.ParseTemplate(data)
	if err != nil {
		return "(invalid)"
	}
	v := t.APIVersion
	if i := strings.LastIndex(v, "/"); i >= 0 {
		v = v[i+1:]
	}
	return v
}

func refs(ns []int) string {
	var s []string
	for _, n := range ns {
		s = append(s, fmt.Sprintf("#%d", n))
	}
	return strings.Join(s, ", ")
}
