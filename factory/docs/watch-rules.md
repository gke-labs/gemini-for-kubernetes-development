# Watch rules guide

The overseer's watch (`factory watch`) decides what to work on: which issue to
fix, which PR needs its comments answered, its CI fixed, a rebase, a review,
or handing to a human. The watch rules write those decisions down as data:
one YAML file per rule, each a condition on an item and the action taken on
it.

This guide is the reference for a rule file: every field, what it means, and
how a rule is evaluated. Why the watch is moving to rules, and the plan for
getting there without changing what it does, is in
[design/watch-rules.md](../design/watch-rules.md).

> **Status.** The rules engine decides every rule; the scanners list the
> items, read their facts and carry out what the engine decides. The
> overseer's only say is turning rules off (`spec.rules.disabled`).

---

## Where rules live

| source | where | what it can do |
|---|---|---|
| factory | `factory/pkg/watch/rules/<name>.yaml`, embedded in the binary | the prebaked rules: today's watch, out of the box |
| a repository | `.agents/watch/<name>.yaml`, read once when the watch starts, at the Overseer's `spec.repoRecipe.gitCommit`, when its `spec.repoRecipe.mode` is replace or augment (`factory watch rules --dir` lays a checkout's over factory's for listing, explain and replay) | replace a factory rule of the same name, turn one on or off, or add a rule of a new name (augment: new names only), whose recipe may be the repository's own |
| the overseer | the Overseer's `spec.rules.disabled` | the operator's emergency switch: turn rules off |

A rule's file is named after it: `fix.yaml` holds the rule named `fix`.

List the rules, with a checkout's `.agents/watch/` laid over factory's:

```sh
factory watch rules                 # table: NAME ON ORDER RUN AS POLICY SOURCE ENABLED
factory watch rules -o yaml         # every rule, whole
factory watch rules --dir .         # with this checkout's .agents/watch/ laid over
factory watch rules --flow          # how the PR rules are applied, top to bottom (or: --flow issue)
factory watch rules explain <URL>   # one PR or issue through the rules, rule by rule
factory watch rules decide -f <dir> # items written by hand (scenarios) through the rules
```

---

## Anatomy of a rule

`fix.yaml`, annotated:

```yaml
name: fix                    # unique; names the file
description: Fix an issue the overseer is pointed at and open the PR
on: issue                    # the kind of item the rule looks at
order: 20                    # its place among the issue rules; a recipe rule takes the item
when:                        # the condition: every predicate set must hold
  any-of:                    #   pointed at by one of these:
    - labels: {any: ["{{trigger}}"]}               # the trigger label,
      author: [pool, owner, member, collaborator]  #   on a trusted author's issue
    - assignee: pool                               # a pool assignee, likewise
      author: [pool, owner, member, collaborator]
    - opened-by: watcher                           # or the watcher's own issue
  fanout: false              #   not a fan-out's parent (the fan-out controller's)
  graph: false               #   not an issue graph's parent (the graph controller's)
  linked-pr: none            #   no open PR says it closes it
  connected-pr: none         #   nor is one linked to it (its timeline, read only if needed)
  workflow: none             #   its body names no workflow (the workflow rule's)
run:                         # the action
  recipe: fix                #   run the fix recipe in the issue's sandbox
  apply: open-pr             #   and apply its result with open-pr when it ends
  inputs:
    draft: "false"
    labels: "{{pr-labels}}"  #   the trigger, the configuration's labels and the issue's
policy:
  dedupe: update             # once per change: not again until the issue changes after a fix that succeeded
  cooldown: {success: 10m, failure: 20m}   # how long after a run, by its outcome
  phase: 3                   # its tasks' order in the queue, after the priority label
```

