package commands

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"

	githubv39 "github.com/google/go-github/v39/github"
	"github.com/spf13/cobra"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/clients"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
	factorysandbox "github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/sandbox"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/taskoutput"
)

// NewApplyCommand acts on task outputs: what a task found, applied to
// GitHub by whoever runs it, with their token. Tasks never write their
// results themselves, so a result can be looked at, edited, or dropped
// before anything is written.
func NewApplyCommand(ctx context.Context) *cobra.Command {
	var file, action string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "apply -f <file | -> [--action <verb>]",
		Short: "Apply task outputs (a triage, a plan, notes, a review, a change …) to GitHub",
		Long: `Apply task outputs to GitHub.

A task output is the result a task leaves in its task directory
(task-output.yaml): its kind, the issue, PR or repository it is about,
the result, and the actions it offers. ` + "`factory sandbox task output`" + ` prints
it. Applying it writes it to GitHub with your credentials (GITHUB_TOKEN,
else gh's).

Without --action, apply does each write the result offers:
  Triage  label: adds the labels; comment: comments the assessment
  Plan    comment: comments the plan
  Notes   push-notes: commits the notes to docs-exploration/research/<name>.md
          on the research/notes branch of your fork (made if you have none)
  Review  post-review: posts the review as your pending review on the PR,
          at the commit reviewed, replacing one factory posted before; you
          read, change and submit it on GitHub
  Change  open-pr: opens the branch the fix pushed to your fork as a draft
          PR, unless it has one open already, and aliases the fix's
          sandbox to the PR
          post-replies: posts the agent's replies on the PR, each in the
          thread of the review comment it answers, or quoting the
          conversation comment it answers, and its report as a PR comment

--action does one action the result offers:
  label, comment  that write alone
  push-notes      that write alone
  post-review     that write alone
  submit-review   post-review submitted, as a COMMENT review (offered with
                  post-review; factory watch's reviews)
  open-pr         that write alone
  post-replies    that write alone
  run             the follow-up it offers (run:fix names it): the recipe
                  on the result's target, with the result, as edited, as
                  its input from that kind (fix's plan, from: Plan)

edit and reject are for whoever keeps the result as a draft: edit the
file before applying it, or don't apply it.

Applying the same task's output again does not comment again, nor post
a review that was submitted, nor open a second PR, nor reply twice.`,
		Example: `  factory sandbox task output fix-repo-123 | factory apply -f - --dry-run
  factory sandbox task output fix-repo-123 > triage.yaml   # look, edit
  factory apply -f triage.yaml
  factory apply -f plan.yaml --action comment
  factory apply -f plan.yaml --action run:fix`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var data []byte
			var err error
			if file == "-" {
				data, err = io.ReadAll(os.Stdin)
			} else {
				data, err = os.ReadFile(file)
			}
			if err != nil {
				return fmt.Errorf("reading %s: %w", file, err)
			}
			docs, err := taskoutput.Parse(data)
			if err != nil {
				return err
			}
			verb, run, _ := strings.Cut(action, ":")
			if action != "" {
				class, ok := taskoutput.VerbClass(verb)
				if !ok {
					return fmt.Errorf("--action %q is not one of: %s", verb, strings.Join(taskoutput.KnownVerbs(), ", "))
				}
				if class == taskoutput.ClassDraft {
					return fmt.Errorf("%s is for whoever keeps the result as a draft: edit the file before applying it, or don't apply it", verb)
				}
				for _, d := range docs {
					if _, err := d.Offer(verb, run); err != nil {
						return fmt.Errorf("%s: %w", d.Target.URL, err)
					}
				}
				if class == taskoutput.ClassFollowUp {
					return runFollowUps(ctx, c, docs, run, dryRun)
				}
			}
			gh, err := github.NewClient(ctx)
			if err != nil {
				return fmt.Errorf("creating github client: %w", err)
			}
			for _, d := range docs {
				target := d.Target.URL
				if err := applyDocument(ctx, gh, d, verb, "", dryRun); err != nil {
					return fmt.Errorf("applying the %s for %s: %w", d.Kind, target, err)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "filename", "f", "", "Task output file, or - for stdin")
	cmd.Flags().StringVar(&action, "action", "", "Do these actions the task output offers, comma-separated and in order (label, comment, push-notes, post-review, submit-review, open-pr, post-replies, run[:<follow-up>]), instead of all its writes")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print what would be written, and write nothing")
	_ = cmd.MarkFlagRequired("filename")
	return cmd
}

// applyDocument applies d with gh: each write it offers, or verb's alone.
// A Change's open-pr points d at the PR it opened or found, and the
// sandbox the fix ran in — sandboxName, else the one d names, else its
// target's — is then aliased to that PR, which is how the board and the
// watch find a fix's PR. Its other actions alias nothing: the PR they
// write to was opened before, and several sandboxes may work on it.
func applyDocument(ctx context.Context, gh *githubv39.Client, d *taskoutput.Document, verb, sandboxName string, dryRun bool) error {
	before := d.Target.URL
	// What an apply labels with (post-spec): the configured trigger
	// label, or, with none configured, overseer/.
	ctx = taskoutput.WithTriggerLabel(ctx, configuredTriggerLabel())
	ctx = taskoutput.WithPool(ctx, configuredPool())
	ctx = taskoutput.WithSessionLink(ctx, sessionLink(configuredSessionURL(), d, sandboxName))
	var err error
	verbs := taskoutput.SplitActions(verb)
	if len(verbs) == 0 {
		err = taskoutput.Apply(ctx, gh, d, dryRun, os.Stdout)
	}
	// Several, in order (a rule's apply: [comment, label]); the first that
	// fails stops the rest.
	for _, v := range verbs {
		if err = taskoutput.ApplyAction(ctx, gh, d, v, dryRun, os.Stdout); err != nil {
			break
		}
	}
	if err != nil || dryRun || d.Kind != "Change" || (len(verbs) > 0 && !slices.Contains(verbs, "open-pr")) {
		return err
	}
	pr, err := parseGitHubItemURL(d.Target.URL)
	if err != nil || !pr.IsPR {
		return nil // no PR: open-pr was not among the actions done
	}
	if sandboxName == "" {
		sandboxName = d.Source.Sandbox
	}
	if sandboxName == "" {
		if sandboxName, err = findSandbox(ctx, before); err != nil {
			return fmt.Errorf("%s is open, but its sandbox is not aliased to it: %w", d.Target.URL, err)
		}
	}
	if err := aliasSandbox(ctx, sandboxName, pr.Number, d.Target.URL); err != nil {
		return fmt.Errorf("%s is open, but its sandbox is not aliased to it (applying again does): %w", d.Target.URL, err)
	}
	fmt.Printf("Sandbox %s is %s's\n", sandboxName, d.Target.URL)
	return nil
}

// sessionLink is the link to the conversation that wrote d, from tmpl,
// the factory config's sessionURL: {sandbox} is sandboxName, else the one
// d names, and {task} the task whose conversation it is, the one d's task
// continued, else its own. None without a template, a sandbox or a task,
// or with --disclose=false, since the link says an agent wrote it.
func sessionLink(tmpl string, d *taskoutput.Document, sandboxName string) string {
	if tmpl == "" || !rootFlags.Disclose {
		return ""
	}
	if sandboxName == "" {
		sandboxName = d.Source.Sandbox
	}
	task := d.Source.Session
	if task == "" {
		task = d.Source.Task
	}
	if sandboxName == "" || task == "" {
		return ""
	}
	return strings.NewReplacer("{sandbox}", url.PathEscape(sandboxName), "{task}", url.PathEscape(task)).Replace(tmpl)
}

// configuredPool is the factory config's bot logins, every role's: whose
// pull requests a triage's close closes rather than comments on.
func configuredPool() []string {
	var out []string
	if cfg, err := config.LoadConfig(); err == nil && cfg != nil {
		for _, r := range cfg.Roles {
			out = append(out, r.Users...)
		}
	}
	return out
}

func configuredSessionURL() string {
	if cfg, err := config.LoadConfig(); err == nil && cfg != nil {
		return cfg.SessionURL
	}
	return ""
}

// findSandbox and aliasSandbox are applyDocument's Kubernetes calls.
var (
	findSandbox  = sandboxForURL
	aliasSandbox = func(ctx context.Context, sandboxName string, prNum int, prURL string) error {
		kubeClient, err := clients.NewKubernetesClient()
		if err != nil {
			return fmt.Errorf("creating k8s client: %w", err)
		}
		return factorysandbox.AliasSandboxToPR(ctx, kubeClient, rootFlags.Namespace, sandboxName, prNum, prURL)
	}
)

// runFollowUps starts the follow-up each document offers: the recipe it
// names, on the document's target, with the result as the recipe's input
// from its kind.
func runFollowUps(ctx context.Context, c *cobra.Command, docs []*taskoutput.Document, run string, dryRun bool) error {
	if _, err := ResolveRootFlags(c); err != nil {
		return err
	}
	for _, d := range docs {
		a, _ := d.Offer("run", run)
		input, text, err := followUpInput(ctx, d, a.Run, followUpRepo(ctx, d))
		if err != nil {
			return fmt.Errorf("%s: %w", d.Target.URL, err)
		}
		if dryRun {
			fmt.Printf("Would run: factory recipe %s --url %s with the %s as its %s input\n", a.Run, d.Target.URL, d.Kind, input)
			continue
		}
		if err := runFollowUp(ctx, a.Run, d.Target.URL, map[string]string{input: text}); err != nil {
			return fmt.Errorf("%s: %w", d.Target.URL, err)
		}
	}
	return nil
}

// followUpRepo reads the repository of d's target, where a follow-up
// recipe that is not built in is (.agents/recipes); nil when d's target
// is not a GitHub item or no client can be made.
func followUpRepo(ctx context.Context, d *taskoutput.Document) repoFile {
	it, err := parseRecipeTarget(d.Target.URL)
	if err != nil {
		return nil
	}
	gh, err := github.NewClient(ctx)
	if err != nil {
		return nil
	}
	return githubRepoFile(gh, it.Owner, it.Repo)
}

// followUpInput is the input of recipe name — a built-in, or read with
// readRepo — that takes the document's kind, and the document's text to
// give it.
func followUpInput(ctx context.Context, d *taskoutput.Document, name string, readRepo repoFile) (string, string, error) {
	_, rec, err := resolveRecipe(ctx, name, readRepo)
	if err != nil {
		return "", "", err
	}
	input, ok := rec.InputFrom(d.Kind)
	if !ok {
		return "", "", fmt.Errorf("recipe %s takes no input from a %s", name, d.Kind)
	}
	text, err := d.Text()
	return input, text, err
}

// runFollowUp is runFollowUps' sandbox call.
var runFollowUp = func(ctx context.Context, name, url string, inputs map[string]string) error {
	return runRecipe(ctx, name, url, "", "", "", false, applyMode{}, inputs, nil)
}
