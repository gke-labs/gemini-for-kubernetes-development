# Design Note: Issue Graphs v1alpha2 - PRs in the graph, assessment in the graph

| Metadata | Details |
| :--- | :--- |
| **Status** | Building. Step 1 (#2312): the v1alpha2 reader. Step 2 (#2313): §6, handed-over PRs. §5 assessment: 3a (#2315) the `graph-assess` rule; 3b (#2316) step `assess`, asking, grades and `pass`; 3c (#2317) the grade label, `on-fail: needs-human`, the override, and an assessment always a gate (`pass` defaults to `[good]`). Step 4: `factory graph migrate` (§8), and a block's `grouped`/`gates` ignored on a v1alpha2 graph. Next: `on-fail: fix`; KCC's migration. |
| **Created** | 2026-12-16 |
| **Builds on** | [issue-graph.md](issue-graph.md) (v1alpha1: steps, `after`, grouping, `requires`), [issue-graph-plans.md](issue-graph-plans.md), [watch-rules.md](watch-rules.md) |
| **Scope** | `factory/pkg/graph`, the watch's graph subcontroller, `factory graph` CLI; KCC's `.agents/graphs` and `.agents/watch/assess-*` |

---

## 1. Summary

A v1alpha2 graph says in its file **which PRs a run makes** and **how each is assessed**:

```yaml
apiVersion: factory.gemini.google.com/v1alpha2
kind: IssueGraph
metadata:
  name: kcc-brownfield
spec:
  params: [...]
  prs:
    - id: foundation
      steps:                                               # in order, each pushing to this PR
        - {id: types, no-change: ok, title: ..., body: ...}
        - {id: identity, no-change: ok, title: ..., body: ...}
        - id: fuzzer
          assess: {recipe: assess-brownfield-types}        # the PR's last step: its merge grade
          title: ...
          body: ...
    - id: direct
      after: [foundation]                                  # starts once foundation has merged
      steps:
        - id: mockgcp
          assess: {recipe: assess-brownfield-mockgcp, pass: [good, fair]}   # mid-PR: gates the next step
          title: ...
          body: ...
        - {id: controller, title: ..., body: ...}
        - id: validate-promotion
          assess: {recipe: assess-brownfield-validate-promotion}            # the merge grade
          title: ...
          body: ...
```

- **The DAG is between PRs.** `after` names PRs and means *merged* (or closed needing no change), as `after` always meant for ungrouped steps.
- **Inside a PR, steps run in the order written.** A step is still a child issue with its own title, body and fix session; the PR groups step issues onto one branch and one merge.
- **The parent issue only names the graph and its params.** `grouped`, `gates` and `group-gate` are gone: a different grouping is a different graph file.
- **Assessment is part of the graph, on steps.** A step's `assess` grades that step's push. Mid-PR it decides whether the next step in the same PR may start (an assessment is always a gate; `pass`, default `[good]`, only relaxes it); on a PR's last step it is the PR's merge grade, which auto-merge reads. Because it is on the step, regrouping keeps it: joining two PRs turns a merge grade into a mid-PR gate, splitting one turns a gate into a merge grade. The factory runs it, records each grade with the head it graded, and owns the PR's grade label.

v1alpha1 files keep working unchanged (§7). Graphs move to v1alpha2 by rewriting their file in place, with no wait for open parents to finish (§8).

---

## 2. Problems with v1alpha1

Seen on KCC staging, December 2026, with 113 open graph parents:

| Problem | Where it comes from | Seen |
| :--- | :--- | :--- |
| **Reading a graph doesn't tell you its PRs.** | Grouping is chosen per parent (`grouped: true`, `gates: [...]`) on top of the file's `group-gate`. | 7 layouts across 3 graphs: greenfield ungrouped / `[types-judgement]` / `[prepopulate, types-judgement]`; brownfield ungrouped / `[fuzzer]` / `[fuzzer, mockgcp]`; tf-field grouped. |
| **A stale grade lets the next step start early.** | `requires: labels: any: [assessment/good, fair]` reads whatever grade is on the shared PR. After controller pushes, mockgcp's `good` is still there until a `-stale` rule takes it off; a graph pass in between starts validate-promotion, and the controller assessment rule (which excludes `step/validate-promotion`) never runs. | brownfield group 2. |
| **Stale grades nobody takes off.** | `-stale` rules are hand-written per graph and per step label. | #18573 carried the types-only `good` at identity's head: no rule covers `step/types|identity|fuzzer`. |
| **Assessment is wiring, not a declaration.** | 11 of KCC's 21 watch rules exist only to assess graph steps (3 graphs). Each must exclude the others' labels, know the step order, and pick `checks`/`mergeable`/`feedback` conditions. | `assess-brownfield-types` lacks `checks: green`, `mergeable`, `feedback: none`. |
| **No owner for the merge grade.** | Whatever rule graded last sets the label auto-merge reads. If the step that ends a group has no assessment, the PR is never graded at its head. | Any parent whose `gates` end a group at an unassessed step. |
| **A `poor` grade mid-group stalls the graph.** | `needs-human` is added; the assessment comment carries `/overseer-ignore`, so no bot acts. | brownfield, greenfield. |

The root cause of the first five is the same: the PR boundaries, and so what each grade means, are decided per issue, not in the file.

---

## 3. Goals / Non-Goals

**Goals**
* A graph file defines its PRs: which steps share one, and the DAG between them.
* A plan can still generate a DAG (§4.5).
* Grades are per step and per head: no grade can be read for a step or a head it didn't grade.
* One merge grade per PR, graded at the PR's last head, from the graph's own declaration.
* v1alpha1 files run unchanged; graphs move to v1alpha2 in place, with open parents carried over.

**Non-Goals**
* Per-parent grouping, in any form (no `layouts`, no `gates`): a different grouping is a different file (`kcc-brownfield-v2.yaml`).
* One issue per PR. Steps stay child issues (§10).
* Pinning a graph's version to a parent: definitions are still read fresh every pass (issue-graph.md §15).
* Changing the assess recipes. They keep emitting one `overseer/assessment/<grade>` label in their task output.

---

## 4. The v1alpha2 schema

### 4.1 PRs

| Field | Meaning |
| :--- | :--- |
| `prs[].id` | Unique across PRs **and** steps. Names the PR in `after`. |
| `prs[].after` | PR ids that must have merged (or closed needing no change, or been skipped) before this PR's first step starts. A DAG: unknown ids and cycles are invalid. |
| `prs[].steps` | One or more steps, run in the order written (§4.2). Always a list, even of one: a PR and a step never share fields. |
| `prs[].requires` | Optional `labels: {all, any}`, checked on the PRs this one is `after`, for judgements a **person** makes with a label. Not for assessments (use `assess`). |
| `finally` | Unchanged: one step, its own PR, once every PR is done. |
| `maxActive` | Unchanged: active steps. Steps in a PR run one at a time, so this is also open PRs. |

### 4.2 Steps

A step keeps v1alpha1's fields (`id`, `title`, `body`, `labels`, `review`, `assignees`, `then`, `checkpoint`, `no-change`), except:

| Removed | Why |
| :--- | :--- |
| `after` | Order within a PR is the list order; across PRs, `after` is the PR's. |
| `group-gate` | A PR ends where its `steps` list ends. |
| `requires` | Bot grades: the previous step's `assess` + `pass`. People's labels: the PR's `requires`. |

Added:

| Field | Meaning |
| :--- | :--- |
| `assess` | Optional `{recipe, pass, on-fail}` (§5.1). |

Validation, beyond v1alpha1's (issue-graph.md §4.4):
* A PR with more than one step has only `then: fix` steps (a planned or asked step is its own PR).
* `checkpoint` only on a PR's last step (it acts when the PR merges).
* A PR whose last step has no `assess` is valid, with a warning from `factory graph validate`: it gets no merge grade, so it doesn't auto-merge.
* Templates' `step "<id>"` may name any step in a PR this step's PR is `after` (directly or not), or an earlier step in its own PR.
* `grouped`, `gates` in a parent's block naming a v1alpha2 graph: ignored, the file says its PRs. Not an error: parents started under v1alpha1 carry them until §9 strips them, and a file migrated in place (§8) must not make them invalid.

### 4.3 What a step waits for

| Step | Starts when |
| :--- | :--- |
| First in its PR | Every PR in the PR's `after` is done, and the PR's `requires` labels are there. |
| Later in its PR | The step before has pushed to the PR and the PR is ready as the `ready` rule would hand it to people (green, mergeable, no feedback waiting, reviewed at head when the step has `review`) - as v1alpha1 §4.9 - **and**, if the step before has `assess`, its grade at the PR's current head is in `pass` (default `[good]`). A `no-change: ok` step that closed without a commit is passed over. |

### 4.4 A plan's DAG

```yaml
prs:
  - id: core
    steps: [{id: api, ...}, {id: storage, ...}]
  - id: cli
    after: [core]
    steps: [{id: cli, ...}]
  - id: web
    after: [core]
    steps: [{id: ui, ...}, {id: docs, ...}]
  - id: release
    after: [cli, web]
    steps: [{id: release, ...}]
```

`cli` and `web` run in parallel once `core` merges (with `maxActive` ≥ 2); `release` waits for both.

### 4.5 Plans

A plan's Breakdown (issue-graph-plans.md) is read in the v1alpha2 shape when it has `prs:`, in the v1alpha1 shape when it has `steps:`. The plan recipe is changed to emit `prs:`, putting steps in one PR only where it means them to share one; a planner that wants no grouping writes one step per PR.

---

## 5. Assessment

### 5.1 A step's `assess`

```yaml
- id: mockgcp
  assess:
    recipe: assess-brownfield-mockgcp
    pass: [good, fair]     # optional, default [good]: the grades that pass
    on-fail: needs-human   # needs-human (default) | fix
```

`assess` is on steps only. It grades the step's push; where the step sits in its PR decides when, and what the grade gates:

| The step is | Assessed | The grade gates |
| :--- | :--- | :--- |
| **Mid-PR** | Once it has pushed and the PR is ready as in §4.3 (green, mergeable, no feedback waiting, reviewed at head when the step has `review`) - a draft, without `ready-for-human`. | The next step in the PR: it starts only on a grade in `pass` (default `[good]`). A step that closed without a push of its own has nothing to grade and holds nothing. |
| **Its PR's last** (a PR of one step included) | At handover: the PR has `ready-for-human`. | The merge: it is the PR's **merge grade**, what auto-merge reads. A grade not in `pass` fails (`on-fail`). Graded at handover even when the step closed without a push of its own. |

- **Regrouping keeps every grade.** Two PRs joined into one: the first PR's last step's merge grade becomes a mid-PR gate (with its `pass`). One PR split in two: a mid-PR gate becomes the first PR's merge grade. No field moves, and no file becomes invalid.
- **A PR whose last step has no `assess`** gets no merge grade and doesn't auto-merge: people merge it. Earlier steps' grades are not at its final head, so they never stand in. `factory graph validate` warns.
- **The merge grade grades the whole PR.** A last step's recipe should read the PR's whole change, not only its step's commits: everything in the PR merges on its grade. (KCC's `assess-brownfield-validate-promotion` already carries findings from earlier steps forward.)
- **`on-fail`**, when a grade fails - not in `pass` (default `[good]`):
  - `needs-human`: `<trigger>/needs-human` on the step's issue; the status says what it waits for. A person can re-run the step's fix, or override (§5.3).
  - `fix`: the assessment comment goes to the step's fix as feedback (a revise on the same PR, in the same sandbox), and the step is assessed again at the new head; after `max-attempts` (default 2) it falls back to `needs-human`.
