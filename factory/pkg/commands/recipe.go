package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	githubv39 "github.com/google/go-github/v39/github"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/clients"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/common"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/watch/conventions"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/constants"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/github"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/graph"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/k8s"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/recipe"
	factorysandbox "github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/sandbox"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/spool"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/taskapi"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/taskoutput"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/tasks"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/usagereport"
)

// NewRecipeCommand groups the recipe runner's commands.
func NewRecipeCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "recipe",
		Short:  "Run tasks as recipes: steps around one agent session (experimental)",
		Hidden: true,
	}
	cmd.AddCommand(newRecipeRunCommand(ctx))
	cmd.AddCommand(newRecipeExecCommand(ctx))
	cmd.AddCommand(newRecipeListCommand(ctx))
	for _, name := range recipe.BuiltinNames() {
		// run, exec and list are taken; TestBuiltinRecipeCommands keeps
		// them so.
		cmd.AddCommand(newBuiltinRecipeCommand(ctx, name))
	}
	return cmd
}

// recipeRunFlags are the flags every way of running a recipe takes.
type recipeRunFlags struct {
	itemURL, runName, sandboxKey string
	// sandbox is the sandbox a recipe on sandboxes runs in (--sandbox),
	// instead of a URL.
	sandbox       string
	inputArgs     []string
	apply, dryRun bool
	newSession    bool
	prLabels      bool
	// action is the one write --apply does, instead of each the result
	// offers.
	action string
	// instructions are the values of each instructions-type input's flag,
	// resolved once the repository is known.
	instructions map[string]*[]string
}

func (f *recipeRunFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.itemURL, "url", "", "GitHub issue, PR or repository URL (or --sandbox, for a recipe on sandboxes)")
	cmd.Flags().StringVar(&f.sandbox, "sandbox", "", "For a recipe on sandboxes (on: [sandbox]): the existing sandbox it runs in, instead of --url")
	cmd.Flags().StringVar(&f.sandboxKey, "sandbox-key", "", "For a recipe on a repository whose sandbox kind is keyed (research, run): names the sandbox it runs in, made if missing; runs given the same key share it. Required for those, refused otherwise")
	cmd.Flags().StringArrayVar(&f.inputArgs, "input", nil, "An input as name=value; overrides what the URL sets. Repeatable.")
	cmd.Flags().StringVar(&f.runName, "run-name", "", "Names this run: running again with the same name follows that task, or returns or applies its result, instead of starting another; find it with sandbox task status|output|attach --run-name")
	cmd.Flags().BoolVar(&f.newSession, "new-session", false, "For a recipe in a session (session:): open a new conversation instead of continuing the one its group's last run recorded")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "With --apply: print what would be written to GitHub, write nothing, and leave the result to apply")
	cmd.Flags().StringVar(&f.action, "action", "", "With --apply: do these actions of the result, comma-separated and in order (as factory apply --action), instead of each write it offers")
	cmd.Flags().BoolVar(&f.prLabels, "pr-labels", false, "For an issue's Change: label the PR open-pr opens as the overseer does, with the trigger label, the factory config's additional labels and the issue's labels (the overseer's)")
	cmd.Flags().BoolVar(&f.apply, "apply", false, "Wait for the task's result and apply it to GitHub, as factory apply does. Interrupting stops the waiting, not the task; running the same command again waits for that task, or applies its result if it has finished.")
}

// run runs recipeArg with the flags' inputs and extra, which overrides
// them.
func (f *recipeRunFlags) run(ctx context.Context, c *cobra.Command, recipeArg string, extra map[string]string) error {
	if _, err := ResolveRootFlags(c); err != nil {
		return err
	}
	if (f.itemURL == "") == (f.sandbox == "") {
		return fmt.Errorf("give the recipe's target: --url, or --sandbox for a recipe on sandboxes")
	}
	if f.dryRun && !f.apply {
		return fmt.Errorf("--dry-run goes with --apply")
	}
	if f.action != "" && !f.apply {
		return fmt.Errorf("--action goes with --apply")
	}
	if f.apply && rootFlags.Detached {
		return fmt.Errorf("--apply waits for the task; it cannot be --detached")
	}
	if rootFlags.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, rootFlags.Timeout)
		defer cancel()
	}
	overrides, err := parseInputArgs(f.inputArgs)
	if err != nil {
		return err
	}
	for k, v := range extra {
		overrides[k] = v
	}
	instructions := map[string][]string{}
	for in, vals := range f.instructions {
		if len(*vals) > 0 {
			instructions[in] = *vals
		}
	}
	return runRecipeIn(ctx, recipeRunOpts{sandbox: f.sandbox}, recipeArg, f.itemURL, f.runName, f.sandboxKey, "", f.newSession, applyMode{on: f.apply, dryRun: f.dryRun, verb: f.action, asUser: rootFlags.User != "", prLabels: f.prLabels}, overrides, instructions)
}

// newBuiltinRecipeCommand makes a built-in recipe a command of its own,
// `factory recipe <name>`, with a flag for each input it declares: adding
// a recipe file adds the command.
func newBuiltinRecipeCommand(ctx context.Context, name string) *cobra.Command {
	_, rec, err := recipe.Builtin(name)
	if err != nil {
		// Built-ins are parsed by the tests; this is a broken build.
		panic(err)
	}
	f := recipeRunFlags{instructions: map[string]*[]string{}}
	inputs := map[string]*string{}
	short := fmt.Sprintf("Run the built-in %s recipe against a GitHub issue, PR or repository", name)
	example := fmt.Sprintf(`  factory recipe %[1]s --url https://github.com/owner/repo/issues/123
  factory recipe %[1]s --url https://github.com/owner/repo --session my-question`, name)
	if rec.OnSandboxes() {
		short = fmt.Sprintf("Run the built-in %s recipe in an existing sandbox", name)
		example = fmt.Sprintf(`  factory recipe %s --sandbox fix-myrepo-123`, name)
	}
	cmd := &cobra.Command{
		Use:     name,
		Short:   short,
		Example: example,
		Args:    cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			extra := map[string]string{}
			for in, v := range inputs {
				if c.Flags().Changed(inputFlagName(in, rec.Inputs[in])) {
					extra[in] = *v
				}
			}
			return f.run(ctx, c, name, extra)
		},
	}
	f.add(cmd)
	for _, in := range sortedInputNames(rec) {
		decl := rec.Inputs[in]
		if decl.Type == recipe.InstructionsType {
			// An array, not a slice: an instruction's text may have commas.
			f.instructions[in] = cmd.Flags().StringArray(inputFlagName(in, decl), nil, decl.Description+" (a local file, a file in the repository, or the text itself). Repeatable.")
			continue
		}
		// Not marked required: the URL may set it; the recipe says what is
		// missing when it runs.
		inputs[in] = cmd.Flags().String(inputFlagName(in, decl), decl.Default, decl.Description)
	}
	if rec.TaskOutput != nil {
		cmd.Long = fmt.Sprintf("Run the built-in %s recipe against a GitHub issue, PR or repository.\n\nIts result is a %s task output, which `factory apply` acts on.", name, rec.TaskOutput.Kind)
	}
	return cmd
}

// inputFlagName is the flag an input is set with: issue_body →
// --issue-body. An instructions input's flag is singular, as it is given
// once per instruction: instructions → --instruction.
func inputFlagName(input string, decl recipe.Input) string {
	name := strings.ReplaceAll(input, "_", "-")
	if decl.Type == recipe.InstructionsType {
		name = strings.TrimSuffix(name, "s")
	}
	return name
}

// resolveInstructions reads each instruction (a local file, a file in the
// repository or the text itself) and joins them.
func resolveInstructions(ctx context.Context, ghClient *githubv39.Client, owner, repo string, vals []string) (string, error) {
	var out []string
	for _, v := range vals {
		content, isFile, err := resolveInstruction(ctx, ghClient, owner, repo, v)
		if err != nil {
			return "", err
		}
		if isFile {
			fmt.Printf("Loaded instruction file: %s\n", v)
		} else {
			fmt.Printf("Loaded instruction: %q\n", v)
		}
		out = append(out, content)
	}
	return strings.Join(out, instructionSeparator), nil
}

func sortedInputNames(rec *recipe.Recipe) []string {
	names := make([]string, 0, len(rec.Inputs))
	for n := range rec.Inputs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// newRecipeRunCommand runs any recipe against an issue or a PR: a new task
// is a YAML file, no Go. It prints the recipe's outputs and publishes
// nothing; the dedicated commands (triage, fix …) still do that.
func newRecipeRunCommand(ctx context.Context) *cobra.Command {
	var recipeArg string
	var f recipeRunFlags
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run a recipe file, a built-in recipe or one of the repository's against a GitHub issue, PR or repository",
		Example: `  # One of the repository's recipes, .agents/recipes/explain-pr.yaml at its default branch
  factory recipe run --recipe explain-pr --url https://github.com/owner/repo/pull/45

  # A recipe file, with an input it declares
  factory recipe run --recipe ./explain-pr.yaml --url https://github.com/owner/repo/pull/45 --input focus="error handling"

  # A built-in recipe; the same as: factory recipe triage --url …
  factory recipe run --recipe triage --url https://github.com/owner/repo/issues/123`,
		RunE: func(c *cobra.Command, _ []string) error {
			return f.run(ctx, c, recipeArg, nil)
		},
	}
	cmd.Flags().StringVar(&recipeArg, "recipe", "", "A recipe file (a path, or a name ending in .yaml), a built-in recipe's name, or one of the target repository's (.agents/recipes/<name>.yaml at its default branch)")
	f.add(cmd)
	_ = cmd.MarkFlagRequired("recipe")
	return cmd
}

func parseInputArgs(args []string) (map[string]string, error) {
	out := map[string]string{}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--input %q: want name=value", a)
		}
		out[k] = v
	}
	return out, nil
}

// githubItem is an issue or PR URL taken apart, or a repository's, with
// Number 0.
type githubItem struct {
	Owner, Repo string
	Number      int
	IsPR        bool
}

// IsRepo reports whether it is a repository, not an issue or PR in one.
func (it githubItem) IsRepo() bool { return it.Number == 0 }