Read aloud: *for an issue the overseer tracks (see [Which items a rule
sees](#which-items-a-rule-sees)), labelled or assigned on a trusted author's
issue, or the watcher's own; not held back by a fan-out; with no open
PR; naming no workflow; and changed since the last fix that succeeded - once
the last fix is 10 minutes old (20 after a failure), queue the fix recipe (a coder
bot runs it) and open the PR with the issue's labels when it ends.*

A queued task is checked again just before it starts, and dropped (not
counted as an attempt) if the item closed or was stopped, or the facts it
was decided on moved: a PR's head for ci, conflict and review, a PR
linked to the issue for fix. A rule does not say which; see
[Before a task starts](#before-a-task-starts).

---

## Top-level fields

| field | values | meaning |
|---|---|---|
| `name` | string | Unique in the set; the file is `<name>.yaml`. |
| `description` | string | What the rule is for, in a line. |
| `on` | `issue`, `pr` | The kind of item. Scheduled chores and the linked-issue nudge are not rules (below). |
| `enabled` | `true`, `false`; unset is on | A rule shipped off says `enabled: false`. See [Turning rules on and off](#turning-rules-on-and-off). |
| `order` | a number above 0 | The rule's place among the rules on its kind of item, lower first. A rule without one goes after those with one; a rule that takes the item needs one, and no two rules on a kind share one. See [Order](#order). |
| `exclusive` | `true`, `false`; unset: a recipe rule `true`, GitHub writes `false` | Whether the rule takes the item: of the rules that do, only the first that holds is decided. See [Order](#order). |
| `when` | predicates | The condition. See [`when`](#when-the-predicates). |
| `run` | a recipe, or GitHub writes | The action. See [`run`](#run-the-action). |
| `policy` | see below | Dedupe, cooldown, give-up, ordering and a scan's pace. See [`policy`](#policy). |
| `scan` | `{order: oldest}` or `{order: newest}` | The rule lists its own issues and hands them on at its pace: by their `priority/<level>` label, then oldest (or newest) first. See [A scan: a backlog at a pace](#a-scan-a-backlog-at-a-pace). |

---

## Which items a rule sees

The watch tracks these open items:

| tracked because | items |
|---|---|
| labelled | open issues and PRs with the trigger label (`overseer`, or the overseer's own) |
| assigned | open issues and PRs assigned to a bot of the pool |
| opened by the watcher | open issues the watcher's own login opened (a workflow's, a chore's, a fan-out's children) |
| labelled for a rule | open issues and PRs with a label a rule on them requires that is in the overseer's own namespace (`overseer/...`, `<trigger>/...`), for the rules nothing above reaches |

A rule sees every tracked item of its `on` kind, and `when` narrows that:
`labels`, `assignee`, `author`, `opened-by`, in `any-of` if need be.

The last row is how a rule reaches an issue or a PR someone outside the pool opened:
a rule that does not say `author: pool` or `assignee: pool`, nor requires
the trigger label, is listed by the namespaced labels in its `labels.all`
and `labels.any` (placeholders filled, `*/x` in each prefix), all of them in
one query (an OR) per full listing. Only the overseer's own labels count,
and never `*/stop` or `*/ready-for-human`, so a label like `bug` widens
nothing and mislabelling cannot make the watch list arbitrary items. A
rule nothing reaches gets a warning when the watch starts. For example,
`.agents/watch/adopt.yaml`:

```yaml
name: adopt
on: pr
order: 8
when:
  author: [owner, member, collaborator, external]   # anyone but the pool
  labels: {any: ["{{trigger}}/adopt"]}   # listed by overseer/adopt
run: {recipe: adopt, apply: open-pr, inputs: {strategy: reuse}}
policy: {dedupe: head}
```

A PR whose author no rule admits (with factory's rules alone, anyone
outside the pool) is left there: nothing more of it is read.

An issue a rule's task is queued for gets the trigger label, so that an
issue the watcher was pointed at by assignment is tracked like a labelled
one - unless the rule is reached by a label of its own, like
`.agents/watch/triage.yaml`'s `overseer/triage`: the trigger label would
point every other rule (fix) at the issue too.

---

## `when`: the predicates

Every predicate set must hold. A predicate left out is not checked.

### Any item

| predicate | values | holds when |
|---|---|---|
| `labels` | `{any: [...], all: [...], none: [...]}` | the item has any of `any`, all of `all` and none of `none`. `{{trigger}}` is the trigger label; `*/name` is `name` under any of the overseer's prefixes (`overseer/review`, `kcc/review`). Case-insensitive. |
| `assignee` | `pool`, `not-pool`, `none` | a bot of the pool is assigned; none is; nobody is |
| `author` | one or a list of `pool`, `owner`, `member`, `collaborator`, `external` | the kind of author that opened it (below). Factory's PR rules say `pool`: they push to the PR's branch |
| `last-run` | `failed` | the rule's last run on the item failed; on a PR, on its current head |
| `any-of` | a list of predicate sets | at least one set holds (see [`any-of`](#any-of)) |

Each author is one kind, the first that applies:

| kind | who |
|---|---|
| `pool` | a bot of the overseer's pool |
| `owner` | GitHub's `author_association` is `OWNER` |
| `member` | `MEMBER` (a member of the repository's organization), or a login the overseer trusts: its `allowlistedUsers`, `allowlistedBots` and reviewers |
| `collaborator` | `COLLABORATOR` (invited to the repository) |
| `external` | anyone else: `CONTRIBUTOR`, `FIRST_TIME_CONTRIBUTOR`, `NONE`... |

GitHub reports an organization member whose membership is private as a
contributor to a token that cannot see it: list such a login in
`allowlistedUsers` and it is a member. `author: [owner, member,
collaborator, external]` is anyone but the pool; `author: external` an
outside contributor alone.

`when` is about the item: what it is and what has happened to it. How
often the overseer acts on it, and when it stops trying, is `policy`'s
(dedupe, cooldown, give-up). A predicate about the overseer's own runs is
in `when` only when it is a reason to run (`last-run: failed`), never a
limit. There is no `stopped` or `merge-queue`: a stopped item and a PR in
the merge queue get nothing from any rule.

### Issues

| predicate | values | holds when |
|---|---|---|
| `linked-pr` | `none`, `open` | no open PR closes the issue; one does (a closing reference such as "Fixes #N", from the PR listing the scan already has) |
| `connected-pr` | `none`, `open` | no open PR is linked to the issue, by a closing reference or GitHub's sidebar link; one is. Read from the issue's timeline, one call per issue, so only when a rule that could otherwise step asks for it |
| `workflow` | `none`, `any`, `missing` | the issue's body names no workflow definition; it names one it can load; it names one that cannot be loaded (missing, or not a workflow it can run) |
| `opened-by` | `watcher`, `bot`, `human` | `watcher`: the watcher's own login opened it. `bot`: a bot did - the watcher, one of the pool, a GitHub App (`renovate[bot]`), or a login ending `-bot` or `-robot`, whatever its standing in the repository. `human`: anyone else, a person |
| `fanout` | `true`, `false` | it is a fan-out's parent (the fanout label): the fan-out controller's, never fixed itself. A child is an ordinary issue, created when it is to be worked on |
| `graph` | `true`, `false` | it is an issue graph's parent (the graph label): the graph controller's, never fixed itself. A child is an ordinary issue, created when its step is ready ([issue graphs](../design/issue-graph.md)) |
| `questions` | `none`, `open`, `answered` | the issue's own description still asks: its `## Questions` section has a question with no box ticked (open), or not (none); `answered` is narrower than `none` - the section asks at least one question and every one is ticked, so an issue that never asked is not answered. From the issue's body, no read of its own. The prebaked `fix` says `none`: an issue waits on its questions, then is fixed |
| `plan` | `none`, `pr`, `graph`, `asking`, `replanning` | the shape of the issue's plan: its plan comment (key `plan`, the plan recipe's) by a pool bot or a maintainer - none; one without a Breakdown (one PR); one with a `yaml graph` block (an issue graph, [plans](../design/issue-graph-plans.md)); one still asking - its `## Questions` section has a question with no box ticked - is `asking`, whatever else it holds; one whose questions are all ticked but still carries the section (the plan is being rewritten with the answers) is `replanning`. Read from the issue's comments, so only when a rule that could otherwise step asks for it. A graph-labelled issue whose plan has a Breakdown is started from its plan |

### Pull requests

| predicate | values | holds when |
|---|---|---|
| `checks` | `failing`, `pending`, `green` | its head's checks |
| `mergeable` | `true`, `false` | GitHub says it merges (unknown while GitHub computes it: neither) |
| `draft` | `true`, `false` | it is a draft |
| `feedback` | `new-trusted`, `none` | a trusted human's feedback is waiting for an answer; none is |
| `closes` | `{labels: {any, all, none}}` | the labels of the issues it closes, between them, match |
| `reviewed-at-head` | `true`, `false` | the automated reviewer reviewed its head |
| `changes-requested` | `true`, `false` | that review asked for changes |
| `approved` | `true`, `false` | it is approved (or LGTM'd) |
| `inactive-for` | a duration, or `{{pr-inactivity-timeout}}` | no trusted human has acted on it for that long (the overseer's `prInactivityTimeout`; 0 is never) |

### Chores and the nudge are not rules

- **Scheduled chores:** the chore scheduler runs an `.agents/<name>.md`
  whose `schedule:` is due, as the `agent` recipe. The Overseer's
  `chores.mode` (enabled, disabled, dryrun) switches them.
- **The linked-issue nudge:** when the sandbox GC confirms an issue closed,
  a workflow on an open issue that links it takes its next step at once,
  inside the `workflow` rule's cooldown. The step is a workflow task: just
  before it starts it is held to the gates, and turning the `workflow`
  rule off drops it.

### `any-of`

`any-of` holds when one of its sets does, besides every other predicate:

```yaml
when:
  author: pool
  any-of:
    - feedback: new-trusted        # new trusted feedback,
    - last-run: failed             # or the last run on this head failed
```

A set may hold several predicates, all of which must hold for it:

```yaml
  any-of:
    - reviewed-at-head: true
      changes-requested: false
    - labels: {none: ["*/review"]}
      closes: {labels: {none: ["*/review"]}}
```

It is one level deep (a set has no `any-of` of its own) and needs two sets
or more.

---

## `run`: the action

A rule runs a recipe or makes GitHub writes, not both.

### A recipe

| field | meaning |
|---|---|
| `recipe` | a built-in recipe (`fix`, `workflow`, `agent`, `care-comments`, `care-rebase`, `care-ci`, `review`, ...), a repository's own (`.agents/recipes`), or, on a PR rule, `{{graph-assess-recipe}}` |
| `apply` | the action its task output is applied with when the run ends (`open-pr`, `post-replies`, `submit-review`); none leaves the output for a person |
| `inputs` | the recipe's inputs, by name; values may use `{{trigger}}`, on issues `{{pr-labels}}`, and on PRs `{{review-instructions}}` |
| `acknowledge` | PRs: `feedback` marks the feedback the task answers as seen (👀) when it starts, and resolved (👍) or failed (😕) when it ends (the prebaked comments) |
| `on-start`, `on-success`, `on-failure`, `on-end` | the [lifecycle hooks](#lifecycle-hooks): writes the watcher makes when the task starts, completes, fails, and ends either way |

`acknowledge` and the hooks are read from the rule again just before the
task starts, so a task queued earlier does
what the rule says now. The task is queued and runs in the item's sandbox. A rule does not say
which bot runs it: that is the recipe's and the overseer's (see [Who runs
it](#who-runs-it)).

### Lifecycle hooks

A recipe rule may say what the watcher writes on the item at points of
its task's life, with the vocabulary of [GitHub writes](#github-writes)
(`label`, `unlabel`, `assign`, `unassign`, `comment`):

| hook | when |
|---|---|
| `on-start` | the task starts; `{{bot}}` in `assign`/`unassign` is the bot it runs as - `assign: "{{bot}}"` with `unassign: "{{watcher}}"` claims the item (the prebaked fix and workflow); a `comment` here is the start comment (the prebaked fix, ci, comments, conflict, review) |
| `on-success` | the task completed: its steps passed, its result was read and its `apply` worked |
| `on-failure` | the task failed: a step, its result (missing, empty or unreadable) or its apply; the only hook that may `stop` the item, which also drops its queued tasks |
| `on-end` | the task ended either way, after `on-success` or `on-failure` |

The watcher writes them with its own token: it may label and assign where
the bot a task runs as may only comment and open its own PR. A task
dropped before it starts runs none; one a restart interrupts ends when it
really does.

A rule whose trigger is a label it takes off when it is done is a **command**:
apply the label to run it, apply it again to run it again - no new commit,
no policy to wait out, and the label tells everyone whether it is pending
(there) or done (gone). For example, adopting someone else's PR:

```yaml
name: adopt
on: pr
order: 8
when:
  author: [owner, member, collaborator, external]
  labels: {any: ["{{trigger}}/adopt"]}
run:
  recipe: adopt
  apply: open-pr
  inputs: {strategy: reuse, draft: "false", labels: "{{trigger}}"}
  on-start: {label: ["{{trigger}}/adopting"]}
  on-failure: {comment: "Adopting this PR failed; label it again to retry."}
  on-end: {unlabel: ["{{trigger}}/adopt", "{{trigger}}/adopting"]}   # used up, whatever happened
```

Taking the command label off on `on-end` makes every run one try: a failure
waits for someone to apply the label again. Taking it off on `on-success`
only retries a failure at the next scan instead - then bound it with a
`give-up` policy.

### Who runs it

The bot a task runs as follows from what it runs, not from the rule: the
recipe says, `as:`.

| recipe `as` | who |
|---|---|
| `author` | the PR's own bot: the pool bot assigned to it, else its author (its branch is in that bot's fork). The care recipes |
| `coder`, `agent`, `reviewer` | a bot of that pool of factory's roles (an overseer's `spec.roles`): the one pinned to the item's sandbox, then a pool bot assigned to it, else any; `agent` falls back to coder when there is no agent pool. fix and the other issue recipes coder, review reviewer, workflow agent |

A repository's recipe must say it, and may say only `author` or `coder`
(any in replace mode). A task with no recipe (a scheduled chore) runs as
its type's role. GitHub writes are always the watcher's own.

### GitHub writes

Made by the watcher, and only what changes something: a label the item
already has is not added again, and a write rule whose writes would change
nothing does not fire.

| field | values |
|---|---|
| `label`, `unlabel` | label names; `{{trigger}}`; `*/name` (added in the overseer's own spelling, removed in either); on a PR `{{closing-issue-labels}}` (the closing issues' labels, but ready-for-human) |
| `assign`, `unassign` | a login; `{{watcher}}`; `{{pool}}` (the pool's bots assigned to it); on a PR `{{closing-issue-assignees}}` (the closing issues' human assignees) |
| `comment` | a comment to post |
| `stop` | `{comment: ...}`: the stop label, and the comment saying why |
| `drop` | `true`: drop the item's queued tasks |

### Placeholders

Placeholders are a closed set, checked where they are used: a name the
engine does not fill in there is an error when the rule loads.

| placeholder | where | is |
|---|---|---|
| `{{trigger}}` | labels, inputs | the trigger label |
| `{{closing-issue-labels}}` | PR label writes | the labels of the issues the PR closes, but ready-for-human |
| `{{closing-issue-assignees}}` | PR assign | the human assignees of the issues the PR closes |
| `{{pool}}` | assign, unassign | the pool's bots assigned to the item |
| `{{watcher}}` | assign, unassign | the watcher's own login |
| `{{pr-labels}}` | issue recipe inputs | the trigger, the configuration's additional labels and the issue's labels (what `--pr-labels` resolves) |
| `{{review-instructions}}` | PR recipe inputs, whole | the review instructions in the PR's body, else in the issues it closes (a `Review instructions` heading), given to the recipe as its `--instruction` flags; the prebaked review asks for them |
| `{{pr-inactivity-timeout}}` | a duration | the overseer's `prInactivityTimeout` |
| `{{graph-assess-recipe}}` | a PR rule's `run.recipe`, whole | the recipe an issue graph asked to assess the PR with at its head: the request in the watcher's own `graph-assess` keyed comment on the PR ([issue graphs v1alpha2](../design/issue-graph-v1alpha2.md) §5.2); none asked, the rule holds. The request's inputs (the step's `assess.inputs`) are given to the recipe over the rule's `run.inputs`. The prebaked `graph-assess` runs it |
| `{{workflow-cooldown}}` | a duration | the cooldown the workflow definition declares (10m when it sets none); as a success cooldown, plus up to a fifth more, by item and last run, so a batch of workflows does not step again as one |

---

## `policy`

| field | values | meaning |
|---|---|---|
| `dedupe` | `head`, `update` | Every rule decides nothing while its task for the item is queued or running; `dedupe` narrows that. `head`: once per PR head. `update`: once per change to the item, not again until it is updated after the run. A failed run does not count, so it retries after its cooldown. |
| `cooldown` | see below | how long after its last run the rule waits before it runs on the item again |
| `give-up` | see below | when the rule stops trying and stops the item |
| `phase` | a number | its tasks' order in the queue, after the priority label: lower first |
| `revisit` | `every-scan` | look at the item again every scan once the rule is decided, rather than skipping it until it changes: what the rule waits on need not change the item (the prebaked conflict: resolving it upstream does not touch the PR) |
| `pace` | `{in-flight: N, per-day: M}` | a scan rule's alone: how many issues it hands on. See [A scan](#a-scan-a-backlog-at-a-pace). |

### `cooldown`

```yaml
cooldown:
  success: 2h                     # after a run that succeeded
  failure: 20m                    # after one that failed (unset: none)
  reset-on: [head]                # a PR's new head ends the wait
  skip-when: {assignee: pool}     # no wait for a PR assigned to the pool explicitly
```

A duration is Go's (`10m`, `2h`), at least `1m`, or a named one
(`{{workflow-cooldown}}`). `skip-when` says `assignee`, and only that.

### `give-up`

```yaml
give-up:
  attempts: 3                     # 1-10
  since: [head, human, pause]     # counted since the latest of these
  failed: true                    # optional: count only the runs that failed (comments: new feedback is always answered)
  comment: Pausing after 3 attempts to fix the failing checks.
  assign: "{{closing-issue-assignees}}"   # optional: assigned with the stop
```

`since` is one event or a list, and the count starts at the latest of them:

| event | when |
|---|---|
| `head` | the PR's head last changed |
| `human` | a trusted human last commented |
| `pause` | the watcher last put the item on hold (its comment attaching the stop label) |

When the rule's `when` holds but it has run `attempts` times since `since`,
it gives up instead of running: the stop label and the comment. The stop
label then keeps every rule off the item until a person takes it off; no
run happens while it is on, so a count since `pause` starts again from
zero.

`assign` is assigned with the give-up's stop, as `run.assign` is (the same
values). On a PR, `{{closing-issue-assignees}}` hands the paused PR to the
human assignees of the issues it closes, so it has a person to look at it:
the built-in `ci` and `comments` give-ups do, as `inactive` does with its
`run.stop` and `run.assign`. A give-up without `assign` assigns nobody.

### A scan: a backlog at a pace

A rule with `scan` works through a backlog: on each full listing (every
10 minutes) it lists open issues in its `order` and labels the first that
hold, as many as its `pace` leaves room for. The label hands each issue to
the rules that act on it, which pick it up by that label like an issue
labelled by hand. For example, KCC's untriaged issues, a few at a time,
handed to its `issue-triage` rule:

```yaml
# .agents/watch/issue-triage-backlog.yaml
name: issue-triage-backlog
on: issue
order: 7
scan: {order: oldest}
when:
  labels:
    none: [overseer/triaged, overseer/triage, workflow/greenfield, workflow/brownfield]
run:
  label: [overseer/triage]
policy:
  pace: {in-flight: 2, per-day: 12}
```

- **Pace.** `in-flight`: it labels only while fewer open issues carry its
  label than that - whoever labelled them, so issues labelled by hand
  count, and the backlog backs off while they wait. `per-day`: at most that
  many in any 24 hours, kept in a file beside the shared scan's snapshot
  (`scan_pace.json`), so a restart does not reset it. `per-day: 0` pauses
  it. Bounds: `in-flight` 1 to 50, `per-day` 0 to 500.
- **Only its scan decides it.** An issue another listing brings is not
  labelled by a scan rule, and an issue its scan brings is decided by that
  rule alone.
- **What it may say.** `on: issue`; in `when`, only what the listing
  carries (`labels`, `assignee`, `author`, `opened-by`, `fanout`, `graph`,
  `questions`);
  in `run`, only `label`, spelled out (no placeholders: the pace counts
  them). The stop label and `minNumber` hold as everywhere.
- **Order.** By the issue's `priority/<level>` label first - `critical`,
  `urgent`, `important`, `high`, `medium`, then an issue with no level,
  then `low` - and within a level by `order`: `oldest`, the
  lowest-numbered first, or `newest`, the most recently opened first. The levels rank as the task queue ranks them,
  except that an explicit `medium` goes ahead of no level, so labelling
  issues `priority/high` (or any level) is how a person puts them at the
  front of a backlog the rule works through anyway. With no priority
  labels it is plain oldest (or newest) first.
- **How far.** A sweep pages at most 2000 open issues - the oldest 2000,
  or by `newest` the newest - all of them before it decides any, so a
  high-priority issue anywhere in those 2000 goes first.

---

## Order

The rules on one kind of item are one list, walked in `order`. A rule
**takes the item** (`exclusive`; a recipe rule does unless it says
otherwise) or does not:

- of the rules that take the item, only the first that holds is decided,
  and none is while a task of the item is queued or running: one task at
  a time per item, in priority order;
- a rule that does not (label writes) decides on its own, and its label
  writes are what the rules after it see; one that writes the stop label
  ends the walk.

The prebaked PR rules, in order:

| order | rule | takes the item | does |
|---|---|---|---|
| 5 | `inherit-labels` | no | copies the closing issues' labels, so the rules after it see them |
| 7 | `inactive` | no | pauses an idle PR (the stop label ends the walk) |
| 10 | `comments` | yes | answers new trusted feedback |
| 20 | `conflict` | yes | rebases a PR that conflicts |
| 30 | `ci` | yes | fixes failing checks |
| 40 | `review` | yes | reviews a green PR that wants one |
| 50 | `ready` | yes (`exclusive: true`) | hands a ready PR to the humans |
| 60 | `ready-unreview` | yes (`exclusive: true`) | takes `*/review` off a PR already handed over |

On issues, `workflow-missing` (5) stops an issue whose workflow cannot be
loaded, which ends the walk; `workflow` (10) and `fix` (20) both take the item; their
predicates (`workflow: any` and `workflow: none`) keep them apart. The plan
flow's command labels come between: `plan` (14), then `implement` (16),
`implement-graph` (17), `implement-unplanned` (18) and `implement-not-ready` (19), kept apart by
`plan: none | asking | replanning | pr | graph`, after `plan-asking` (12) and `plan-answered` (13); `fix` leaves an issue being planned or planned
alone ([plans and issue graphs](plan-and-graph.md)). Like a PR, an issue gets
one task at a time: while its fix or a workflow step is queued or running,
neither rule decides (an edited body naming a workflow waits for the fix). `ready`
writes labels but takes the item: it must not hold beside a care rule, nor
while a task runs.

Some facts cost a GitHub call per issue: `connected-pr` (the timeline), `plan` (the comments),
and, for an issue naming a workflow, its definition (`workflow: any` and
`missing`) and its cooldown (`{{workflow-cooldown}}`). The scan reads
them only when a rule that would step on every other fact uses them, so a
rule of your own may use them as freely as factory's do. A fact that
cannot be read holds the issue for that pass.

A PR's facts are read in stages: the PR and its closing issues, then its
history (commits, comments, reviews), then its feedback and checks. After
each stage the scan carries out the writes of the rules decided so far:
the walk in `order`, up to the first rule a fact not read yet could
change. So a rule of writes runs where its `order` and its facts put it,
whatever its name:

- before `inactive` (order below 7) on labels, the author or the closing
  issues: right after the first stage - also on a PR whose task is queued
  or running, where the scan stops before the history;
- after the care rules: once everything is read, like `ready`.

A stop label written at any stage (`inactive`'s, or one inherited from a
closing issue) ends the pass: no later stage is read.

---

## How a decision is made

For one item, the engine (`rules.Set.Decide`) decides from facts already
gathered - it makes no GitHub calls:

1. **Gates on every rule.** An issue or PR with the stop label gets nothing,
   and neither does a PR in the merge queue.
2. **The rules that apply.** The enabled rules of the item's kind (the item
   is one the watch tracks).
3. **In order.** The rules are walked in `order`. A rule that takes the
   item is decided only if none before it was and no task of the item is
   active; any other rule decides on its own, and its label writes are what
   the rules after it see. A stop label written by one (`inactive`, or
   inherited from a closing issue) ends the decision.

A single rule decides:

- nothing while its own task for the item is queued or running;
- nothing unless `when` holds;
- to **give up**, when `give-up`'s count is reached;
- nothing while the head is already done (`dedupe: head`), the item has not
  changed since (`dedupe: update`), or the cooldown holds (unless `reset-on` or `skip-when` lifts it);
- otherwise to **run**: queue the recipe, or make the writes (if they change
  something).

---

## Before a task starts

A decision is made at scan time; the task may wait in the queue behind
the concurrency limits. Just before it starts, the dispatcher has the
engine decide the task's rule again, on the item's facts read then, as
if the task were not there (not queued, its own run not counted). It
drops the task if:

- a gate now holds: the item closed, has the stop label, or is in the
  merge queue;
- a PR task's head moved since it was decided;
- the rule no longer decides it: feedback answered or gone, checks green,
  an earlier rule now takes the item, a give-up due, a fix whose issue
  got a linked PR;
- the rule is disabled (`spec.rules.disabled`).

A drop is not an attempt and starts no cooldown; the next scan decides
again. The reason is in the log and in the rule's `lastDrop` on the queue
API. A workflow step the linked-issue nudge queued is held to the gates
alone (the nudge steps inside the workflow's cooldown). A comments task
acknowledges its feedback (👀) only when it starts, so the feedback is
still new at this check. A task already running when the watch restarts
is followed by its run name, never dropped.

A workflow step whose sandbox's pod does not start in time (a node still
scaling up) is dropped once it has started, not failed: no failure
cooldown, no on-failure writes, and its sandbox stays up for the pod; the
next scan queues it again.

---

## Turning rules on and off

A rule is on unless something turns it off. Each source overrides the one
before it:

1. **factory's file:** `enabled: false` ships a rule off (no prebaked rule
   does today). `inactive` ships on but holds only with a timeout above 0
   (`--pr-inactivity-timeout`).
2. **a repository's file** of the same name with nothing but its name and
   `enabled` turns factory's rule off - or on - keeping the rest of it:

   ```yaml
   # .agents/watch/review.yaml
   name: review
   enabled: false
   ```

   A repository's file that is a whole rule replaces factory's rule of that
   name, or adds a rule of a new name, which runs as a rule task
   (`task-pr-<n>-rule-<name>.yaml`, `task-issue-<n>-rule-<name>.yaml`): its
   recipe, factory's or one in the repository's `.agents/recipes`, or its
   writes. `--dir` shows what a checkout's files do.
3. **the overseer** (`spec.rules.disabled: [review]`): the operator's
   emergency switch, which only turns rules off: nothing decides a disabled
   rule, and its queued tasks are dropped before they start.

`factory watch rules --dir <checkout>` shows whose each rule is (SOURCE) and
whose its enabled is (`false (repo)`).

---

## Writing a rule

A repository rule that asks for a review of every green bot PR labelled
`needs-review`, once per head:

```yaml
# .agents/watch/review-on-label.yaml
name: review-on-label
description: Review a green bot PR labelled needs-review
on: pr
order: 45                    # after review (40), before ready (50)
when:
  author: pool
  labels: {all: [needs-review]}
  checks: green
  reviewed-at-head: false
run:
  recipe: review
  apply: submit-review
policy:
  dedupe: head
```

Rules are checked strictly when they load:

- an unknown field, a predicate of another kind of item (`checks` on an
  issue rule), or a value outside a predicate's (`checks: red`) is an error;
- `run` is a built-in recipe or GitHub writes, not both, and not neither;
- the floors: `give-up.attempts` at most 10, a cooldown
  at least 1m - a rule cannot loop on an item;
- a placeholder the engine does not fill in where it is used is an error;
- a rule that takes the item has an `order`; `order` and `exclusive` are
  only for rules on issues and PRs;
- in a set: unique names; no two rules on one kind share an `order`.

---

## Seeing how the rules apply

`factory watch rules --flow [pr|issue]` draws a kind's rules
in the order the engine walks them: the gates, then each rule with its
`when`, what holds it back (`held`: dedupe and cooldown), its give-up, and
what it does. `●` marks the rules that take the item.

`factory watch rules explain <PR or issue URL>` walks one item through the
rules and says, for each, what it decides or why not:

```
PR o/r#7  (facts the overseer's record of 2026-10-19T13:00:00Z)
facts   author ada-coder-bot · labels overseer · head abc1234 · checks failing · mergeable true · …

  5   inherit-labels  ⏸  held: its writes would change nothing
  7   inactive        ✗  inactive-for: '{{pr-inactivity-timeout}}' (has no inactivity timeout set)
 10 ● comments        ✗  any-of: [{feedback: new-trusted}, {last-run: failed}]
 20 ● conflict        ✗  mergeable: false (has mergeable true)
 30 ● ci              ✓  run care-ci → post-replies
 40 ● review          –  skipped: ci took the item

decides ci run
```

`✓` decided, `✗` a predicate of its `when` failed (with what the item has),
`⏸` its policy held it back, `–` skipped (off, a task active, an earlier
rule took the item). By default the facts are read live, as today's scanner
reads them, with a GitHub client that refuses every write and the
overseer's settings from the flags (`--pool`, `--watcher`, `--trigger`,
`--inactivity`); the run history behind cooldowns and give-ups is the
overseer's, so `--record decisions.jsonl` explains the overseer's own last
record of the item instead, history and settings included. `-o json` gives
the record and the explanation.

`factory watch rules decide -f <scenario.yaml or directory>` does the same
for items written by hand: no GitHub, just facts. A scenario is a YAML
document with the item's facts (the record's `item` fields, in any case),
optionally the overseer's side (`env: {trigger, pool, watcher, inactivity,
now}`) and what the rules should decide (`expect: [ready run]`, `[]` for
nothing); one that decides otherwise fails the command. With `--dir`, a
checkout's rules are decided with: try a rule change on the cases that
matter before anything runs it. `factory/pkg/watch/rules/scenarios/` is
the suite CI runs.

---

## The record, and replaying it

1. **Record.** With the Overseer's `spec.rulesRecord: true` (`factory watch
   --rules-record <file>`), the issue and PR scanners record every decision
   with the facts it was made on, in
   `/workspaces/.cache/factory-watch/decisions.jsonl` on the overseer's
   volume, rotated daily into `decisions-<date>.jsonl` and kept 30 days (at
   most 5 GiB). Recording reads what the scanners already fetched - no extra
   GitHub calls. A decision a gate outside the rules held back (a busy
   sandbox, one needing a person) is recorded as such. The watch's queue
   API serves a summary beside the queue (`rules`): each rule's runs,
   give-ups and tasks dropped at start (with the last reason), and how many
   recorded decisions the engine decides the same on again (`consistent`;
   one that does not was decided on facts other than those recorded),
   which the overseer's view shows.
2. **Replay** - the rules, or a change to them, on what was recorded:

   ```sh
   kubectl exec -n overseer-kcc overseer-kcc -- \
     cat /workspaces/.cache/factory-watch/decisions.jsonl > decisions.jsonl
   factory watch rules replay decisions.jsonl          # summary, by rule, first differences
   factory watch rules replay decisions.jsonl -o json  # every difference, with its record
   factory watch rules replay decisions.jsonl --dir .  # with a checkout's rules laid over
   kubectl cp overseer-kcc/overseer-kcc:/workspaces/.cache/factory-watch ./record
   factory watch rules replay ./record                 # every day kept, in order
   factory watch rules explain <URL> --record decisions.jsonl
   ```

3. **Decided again at start.** Just before a queued task starts, the watch
   reads the item's facts again (what `factory watch rules explain <URL>`
   reads live) and asks the engine whether it still decides the task's
   rule, its own task taken out. A task it no longer decides is dropped:
   feedback that came while a ci task waited (comments, earlier, takes the
   PR), checks re-run and green, a head that moved, a PR linked to the
   issue, the trigger label taken off, the item closed or stopped, the rule
   disabled. A dropped task is journalled `Dropped` with the reason and
   served with the queue's drops; it is not an attempt and starts no
   cooldown, and the next scan decides anew. It costs one read of the item
   per task started. A workflow step the nudge queued (a linked issue
   closed) is held to the gates alone (stopped, closed): it steps the
   workflow inside its cooldown on purpose. A comments task acknowledges
   the feedback it answers (the 👀 reaction, the addressed time) when it
   starts, not when it is queued, so one dropped before it starts leaves
   the feedback for the next scan.

---

## The prebaked rules

| rule | on | does |
|---|---|---|
| `fix` | issue | fixes an issue the overseer is pointed at and opens the PR. Only an issue a trusted author opened (`author: [pool, owner, member, collaborator]`) or the watcher opened: its title and body go into the agent's prompt, so an outsider's issue is not fixed however it is labelled or assigned; restate it in an issue of your own |
| `workflow-missing` | issue | stops an issue whose workflow definition cannot be loaded, with a comment saying so |
| `workflow` | issue | takes the next step of the workflow an issue names (held while an open PR closes the issue) |
| `plan` | issue | `<trigger>/plan`: the plan recipe writes or revises the issue's one plan comment (key `plan`), with a Breakdown when the work needs more than one PR; `<trigger>/planned` on success |
| `implement` | issue | `<trigger>/implement` on a one-PR plan (`plan: pr`): fix-with-plan opens the PR |
| `implement-graph` | issue | `<trigger>/implement` on a plan with a Breakdown (`plan: graph`): the graph label, for the graph controller (`--graphs`) to start from the plan; no task |
| `implement-unplanned` | issue | `<trigger>/implement` with no plan: a comment, the label off |
| `implement-not-ready` | issue | `<trigger>/implement` on a plan still asking or not yet rewritten (`plan: asking`/`replanning`): a comment, the label off |
| `issue-asking` | issue | an issue pointed at whose description asks (`questions: open`): `<trigger>/needs-human` while it waits |
| `issue-answered` | issue | its questions answered (`questions: answered` - it asked, and every question is ticked), not stopped: `needs-human` off (fix starts in the same pass); an issue that never asked keeps a `needs-human` someone else put there, such as an issue graph's assess `on-fail` |
| `plan-asking` | issue | a planned issue whose plan asks questions: `<trigger>/needs-human` |
| `plan-answered` | issue | a planned issue whose plan's questions are all ticked: `needs-human` off, `<trigger>/plan` on, so the plan is written with the answers |
| `inherit-labels` | pr | copies the closing issues' labels onto the PR, ahead of the rules that take it |
| `inactive` | pr | (no timeout by default, so it never holds) pauses a PR nobody looked at |
| `comments` ... `review` | pr | PR care, in [order](#order) |
| `graph-assess` | pr | `<trigger>/graph-assess`, which a v1alpha2 issue graph puts on a step's PR with a keyed comment naming the recipe and head: runs that recipe (`{{graph-assess-recipe}}`) on a green PR with nothing waiting, drafts included, applying its comment and label; the grade labels and `<trigger>/needs-human` come off as it starts (as a repository's assess rules did), the trigger label when it ends |
| `ready`, `ready-unreview` | pr | PR care, in [order](#order) |

Each file starts with a `# Mirrors` comment naming the code of today's watch
it describes; the plan flow's, born rules, say what they do.