- **Any push** (a care fix, a rebase) makes a grade stale: a grade counts only at the head it graded. Mid-PR, the next step waits for a grade at the new head; at handover, the merge grade is asked for again once the PR is ready again.

### 5.2 Running it: the reconciler asks, a built-in rule runs, GitHub keeps the grade

A rule's recipe is fixed (`run.recipe` is a literal) and the graph reconciler only reads GitHub, so an assessment goes through the PR:

1. **The reconciler asks.** When a step's assessment is due (§5.1) and its PR has no grade for that step at its head, it
   - writes a keyed comment on the PR (`<!-- factory:comment key=graph-assess v=N -->`, one per PR, edited in place) carrying `<!-- factory:graph-assess step=mockgcp recipe=assess-brownfield-mockgcp head=<sha> -->`,
   - takes any `overseer/assessment/*` label off the PR, and
   - labels the PR `<trigger>/graph-assess`.
2. **The built-in `graph-assess` rule runs it.** It triggers on that label; its recipe is the placeholder `{{graph-assess-recipe}}`, which the PR scanner fills from the keyed comment it reads with the PR's comments (a recipe the comment names that the repository doesn't have fails the task). It applies the recipe's comment and label actions, as KCC's assess rules do today, and takes the trigger label off when the task ends either way. It keeps the safety net `checks: green` and `feedback: none` (a red PR is never assessed), allows drafts, and has the usual dedupe by head, cooldown and give-up.
3. **The reconciler records the grade.** The trigger label is gone, the PR's head is the one asked for, and an `overseer/assessment/<grade>` label is on the PR - this run's, since the reconciler took the old one off when it asked: it edits the keyed comment to `<!-- factory:graph-grade step=mockgcp head=<sha> grade=good -->` (one line per step graded at the PR). Trigger label gone and no grade label: the run failed; the reconciler asks again, and the rule's cooldown and give-up pace it.
4. **`pass` and the merge grade read that comment.** A grade counts only while its head is the PR's head.