// parseRecipeTarget is what a recipe runs against: an issue, a PR or a
// repository.
func parseRecipeTarget(raw string) (githubItem, error) {
	if it, err := parseGitHubItemURL(raw); err == nil {
		return it, nil
	}
	u, err := url.Parse(raw)
	if err == nil && u.Host == "github.com" && len(strings.Split(strings.Trim(u.Path, "/"), "/")) == 2 {
		if owner, repo, err := parseGitHubRepoURL(raw); err == nil {
			return githubItem{Owner: owner, Repo: repo}, nil
		}
	}
	return githubItem{}, fmt.Errorf("expected https://github.com/owner/repo, …/issues/N or …/pull/N, got %s", raw)
}

func parseGitHubItemURL(raw string) (githubItem, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return githubItem{}, fmt.Errorf("invalid URL: %w", err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if u.Host != "github.com" || len(parts) < 4 || (parts[2] != "issues" && parts[2] != "pull") {
		return githubItem{}, fmt.Errorf("expected https://github.com/owner/repo/issues/N or …/pull/N, got %s", raw)
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n <= 0 {
		return githubItem{}, fmt.Errorf("invalid number in URL: %s", parts[3])
	}
	return githubItem{Owner: parts[0], Repo: parts[1], Number: n, IsPR: parts[2] == "pull"}, nil
}

// issueInputs and prInputs are what every recipe gets from its URL.
func issueInputs(it githubItem, issue *githubv39.Issue) map[string]string {
	return map[string]string{
		"repo_owner":   it.Owner,
		"repo_name":    it.Repo,
		"url":          issue.GetHTMLURL(),
		"issue_url":    issue.GetHTMLURL(),
		"issue_number": strconv.Itoa(it.Number),
		"issue_title":  issue.GetTitle(),
		"issue_body":   issue.GetBody(),
		"issue_labels": strings.Join(labelNames(issue.Labels), ","),
	}
}

// repoInputs are what a recipe run against a repository gets.
func repoInputs(it githubItem, repo *githubv39.Repository) map[string]string {
	return map[string]string{
		"repo_owner": it.Owner,
		"repo_name":  it.Repo,
		"url":        repo.GetHTMLURL(),
		"repo_url":   repo.GetHTMLURL(),
	}
}

func prInputs(it githubItem, pr *githubv39.PullRequest) map[string]string {
	return map[string]string{
		"repo_owner": it.Owner,
		"repo_name":  it.Repo,
		"url":        pr.GetHTMLURL(),
		"pr_url":     pr.GetHTMLURL(),
		"pr_number":  strconv.Itoa(it.Number),
		"pr_title":   pr.GetTitle(),
		"pr_body":    pr.GetBody(),
		"pr_head":    pr.GetHead().GetRef(),
		"pr_base":    pr.GetBase().GetRef(),
	}
}

// runRecipe runs recipeArg against itemURL. instructions are the raw
// values of instructions-type inputs, each resolved as
// `factory pr review --instruction` resolves its own. With apply it applies
// the task's result, picking up where an interrupted run left off. user is
// the account the task runs as; empty, the command's own (--user).
func runRecipe(ctx context.Context, recipeArg, itemURL, runName, sandboxKey, user string, newSession bool, apply applyMode, overrides map[string]string, instructions map[string][]string) error {
	return runRecipeIn(ctx, recipeRunOpts{}, recipeArg, itemURL, runName, sandboxKey, user, newSession, apply, overrides, instructions)
}

// checkSandboxKey holds --sandbox-key to the recipe's sandbox: a recipe on
// a repository that runs in its own is given one; warm's, or a recipe on
// an issue or PR is not; and an agent's runs in the sandbox factory agent
// create makes.
func checkSandboxKey(rec *recipe.Recipe, it githubItem, opts recipeRunOpts, key string) error {
	if opts.sandbox != "" {
		if key != "" {
			return fmt.Errorf("--sandbox-key is for a recipe on a repository; a recipe on a sandbox runs in the one --sandbox names")
		}
		return nil
	}
	if !it.IsRepo() {
		if key != "" {
			return fmt.Errorf("--sandbox-key is for a recipe on a repository; an issue's or PR's recipes run in its own sandbox")
		}
		return nil
	}
	sb := rec.Sandbox
	switch {
	case sb.Kind == recipe.SandboxAgent && opts.ensure == nil:
		return fmt.Errorf("recipe %s runs in an agent's own sandbox: run it with factory agent create", rec.Name)
	case sb.Own() && key == "":
		return fmt.Errorf("recipe %s runs in a %s sandbox of its own: give it one with --sandbox-key <id> (runs with the same key share it)", rec.Name, sb.Prefix)
	case !sb.Own() && key != "":
		return fmt.Errorf("recipe %s runs in the repository's %s sandbox, which no key names: drop --sandbox-key", rec.Name, sb.Kind)
	}
	return nil
}

// ensureSandbox makes the sandbox a run goes to, given its target's
// clone and web URLs and the account it runs as.
type ensureSandbox func(ctx context.Context, kubeClient *clients.KubernetesClient, cloneURL, htmlURL, user string) (string, error)

// recipeRunOpts are what `factory agent create` sets on a recipe's run.
type recipeRunOpts struct {
	// ensure makes the sandbox the run goes to, rather than the one its
	// target's kind gets: the agent's own.
	ensure ensureSandbox
	// usage adds to the usage record of the run's task what only the
	// caller knows: a workflow's session and name.
	usage func(*usagereport.Meta)
	// files are files the caller gives the run's task, in its directory
	// before its first step: factory retro's staged week.
	files *taskapi.Files
	// sandbox is the existing sandbox a recipe on sandboxes (on:
	// [sandbox]) runs in: its target, in place of an item URL. The run
	// makes no sandbox; it wakes this one.
	sandbox string
	// started is told the sandbox and the task of the run once its task
	// has started - or, a run name picked up, of the task it names -
	// before the run follows it: the per-PR retro's start comment.
	started func(sandboxName, taskID string)
	// sandboxReady is told the run's sandbox once it is made or found,
	// before any task is started or picked up in it.
	sandboxReady func(sandboxName string)
	// abortOnCancel asks spoolRecipe to cancel the task if attaching to
	// it is interrupted; set per run instead of mutating rootFlags so
	// concurrent runs do not race.
	abortOnCancel bool
}

// runRecipeIn is runRecipe with opts.
func runRecipeIn(ctx context.Context, opts recipeRunOpts, recipeArg, itemURL, runName, sandboxKey, user string, newSession bool, apply applyMode, overrides map[string]string, instructions map[string][]string) error {
	// A recipe on sandboxes: its target is the sandbox, its repository the
	// one the sandbox holds, its account the sandbox's.
	if opts.sandbox != "" {
		if itemURL != "" {
			return fmt.Errorf("a recipe on a sandbox takes no URL: the sandbox says its repository")
		}
		kc, err := clients.NewKubernetesClient()
		if err != nil {
			return fmt.Errorf("creating k8s client: %w", err)
		}
		es, err := factorysandbox.GetExistingSandbox(ctx, kc, rootFlags.Namespace, opts.sandbox)
		if err != nil {
			return err
		}
		itemURL = es.RepoURL
		if user == "" {
			user = es.User
		}
	}
	it, err := parseRecipeTarget(itemURL)
	if err != nil {
		return err
	}
	ghClient, err := github.NewClient(ctx)
	if err != nil {
		return fmt.Errorf("creating github client: %w", err)
	}
	// A built-in, a file, or the target repository's own recipe.
	recipeBytes, rec, err := resolveRecipe(ctx, recipeArg, githubRepoFile(ghClient, it.Owner, it.Repo))
	if err != nil {
		return err
	}
	if apply.on && rec.TaskOutput == nil {
		return fmt.Errorf("recipe %s declares no task output; there is nothing to --apply", rec.Name)
	}
	switch {
	case rec.OnSandboxes() && opts.sandbox == "":
		return fmt.Errorf("recipe %s runs on a sandbox (on: [%s]): name it with --sandbox", rec.Name, recipe.OnSandbox)
	case !rec.OnSandboxes() && opts.sandbox != "":
		return fmt.Errorf("recipe %s does not run on sandboxes; give it a --url", rec.Name)
	}
	if err := checkSandboxKey(rec, it, opts, sandboxKey); err != nil {
		return err
	}
	if newSession && rec.Session == "" {
		return fmt.Errorf("recipe %s is in no session (session:); every run of it opens a new conversation", rec.Name)
	}

	// The process's own client: an overseer's, which labels the PRs its
	// Changes open where the bot that opens them may not (labelsAsSelf).
	ownClient := ghClient
	kubeClient, err := clients.NewKubernetesClient()
	if err != nil {
		return fmt.Errorf("creating k8s client: %w", err)
	}
	secretName := rootFlags.SecretName
	if user == "" {
		user = rootFlags.User
	} else {
		secretName = fmt.Sprintf("user-%s", user)
	}
	secret, err := kubeClient.Clientset.CoreV1().Secrets(rootFlags.Namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("fetching %s secret in namespace %s: %w (make sure to run 'factory user onboard' first)", secretName, rootFlags.Namespace, err)
	}
	if apply.asUser {
		token := string(secret.Data[constants.KeyGithubToken])
		if token == "" {
			return fmt.Errorf("secret %s has no %s to apply the result with", secretName, constants.KeyGithubToken)
		}
		ghClient = github.NewClientWithToken(ctx, token)
		github.NameToken(token, user)
	}
	var standard map[string]string
	var htmlURL string
	var labels []string
	var pr *githubv39.PullRequest
	var issue *githubv39.Issue
	switch {
	case it.IsRepo():
		repo, _, err := ghClient.Repositories.Get(ctx, it.Owner, it.Repo)
		if err != nil {
			return fmt.Errorf("fetching %s/%s: %w", it.Owner, it.Repo, err)
		}
		standard, htmlURL = repoInputs(it, repo), repo.GetHTMLURL()
	case it.IsPR:
		pr, _, err = ghClient.PullRequests.Get(ctx, it.Owner, it.Repo, it.Number)
		if err != nil {
			return fmt.Errorf("fetching PR #%d: %w", it.Number, err)
		}
		standard, htmlURL = prInputs(it, pr), pr.GetHTMLURL()
		labels = labelNames(pr.Labels)
	default:
		issue, _, err = ghClient.Issues.Get(ctx, it.Owner, it.Repo, it.Number)
		if err != nil {
			return fmt.Errorf("fetching issue #%d: %w", it.Number, err)
		}
		standard, htmlURL = issueInputs(it, issue), issue.GetHTMLURL()
		labels = labelNames(issue.Labels)
	}
	target := recipeTarget(it, pr, string(secret.Data[constants.KeyGithubLogin]))
	if opts.sandbox != "" {
		target = recipe.OnSandbox
		standard["sandbox"] = opts.sandbox
	}
	if err := checkOn(rec, it, target); err != nil {
		return err
	}
	if err := checkApplicable(rec, it, labels, watchTriggerLabel()); err != nil {
		return err
	}
	if rec.Credentials == recipe.CredentialsClone && !it.IsPR && !it.IsRepo() {
		// The issue's sandbox is its fix's too, whose setup-git leaves
		// the token in gh's hosts.yml for the agent to read.
		return fmt.Errorf("recipe %s is credentials: clone, which an issue's sandbox, shared with its fix, cannot keep; run it on the PR or the repository", rec.Name)
	}

	for in, vals := range instructions {
		joined, err := resolveInstructions(ctx, ghClient, it.Owner, it.Repo, vals)
		if err != nil {
			return err
		}
		overrides[in] = joined
	}
	// Whether what the agent writes for GitHub says an agent wrote it.
	standard["disclose"] = strconv.FormatBool(rootFlags.Disclose)
	// Where the member deploys, if they said (factory user onboard): a
	// run's agent resolves params.env from it. Workload Identity supplies
	// the credentials; the secret only says where.
	standard["gcp_project"] = string(secret.Data[constants.KeyGcpProject])
	standard["gcp_region"] = string(secret.Data[constants.KeyGcpRegion])
	inputs, err := rec.ResolveInputs(standard, overrides)
	if err != nil {
		return err
	}
	cfg, err := config.LoadConfig()
	if err != nil {
		klog.Warningf("Failed to load factory config: %v", err)
	}
	// Whose comments the pr-comments and issue-comments steps let
	// through, besides the repository's owners, members and collaborators
	// and GitHub Apps: the factory config's trusted logins and the task's
	// login, and a PR's author. Set here, after the overrides: --input
	// cannot widen it.
	login := string(secret.Data[constants.KeyGithubLogin])
	switch {
	case pr != nil:
		inputs["trusted_logins"] = strings.Join(trustedLogins(cfg, pr.GetUser().GetLogin(), login), ",")
	case issue != nil:
		inputs["trusted_logins"] = strings.Join(trustedLogins(cfg, login), ",")
	}
	// Whose comments are the pool's (the keyed-comment step's author kind
	// pool): the factory config's roles' bots. Set here too, past --input.
	if pool := poolLogins(cfg); len(pool) > 0 {
		inputs["pool_logins"] = strings.Join(pool, ",")
	}
	if apply.prLabels {
		if issue == nil || rec.TaskOutput == nil || rec.TaskOutput.Kind != "Change" {
			return fmt.Errorf("--pr-labels is for a recipe whose Change opens a PR for an issue")
		}
		inputs["labels"] = mergeLabels(inputs["labels"], resolvePRLabels(cfg, issue, true))
	}
	if labelsAsSelf(apply, rec) {
		ctx = taskoutput.WithLabeler(ctx, ownClient)
	}
	if pr != nil && (rec.Pushes() || rec.TaskOutput != nil && rec.TaskOutput.Kind == "Change") {
		// A recipe that pushes, or a Change, on a PR continues it: the PR's
		// head stands in for the push a start would otherwise make.
		if err := prPushInputs(ctx, ghClient, it, pr, inputs); err != nil {
			return err
		}
	}
	// A grouped graph's step (its child's marker says so): the first opens
	// the group's PR as a draft; one after it continues that PR.
	var group graph.ChildInfo
	if issue != nil && rec.TaskOutput != nil && rec.TaskOutput.Kind == "Change" {
		if m, ok := graph.ParseChildMarker(issue.GetBody()); ok && m.Group != "" {
			group = m
			if err := groupInputs(ctx, ghClient, it, group, login, inputs); err != nil {
				return err
			}
		}
	}
	if issue != nil {
		issueReviewInstructions(rec, issue, inputs)
	}
	if err := rec.CheckRender(inputs); err != nil {
		return fmt.Errorf("recipe %s on %s: %w", rec.Name, htmlURL, err)
	}

	cloneURL := fmt.Sprintf("https://github.com/%s/%s.git", it.Owner, it.Repo)
	// An issue's recipes run in the issue's sandbox, beside its triage,
	// plan and fix; a PR's in its fix sandbox, beside the fix that opened
	// it, except a credentials: clone recipe's, in one of its own which no
	// token has touched; a repository's in one per conversation, named as
	// a research session's is, since its transcript is the sandbox's.
	var sandboxName string
	switch {
	case opts.sandbox != "":
		// A recipe on sandboxes runs in the one it was given: woken, moved
		// to the overseer's image, never made.
		fmt.Printf("Waking sandbox %s...\n", opts.sandbox)
		sandboxName, err = opts.sandbox, factorysandbox.ReuseExistingSandbox(ctx, kubeClient, rootFlags.Namespace, opts.sandbox, user, rootFlags.Image)
	case opts.ensure != nil:
		sandboxName, err = opts.ensure(ctx, kubeClient, cloneURL, htmlURL, user)
	case it.IsRepo() && rec.Sandbox.Kind == recipe.SandboxWarm:
		// Its disk becomes every new sandbox's (design/warm-workspace.md):
		// a sandbox of its own, never restored, with no secret mounted.
		fmt.Printf("Ensuring the warm sandbox for %s/%s...\n", it.Owner, it.Repo)
		var warm *unstructured.Unstructured
		warm, err = factorysandbox.EnsureWarmSandbox(ctx, kubeClient, rootFlags.Namespace, it.Repo, cloneURL, htmlURL, rootFlags.Image, rootFlags.DiskSize, rootFlags.StorageClass, rootFlags.EphemeralStorage, rootFlags.ResolvedEnvs, user)
		if warm != nil {
			sandboxName = warm.GetName()
		}
	case it.IsRepo():
		// The recipe's own (research's, a run's): the one its prefix and
		// the key name, sized as its sandbox: says - nothing the caller
		// passes (factorysandbox.EnsureRepoSandbox).
		sb := rec.Sandbox
		fmt.Printf("Ensuring the %s sandbox %s for %s/%s...\n", sb.Prefix, sandboxKey, it.Owner, it.Repo)
		sandboxName, err = factorysandbox.EnsureRepoSandbox(ctx, kubeClient, rootFlags.Namespace, factorysandbox.RepoSandbox{
			Prefix: sb.Prefix, Key: sandboxKey, Warm: rec.Warm,
			Size: factorysandbox.Size{Disk: sb.Disk, EphemeralStorage: sb.EphemeralStorage,
				CPURequest: sb.CPURequest, CPULimit: sb.CPULimit, MemoryRequest: sb.MemoryRequest, MemoryLimit: sb.MemoryLimit},
		}, it.Repo, cloneURL, htmlURL, rootFlags.Image, rootFlags.StorageClass, rootFlags.ResolvedSecrets, rootFlags.ResolvedEnvs, user)
	case it.IsPR:
		fmt.Printf("Ensuring the sandbox for #%d...\n", it.Number)
		if rec.OwnSandbox() {
			// No recipe holding the token has run there - nor, for a
			// merger, any other identity.
			sandboxName, err = factorysandbox.EnsureRecipeSandbox(ctx, kubeClient, rootFlags.Namespace, it.Repo, it.Number, rec.Name, rec.Warm, cloneURL, htmlURL, rootFlags.Image, rootFlags.DiskSize, rootFlags.StorageClass, rootFlags.EphemeralStorage, rootFlags.ResolvedSecrets, rootFlags.ResolvedEnvs, user)
		} else {
			sandboxName, err = factorysandbox.EnsurePRSandbox(ctx, kubeClient, rootFlags.Namespace, it.Repo, it.Number, rec.Warm, cloneURL, htmlURL, standard["pr_title"], rootFlags.Image, rootFlags.DiskSize, rootFlags.StorageClass, rootFlags.EphemeralStorage, rootFlags.ResolvedSecrets, rootFlags.ResolvedEnvs, user)
		}
	case rec.OwnSandbox():
		// An issue's recipe of its own sandbox (a triage's): the issue's
		// fix sandbox is left to the recipes that build, so the first of
		// them makes it, warm.
		fmt.Printf("Ensuring the %s sandbox for #%d...\n", rec.Name, it.Number)
		sandboxName, err = factorysandbox.EnsureRecipeSandbox(ctx, kubeClient, rootFlags.Namespace, it.Repo, it.Number, rec.Name, rec.Warm, cloneURL, htmlURL, rootFlags.Image, rootFlags.DiskSize, rootFlags.StorageClass, rootFlags.EphemeralStorage, rootFlags.ResolvedSecrets, rootFlags.ResolvedEnvs, user)
	default:
		// A step continuing its group's PR runs in the group's first
		// step's sandbox: the PR's branch is checked out there, its builds
		// warm.
		key := strconv.Itoa(it.Number)
		if group.Group == graph.GroupNext && group.In > 0 {
			key = strconv.Itoa(group.In)
		}
		fmt.Printf("Ensuring the sandbox for #%s...\n", key)
		sandboxName, err = factorysandbox.EnsureFixSandbox(ctx, kubeClient, rootFlags.Namespace, it.Repo, key, rec.Warm, cloneURL, htmlURL, standard["issue_title"], rootFlags.Image, rootFlags.DiskSize, rootFlags.StorageClass, rootFlags.EphemeralStorage, rootFlags.ResolvedSecrets, rootFlags.ResolvedEnvs, user)
	}
	if err != nil {
		return fmt.Errorf("ensuring the sandbox: %w", err)
	}
	if opts.sandboxReady != nil {
		opts.sandboxReady(sandboxName)
	}

	fmt.Printf("Connecting to sandbox %s...\n", sandboxName)
	sb, err := taskapi.Connect(ctx, rootFlags.Namespace, sandboxName)
	if err != nil {
		return fmt.Errorf("connecting to sandbox: %w", err)
	}
	defer sb.Close()
	envMap, secrets, err := recipeEnv(secret, it, rec.Credentials)
	if err != nil {
		return err
	}
	if it.IsPR {
		// The base branch the clone step fetches beside the PR's head.
		envMap["PR_BASE"] = standard["pr_base"]
	}

	if runName != "" {
		entries, err := sb.List(ctx)
		if err != nil {
			return err
		}
		e, ok, err := runByName(entries, runName, rec.Name, htmlURL)
		if err != nil {
			return err
		}
		if ok {
			if opts.started != nil {
				opts.started(sandboxName, e.ID)
			}
			return resumeNamedRun(ctx, sb, ghClient, rec, sandboxName, e, apply)
		}
	}
	// A run name names this run: one not taken yet starts it, rather than
	// picking up an earlier run's result.
	if apply.on && runName == "" {
		e, ok, err := resumableTask(ctx, sb, rec.Name, htmlURL)
		if err != nil {
			return err
		}
		if ok {
			fmt.Printf("Picking up task %s, this recipe's last run on %s (run again once it is applied to start a new one).\n", e.ID, htmlURL)
			return awaitAndApply(ctx, sb, ghClient, rec, sandboxName, e.ID, apply.verb, apply.dryRun)
		}
	}
	// Interrupting an --apply run stops the waiting; the task runs on, for
	// the next run to pick up. Kept on opts rather than mutating rootFlags
	// so concurrent callers (watch's per-PR retros) do not race.
	opts.abortOnCancel = rootFlags.AbortOnCancel && !apply.on
	if err := refuseIfBusy(ctx, sb, sandboxName); err != nil {
		return err
	}

	task := newSpoolTask(rec.Name, runName, itemURL)
	task.Output = rec.OutputDecl()
	task.TaskType = rec.TaskType
	if rec.Session != "" && !newSession && !it.IsRepo() {
		if task.Session, err = sessionToContinue(ctx, kubeClient, sb, sandboxName, rec, it); err != nil {
			return err
		}
	}
	if task.Session != "" {
		fmt.Printf("Running recipe %s (task %s) in session %s's conversation, task %s...\n", rec.Name, task.ID, rec.Session, task.Session)
	} else {
		fmt.Printf("Running recipe %s (task %s)...\n", rec.Name, task.ID)
	}
	if apply.on {
		fmt.Println("Interrupting stops the waiting, not the task: run the same command again to wait for it and apply its result.")
	}
	if done, err := startRecipeTask(ctx, kubeClient, sb, it, rec, task, recipeBytes, inputs, envMap, secrets, opts); err != nil || !done {
		return err
	}
	if apply.on {
		return awaitAndApply(ctx, sb, ghClient, rec, sandboxName, task.ID, apply.verb, apply.dryRun)
	}
	printResultHint(task, sandboxName)
	return nil
}

// sessionToContinue is the conversation a run of rec, a recipe in a
// session, continues: the one its group's last run in sb recorded, which
// that run opened or itself continued; "" when there is none, and the
// run opens one. A conversation the task server has lost is opened
// again under the same id (recipe.OpenDaemonSession).
func sessionToContinue(ctx context.Context, kubeClient *clients.KubernetesClient, sb taskapi.Sandbox, sandboxName string, rec *recipe.Recipe, it githubItem) (string, error) {
	obj, err := k8s.NewManager(kubeClient).GetSandbox(ctx, rootFlags.Namespace, sandboxName)
	if err != nil {
		return "", fmt.Errorf("getting sandbox %s: %w", sandboxName, err)
	}
	entries, err := sb.List(ctx)
	if err != nil {
		return "", err
	}
	taskType, _ := recipeTaskType(rec, it)
	return continuedSession(obj.GetAnnotations()[factorysandbox.RunAnnotation(taskType)], entries), nil
}

// continuedSession is the conversation the recorded run recorded (its
// RunAnnotation) is in, the one it opened or continued, if its task is
// one of the sandbox's: a run recorded by a sandbox since recreated is
// not a conversation here.
func continuedSession(recorded string, entries []spool.Entry) string {
	var run factorysandbox.RecordedRun
	if json.Unmarshal([]byte(recorded), &run) != nil || run.Task == "" {
		return ""
	}
	session := run.Session
	if session == "" {
		session = run.Task
	}
	// A run that left the conversation it continued, full, for one of its
	// own says so in its task.json (Rotated): the next run continues that.
	if e, err := spool.Find(entries, run.Task, ""); err == nil && e.Rotated {
		session = run.Task
	}
	if _, err := spool.Find(entries, session, ""); err != nil {
		return ""
	}
	return session
}

// groupInputs sets the inputs of a grouped graph's step (its marker,
// group): the group's first step opens its PR as a draft, for the steps
// after it to continue; a step after it continues that PR - pushing to its
// branch as its author, the only one who can, from its head now (the
// pushed_* inputs, as a PR's Change has) - and the group's last marks it
// ready. Set past --input, as the draft is the group's to say.
func groupInputs(ctx context.Context, gh *githubv39.Client, it githubItem, group graph.ChildInfo, login string, inputs map[string]string) error {
	switch group.Group {
	case graph.GroupFirst:
		inputs["draft"] = "true"
	case graph.GroupNext:
		if group.As != "" && !strings.EqualFold(group.As, login) {
			return fmt.Errorf("issue #%d continues PR #%d, which only %s can push to; run as --user %s", it.Number, group.PR, group.As, group.As)
		}
		pr, _, err := gh.PullRequests.Get(ctx, it.Owner, it.Repo, group.PR)
		if err != nil {
			return fmt.Errorf("fetching PR #%d, the group's issue #%d continues: %w", group.PR, it.Number, err)
		}
		if pr.GetState() != "open" {
			return fmt.Errorf("PR #%d, the group's issue #%d continues, is %s", group.PR, it.Number, pr.GetState())
		}
		if err := prPushInputs(ctx, gh, githubItem{Owner: it.Owner, Repo: it.Repo, Number: group.PR, IsPR: true}, pr, inputs); err != nil {
			return err
		}
		// The step's result is the issue's, not the PR's: its Change says
		// what this step did (open-pr adds it to the PR), and a step that
		// changed nothing says why on the issue.
		delete(inputs, "pr_url")
		delete(inputs, "pushed_title")
		delete(inputs, "pushed_body")
		inputs["group_pr"] = strconv.Itoa(group.PR)
		inputs["draft"] = strconv.FormatBool(!group.Last)
	default:
		return fmt.Errorf("issue #%d's graph marker says group=%s, neither %s nor %s", it.Number, group.Group, graph.GroupFirst, graph.GroupNext)
	}
	return nil
}

// issueReviewInstructions gives a recipe that takes review instructions
// (fix) the issue's own - its ## Review Instructions section - unless the
// caller gave some: a fact of the issue, as its body is. Whether to review
// is the recipe's to decide (fix: the review input, else */review in the
// issue's labels).
func issueReviewInstructions(rec *recipe.Recipe, issue *githubv39.Issue, inputs map[string]string) {
	if _, ok := rec.Inputs["review_instructions"]; ok && strings.TrimSpace(inputs["review_instructions"]) == "" {
		inputs["review_instructions"] = strings.Join(common.ExtractReviewInstructions(issue.GetBody()), "\n")
	}
}

// prPushInputs sets the pushed_* inputs a Change recipe on a PR pushes
// from to the PR's: its head branch on the fork, leased at its head
// commit, from the base it branched off; and its title and body, which
// its Change keeps unless the agent writes new ones.
func prPushInputs(ctx context.Context, gh *githubv39.Client, it githubItem, pr *githubv39.PullRequest, inputs map[string]string) error {
	cmp, _, err := gh.Repositories.CompareCommits(ctx, it.Owner, it.Repo, pr.GetBase().GetRef(), pr.GetHead().GetLabel(), nil)
	if err != nil {
		return fmt.Errorf("finding where PR #%d branched off %s: %w", it.Number, pr.GetBase().GetRef(), err)
	}
	inputs["pushed_fork"] = pr.GetHead().GetRepo().GetFullName()
	inputs["pushed_branch"] = pr.GetHead().GetRef()
	inputs["pushed_head"] = pr.GetHead().GetSHA()
	inputs["pushed_base"] = cmp.GetMergeBaseCommit().GetSHA()
	inputs["pushed_title"], inputs["pushed_body"] = pr.GetTitle(), pr.GetBody()
	inputs["pr_url"] = pr.GetHTMLURL()
	return nil
}

// resolvePRLabels returns the comma-separated label set a PR a fix opens
// should carry (--pr-labels): the trigger label, whatever the repository
// adds to every factory change, and - for a task fixing an issue - the
// labels of the issue itself, so the PR inherits how the repository has
// already classified the work.
//
// The set is deduplicated case-insensitively. The parent issue almost always
// carries the trigger label too, and the raw concatenation produced strings
// like "overseer,overseer,overseer/review" that ended up quoted verbatim in
// agent-written PR descriptions.
func resolvePRLabels(cfg *config.FactoryConfig, issue *githubv39.Issue, isIssue bool) string {
	triggerLabel := resolveTriggerLabel(cfg)

	var allLabels []string
	seen := make(map[string]bool)
	add := func(name string) {
		if name == "" || seen[strings.ToLower(name)] {
			return
		}
		seen[strings.ToLower(name)] = true
		allLabels = append(allLabels, name)
	}

	add(triggerLabel)
	if cfg != nil {
		for _, label := range cfg.AdditionalLabels {
			add(label)
		}
	}
	if isIssue && issue != nil {
		for _, label := range issue.Labels {
			add(label.GetName())
		}
	}
	return strings.Join(allLabels, ",")
}

// resolveTriggerLabel returns the configured trigger label, defaulting to
// "factory". It doubles as the agent's name in PR attribution.
func resolveTriggerLabel(cfg *config.FactoryConfig) string {
	if cfg != nil && cfg.TriggerLabel != "" {
		return cfg.TriggerLabel
	}
	return "factory"
}

// mergeLabels joins comma-separated label lists, each label once
// (case-insensitively), in the order first given.
func mergeLabels(lists ...string) string {
	var out []string
	seen := map[string]bool{}
	for _, list := range lists {
		for _, l := range strings.Split(list, ",") {
			if l = strings.TrimSpace(l); l != "" && !seen[strings.ToLower(l)] {
				seen[strings.ToLower(l)] = true
				out = append(out, l)
			}
		}
	}
	return strings.Join(out, ",")
}

// recipeTarget is which of recipe.On it is: a PR is my-pr when login
// authored it from their fork (isMyPR).
func recipeTarget(it githubItem, pr *githubv39.PullRequest, login string) string {
	switch {
	case it.IsRepo():
		return recipe.OnRepo
	case it.IsPR && pr != nil && isMyPR(pr, login):
		return recipe.OnMyPR
	case it.IsPR:
		return recipe.OnPR
	default:
		return recipe.OnIssue
	}
}

// checkOn refuses a target (recipeTarget) the recipe does not run on
// (recipe.On; unset, it runs on any). A recipe on pr runs on a my-pr; one
// on my-pr only, not on a pr: push pushes only to the caller's fork.
func checkOn(rec *recipe.Recipe, it githubItem, target string) error {
	if len(rec.On) == 0 || slices.Contains(rec.On, target) {
		return nil
	}
	switch target {
	case recipe.OnMyPR:
		if slices.Contains(rec.On, recipe.OnPR) {
			return nil
		}
	case recipe.OnPR:
		if slices.Contains(rec.On, recipe.OnMyPR) {
			return fmt.Errorf("recipe %s runs on a PR you can push to, one you authored from your fork; #%d is not (factory pr adopt takes it over)", rec.Name, it.Number)
		}
	}
	what := map[string]string{recipe.OnRepo: "repository", recipe.OnIssue: "issue", recipe.OnPR: "pull request", recipe.OnMyPR: "pull request"}[target]
	return fmt.Errorf("recipe %s runs on %s, not on a %s", rec.Name, strings.Join(rec.On, ", "), what)
}

// applicableLabels are the labels rec applies to items with one of
// (recipe.ApplicableWhen), as a watch with triggerLabel spells them; none
// when it applies to every item.
func applicableLabels(rec *recipe.Recipe, triggerLabel string) ([]string, error) {
	if rec.ApplicableWhen == nil {
		return nil, nil
	}
	return rec.ApplicableWhen.Labels(conventions.Prefixes(triggerLabel)...)
}

// checkApplicable refuses an item the recipe does not apply to
// (applicableLabels): one with none of its labels. A repository has no
// labels.
func checkApplicable(rec *recipe.Recipe, it githubItem, labels []string, triggerLabel string) error {
	want, err := applicableLabels(rec, triggerLabel)
	if err != nil || len(want) == 0 {
		return err
	}
	for _, w := range want {
		if slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, w) }) {
			return nil
		}
	}
	what := "issue"
	switch {
	case it.IsRepo():
		return fmt.Errorf("recipe %s applies only to items labelled %s; a repository has no labels", rec.Name, strings.Join(want, " or "))
	case it.IsPR:
		what = "PR"
	}
	return fmt.Errorf("recipe %s applies only to items labelled %s; %s #%d is not", rec.Name, strings.Join(want, " or "), what, it.Number)
}

