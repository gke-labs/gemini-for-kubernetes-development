# Design Note: Recipes, Task Outputs and Apply

**Status:** built, except extensible verbs (phase 3) and agent-filled action parameters. Triage (#1707–#1725) and plan (#1727–#1729) came first; every task is now a recipe: review (#1767), fix and care (#1771, #1805), research (#1754), summarize (#1793), fan-out, warm, adopt, agent and workflow, and the run phases ([remove-envd.md](remove-envd.md)). Kinds: Triage, Plan, Notes, Review, Change, Summary, FanOut. Actions: phase 1 #1733, phase 2 #1734–#1737, later reworked by the recipe-driven board (#1786–#1788, [recipe-driven-board.md](recipe-driven-board.md)). Changed since: tasks are submitted to the sandbox's task server ([recipe-task-server.md](recipe-task-server.md), #1739); results are files the agent writes, not captured replies, and revise is gone (#1938, [repo-recipes.md](repo-recipes.md)); the overseer runs recipes too (#1873–#1884), chosen by its rules engine ([watch-rules.md](watch-rules.md)).

This note describes how a factory task runs and how its result reaches GitHub. A **recipe** describes the work. A **spooled task** runs it inside the sandbox, independent of whoever started it. The task leaves a **task output**, a typed document of what it found. **`factory apply`** is the one place that turns that document into GitHub writes, using the caller's identity.

---

## Background & Problem Statement

`factory triage` was typical of the per-verb tasks:

1. **Policy lived in a script per verb.** `triage_issue.sh` plus a rendered prompt were uploaded on every run. Changing the order of steps meant changing shell code, and every verb carried its own copy of the agent loop.
2. **The result was stdout.** The triage was printed between `ISSUE TRIAGE` banners. Callers such as repo-agent scraped it, so the banner format was a wire contract.
3. **The result belonged to the caller's process.** If the CLI died, the result was only in a file that one script knew the name of. repo-agent had to adopt orphaned runs by guessing at the "newest task directory with this prefix".
4. **The task could publish.** `--publish yes` applied labels and comments from inside the run. That made publishing hard to separate from producing, and hard to repeat safely.
5. **Each verb had its own sandbox.** Triage used `triage-<repo>-<N>`, separate from plan and fix in `fix-<repo>-<N>`, which split one issue's work and state across two sandboxes.

---

## Architecture

```mermaid
sequenceDiagram
    autonumber
    participant Caller as Caller (CLI user or repo-agent)
    participant CLI as factory CLI (host)
    participant Spool as Sandbox: spool + daemon (PID 1)
    participant Task as Sandbox: factory recipe exec
    participant GH as GitHub

    Caller->>CLI: factory recipe triage --url ISSUE --run-name NAME [--apply]
    CLI->>CLI: find or create the issue's sandbox (by label)
    CLI->>Spool: a task with this run name already? Follow it or return its result
    CLI->>Spool: otherwise refuse if a task is pending or running
    CLI->>Spool: POST /v1/tasks over a port-forward (recipe, inputs, env, task.json)
    Spool->>Task: claim into /workspaces/tasks/ID, run steps
    CLI-->>Task: attach and tail logs (optional). Ctrl-C detaches or aborts
    Task->>Task: steps: uses, run, ask (one agent session)
    Task->>Task: write task-output.yaml (kind, target, source, spec)
    Caller->>CLI: factory sandbox task output SANDBOX --run-name NAME
    CLI-->>Caller: task-output.yaml
    Caller->>CLI: factory apply -f - [--dry-run], or --apply did it
    CLI->>GH: labels and comment (with a hidden marker), using the caller's token
```

The pattern has five parts and one addressing rule.

### 1. Recipe: what runs

A recipe is YAML shaped like a GitHub Actions workflow. Built-in recipes are embedded in the factory binary and are commands, for example `factory recipe triage`; any other name is the repository's `.agents/recipes/<name>.yaml` (`factory recipe run --recipe <name>`, [repo-recipes.md](repo-recipes.md)). The table lists the core fields; `on`, `applicable-when`, `session`, `sandbox`, `credentials`, `agent-env` and `timeout` are described in the notes that added them.

| Field | Meaning |
|---|---|
| `inputs:` | Named inputs with defaults and `required`. `type: instructions` takes repeatable `--instruction` values (a file, a repo path, or text). |
| `context:` | Rules sent to the agent once, at the start of the session. |
| `start: steps:` | `uses:` runs a named `lib.sh` step from a closed set. These are the only steps that get the token. `run:` is inline shell without the token, with inputs as `INPUT_*`. `ask:` is one prompt turn; the asks share the run's agent session, except one that names a `session:` of its own: a separate conversation in the task (a reviewer beside the agent), started at its first ask on the run's engine, continued by the asks that name it, not sent `context:`, with no way to GitHub (gh logged out, git without credential helpers, URL rewrites or includes: it reads the checkout, and pushes, comments and reviews stay the run's steps'), its transcript in `session-<name>/` (a step's `session:` is not the recipe's `session:` tag, which names the run's conversation across tasks). `expects:` names the file an ask must leave (the agent writes its result to `{{ output "<file>" }}`); `capture:`, which saved a reply, is no longer used by any built-in (#1938). `if:` and `continue-on-error:` gate steps (#1911). |
| `outputs:` | Files the task's result consists of. |
| `task-output:` | `{kind, from, optional, actions, preview, comment, on-finish}`: the file that becomes the typed result, its kind, what may be done with it (part 5), and the spec field (`spec.assessment`) a glance at it shows, such as a board chip's hover. Without `preview`, a glance shows the `edit` action's field when that is markdown. The runner copies `actions` and `preview` into the document. `optional` lets a run leave none (#1914); `on-finish` names the action a board runs when the run ends (#1946). `comment: {key: <k>}` makes the `comment` action keep one comment of that key per item: the first apply posts it, every later task's result edits it, the version counted up in its marker (`<!-- factory:comment key=<k> v=<n> -->`) and on its heading; a bot edits only its own, so the watch runs an issue's next task as that comment's author when no sandbox pins one, and another's is followed by a new one. A recipe reads such a comment back with the `keyed-comment` step (`with: {key, authors, to, optional}`): the newest comment of the key whose author is of a listed kind - the watch rules' author kinds (`pool`, from `INPUT_POOL_LOGINS`, which factory sets from its roles; `owner`; `member`, or one of `INPUT_TRUSTED_LOGINS`; `collaborator`; `external`) - to `to`, its version to `to`.version; anyone else's marker is ignored. `comment:` also shapes what is written: `prefix: <line>` goes first, above the heading - `/overseer-ignore`, so the overseer does not take the comment for a request; `heading: <line>` replaces the kind's (**Triage assessment**, **Implementation plan**, **Summary**), `heading: ""` leaves it out; `attach: [<file>, ...]` carries task files verbatim after the result, each in a collapsed block naming the file, its size and the sha256 of the whole file - evidence a step produced (a script's capture), not the agent's words. They are read into the result when it is wrapped (`attachments` in task-output.yaml), so apply has them wherever it runs, and what does not fit GitHub's 65,536-character comment is cut at a line end, the block saying how much is shown; the sha256 matches the task's archived copy. |
| `task-type:` | Makes the recipe its sandbox's main task, of that type, as plan and fix are: its state is `last-task-*`, and it lists as that type. Unset, the recipe is a side task, `recipe-<name>`. |

The sandbox runs the recipe with its own `factory recipe exec`. The CLI strips the fields it handles itself, such as `task-output:` and `task-type:`, before uploading (`recipe.ForSandbox`).

### 2. Spooled task: where and how it runs

- **Submission.** The client posts the task to the daemon's task server (`POST /v1/tasks`, #1739); the daemon still claims task directories from `/workspaces/spool/incoming/` (#1714). The sandbox's daemon (PID 1) claims it, moves it to `/workspaces/tasks/<id>`, and runs it as its own child. The task does not depend on the client's connection or process.
- **Identity.** Task IDs are `recipe-<name>-<YYYYMMDD-HHMMSS>-<hex>`, so they sort by time. `task.json` records the ID, `run_name`, recipe, target URL, submission time and the output declaration.
- **Lifecycle.** A task is Pending, then Claimed, then Running, then Exited with an exit code. A dead PID reads as exited 137.
- **Tools.** `factory sandbox task list | attach | logs | status | output <sandbox | issue/PR URL>` work with any task. You can pick a task with `--task <id>` or `--run-name <id>`; the newest match wins.

### 3. Task output: the typed result

```yaml
apiVersion: factory.gemini.google.com/v1alpha1
kind: Triage
target:
  url: https://github.com/owner/repo/issues/123
source:
  sandbox: fix-repo-123
  task: recipe-triage-20261003-085545-13f9
  recipe: triage
  engine: gemini
spec:
  labels: [repo-agent, enhancement]
  priority: medium
  duplicates: []
  assessment: "…"
```

The runner wraps the declared file (`from:`) into this document as `task-output.yaml` in the task directory. When the runner predates task outputs, or doesn't know the kind, it leaves the file as it is, and `sandbox task output` wraps it on the client side. Runners older than this rule fail the task on a kind they don't know. Since #1938 the agent may rewrite the result file later in its session; the task server re-wraps it (`taskoutput.Refresh`) whenever it is newer than `task-output.yaml`. The document is a draft: a person or program can read it, edit it, and keep it. Nothing has happened on GitHub at this point.

### 4. Apply: the one publisher

`factory apply -f <file|->` parses the document according to its kind and performs that kind's writes using the **caller's** token. Tasks never write to GitHub through factory; the one exception is git push from the sandbox (PRs are opened by the `open-pr` apply). The token the engine's shell holds under `credentials: full` is not yet scoped (engine GitHub write access is an open item).

- **Dry run.** `--dry-run` prints what it would write and writes nothing.
- **Idempotent.**
  - A comment carries a hidden marker, `<!-- factory:task-output kind=… task=… -->`, and apply skips posting if a comment with that marker already exists.
  - Adding labels is idempotent anyway.
- **Kind-aware.** Each kind decides which targets it accepts; for example, a Triage refuses a PR URL.

| Kind | Recipe | Apply |
|---|---|---|
| Triage | `triage`, a repository's own (KCC's `issue-triage`) | `label` adds the suggested labels, `comment` comments the assessment. Two more, only when the recipe declares them: `close` closes the issue as `close` says (`completed`, `not_planned`, or `duplicate` of `duplicate_of`, GitHub's own duplicate marker) and says so on it with a hint to reopen if the triage got it wrong, leaving an issue a person reopened after the close as it is, and settles the open pull requests that would close the issue (its closing references): a bot's (factory's role users, a GitHub App, or a login ending in `-bot` or `-robot`) closed with a comment, anyone else's commented on and left open. An issue such a pull request updated in the last 90 days would close is left open: it is being worked on; `block` records each `blocked_by` as a GitHub "blocked by" dependency. `outcome` is the recipe's own word for the recommendation, recorded and never interpreted; `partially_implemented_by` and `related` are recorded only. |
| Plan | `plan` | Comments the plan on the issue. The plan is also linked at `/workspaces/plan-issue-<n>.md`, where the next plan run and a continued chat read it; fix takes it as its `plan` input (`run: fix`). |
| Review | `review` | `post-review` posts a pending review; `submit-review` submits it. |
| Change | `fix`, `care`, `adopt`, `agent` | `open-pr` opens (or finds) the PR; `post-replies` answers review comments. |
| Notes | `research` | `push-notes` saves to the member's `research/notes`. |
| Summary | `summarize` | Comments the summary. |
| FanOut | `fanout` | `post-spec` posts the spec. |
| Issues | a repository's own (KCC's `file-validate-bug`) | `open-issues` files each issue in the target's repository, once per `key`: an open issue with that key (a hidden marker in its body) gets a comment instead; then one comment on the target lists what was filed, with the note. |

### 5. Actions: what can be done with a result

**Built (phases 1 and 2).** Callers used to hard-code what a result offers: the board knew a triage had Edit, Publish and Reject, and a plan had Edit, Feedback, Approve and Reject. Instead, a task output carries its **actions**, so a UI renders whatever the document declares and a new kind needs no new UI code.

```yaml
# recipes/plan.yaml
task-output:
  kind: Plan
  from: plan-output.md
  actions:
    - verb: edit
      field: spec.markdown
      format: markdown
    - verb: comment
      label: Post plan
    - verb: run
      run: fix
      label: Fix with this plan
    - verb: reject
```

The runner copies the declaration into the document, next to `spec`:

```yaml
kind: Plan
target: {url: https://github.com/owner/repo/issues/123}
spec: {markdown: "…"}
actions:
  - {verb: edit, field: spec.markdown, format: markdown}
  - {verb: comment}
  - {verb: run, run: fix, label: Fix with this plan}
  - {verb: reject}
```

**Verbs come from a registry.** An action names a verb; it never carries code, a command line, or a URL. The registry is the built-in verbs in `pkg/taskoutput`; extending it with verbs defined as REST calls (see *Extensible verbs* below) is not built. A task output can only name them. There are three classes of verb:

| Class | Verbs | Who executes it | Meaning |
|---|---|---|---|
| Apply | `comment`, `label`, `post-review`, `submit-review`, `open-pr`, `post-replies`, `push-notes`, `post-spec`, `open-issues`, `close`, `block` | `factory apply --action <verb>` | A write to the document's `target`, using the caller's token, idempotent as in part 4. |
| Follow-up | `run` | `factory apply --action run` | Starts the named recipe on the target, with this document (its markdown, else its spec as YAML) as the recipe's input declared `from:` this kind — fix's `plan: {from: Plan}`. |
| Draft | `edit`, `reject` | The caller that keeps the draft | `edit` names the field and format to edit (`spec.markdown` as markdown; `spec` as YAML for a Triage). `reject` discards the draft. factory executes neither; from the CLI, editing is editing the file before `apply -f`, and rejecting is not applying. |

The registry also records which kinds each verb accepts: for example, `label` is a Triage verb, and `comment` refuses a PR target where the kind does.

**Who decides what.** The document is written next to an agent that read untrusted issue text, so it can narrow what is offered, but never widen it:

| Layer | Decides | Example |
|---|---|---|
| Registry (factory code) | What a verb does, and which kinds accept it | `comment` posts once with the marker |
| Recipe, copied into the document | Which of those verbs this result offers | A plan offers `run: fix`; an audit-only plan recipe might not |
| Caller, at read time | Which offered verbs are available now | Already posted: no `comment`. The viewer can't write to the repo: no `run`. The sandbox is busy: `run` is disabled. |

A UI shows the intersection. A verb it doesn't know is hidden, as the runner ignores a kind it doesn't know.

**Rules:**
- **Validated twice.** `recipe` validation rejects a recipe whose actions name an unknown verb, or a verb its kind doesn't accept. `apply --action` refuses a verb the document doesn't offer, or one the registry doesn't accept for its kind.
- **Defaults.** A document without `actions:` (from an older runner, or written by hand) gets its kind's defaults from the registry: Triage `edit, label, comment, reject`; Plan `edit, comment, run fix, reject`; every other kind its own (`actions.go`).
- **`factory apply -f` without `--action`** runs the document's apply-class actions, which is today's behaviour: a Triage still gets labels and a comment.
- **Agent-filled parameters are later.** An agent may eventually fill in a declared verb's parameters, for example `close-duplicate: {of: 123}`. It may never add a verb the recipe didn't declare; the runner enforces that when it writes `task-output.yaml`.

**Extensible verbs (follow-up, not built).** A verb is, at bottom, a REST call against the target: which endpoint to call, with which parameters. Rather than adding Go code for each new verb, the registry accepts verb definitions of that shape:

```yaml
# A verb definition: in factory's config, or a recipe's verbs:. Never in a task output.
verbs:
  close-duplicate:
    class: apply
    kinds: [Triage]
    label: Close as duplicate
    params:
      of: {type: integer, required: true}    # from the action, or filled by the agent
    auth: github                             # the caller's GitHub token
    calls:
      - method: POST
        path: /repos/{{ .Target.Owner }}/{{ .Target.Repo }}/issues/{{ .Target.Number }}/comments
        body: {body: "Duplicate of #{{ .Params.of }}"}
        idempotency: marker                  # skip if the marker comment exists
      - method: PATCH
        path: /repos/{{ .Target.Owner }}/{{ .Target.Repo }}/issues/{{ .Target.Number }}
        body: {state: closed, state_reason: duplicate}
```

- **Where definitions live.** In config the operator controls (factory's config; a board's verb set for repo-agent), or in a recipe, which is as trusted as whoever runs it. Never in the task output, which is written next to an agent that read untrusted text.
- **What a template may read.** The document's `target` (owner, repo, number, URL), its `spec` fields, and the action's typed `params`. Values are escaped for where they go: path segments are path-escaped, and bodies are built as JSON, never by string concatenation.
- **Where calls may go.** `auth: github` sends the caller's token only to the GitHub API host, and `path` is relative to it. A verb that calls another service names a host the operator has allowed and a credential of its own; the GitHub token never leaves for another host.
- **Parameters are typed and validated** before any call: the type, `required`, and an optional `enum` or pattern. A document or click that supplies a parameter the definition doesn't declare is refused.
- **Idempotency is declared**, for example `marker` (a hidden comment marker, as part 4) or `natural` (the call is idempotent itself, as adding labels is). A verb without either is offered only for explicit clicks, never by `apply -f` without `--action`.
- **Dry run** prints each resolved call, method, path and body, without sending it.
- **Built-in verbs stay Go code** where they need logic a template can't express (finding an existing marker comment, refusing a PR target), but are described by the same definition shape, so callers render built-in and defined verbs alike.

### Addressing: one sandbox per issue

An issue's triage, plan, fix and recipes all run in one sandbox.

Other targets have their own: a PR you opened shares its fix sandbox (`fix-<repo>-<n>`), a review of someone else's PR runs in `review-<repo>-<n>`, a run in `run-<repo>-<run>`, a chore in its agent's sandbox, a workflow in `wf-issue-<n>`, and a repository session in one of its own.

- **Finding it.** factory labels the sandbox `factory.gemini.google.com/repo` and `/issue`, and callers find it by those labels rather than by name.
- **State.** A side task records its state in `sandbox.gemini.google.com/<type>-task-state`, for example `recipe-triage-task-state`. It never touches `last-task-*`, which stays the plan's or fix's. A recipe with `task-type:`, such as plan, is the main task and records its state in `last-task-*`.
- **One at a time.** A sandbox with a pending or running task refuses another, because two agents in one checkout would get in each other's way.

---

## How callers run it

| Mode | Command | Ctrl-C / caller dies | Rerun |
|---|---|---|---|
| Foreground | `factory recipe triage --url U` | Aborts the task (`--abort-on-cancel`, the default) | New task; with `--run-name`, the same task |
| Detached | `… --detached`, later `sandbox task status`, then `output` | Nothing to interrupt | Read by `--run-name`, or rerun with it |
| Wait and apply | `… --apply [--dry-run]` | Stops waiting; the task keeps running | Picks up the newest run of this recipe and URL: waits if it's running, applies if it exited 0 and isn't yet applied (`task-output.applied`) |
| Program (repo-agent, the overseer) | `… --run-name NAME --abort-on-cancel=false`, then `sandbox task output --run-name NAME` | The task survives; a restarted caller reruns under the recorded run name and finds it (#1741, #1924) | Same run name finds the same task |

**Run names** are chosen by the caller and opaque to factory. They contain identifiers only, because anyone in the sandbox can read them. They are recorded in the task's `task.json` (`run_name`). The task directory keeps its generated, time-sorted name, because a run name may contain `/`.

**A run name is one run's, so launching with one is idempotent.** `factory recipe … --run-name NAME` looks for a task recorded under NAME before starting anything:

| Task under NAME | Without `--apply` | With `--apply` |
|---|---|---|
| None | Start one | Start one, wait, apply |
| Pending or running | Follow it (`--detached`: print how to) | Wait for it, apply |
| Exited 0 | Print its outputs | Apply, unless already applied |
| Failed | Error: retry under a new name | Error: retry under a new name |
| Another recipe or URL | Error: the name is taken | Error: the name is taken |

A run name takes precedence over `--apply`'s "newest run of this recipe and URL" rule. repo-agent uses `request/<Request UID>` for a click (one task per click) and `auto/<board>/<issue>/<launch time>` for auto-triage, one per attempt, so a failed run is retried rather than returned.

---

## Worked example: triage

| Step | PRs | What changed |
|---|---|---|
| Recipe model | #1707–#1710 | `triage.yaml` replaces `triage_issue.sh` with steps. `recipe run`, `outputs:`, and the default branch checked out from upstream. |
| Spool and task tools | #1714–#1716 | The daemon claims spooled tasks. `sandbox task list/attach/logs/status/output`. |
| Task output and apply | #1717, #1718 | `task-output.yaml` (kind Triage), `factory apply`, and `factory recipe triage`. |
| One sandbox per issue | #1719 | Triage runs in the issue's sandbox, found by label, with its own `<type>-task-state`. Repeatable `--instruction`. |
| Wait, apply, resume | #1720 | `recipe … --apply`, which picks up after an interruption. |
| repo-agent | #1721 | Runs `recipe triage --run-name` and reads the result by run name instead of from stdout banners. |
| Idempotent launch | #1725 | A rerun with the same run name follows or returns that task instead of starting another. |
| Removal | #1722, #1723 | `factory triage`, its script and prompt, and repo-agent's support for old `triage-*` sandboxes and old annotations are gone. |

---

## Adding a new kind

1. **Write the recipe.** Its steps must produce one file, declared as `task-output: {kind: X, from: x-output.yaml}`. Tell the agent in `context:` not to write to GitHub.
2. **Add the kind to `pkg/taskoutput`.**
   - A parser for the agent's raw output.
   - A typed spec.
   - `apply` logic. Make it idempotent with a marker, or with a natural key such as the commit SHA.
   - The kind's verbs and default actions in the registry (part 5); declare the recipe's actions in its `task-output:`.
3. **Pin the target to what the task saw.** For example, add `target.commit` for a Review, so that applying a stale review to newer code is refused or flagged.
4. **Update callers.** Start the task with a run name and read the output by that name. Leave publishing to `apply`, and never publish from inside the task.

Plan is built: `factory recipe plan` (`task-type: plan`) revises the plan it finds in the sandbox, and fix takes it as its `plan` input. repo-agent runs it (#1728), and `factory plan`, its script and prompt are gone.

Since built: Review (#1767, a pending review at the PR's head), Change (#1771; fix's PR and replies, which took the place of the planned PullRequest kind), Notes (#1753), Summary (#1793), FanOut. repo-agent's drafts are the documents themselves, one stored output per run, applied through the same applier (#1786–#1788).

---

## Building actions

Factory first, then repo-agent. The factory phase stands alone: `apply --action` is useful from the CLI. repo-agent then only consumes factory's commands and documents, so no dependency points from factory to repo-agent.

**Phase 1: factory.** Built.
1. Add `Action {verb, field, format, run, label}` to `taskoutput.Decl` and `Document`, the verb registry, and validation of a recipe's actions.
2. Have the runner copy `actions` into `task-output.yaml`; client-side wrapping copies them from the client's recipe. A document without actions gets the kind's defaults.
3. Add `factory apply --action <verb>` with the apply and follow-up verbs. Split Triage's apply into `label` and `comment`. Plain `apply -f` stays as it is.
4. Declare actions in `triage.yaml` and `plan.yaml`, and print them in `sandbox task output`.

**Phase 2: repo-agent** (#1734–#1737). Reworked since by the recipe-driven board: each run's output is stored whole with one applied stamp per run (#1786), an apply Request names `{sandbox, run, action}` for any kind (#1787, #1788), and the per-kind `triageActions`/`planActions` and stamps below gave way to that.
1. **Built.** Keep the task output document next to the draft: the harvest stores it without its spec (`board.gemini.google.com/triage-output`, `…/plan-output`), since the draft is the spec and edits change the draft. A draft stored before documents were kept, or a document that declares no actions, offers the kind's defaults. `apply` (step 3) reassembles the document from the two.
2. **Built.** Return `triageActions` and `planActions: [{verb, run, label, field, format, enabled, reason}]` on each issue row (a row can carry both drafts): the document's actions the board executes, with what the board's state says of each (labels added, posted, being revised, a task running).
3. One endpoint, `POST /board/:board/issues/:id/actions/:verb` with `{kind, run, text}`. **Built:** it refuses an action that is not offered (400) or not enabled (409), and runs the handler the board's buttons already call; plan `comment` is new and marks its comment as `factory apply` does, so neither posts it twice. **Built, then:** `label` and `comment` file an `apply` Request (`{kind, action}`; 202), which the controller executes with `factory apply -f <doc> --action <verb>` and the clicker's token: the document is reassembled from the stored one and the draft as it is at that moment, so an edit made before the click is what gets written (a draft from before documents were kept gets a fresh one, whose source task is named for the draft so that factory's comment dedup holds). Success stamps the sandbox (`triage-labeled-at`, `triage-published-at`, `plan-commented-at`). While the write stands the action reads `posting`; a failed one carries its error and stays clickable. The review-api image does not carry the factory binary, which is why this runs in the controller. `run:fix` stays the board's fix Request: `factory apply --action run:fix` would start the fix outside the board's launcher (limits, executor, sandbox resume).
4. **Built.** The UI renders buttons and the editor from `actions`, replacing the hard-coded triage and plan controls: the document's label (or the verb's default), disabled with the reason when the board's state or the viewer's access rules it out. Access is per action, not the board's role: `label` needs triage access on the repo (else disabled, "needs triage access on the repo"), while `comment` needs none, since anyone may comment on a public issue. The feed is cached per board, so the API applies this to the viewer's copy as it serves the feed, and the action endpoint holds to it (409). Board-only steps that are not about the result, such as plan feedback (a rerun with `--feedback`), stay board verbs.
5. **Built.** The board's own GitHub writes for triage and plan are gone (`publish-triage`, its label and comment calls, the plan comment): every write to an issue a task output makes is `factory apply`'s.

**Phase 3: extensible verbs (follow-up, not built).**
1. In factory: the verb definition schema, loading definitions from config and from a recipe's `verbs:`, the template and parameter validation, the host and credential rules, and `apply --action` executing defined verbs (with `--dry-run` printing the resolved calls).
2. Describe the built-in verbs in the same shape, so `sandbox task output` and callers list every verb the same way.
3. In repo-agent: a board's verb set (which defined verbs its documents may offer), and the work item's `actions` carrying each verb's label and parameters, so the UI can prompt for a parameter such as `of`.

---

## Pitfalls & Mitigations

| Pitfall | Mitigation |
|---|---|
| **Image skew.** A reused sandbox keeps the image it was created with. An image without `factory recipe exec`, or with an older recipe schema, fails the task. | Decided: recreate the sandbox. There is no fallback to old task scripts, and recipes are not stripped down for old runners. The envd fallback is gone too (#1929). |
| **The applied marker is best-effort.** `task-output.applied` is written after apply. If writing it fails, a rerun applies again. | Apply is idempotent through the comment marker and label semantics, so applying twice is harmless. |
| **Agent output is untrusted.** | Apply acts only on the parsed fields of a known kind, against the document's `target`, using the caller's token. A dry run shows exactly what would be written. |
| **Actions in an untrusted document.** An agent, or an injected issue, could try to offer a destructive action. | Actions name verbs from the registry and carry no code. A document can only narrow what its recipe declares, `apply --action` re-checks the verb against the kind, and the caller still decides what is available. |
| **Defined verbs make REST calls.** A definition, or values interpolated into it, could reach an unintended endpoint or leak the token. | Definitions come only from operator config or a recipe, never a task output. Values are escaped and typed. The GitHub token goes only to the GitHub API host; other hosts need the operator's allowance and their own credential. |
| **Two tasks in one sandbox.** | The busy check refuses to start a second one. Side-task state annotations keep each task's status separate. |
| **"Newest" is ambiguous** when several runs exist. | Programs use `--run-name`. "Newest run of this recipe and URL" is only the human `--apply` resume rule. |

---

## Non-goals

- ~~No change to overseer or `factory watch`.~~ Dropped: the overseer migrated to recipes (#1873–#1884); its rules engine names the recipe each task runs ([watch-rules.md](watch-rules.md)).
- **No caller-chosen task IDs.** Task IDs stay generated and timestamped; the run name is the caller's handle, and it makes launching idempotent.
- **No GitHub writes from tasks.** Git push from the sandbox remains the only exception; PRs are opened by `open-pr`. Agent and workflow chores keep the engine's token on purpose (`credentials: full`).