Grades live on the PR, in one keyed comment, next to the work they grade - visible to people, naturally per head - not in the parent's state.

### 5.3 The label, and people

- **The PR's label** (`overseer/assessment/<grade>`) is the factory's: on any push the reconciler takes it off (the grade is no longer at head); after a run it is the run's. On a v1alpha2 graph's PRs a grade label with no grade recorded at the PR's head is taken off. `.agents/watch/auto-merge.yaml` doesn't change; a mid-PR grade can't merge anything (the PR is a draft without `ready-for-human`).
- **Override.** A maintainer lets the next step start despite a failing grade by adding `<trigger>/assessment-override` to the step's issue; the status records who. (Labelling the PR `good` by hand does nothing: the label is the factory's.)
- **Re-assess.** A person labelling the PR `<trigger>/graph-assess` when the graph has asked for nothing at its head (so the label is not the graph's: it writes its request before it labels) has the head assessed again: the grade of the PR's last step graded at its head is dropped and a run asked for, as when it was due. For evidence that changes with no push (KCC #18733: a real-GCP backward-compatibility run recorded in Cloud Logging after the grade). Who put the label on is read from the PR's timeline; a pool bot's is not heeded. Taking the step's grade line out of the keyed comment queues it again too.

---

## 6. Changing a graph file

Graph files stay live: every pass reads the default branch (issue-graph.md §15). A change - including moving steps between PRs - reaches open parents. The rule: **started work follows its markers, the rest follows the file.**

State is recorded per **step id** (parent state `children: {step: issue}`, child marker `step=`), never per group or format. For each step:

| Child | Decided by | Under the new file |
| :--- | :--- | :--- |
| Closed (merged, no change, skipped) | GitHub | Done. |
| Open, marker `group=next pr=N` | Marker | Keeps continuing PR N, as the same bot (`as=`), in the same sandbox (`in=`). |
| Open, no `group` or `group=first` | Marker | Keeps its own PR. |
| None yet | File | Opened by the new file's PRs (§4.3), with a marker computed from them. |

And one boundary rule: **a PR handed to people is continued only if they haven't moved it towards merging.** A step whose child was made ungrouped, or as its PR's last, has handed its PR over. If the file now groups the next step with it, the next step continues that PR and its push makes it a draft again (as v1alpha1 §4.9 does) - unless the PR is approved, in the merge queue, set to auto-merge, or labelled `<trigger>/auto-merge`. Then its PR ends there: the next step waits for the merge and opens a new PR, so no commits land under an approval and no step's PR merges mid-step. This applies to v1alpha1 graphs too. So:

- **An ungrouped parent moving to a file that groups:** the remaining steps continue the open PR and re-draft it, unless people have acted on it (above); then they wait for the merge and share a new one.
- **A file that splits an open PR:** the PR ends at its last created step; when that step's push is ready, the reconciler hands the PR over (marks it ready, as a last step would). The rest start after the merge.
- **A file that joins two PRs, the first already merged:** nothing to join; the second opens its own.

Existing markers are never rewritten.

What must line up for a change to carry open parents over: **step ids** (a removed id orphans its child), the **graph name**, and **param names** (params are validated against the file and hashed in state). New steps are allowed but open as soon as they're ready - add them at the end. To leave open parents untouched entirely, write a new file (`<name>-v2.yaml`) and point new parents at it.

---

## 7. v1alpha1 compatibility

- The `apiVersion` picks the reader. Both load into **one model** (PRs of steps); the reconciler, status and CLI use only that.
- A v1alpha1 file plus its parent's `grouped`/`gates` converts on load into PRs exactly as v1alpha1 groups today: ungrouped, one PR per step; grouped, a new PR after each gate (or `group-gate`), and where §4.9's eligibility rules end a group. `requires` on a v1alpha1 step stays a label check on the after steps' PRs, by the same code as v1alpha2's PR `requires`.
- v1alpha1 gets none of §5: no `assess`, no factory-owned grade label. Its assess rules keep working as they do.
- A v1alpha2 file must not reach a repo's default branch before the overseer runs a release that reads it: the old reader marks every open parent on it `Invalid`.

---

## 8. Migration

1. **Factory release** with both readers, §5, §6 and `factory graph migrate` (below). v1alpha1 behaviour is unchanged; that is the release's main test target.
2. **Upgrade the overseer.** Nothing should change on open parents; watch a few graph passes.
3. **One KCC PR per graph, smallest first** - tf-field (13 open parents), brownfield (15), greenfield (76). Each PR:
   - rewrites the file as v1alpha2 **in place, same step ids, same params**, with one grouping (KCC's choice per graph);
   - adds `assess` to steps (on each PR's last step for its merge grade, mid-PR where a step should be graded before the next builds on it), and deletes that graph's `.agents/watch/assess-*` rules (and their `-stale` companions) and every `requires`, so the old rules and the factory never both grade;
   - is checked with `factory graph migrate --file <new file> --open-parents` before merging.
4. **Watch the first passes:** orphans (should be none), grades adopted, PRs handed over by splits. The first v1alpha2 pass over a parent adopts a handed-over PR's single grade label (the old rules' grade, kept at head by their `-stale` rules) as its last step's grade at head, `from=label` in the keyed comment, instead of asking again - so migrating doesn't re-run, and take the labels off, every handed-over PR's assessment. Once per parent (state `assessed`); never mid-PR.

`factory graph migrate --file F [--open-parents | <parent>...]` is the reconciler's dry run against a candidate file. Per parent it prints which steps continue or open which PR, PRs handed over early, grade labels taken off, assessments queued, and anything that wouldn't line up (missing step ids, unknown params). Run against all open parents with no `--file`, it lists what still uses v1alpha1 (§9).

Rollback: before step 3, roll back the overseer; after it, revert the KCC PR - parents continue under v1alpha1 grouping by the same marker rules.

---

## 9. Cleanup

The v1alpha1 reader and converter, `group-gate`, parent `grouped`/`gates` and step `requires` are deleted once:
1. no graph file an overseer reads is v1alpha1 (KCC's three; the factory's own examples and fixtures);
2. the plan recipe emits v1alpha2, and open plan-made v1alpha1 graphs have finished or been re-planned;
3. open parents' blocks no longer carry `grouped`/`gates` (a one-off script strips them; on v1alpha2 graphs they do nothing);
4. a week or two has passed since the last migration with no revert.

Markers and parent state need no cleanup.

---

## 10. Alternatives considered

| Alternative | Why not |
| :--- | :--- |
| **Collapse a group into one step** | One session running three skills: hours long, no green/review checkpoint between them, no per-step `no-change`, a failure re-runs everything, nowhere for a mid-PR grade. |
| **`pr:` on each step, `after` between steps** | `after` would mean "merged" or "continue" depending on where the other step's work lands, and a step could wait on another PR while its own is half done (interleaving). |
| **Named layouts in the file, picked by the parent** | Brings back per-parent grouping under another name. |
| **`at-head: true` on v1alpha1 `requires`** | Fixes the stale-grade race only; leaves the wiring, the missing stale rules and the merge-grade owner. |
| **`assess` on PRs** (a merge grade per PR, beside step gates) | Joining two PRs leaves one merge grade with nowhere to go, splitting one leaves a PR without; and a last step with both needs an overlap rule. On steps, the last step's grade is the merge grade, whatever the grouping. |
| **One `assess` per PR, no mid-PR gates** | Simplest, but grading a step before the next builds on it then costs a merge (a human review and the merge queue), and a graph regrouped from two PRs to one would lose the first PR's grade. |
| **Grades in the parent's state, read from the run** | The reconciler only reads GitHub; a keyed comment on the PR keeps the grade next to the work, per head, visible. |
| **Only step `assess` + factory-owned label in v1alpha1** | Most of §5's correctness for less work, but per-parent grouping stays, so the merge grade still has no owner. |
| **Fix KCC's rules only** (types stale rule, conditions, brownfield gate after mockgcp) | Fixes today's bugs; the next graph's rules can get them wrong the same way. Worth doing now regardless, on v1alpha1. |
| **One child issue per PR** | Fewer issues, but the `fix` rule, `no-change` closure and per-step review all key off the step's issue. Later, if wanted. |
| **Pin the file version per parent** | Prompt fixes wouldn't reach open runs, and every old version (and format) would stay readable. A `-v2` file gives the same isolation where it's wanted. |

---

## 11. Testing

* Loader: every v1alpha1 layout on KCC today (the seven in §2) converts to the PRs v1alpha1 runs - table tests, one per layout, plus `done` receipts and no-change steps.
* Reconcile on the one model: §4.3 readiness; §5 grades, `pass`, `on-fail` (both), stale on push, override; §6 every row and the three boundary cases.
* Grade label: set at head, taken off on push, foreign grade labels taken off, the last step's grade as the merge grade; regrouping 2 → 1 and 1 → 2 PRs keeps every grade.
* `factory graph validate` for v1alpha2's rules (§4.2) and `migrate` against fixtures.
* End to end on a scratch repo: a two-PR graph, the second PR of two steps with a `pass` gate, a `poor` then `good` grade, auto-merge on the PR grade.

---

## 12. Decisions

| Question | Decision |
| :--- | :--- |
| Where grouping is decided | **Only in the graph file.** No per-parent grouping, no layouts. |
| What `after` means | **Merged**, between PRs. |
| Steps inside a PR | Run in the order written; still child issues with `title` and `body`. |
| Where `assess` lives | **On steps only**, so regrouping keeps it. Always a gate, `pass` (default `[good]`) relaxes it. Mid-PR: gates the next step. A PR's last step: its merge grade. No `assess` on the last step, no auto-merge. |
| Grades | Per step, per head, in a keyed comment on the PR; the PR's label is the factory's. |
| Who runs assessments | The reconciler asks (keyed comment + `<trigger>/graph-assess`); the built-in `graph-assess` rule runs the recipe the comment names (`{{graph-assess-recipe}}`). |
| File changes on open parents | Live; started work follows markers, the rest the file. Isolation by a new file name. |
| v1alpha1 | Read and converted to the same model until §9; no new features. |