// labelNames are the names of GitHub labels.
func labelNames(labels []*githubv39.Label) []string {
	var out []string
	for _, l := range labels {
		out = append(out, l.GetName())
	}
	return out
}

// isMyPR reports whether login authored pr and its head is a branch on
// login's fork of the base repository.
func isMyPR(pr *githubv39.PullRequest, login string) bool {
	head := pr.GetHead().GetRepo()
	return login != "" && strings.EqualFold(pr.GetUser().GetLogin(), login) &&
		head != nil && head.GetFork() && strings.EqualFold(head.GetOwner().GetLogin(), login) &&
		!strings.EqualFold(head.GetFullName(), pr.GetBase().GetRepo().GetFullName())
}

// printResultHint says where a finished task's result is: its task output.
func printResultHint(task spool.Task, sandboxName string) {
	if task.Output != nil {
		fmt.Printf("Its %s result, to look at and apply:\n  factory sandbox task output %s -n %s --task %s | factory apply -f -\n", task.Output.Kind, sandboxName, rootFlags.Namespace, task.ID)
	}
}

// recipeEnv is the environment a recipe task on it runs with, and its
// secrets: the member's GitHub identity and engine credentials, from
// their secret. The GitHub token is in the environment, or under
// credentials: clone, the one secret.
func recipeEnv(secret *corev1.Secret, it githubItem, credentials string) (envMap, secrets map[string]string, err error) {
	githubLogin := string(secret.Data[constants.KeyGithubLogin])
	token := string(secret.Data[constants.KeyGithubToken])
	envMap = map[string]string{
		"HOME":                       "/workspaces/.home",
		"GEMINI_CLI_TRUST_WORKSPACE": "true",
		"REPO_OWNER":                 it.Owner,
		"REPO_NAME":                  it.Repo,
		"CLONE_URL":                  fmt.Sprintf("https://github.com/%s/%s.git", it.Owner, it.Repo),
		"GITHUB_USER_ID":             githubLogin,
		"GITHUB_USER_EMAIL":          string(secret.Data[constants.KeyGithubEmail]),
		"GITHUB_USER_NAME":           githubLogin,
	}
	if credentials == recipe.CredentialsClone {
		secrets = map[string]string{"GITHUB_TOKEN": token}
	} else {
		envMap["GITHUB_TOKEN"] = token
	}
	// What lib.sh's checkout functions read.
	switch {
	case it.IsRepo():
	case it.IsPR:
		envMap["PR_NUMBER"] = strconv.Itoa(it.Number)
	default:
		envMap["ISSUE_NUMBER"] = strconv.Itoa(it.Number)
	}
	if err := applyEngineEnv(envMap, secret); err != nil {
		return nil, nil, err
	}
	return envMap, secrets, nil
}

// recordedRun is the run recorded on the sandbox for task.
func recordedRun(task spool.Task, rec *recipe.Recipe, started time.Time) factorysandbox.RecordedRun {
	run := factorysandbox.RecordedRun{Name: task.RunName, Task: task.ID, Session: task.Session, StartedAt: started, Recipe: rec.Name, Source: rec.Source, State: "Running"}
	if rec.TaskOutput != nil {
		run.Kind = rec.TaskOutput.Kind
	}
	return run
}

// recipeTaskType is the task type a recipe's task on it records its state
// under, and whether that is a side task's: in an issue's sandbox a
// recipe is a side task, and last-task-* stay the plan's or fix's, unless
// it is the sandbox's main task itself. Recipes that share a session tag
// record under it, one run for the group.
func recipeTaskType(rec *recipe.Recipe, it githubItem) (string, bool) {
	switch {
	case rec.OnSandboxes():
		// A sandbox's own upkeep: last-task-* stay its main task's.
		return "recipe-" + rec.SessionName(), true
	case rec.TaskType != "":
		return rec.TaskType, false
	case !it.IsPR && !it.IsRepo():
		return "recipe-" + rec.SessionName(), true
	default:
		return "recipe-" + rec.SessionName(), false
	}
}

// settleRun records the end of e, a recipe task found ended by a run that
// did not start it, on the run its sandbox recorded for it, and marks the
// sandbox as needing a person when the task says it does.
func settleRun(ctx context.Context, rec *recipe.Recipe, sandboxName string, e spool.Entry) {
	it, err := parseRecipeTarget(e.URL)
	if err != nil {
		return
	}
	kubeClient, err := clients.NewKubernetesClient()
	if err != nil {
		return
	}
	if e.RequiresHuman != "" && e.ExitCode != "0" {
		if err := factorysandbox.MarkRequiresHuman(ctx, kubeClient, rootFlags.Namespace, sandboxName, e.RequiresHuman); err != nil {
			fmt.Printf("::warning %v\n", err)
		} else {
			fmt.Printf("Sandbox %s needs a person: %s\n", sandboxName, e.RequiresHuman)
		}
	}
	state := "Completed"
	if e.ExitCode != "0" {
		state = "Failed"
	}
	taskType, side := recipeTaskType(rec, it)
	_ = factorysandbox.SettleRecordedRun(ctx, kubeClient, rootFlags.Namespace, sandboxName, taskType, side, e.ID, state)
}

// needsAPerson is what a failed task's error adds when it needs a person,
// or its agent ran out of turns.
func needsAPerson(e spool.Entry) string {
	var why string
	if e.OutOfTurns() {
		why += ": its agent ran out of turns (" + e.StopReason + "), the engine's limit of model turns for one request"
	}
	if e.RequiresHuman != "" {
		why += " and needs a person: " + e.RequiresHuman
	}
	return why
}

// startRecipeTask records the task on its sandbox and hands it over.
// Unless --detached it follows the task to its end and prints its
// outputs, and returns true.
func startRecipeTask(ctx context.Context, kubeClient *clients.KubernetesClient, sb taskapi.Sandbox, it githubItem, rec *recipe.Recipe, task spool.Task, recipeBytes []byte, inputs, envMap, secrets map[string]string, opts recipeRunOpts) (bool, error) {
	sandboxName := sb.Name()
	taskType, side := recipeTaskType(rec, it)
	update := factorysandbox.UpdateSandboxTaskAnnotation
	if side {
		update = factorysandbox.UpdateSandboxSideTaskAnnotation
	}
	_ = factorysandbox.MarkSandboxRunStarted(ctx, kubeClient, rootFlags.Namespace, sandboxName, taskType, rootFlags.Engine, side, recordedRun(task, rec, time.Now().UTC()))
	var readyErr error
	onStart := func(sbName, id string) error {
		if opts.started != nil {
			opts.started(sbName, id)
		}
		if it.IsRepo() {
			// A repository's sandbox is the session's (the run's) once
			// its task is accepted, before attaching to it for what may
			// take hours: the receipt that keeps EnsureRepoSandbox from
			// replacing it as an interrupted launch's husk if watching
			// stops mid-run. Harmless on warm's and an agent's, which
			// nothing replaces.
			readyErr = factorysandbox.MarkReady(ctx, kubeClient, rootFlags.Namespace, sandboxName, rootFlags.Engine)
			return readyErr
		}
		return nil
	}
	if err := spoolRecipe(ctx, sb, task, recipeBytes, inputs, envMap, secrets, opts.files, opts.abortOnCancel, onStart); err != nil {
		if readyErr == nil && (ctx.Err() == nil || opts.abortOnCancel) {
			_ = update(ctx, kubeClient, rootFlags.Namespace, sandboxName, taskType, "Failed")
		}
		if readyErr != nil {
			return false, readyErr
		}
		return false, fmt.Errorf("running recipe: %w", err)
	}
	if rootFlags.Detached {
		return false, nil
	}
	_ = update(ctx, kubeClient, rootFlags.Namespace, sandboxName, taskType, "Completed")

	meta := usagereport.Meta{Repo: it.Owner + "/" + it.Repo, TaskType: taskType, Sandbox: sandboxName}
	switch {
	case it.IsRepo():
	case it.IsPR:
		meta.PR = it.Number
	default:
		meta.Issue = it.Number
	}
	if opts.usage != nil {
		opts.usage(&meta)
	}
	taskDir := spool.TaskDir(task.ID)
	usagereport.HarvestTask(ctx, sb, task.ID, meta)

	if err := printRecipeOutputs(ctx, sb, rec, task.ID); err != nil {
		return false, err
	}
	fmt.Printf("\nRecipe %s completed. Step logs and the session transcript: %s:%s\n", rec.Name, sandboxName, taskDir)
	return true, nil
}

func printRecipeOutputs(ctx context.Context, sb taskapi.Sandbox, rec *recipe.Recipe, id string) error {
	for _, name := range rec.OutputFiles() {
		out, err := sb.ReadFile(ctx, id, name)
		if errors.Is(err, os.ErrNotExist) {
			continue // not written: an optional result nobody asked for yet
		}
		if err != nil {
			return fmt.Errorf("reading %s from sandbox: %w", name, err)
		}
		fmt.Printf("\n================= %s =================\n%s\n", name, strings.TrimSpace(string(out)))
	}
	return nil
}

// newSpoolTask names a recipe task: unique, and sortable by when it was
// started.
func newSpoolTask(recipeName, runName, itemURL string) spool.Task {
	now := time.Now()
	return spool.Task{
		ID:          fmt.Sprintf("recipe-%s-%s-%04x", recipeName, now.Format("20060102-150405"), rand.Intn(1<<16)),
		RunName:     runName,
		Recipe:      recipeName,
		URL:         itemURL,
		SubmittedAt: now.UTC(),
	}
}

// spoolRecipe hands a recipe to the sandbox and follows it, or, with
// --detached, returns once the sandbox has started it.
func spoolRecipe(ctx context.Context, sb taskapi.Sandbox, task spool.Task, recipeBytes []byte, inputs, envMap, secrets map[string]string, files *taskapi.Files, abortOnCancel bool, started func(sandboxName, taskID string) error) error {
	stripped, err := recipe.ForSandbox(recipeBytes)
	if err != nil {
		return err
	}
	// The task keeps the recipe it ran, whole, for its resumes and
	// applies to read (taskRecipe).
	if err := sb.Start(ctx, task, stripped, recipeBytes, inputs, envMap, secrets, files); err != nil {
		return err
	}
	if started != nil {
		if err := started(sb.Name(), task.ID); err != nil {
			return err
		}
	}
	if rootFlags.Detached {
		printDetachedHint(sb.Name(), task.ID)
		return nil
	}
	return sb.Attach(ctx, task.ID, envMap, abortOnCancel)
}

// taskRecipe is the recipe task e ran, or nil for a task that ran none:
// the source the task keeps (spool.RecipeSourceFile), whichever recipe it
// was — a built-in, a file, a repository's — as it was when the task
// started. A task started before tasks kept it has the sandbox's copy
// (spool.RecipeFile, factory's fields stripped), and else ran a built-in,
// read by its name.
func taskRecipe(ctx context.Context, sb taskapi.Sandbox, e spool.Entry) ([]byte, *recipe.Recipe, error) {
	if e.Recipe == "" {
		return nil, nil, nil
	}
	for _, name := range []string{spool.RecipeSourceFile, spool.RecipeFile} {
		data, err := sb.ReadFile(ctx, e.ID, name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("reading task %s's recipe: %w", e.ID, err)
		}
		if len(data) == 0 {
			continue
		}
		if name == spool.RecipeFile {
			// Stripped: a built-in's whole copy, where there is one,
			// knows its task output.
			if b, r, err := recipe.Builtin(e.Recipe); err == nil {
				return b, r, nil
			}
		}
		rec, err := recipe.ParseKept(data)
		if err != nil {
			return nil, nil, fmt.Errorf("task %s's recipe: %w", e.ID, err)
		}
		return data, rec, nil
	}
	return recipe.Builtin(e.Recipe)
}

func printDetachedHint(sandboxName, taskID string) {
	fmt.Printf("Task %[1]s started in the sandbox. Follow it, or check on it and read its outputs, with:\n  factory sandbox task attach %[2]s -n %[3]s --task %[1]s\n  factory sandbox task status %[2]s -n %[3]s --task %[1]s\n  factory sandbox task output %[2]s -n %[3]s --task %[1]s\n", taskID, sandboxName, rootFlags.Namespace)
}

// runByName is the task in entries (newest first) run under
// runName, if any. A run name is one run's: of one recipe on one
// item, so finding it under another is the caller's mistake.
func runByName(entries []spool.Entry, runName, recipeName, itemURL string) (spool.Entry, bool, error) {
	for _, e := range entries {
		if e.RunName != runName {
			continue
		}
		if e.Recipe != recipeName || normalizeItemURL(e.URL) != normalizeItemURL(itemURL) {
			return e, false, fmt.Errorf("run name %s is task %s, recipe %s on %s: use another name for this run", runName, e.ID, e.Recipe, e.URL)
		}
		return e, true, nil
	}
	return spool.Entry{}, false, nil
}

// resumeNamedRun is a recipe run whose run name names a task already:
// rather than start another it follows that one, or, if it has ended,
// prints its outputs or applies its result. A failed run stays failed;
// retrying takes a new id.
func resumeNamedRun(ctx context.Context, sb taskapi.Sandbox, gh *githubv39.Client, rec *recipe.Recipe, sandboxName string, e spool.Entry, apply applyMode) error {
	fmt.Printf("Run name %s is task %s (%s): picking it up instead of starting another.\n", e.RunName, e.ID, e.State)
	if apply.on {
		if e.State == spool.Exited && e.ExitCode == "0" && !apply.dryRun && taskApplied(ctx, sb, e.ID) {
			fmt.Printf("Task %s's result is applied already.\n", e.ID)
			return nil
		}
		return awaitAndApply(ctx, sb, gh, rec, sandboxName, e.ID, apply.verb, apply.dryRun)
	}
	if e.State != spool.Exited {
		if rootFlags.Detached {
			printDetachedHint(sandboxName, e.ID)
			return nil
		}
		if err := awaitTaskStart(ctx, sb, e); err != nil {
			return err
		}
		if err := sb.Attach(ctx, e.ID, nil, rootFlags.AbortOnCancel); err != nil {
			return fmt.Errorf("task %s: %w", e.ID, err)
		}
	}
	// Finding it again settles the sandbox's record of it, if it ended
	// unwatched.
	sel := taskSelectFlags{id: e.ID}
	e, err := sel.find(ctx, sb)
	if err != nil {
		return err
	}
	if e.State != spool.Exited {
		return fmt.Errorf("task %s is %s; run again to follow it", e.ID, e.State)
	}
	settleRun(ctx, rec, sandboxName, e)
	if e.ExitCode != "0" {
		return fmt.Errorf("task %s failed (exit %s)%s; a run name is one run's, so retry under a new one. Its log: factory sandbox task logs %s -n %s --task %s", e.ID, e.ExitCode, needsAPerson(e), sandboxName, rootFlags.Namespace, e.ID)
	}
	if rootFlags.Detached {
		fmt.Printf("Task %s has finished.\n", e.ID)
	}
	if err := printRecipeOutputs(ctx, sb, rec, e.ID); err != nil {
		return err
	}
	if rec.TaskOutput != nil {
		fmt.Printf("Its %s result, to look at and apply:\n  factory sandbox task output %s -n %s --task %s | factory apply -f -\n", rec.TaskOutput.Kind, sandboxName, rootFlags.Namespace, e.ID)
	}
	return nil
}

// applyMode is what --apply, --dry-run and --action ask of a recipe run.
// labelsAsSelf is whether the PR a Change's open-pr opens is labelled as
// this process rather than as the account the task runs as: when that is
// another (--user, an overseer's pool bot), which may open its PR from its
// fork but not label the repository's - fix's --pr-labels and any Change
// with a labels input (adopt's) alike.
func labelsAsSelf(apply applyMode, rec *recipe.Recipe) bool {
	return apply.asUser && rec != nil && rec.TaskOutput != nil && rec.TaskOutput.Kind == "Change"
}

type applyMode struct {
	on, dryRun bool
	// verb is the actions to apply, comma-separated and in order (--action;
	// a rule's apply: list); empty, each write offered.
	verb string
	// asUser applies with the token of the account the task runs as
	// (--user's secret) rather than the caller's: a watch's review is
	// posted by the reviewer it picked.
	asUser bool
	// prLabels gives the PR a Change's open-pr opens the labels factory
	// fix gave its PRs (resolvePRLabels): the trigger label, the factory
	// config's additional labels and the issue's. The watch scans only
	// labelled PRs.
	prLabels bool
}

// resumableTask is the newest run of recipeName on itemURL in the sandbox
// when it is one `--apply` picks up: still pending or running, or
// finished well and not applied yet. Anything else — failed, applied, no
// run — starts a new one.
func resumableTask(ctx context.Context, sb taskapi.Sandbox, recipeName, itemURL string) (spool.Entry, bool, error) {
	entries, err := sb.List(ctx)
	if err != nil {
		return spool.Entry{}, false, err
	}
	e, ok := lastRun(entries, recipeName, itemURL)
	if !ok || e.State != spool.Exited {
		return e, ok, nil
	}
	if e.ExitCode != "0" || taskApplied(ctx, sb, e.ID) {
		return spool.Entry{}, false, nil
	}
	return e, true, nil
}

// lastRun is the newest task in entries (newest first) that ran
// recipeName on itemURL.
func lastRun(entries []spool.Entry, recipeName, itemURL string) (spool.Entry, bool) {
	want := normalizeItemURL(itemURL)
	for _, e := range entries {
		if e.Recipe == recipeName && normalizeItemURL(e.URL) == want {
			return e, true
		}
	}
	return spool.Entry{}, false
}

func taskApplied(ctx context.Context, sb taskapi.Sandbox, id string) bool {
	out, _ := sb.ReadFile(ctx, id, taskoutput.AppliedFile)
	return len(out) > 0
}

// awaitAndApply follows task id to its end, unless it has ended, and
// applies its result with gh, as `factory apply` does: each write it
// offers, or verb's alone. Applying again is harmless: a triage's comment
// is not posted twice. rec is the task's recipe; nil, the built-in it ran.
func awaitAndApply(ctx context.Context, sb taskapi.Sandbox, gh *githubv39.Client, rec *recipe.Recipe, sandboxName, id, verb string, dryRun bool) error {
	sel := taskSelectFlags{id: id}
	e, err := sel.find(ctx, sb)
	if err != nil {
		return err
	}
	if e.State != spool.Exited {
		fmt.Printf("Waiting for task %s to finish; interrupting stops the waiting, not the task...\n", e.ID)
		if err := awaitTaskStart(ctx, sb, e); err != nil {
			return err
		}
		if err := sb.Attach(ctx, e.ID, nil, false); err != nil {
			return fmt.Errorf("task %s: %w", e.ID, err)
		}
		if e, err = sel.find(ctx, sb); err != nil {
			return err
		}
	}
	if e.State != spool.Exited {
		return fmt.Errorf("task %s is %s; run again to wait for it", e.ID, e.State)
	}
	if rec == nil {
		_, rec, _ = taskRecipe(ctx, sb, e)
	}
	if rec != nil {
		settleRun(ctx, rec, sandboxName, e)
	}
	if e.ExitCode != "0" {
		return fmt.Errorf("task %s failed (exit %s)%s; nothing applied. Its log: factory sandbox task logs %s -n %s --task %s", e.ID, e.ExitCode, needsAPerson(e), sandboxName, rootFlags.Namespace, e.ID)
	}
	data, err := readTaskOutput(ctx, sb, e)
	if err != nil {
		return err
	}
	if data == nil {
		if e.Output != nil && e.Output.Optional {
			fmt.Printf("Task %s left no result: there is nothing to apply.\n", e.ID)
			// Settled, as an applied one is: the next run starts anew.
			if !dryRun {
				_ = sb.WriteFile(ctx, e.ID, taskoutput.AppliedFile, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"))
			}
			return nil
		}
		return fmt.Errorf("task %s left no task output to apply", e.ID)
	}
	docs, err := taskoutput.Parse(data)
	if err != nil {
		return fmt.Errorf("task %s: %w", e.ID, err)
	}
	fmt.Printf("\nApplying the result of task %s...\n", e.ID)
	for _, d := range docs {
		target := d.Target.URL
		if err := applyDocument(ctx, gh, d, verb, sandboxName, dryRun); err != nil {
			err = fmt.Errorf("applying the %s for %s: %w", d.Kind, target, err)
			if !dryRun {
				markApplyFailed(ctx, sb, e.ID, verb, err)
			}
			return err
		}
	}
	if dryRun {
		return nil
	}
	if err := sb.WriteFile(ctx, e.ID, taskoutput.AppliedFile, []byte(time.Now().UTC().Format(time.RFC3339)+"\n")); err != nil {
		fmt.Fprintf(os.Stderr, "Applied, but could not mark task %s applied (%v): running this again applies it again, which posts nothing twice.\n", e.ID, err)
	}
	clearApplyFailed(ctx, sb, e.ID)
	return nil
}

// clearApplyFailed empties a failure an earlier apply of task id recorded
// (markApplyFailed): it is over once an apply succeeds.
func clearApplyFailed(ctx context.Context, sb taskapi.Sandbox, id string) {
	if out, _ := sb.ReadFile(ctx, id, taskoutput.ApplyFailedFile); len(out) > 0 {
		_ = sb.WriteFile(ctx, id, taskoutput.ApplyFailedFile, nil)
	}
}

// markApplyFailed records in task id's directory that applying its result
// failed, and why (taskoutput.ApplyFailedFile), beside the result: the
// task's own state says it succeeded. Best effort: the apply's error is
// what the caller gets either way.
func markApplyFailed(ctx context.Context, sb taskapi.Sandbox, id, verb string, applyErr error) {
	data, err := json.Marshal(taskoutput.ApplyFailure{Action: verb, At: time.Now().UTC(), Error: applyErr.Error()})
	if err == nil {
		err = sb.WriteFile(ctx, id, taskoutput.ApplyFailedFile, data)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not record in task %s that its apply failed: %v\n", id, err)
	}
}

// newRecipeExecCommand runs a recipe inside a sandbox: the sandbox's
// daemon starts it for a task the CLI spooled, in the task's directory.
func newRecipeExecCommand(ctx context.Context) *cobra.Command {
	var recipePath, inputsPath, taskDir string
	cmd := &cobra.Command{
		Use:   "exec",
		Short: "Run a recipe in this sandbox (started by the CLI, not by hand)",
		RunE: func(c *cobra.Command, _ []string) error {
			return runRecipeExec(c.Context(), recipePath, inputsPath, taskDir)
		},
	}
	cmd.Flags().StringVar(&recipePath, "recipe", "", "Recipe file")
	cmd.Flags().StringVar(&inputsPath, "inputs", "", "Inputs file (a JSON object of strings)")
	cmd.Flags().StringVar(&taskDir, "task-dir", "", "Task directory: step logs, the session transcript, captured replies")
	_ = cmd.MarkFlagRequired("recipe")
	_ = cmd.MarkFlagRequired("task-dir")
	return cmd
}

func runRecipeExec(ctx context.Context, recipePath, inputsPath, taskDir string) error {
	// First, so that no failure below leaves them on disk.
	secrets, err := takeSecrets(taskDir)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(recipePath)
	if err != nil {
		return err
	}
	rec, err := recipe.Parse(data)
	if err != nil {
		return err
	}
	if rec.Credentials == recipe.CredentialsClone {
		// The token in the environment is readable by the agent from
		// /proc for as long as this process lives; the caller hands it
		// over as a secret instead.
		for _, k := range recipe.GitHubTokenEnv {
			if os.Getenv(k) != "" {
				return fmt.Errorf("recipe %s is credentials: clone, but the task's environment carries %s; it goes in the task's secrets", rec.Name, k)
			}
		}
	}
	inputs := map[string]string{}
	if inputsPath != "" {
		b, err := os.ReadFile(inputsPath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &inputs); err != nil {
			return fmt.Errorf("parsing inputs: %w", err)
		}
	}
	repoName := os.Getenv("REPO_NAME")
	if repoName == "" {
		return fmt.Errorf("REPO_NAME is not set")
	}
	repoDir := filepath.Join("/workspaces", repoName)
	stepScript, err := tasks.GetRecipeStepScript()
	if err != nil {
		return err
	}

	engine := os.Getenv("ENGINE")
	if engine == "" {
		engine = "gemini"
	}
	// The run's models, in order of preference (MODELS: the engine's
	// list, the gemini one without the models the key is out of quota
	// for): it starts on the first, and falls back down the list when the
	// engine cannot serve a turn (Runner.Fallback).
	var models []string
	if ms := strings.Fields(os.Getenv("MODELS")); len(ms) > 0 && ms[0] != "default" {
		models = ms
	}
	model := ""
	if len(models) > 0 {
		model = models[0]
	}

	task := readSpoolTask(taskDir)
	// reopen opens the conversation the run is in now - its session's, or
	// its own after a rotation - on a model: the Fallback's way back in.
	var reopen func(ctx context.Context, model string) (recipe.Session, error)
	// fresh opens a conversation of this run's own: on the daemon's task
	// server when it hosts sessions, else in this process.
	fresh := func(ctx context.Context, env map[string]string, model string) (recipe.Session, error) {
		apiKey := os.Getenv("GEMINI_API_KEY")
		if token := os.Getenv(taskapi.EnvTaskToken); token != "" {
			base := fmt.Sprintf("http://127.0.0.1:%d/v1", taskapi.Port)
			return recipe.StartDaemonSession(ctx, base, token, engine, model, apiKey, repoDir, taskDir, env)
		}
		return recipe.StartACPSession(ctx, engine, model, apiKey, repoDir, taskDir, env)
	}
	openRun, openOwn := openSessionsFor(rec, inputs, task, engine, repoDir, taskDir, fresh)
	r := &recipe.Runner{
		Exec: &recipe.SandboxExecutor{
			StepScript:  stepScript,
			TaskDir:     taskDir,
			RepoDir:     repoDir,
			Env:         os.Environ(),
			Credentials: rec.Credentials,
			Secrets:     secrets,
		},
		StartSession: func(ctx context.Context) (recipe.Session, error) {
			reopen = openRun
			return openRun(ctx, model)
		},
		Continues: task.Session != "",
		NewSession: func(ctx context.Context) (recipe.Session, error) {
			reopen = openOwn
			return openOwn(ctx, model)
		},
		Fallback: func(ctx context.Context) (recipe.Session, string, error) {
			next, ok := nextModel(models, model)
			if reopen == nil || !ok {
				return nil, "", recipe.ErrNoFallback
			}
			model = next
			s, err := reopen(ctx, model)
			return s, model, err
		},
		// The exchange with the model broke on a turn: the same
		// conversation reopened on the same model, to ask it again.
		Reopen: func(ctx context.Context) (recipe.Session, error) {
			if reopen == nil {
				return nil, errors.New("no conversation to reopen")
			}
			return reopen(ctx, model)
		},
		// The run's conversation is its task's now: task.json says so,
		// which is what the next run in the session reads
		// (continuedSession).
		Rotated: func() error { return markSpoolRotated(taskDir) },
		// A step session (Step.Session): a conversation of the run's own
		// beside its main one, in this process, on the run's engine and
		// its model list from the top, fallback models down.
		StartNamed: func(ctx context.Context, name string, fallback int) (recipe.Session, string, error) {
			m, ok := modelAt(models, fallback)
			if !ok {
				return nil, "", recipe.ErrNoFallback
			}
			env, err := rec.RenderAgentEnv(inputs)
			if err != nil {
				return nil, "", err
			}
			s, err := recipe.StartNamedACPSession(ctx, name, engine, m, os.Getenv("GEMINI_API_KEY"), repoDir, taskDir, env)
			return s, m, err
		},
		TaskDir: taskDir,
		Inputs:  inputs,
		Log:     os.Stdout,
	}
	if err := r.Run(ctx, rec); err != nil {
		return err
	}
	return writeTaskOutput(taskDir, repoDir, inputs, engine)
}

// modelAt is the model i places down a run's list. A run with no list
// (the engine's default) has its one model at 0 and none after it.
func modelAt(models []string, i int) (string, bool) {
	if len(models) == 0 {
		return "", i == 0
	}
	if i < 0 || i >= len(models) {
		return "", false
	}
	return models[i], true
}

// nextModel is the model after current in a run's list: the one it falls
// back to. False at the end of the list, or for a model not on it.
func nextModel(models []string, current string) (string, bool) {
	i := slices.Index(models, current)
	if i < 0 || i+1 >= len(models) {
		return "", false
	}
	return models[i+1], true
}

// openSessionsFor are a recipe run's ways into its conversations, on a
// given model: openRun the one the run starts in (its session's, when it
// continues one), openOwn one of the run's own.
func openSessionsFor(rec *recipe.Recipe, inputs map[string]string, task spool.Task, engine, repoDir, taskDir string,
	fresh func(context.Context, map[string]string, string) (recipe.Session, error)) (openRun, openOwn func(context.Context, string) (recipe.Session, error)) {
	openRun = func(ctx context.Context, model string) (recipe.Session, error) {
		apiKey := os.Getenv("GEMINI_API_KEY")
		env, err := rec.RenderAgentEnv(inputs)
		if err != nil {
			return nil, err
		}
		// Started by a daemon that hosts sessions: the session is the
		// daemon's, so it can be watched and continued after the task.
		if token := os.Getenv(taskapi.EnvTaskToken); token != "" {
			base := fmt.Sprintf("http://127.0.0.1:%d/v1", taskapi.Port)
			// A run in a session continues its session's
			// conversation.
			if task.Session != "" {
				return recipe.OpenDaemonSession(ctx, base, token, task.Session, engine, model, apiKey, repoDir, env)
			}
			return recipe.StartDaemonSession(ctx, base, token, engine, model, apiKey, repoDir, taskDir, env)
		}
		if task.Session != "" {
			return nil, fmt.Errorf("continuing a conversation needs the sandbox's daemon to host sessions; recreate the sandbox on a newer image")
		}
		return recipe.StartACPSession(ctx, engine, model, apiKey, repoDir, taskDir, env)
	}
	openOwn = func(ctx context.Context, model string) (recipe.Session, error) {
		env, err := rec.RenderAgentEnv(inputs)
		if err != nil {
			return nil, err
		}
		return fresh(ctx, env, model)
	}
	return openRun, openOwn
}

// takeSecrets reads the task's secrets (spool.SecretsFile) as KEY=VALUE
// and deletes the file: from here on they are in this process's memory
// only, until the step allowed them has run.
func takeSecrets(taskDir string) ([]string, error) {
	path := filepath.Join(taskDir, spool.SecretsFile)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if rerr := os.Remove(path); rerr != nil && err == nil {
		return nil, fmt.Errorf("removing %s: %w", spool.SecretsFile, rerr)
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", spool.SecretsFile, err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", spool.SecretsFile, err)
	}
	out := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return out, nil
}

// markSpoolRotated sets rotated in the task's task.json (spool.Task.Rotated),
// leaving the rest as it is: the conversation the next run in the session
// continues is this task's own.
func markSpoolRotated(taskDir string) error {
	path := filepath.Join(taskDir, spool.TaskFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var task map[string]any
	if err := json.Unmarshal(data, &task); err != nil {
		return err
	}
	task["rotated"] = true
	out, err := json.Marshal(task)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readSpoolTask is the task's task.json, empty for a task started without
// one: which part of the recipe it runs, and whose session.
func readSpoolTask(taskDir string) spool.Task {
	var task spool.Task
	if data, err := os.ReadFile(filepath.Join(taskDir, spool.TaskFile)); err == nil {
		_ = json.Unmarshal(data, &task)
	}
	return task
}

// writeTaskOutput wraps the result the task declared (task.json's output)
// into taskoutput.File. A result that does not parse fails the task: it is
// caught here, not when someone applies it. Any kind but a Change leaves
// its frame too, for the task server to wrap the result in again when the
// agent rewrites it in a later turn (taskoutput.Refresh); an optional
// result the task did not leave is wrapped once the agent writes it.
func writeTaskOutput(taskDir, repoDir string, inputs map[string]string, engine string) error {
	data, err := os.ReadFile(filepath.Join(taskDir, spool.TaskFile))
	if err != nil {
		return nil // started by hand, or by a CLI older than task.json
	}
	var task spool.Task
	if err := json.Unmarshal(data, &task); err != nil || task.Output == nil {
		return nil
	}
	if !slices.Contains(taskoutput.KnownKinds(), task.Output.Kind) {
		// A kind newer than this sandbox's image: the client, which knows
		// it, wraps the result when it is read (sandbox task output).
		fmt.Printf("::task-output %s left in %s for the client to wrap\n", task.Output.Kind, task.Output.From)
		return nil
	}
	target := taskTarget(task, inputs)
	target.Commit = prHeadCommit(repoDir)
	source := taskoutput.Source{
		Task:    filepath.Base(taskDir),
		Session: task.Session,
		Recipe:  task.Recipe,
		Engine:  engine,
	}
	if task.Output.Kind != "Change" {
		frame := &taskoutput.Document{APIVersion: taskoutput.APIVersion, Kind: task.Output.Kind, Target: target, Source: source, Actions: task.Output.Actions, Preview: task.Output.Preview, Comment: task.Output.Comment}
		if err := taskoutput.WriteFrame(taskDir, frame); err != nil {
			return err
		}
	}
	raw, err := os.ReadFile(filepath.Join(taskDir, task.Output.From))
	if (errors.Is(err, os.ErrNotExist) || err == nil && len(raw) == 0) && task.Output.Optional {
		fmt.Printf("::task-output none: the task left no %s\n", task.Output.From)
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the task's %s result: %w", task.Output.Kind, err)
	}
	if len(raw) == 0 {
		return fmt.Errorf("the task's %s result, %s, is empty", task.Output.Kind, task.Output.From)
	}
	if task.Output.Kind != "Change" {
		if _, err := taskoutput.Refresh(taskDir, task.Output.From); err != nil {
			return err
		}
		fmt.Printf("::task-output %s %s\n", task.Output.Kind, taskoutput.File)
		return nil
	}
	doc, err := taskoutput.Wrap(task.Output.Kind, string(raw), target, source)
	if err != nil {
		return err
	}
	if err := fillChange(doc, task, taskDir, inputs); err != nil {
		return err
	}
	doc.Actions = task.Output.Actions
	doc.Preview = task.Output.Preview
	doc.Comment = task.Output.Comment
	// The files its recipe attaches (comment attach), read now, as a
	// framed result's are: open-pr carries them into the PR body, or the
	// no-change comment.
	doc.Attachments = taskoutput.ReadAttachments(taskDir, task.Output.Comment)
	out, err := taskoutput.Marshal(doc)
	if err != nil {
		return err
	}
	fmt.Printf("::task-output %s %s\n", doc.Kind, taskoutput.File)
	return os.WriteFile(filepath.Join(taskDir, taskoutput.File), out, 0o644)
}

// fillChange puts on a Change what the push step recorded (where the
// commits went, and which they are) rather than what the agent said, and
// the labels the task was given, and whether its PR is a draft (the draft
// input; unset, it is). A Change on a PR — such as care's —
// is about the PR (pr_url), and keeps
// the title and body it had (pushed_title, pushed_body) where the agent
// wrote none. A task's names the feedback it was handed (comments.json),
// for post-replies to mark resolved.
func fillChange(doc *taskoutput.Document, task spool.Task, taskDir string, inputs map[string]string) error {
	if u := inputs["pr_url"]; u != "" {
		doc.Target.URL = u
	}
	if err := doc.KeepTitle(inputs["pushed_title"], inputs["pushed_body"]); err != nil {
		return err
	}
	if data, err := os.ReadFile(filepath.Join(taskDir, taskoutput.FeedbackFile)); err == nil && len(bytes.TrimSpace(data)) > 0 {
		var refs []taskoutput.FeedbackRef
		if err := json.Unmarshal(data, &refs); err != nil {
			return fmt.Errorf("parsing %s: %w", taskoutput.FeedbackFile, err)
		}
		if err := doc.SetFeedback(refs); err != nil {
			return err
		}
	}
	data, err := os.ReadFile(filepath.Join(taskDir, taskoutput.PushedFile))
	if err != nil {
		return fmt.Errorf("the Change has no push: %w", err)
	}
	var p taskoutput.Pushed
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("parsing %s: %w", taskoutput.PushedFile, err)
	}
	if err := doc.SetPushed(p); err != nil {
		return err
	}
	var labels []string
	for _, l := range strings.Split(inputs["labels"], ",") {
		if l = strings.TrimSpace(l); l != "" {
			labels = append(labels, l)
		}
	}
	if err := doc.AddLabels(labels); err != nil {
		return err
	}
	// The PR a grouped graph's step continues is factory's to say, never
	// the agent's: whatever change.yaml says is replaced.
	continues := 0
	if v := inputs["group_pr"]; v != "" {
		var err error
		if continues, err = strconv.Atoi(v); err != nil {
			return fmt.Errorf("the group_pr input %q is not a PR number", v)
		}
	}
	if err := doc.SetContinues(continues); err != nil {
		return err
	}
	if v, ok := inputs["draft"]; ok && v != "" {
		draft, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("the draft input %q is not true or false", v)
		}
		return doc.SetDraft(draft)
	}
	return nil
}

// taskTarget is the issue, PR or repository a task's result is about.
func taskTarget(task spool.Task, inputs map[string]string) taskoutput.Target {
	for _, u := range []string{task.URL, inputs["url"], inputs["issue_url"], inputs["pr_url"]} {
		if u != "" {
			return taskoutput.Target{URL: u}
		}
	}
	return taskoutput.Target{}
}

// prHeadCommit is the PR head the clone step checked out
// (refs/factory/pr/head), what a PR's result is of; empty for anything
// else.
func prHeadCommit(repoDir string) string {
	if repoDir == "" {
		return ""
	}
	out, err := exec.Command("git", "-C", repoDir, "rev-parse", "--verify", "-q", "refs/factory/pr/head^{commit}").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// instructionSeparator is between instructions joined into one input.
const instructionSeparator = "\n\n---\n\n"

// refuseIfBusy fails when a task is waiting or running in the sandbox. An
// issue's triage, recipes, plan and fix share its sandbox, and two agents
// in one workspace would trip over each other.
func refuseIfBusy(ctx context.Context, sb taskapi.Sandbox, sandboxName string) error {
	entries, err := sb.List(ctx)
	if err != nil {
		return fmt.Errorf("listing the tasks in sandbox %s: %w", sandboxName, err)
	}
	for _, e := range entries {
		switch e.State {
		case spool.Pending, spool.Claimed, spool.Running:
			return fmt.Errorf("sandbox %s is busy: task %s is %s; try again when it is done (factory sandbox task list %s -n %s)", sandboxName, e.ID, e.State, sandboxName, rootFlags.Namespace)
		}
	}
	return nil
}
