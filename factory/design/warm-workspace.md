# Warm workspaces: a sandbox's disk from a snapshot

**Status:** steps 1 (measured, below), 2 (restore, #1858), 3 (warm, #1860) and 4 (overseer, #1861, fixes #1862 #1864 #1866 #1867) built; the whole cycle verified on autopush (below). Enabled for KCC: `overseer/examples/kcc.yaml` has a `warmWorkspace` block (#1868, #1870) and the staging KCC overseer runs it; #1871 made classic tasks use the warm cache paths. Since then: a dirty tree is reset rather than failing the snapshot (#1977), a failed warm retries after 6 hours (#1978), and the classic task scripts are gone, so every fix is the recipe (#1884). Step 5's fan-out timings are not recorded in this note.

Every sandbox starts on an empty workspace disk. A KCC fix sandbox first clones 4.9 GB, then downloads 2.2 GB of modules, then compiles 4.8 GB of build cache, all before its own change builds once. On 2026-10-08 the KCC fan-out children took 1h45m to 2h each to open their PRs. About 11 minutes of that was the model; the rest was tools, mostly whole-repo builds from those empty caches (`generate-types-and-mappers` 45m, `validate-generated-files` 29m, `make test` 52m).

On 2026-10-09, `generate-types-and-mappers` was timed in a sandbox of the same size (2 CPUs requested): 1943s from an empty cache, 953s from a full one ([KCC #13869](https://github.com/GoogleCloudPlatform/k8s-config-connector/pull/13869), which also drops the script's `go clean -cache`).

This note gives a sandbox a workspace disk restored from a snapshot of a warmed one: the repository checked out, its modules downloaded, its build cache filled. Each sandbox gets its own copy of the snapshot (copy on write), so no write of one sandbox reaches another.

## Which sandboxes are restored

GCE makes a zonal disk from one snapshot at most once every ten minutes, in bursts of at most 6 an hour ([restore-snapshot](https://docs.cloud.google.com/compute/docs/disks/restore-snapshot)); past that, provisioning fails with `RESOURCE_OPERATION_RATE_EXCEEDED` and retries with backoff. On 2026-12-12 a burst of new review and merge sandboxes on the KCC overseer, all restored from one snapshot, held pods Pending for up to 50 minutes, longer than a task waits for its pod.

So warm is the recipe's to ask for (`warm: true`), and only a **new** sandbox is restored: waking a suspended one reattaches its disk. The recipe whose run creates a sandbox decides (`wantsWarm`, `pkg/sandbox/warm.go`):

- factory's recipes that build ask: fix, fix-with-plan, plan, the care recipes, adopt, workflow, and review. A repository's that builds (KCC's validate-kind) sets `warm: true` too.
- the rest start on an empty disk and clone: triage, merge, the assessments, file-validate-bug, research, summarize.
- an agent sandbox (a chore's) is always restored.

A recipe runs on an issue in the issue's fix sandbox, so a triage that came first would make that sandbox, cold, for the fix after it. A triage runs in a sandbox of its own instead (`own-sandbox: true`, `<recipe>-<repo>-<N>`, as review and merge already do on a PR), and the issue's fix sandbox is always made by a recipe that builds. An own sandbox on an issue is collected when the issue closes, as a PR's is when the PR closes.

## Where things are today

- **The disk.** The workspace is a PVC from the Sandbox's `volumeClaimTemplates` (`workspaces-pvc`, `pkg/sandbox/manifests.go`), mounted at `/workspaces`. Its size and class come from `workspaceDiskSize` and `workspaceStorageClass`; KCC uses 40Gi `premium-rwo` (`pd.csi.storage.gke.io`, pd-ssd).
- **Restoring needs no agent-sandbox change.** The Sandbox CRD's claim template already has `dataSource` and `dataSourceRef`, so a sandbox can ask for its disk from a `VolumeSnapshot`.
- **The caches live on the disk.** The sandbox env puts them there (`GOCACHE=/workspaces/.cache/go-build`, `GOMODCACHE=/workspaces/.cache/mod`, `pkg/sandbox/manifests.go`), and `lib.sh` uses the same paths for classic tasks. A restored disk brings both. (Classic tasks were on other paths until #1871, and are deleted since #1884.)
- **Config reaches factory through env.** The Overseer controller passes its CR's fields to the overseer sandbox as env vars (`overseer/pkg/overseer/overseer.go`). The sandbox's `run.sh` writes them into `/workspaces/.factory.cfg` and then runs `factory watch` for one `POLL_INTERVAL` (5m), in a loop.
- **Watch passes call into `commands` through hooks.** `factory watch` runs passes as goroutines (`pkg/commands/watch/subcontrollers.go`). A pass that needs a recipe gets a hook from `commands`, as the fan-out controller gets `ProposeFanout`, which calls `runRecipe` (`watch_fanout_propose.go`).
- **A recipe run is resumable.** `runRecipe` with a run name that already exists waits for that run instead of starting another. A cancelled context stops the waiting, not the task.
- **What `run:` steps see.** Inputs arrive as `INPUT_<NAME>` env vars, never as shell source. The GitHub tokens are stripped from a `run:` step's env (`pkg/recipe/sandbox.go`).
- **`credentials: clone` keeps the token off the disk.** `cloneRepo` (`lib.sh`) clones into `/workspaces/<repo>` with a one-shot credential helper, and leaves `origin` as the clone URL with no credentials.
- **The fix recipe is safe on an old checkout; classic `fix_issue.sh` is not.** (Since #1884 there is no `fix_issue.sh`; the overseer's fixes run the recipe.)
  - The recipe resets to upstream's default branch (`checkout-default-branch`, `checkoutDefaultBranch` in `lib.sh`).
  - Classic `fix_issue.sh`, which the overseer's fix tasks run, goes `setupGitRepos` → `checkoutNewBranch`, branching from HEAD. On a restored disk, HEAD is the snapshot's commit.
- **Snapshots aren't set up.** The cluster has the snapshot CRDs (`snapshot.storage.k8s.io/v1`) but no `VolumeSnapshotClass`.

## End to end

```
Overseer CR spec.warmWorkspace {interval, keep, one of script | scriptURL | scriptPath}
  └─ overseer.go: env WARM_WORKSPACE_{INTERVAL,KEEP,SCRIPT,SCRIPT_URL,SCRIPT_PATH}
       └─ run.sh writeFactoryConfig: an inline script → /workspaces/warm-workspace.sh;
          .factory.cfg gets warmWorkspace: {interval, keep, script | scriptURL | scriptPath}
            └─ factory watch: warmworkspace pass (each cycle)
                 └─ hook commands.warmWorkspace(repoURL)
                      ├─ EnsureWarmSandbox warm-<repo> (never restored from a snapshot)
                      ├─ scriptURL: download it (https) → script
                      ├─ runRecipe("warm", repoURL, run name from the sandbox, inputs {script | script_path})
                      │    └─ in the sandbox: clone → run script → clean → credential check
                      ├─ suspend warm-<repo> (replicas 0) → VolumeSnapshot of its PVC
                      └─ readyToUse → keep the newest N → delete warm-<repo>

any later sandbox for the repo (pkg/sandbox manifests)
  └─ newest readyToUse snapshot labelled for the repo (its own image's first, else any) → volumeClaimTemplates dataSource
       └─ fix recipe: setup-git → setup-fork → checkout-default-branch (classic fix_issue.sh until #1884)
```

### 1. The Overseer CR

```yaml
spec:
  warmWorkspace:
    interval: 24h      # unset: no warming, as today
    keep: 2
    script: |
      go mod download
      dev/tools/controllerbuilder/generate-proto.sh   # .build/googleapis-<sha>.pb
      go build ./...
      go test -run '^$' ./pkg/... ./apis/...           # compile the tests, run none
```

The script comes from exactly one of three fields:

| Field | Resolved by | Runs |
|---|---|---|
| `script` | the CR itself | the inline text |
| `scriptURL` | the hook in `factory watch`, at each warm; `https` only | the downloaded text, passed to the recipe as `script` |
| `scriptPath` | the recipe, in the warm sandbox, after checking out the default branch | `./<path>` in the checkout; relative, no `..` |

```yaml
  warmWorkspace:
    interval: 24h
    scriptPath: dev/tasks/warm-workspace     # in the repository, on its default branch
  # or
    scriptURL: https://raw.githubusercontent.com/<org>/<repo>/<sha>/warm.sh
```

- **`scriptPath`** lets a repository keep its warm script next to the code it builds, so a codegen change updates both in one PR. It never runs from a PR branch; fix sandboxes already run the default branch's `make` and `dev/tasks/*`, so it adds no new trust.
- **`scriptURL`** is for a script kept outside both the CR and the repository. Whoever controls the URL controls what every restored sandbox starts from. Prefer a URL pinned to a commit.
- **Provenance.** Each snapshot records its source: `warm-script: inline`, `url <URL> sha256:<digest>`, or `path <path>@<default branch SHA>`.

`overseer_types.go` gets `WarmWorkspace *WarmWorkspaceSpec`. A CEL rule (`x-kubernetes-validations`) requires exactly one of the three; factory checks it again when it reads `.factory.cfg`. The field is additive, so Overseers without it are unchanged. As with every field, changing it restarts the overseer sandbox.

### 2. Overseer to factory

- `overseer.go` sets `WARM_WORKSPACE_INTERVAL`, `WARM_WORKSPACE_KEEP`, and whichever of `WARM_WORKSPACE_SCRIPT`, `WARM_WORKSPACE_SCRIPT_URL` and `WARM_WORKSPACE_SCRIPT_PATH` is set. A multi-line env value is fine; an inline script is a few lines.
- `run.sh`'s `writeFactoryConfig` writes an inline script to `/workspaces/warm-workspace.sh` and adds this to `.factory.cfg`:
  ```yaml
  warmWorkspace:
    interval: 24h
    keep: 2
    script: /workspaces/warm-workspace.sh    # or scriptURL: <url>, or scriptPath: <path>
  ```
- `FactoryConfig` gets a matching `WarmWorkspace` struct.

### 3. The watch pass

`pkg/commands/watch/warmworkspace` is a controller like `fanouts`. It is built only when `warmWorkspace.interval` is set, and paused while the overseer drains. A watch process lives one `POLL_INTERVAL`, so the pass keeps no state in memory: its state is the cluster's.

- A `readyToUse` snapshot labelled for the repository and younger than `interval` exists, and one of them was made with the overseer's image (the one new sandboxes run): nothing to do. Without one of its image - the overseer upgraded since the last cycle - the cycle runs now, rather than when the last snapshot ages out.
- Otherwise it calls the hook, which picks up a warm already under way: the sandbox `warm-<repo>` and its run name are its state.

The hook `commands.warmWorkspace`, set on the watcher next to `ProposeFanout`, does four things:

1. **Ensure the sandbox.** `EnsureWarmSandbox` (new, `pkg/sandbox`) creates `warm-<repo>`:
   - labelled `factory.gemini.google.com/warm-workspace: <repo>`;
   - the repository's image, resources and storage class;
   - no user secret mounted;
   - **never** a `dataSource`.

   The first time, it records a run name on the sandbox (`factory.gemini.google.com/warm-run: warm-<unix>`).
2. **Run the recipe.** The hook resolves the script first:
   - `script`: the file's contents;
   - `scriptURL`: downloads it (`https` only, size-capped, non-2xx fails the warm) and records its sha256;
   - `scriptPath`: passes the path.

   Then it calls `runRecipe("warm", repoURL, <that run name>, inputs {script} or {script_path})`. It needs a way to be handed the sandbox, since a repository target would otherwise get a research sandbox. A watch cycle that ends mid-run leaves the task running; the next cycle calls again with the same run name and waits on.
3. **Snapshot.** When the run succeeds:
   - suspend the sandbox (`SuspendSandbox`, replicas 0) and wait for the pod to go, so the disk is detached and quiet;
   - create a `VolumeSnapshot` `warm-<repo>-<yyyymmdd-hhmm>` of its PVC, labelled for the repository and annotated with the default branch's SHA, the image digest and the Go version;
   - record it on the sandbox (`warm-snapshot`).

   A later cycle waits for `readyToUse`, deletes all but the newest `keep`, and deletes the sandbox.
4. **On failure.** The sandbox stays, suspended and annotated `warm-failed: <time>`, so its task logs can be read (`factory sandbox task logs warm-<repo>`). The pass tries again 6 hours after the failure (or one `interval`, if shorter), on a new sandbox: most failures pass, and a day's wait could let the last good snapshot expire.

### 4. The recipe

A built-in recipe, `pkg/recipe/recipes/warm.yaml`. Its steps are what make the disk safe to share, so a repository can't edit them; only the script is the repository's.

```yaml
name: warm
on: [repo]
credentials: clone       # the token reaches cloneRepo and nothing else
inputs:
  script: {}             # the script's text (inline or downloaded); or
  script_path: {}        # a path in the repository; the hook passes exactly one
start:
  steps:
    - uses: clone
    - run: |
        cd "/workspaces/$INPUT_REPO_NAME"
        git checkout -q "$(git symbolic-ref --short refs/remotes/origin/HEAD | cut -d/ -f2)"
        if [ -n "$INPUT_SCRIPT_PATH" ]; then
          case "$INPUT_SCRIPT_PATH" in /*|*..*) echo "script_path must be relative, without .." >&2; exit 1;; esac
          bash -euo pipefail "./$INPUT_SCRIPT_PATH"
        else
          printf '%s\n' "$INPUT_SCRIPT" > "$TASK_DIR/warm.sh"
          bash -euo pipefail "$TASK_DIR/warm.sh"
        fi
        # a dirty tree would be in every fix: reset it to the commit, with a
        # warning naming what the script left, rather than lose the snapshot
        [ -z "$(git status --porcelain)" ] || { git status --short; git reset -q --hard HEAD; git clean -q -fd; }
    - run: |
        rm -rf /workspaces/.tmp /workspaces/spool
        # set -e ignores a command negated with !, hence the || exit 1
        ! test -e /workspaces/.home/.config/gh || exit 1
        ! git -C "/workspaces/$INPUT_REPO_NAME" config --get-regexp 'credential|url\..*insteadof' || exit 1
        ! grep -rIlE 'gh[pousr]_[A-Za-z0-9]{20,}|AIza[0-9A-Za-z_-]{20,}' /workspaces/.home --exclude-dir=go --exclude-dir=go-build || exit 1
```

There is no `ask`, no engine and no task output. The recipe's own task directory, under `/workspaces/tasks`, is deleted by the hook after the run and before the snapshot.

### 5. The restore

- **Which snapshot.** Where `pkg/sandbox` builds the claim template, both builders look in the namespace for the newest `VolumeSnapshot` that:
  - is labelled for the repository;
  - is `readyToUse` and not expired;
  - was made with the sandbox's image, if any such snapshot exists; otherwise, the newest of any image. An overseer upgraded several times a day would otherwise start every new sandbox cold until the next cycle (33 in a day on KCC, 2026-11-02/04). Another image's snapshot still has the checkout and the module cache, and while the Go toolchain is the same its build cache hits; at worst its caches miss, which is where an empty disk starts. The restore logs when it uses another image's snapshot.
- **The claim.** If one matches, the claim gets `dataSource: {apiGroup: snapshot.storage.k8s.io, kind: VolumeSnapshot, name: …}`. Its size is the larger of `workspaceDiskSize` and the snapshot's `restoreSize`.
- **No snapshot.** The disk is empty, as today.
- **No changes elsewhere.** No caller of the sandbox builders changes. Neither does repo-agent, nor the overseer's task flow.
- **The checkout.** `fix_issue.sh` (deleted in #1884; the fix recipe's `checkout-default-branch` does this) calls `checkoutDefaultBranch` between `setupGitRepos` and `checkoutNewBranch`, so a branch starts from upstream's default branch as it is now. That is right with or without a snapshot. The recipes already do it.

### 6. Cluster objects

- **The class.** One `VolumeSnapshotClass` `warm-workspace` (`pd.csi.storage.gke.io`, `deletionPolicy: Delete`). It is cluster-scoped and created once. Step 1 measures `snapshot-type: snapshots` against `images` and records which one to use.
- **RBAC.** The overseer sandbox's role (`overseer/k8s/overseer-rbac.yaml`, ClusterRole `overseer`) gets `volumesnapshots`: get, list, create, delete.

## What a restored sandbox saves, and what it does not

| | Today | From a snapshot |
|---|---|---|
| Clone | 4.9 GB | a fetch of a day's commits |
| Modules | 2.2 GB download | present |
| Build cache | empty | the default branch as of the snapshot; a change rebuilds what it touches |
| Repository tool output (KCC `.build/`, `bin/`) | built | present (git-ignored, so `git clean -fd` keeps it) |
| Disk provisioning | an empty PD | a PD restored from the snapshot (lazy: first reads are slower) |

Until #13869 merges, KCC's `generate-types-and-mappers` runs `go clean -cache`. That throws the build cache away halfway through, so KCC's warm script leaves it out.

## Not in this design

- **Repository recipes** (`.agents/recipes/`). warm is built in; with `scriptPath`, only its script comes from the repository. Recipes defined by a repository need their own design, for trust above all (a recipe can ask for `credentials: full`).
- **One snapshot shared across namespaces.** repo-agent members each have a namespace, and a PVC cannot restore from another namespace's snapshot. A static `VolumeSnapshotContent` per namespace, all pointing at the one GCE snapshot, would share it. Later, if member sandboxes need warm disks.
- **A remote build cache (`GOCACHEPROG`).** Considered and rejected: a cache every sandbox can write to lets one agent poison everyone's builds.

## Risks

- **Restore time.** A PD restored from a snapshot is created in seconds to a minute, but reads blocks lazily at first. Step 1 measures this on a 40Gi pd-ssd.
- **A stale or broken snapshot.**
  - A snapshot older than three `interval`s (warming stopped) is ignored with a warning.
  - A broken snapshot breaks every sandbox restored from it. Deleting it puts sandboxes back on empty disks.
- **Disk size.** A restore must be at least the snapshot's size.
- **Cost.**
  - Storage: about 12–15 GB of snapshot per repository per namespace, `keep` of them.
  - Compute: one warm sandbox per `interval`.

## Measured (step 1, 2026-10-09)

Measured by hand on staging (`barney-s`) on KCC `7106e14276`, which includes [#13869](https://github.com/GoogleCloudPlatform/k8s-config-connector/pull/13869), so `generate-types-and-mappers` no longer empties the build cache. The pods matched the overseer's KCC sandboxes: the `factory-golang` image, 2 CPUs requested and 8 limited, a 40Gi `premium-rwo` workspace. Autopilot gave the warm pod a 6-CPU node and the two restored pods 8-CPU nodes.

| | Time |
|---|---|
| Warm from an empty disk: clone / `go mod download` / `generate-types-and-mappers` | 29s / 35s / 1371s |
| The warmed disk afterwards | 12G used: 4.9G checkout, 4.6G modules, 2.1G build cache |
| `generate-types-and-mappers` again, same disk | 720s |
| Snapshot to `readyToUse` (12G used on 40Gi): `snapshots` / `images` | 155s / 140s |
| `restoreSize`, both types | 40Gi, the source disk's size, not what it holds |
| Restored sandbox to `Running`: `snapshots` (image cached on the node) | 48s |
| Restored sandbox to `Running`: `images` (new node, 95s of it was the 2.4 GB image pull) | 137s |
| `git status` on the restored checkout: native / `snapshots` / `images` | 0.3s / 1.7s / 1.4s |
| `go build ./cmd/manager`: first build on the warmed disk / restored `snapshots` / restored `images` | 348s / 78s / 62s |
| `generate-types-and-mappers` on the restored disk: `snapshots` / `images` | 648s / 661s |

- **A restored disk runs as fast as the disk it was taken from.** It took 648–661s on 8-CPU nodes, against 720s on the 6-CPU source. The empty disk took 1371s. Lazy restore shows only in the first reads: `git status` takes 1.5s instead of 0.3s.
- **Provisioning costs nothing measurable.** A restored claim binds and attaches in well under a minute. Image pulls and node scale-up dominate pod start, as they already do.
- **Use `snapshots`.** The two types restore equally fast. Standard snapshots are incremental, so `keep` of them cost little more than one, and they are what the class `warm-workspace` uses. `images` adds nothing here.
- **The warm sandbox's disk must not be larger than a fix sandbox's.** `restoreSize` is the source disk's size, and restore grows the claim to it. The hook uses the repository's `workspaceDiskSize`, as it does today.
- **The script should build what fixes build.** `generate-types-and-mappers` does not build `cmd/manager`. Its first build on the warmed disk took 348s, and 62–78s once it was in a restored cache. KCC's script should run the builds and test compiles its fixes run, e.g. `go build ./...` and `go test -run '^$' ./...`, as well as the generator.
- **Cluster objects.** The classes `warm-workspace` (`snapshots`) and `warm-workspace-images` exist on staging. The second was only for this comparison and can go. Every sandbox, claim and snapshot made for the measurement is deleted.

## Steps

1. **Measure by hand on staging** (no code):
   - create the `VolumeSnapshotClass`;
   - warm a KCC disk by hand and snapshot it;
   - restore a sandbox from it;
   - record here the restore time, the time to the first `go build`, and a fix run's tool time against 2026-10-08. Compare snapshots with images.
2. **factory: restore.**
   - the snapshot lookup and `dataSource` in the sandbox builders;
   - `checkoutDefaultBranch` in `fix_issue.sh`.
3. **factory: warm.**
   - the `warm` recipe;
   - `EnsureWarmSandbox`;
   - the hook;
   - the `warmworkspace` pass;
   - `warmWorkspace` in `FactoryConfig`, with the three script sources.

   Runnable by hand before the overseer passes anything: `.factory.cfg` with `warmWorkspace`, then `factory watch`.
4. **overseer.**
   - `spec.warmWorkspace`;
   - its env in `overseer.go`;
   - `run.sh`'s config lines;
   - the RBAC;
   - `overseer/examples/kcc.yaml`.
5. **Verify** on the next KCC fan-out: time to PR and tool time against 2026-10-08.

## As built

### Step 2: restore

- **One place.** `createSandbox` (`pkg/sandbox/service.go`), which every sandbox creator calls, runs `restoreFromWarmSnapshot` before it creates the Sandbox. The builders and their callers are unchanged.
- **The repository** is the sandbox's `repo` annotation. A sandbox labelled `factory.gemini.google.com/warm-workspace` is the warm one, and is never restored.
- **The image is the reference, not the digest.** factory knows the image a sandbox will run only by its reference, so a snapshot carries `factory.gemini.google.com/warm-image`, the reference the warm sandbox ran, and restores only into sandboxes with that same reference. A moving tag (`:latest`) is not caught; the expiry below bounds that.
- **Expiry.** The snapshot carries `factory.gemini.google.com/warm-expires` (RFC 3339), which step 3 sets to its creation time plus 3 × `interval`. Restore skips expired snapshots, so it needs no configuration of its own.
- **Choice.** The newest snapshot that is labelled for the repository, `readyToUse`, made with the same image and unexpired. The claim gets its `dataSource` and grows to its `restoreSize` if that is larger. The sandbox is annotated `factory.gemini.google.com/warm-restored-from: <snapshot>`.
- **Failure.** If listing snapshots fails (no snapshot API, no RBAC), the disk is empty and the failure is logged at `-v=1`.
- **`fix_issue.sh`** runs `checkoutDefaultBranch` before `checkoutNewBranch`. (Moot since #1884 deleted it.)

### Step 3: warm

- **Config.** `.factory.cfg` `warmWorkspace: {interval, keep, script | scriptURL | scriptPath}` (`config.WarmWorkspaceConfig`); `script` is a file where factory runs. `Validate` checks a positive interval, exactly one source, `https` and a relative path without `..`. An invalid block is logged and the watch runs on without warming.
- **The pass** (`pkg/commands/watch/warmworkspace`) runs in `--mode all|run`, every 5 minutes, unless draining. `sandbox.WarmDue` says whether there is anything to do: a warm sandbox exists, or no ready snapshot is younger than `interval`. One `Warm` at a time; it runs in the background and may block for the whole recipe run.
- **The hook** (`commands.warmWorkspace`, set as `Watcher.WarmWorkspace`) moves the cycle one step from the warm sandbox's annotations:
  - `warm-snapshot`: `FinishWarm` waits for `readyToUse`, deletes all but the newest `keep`, then deletes the sandbox. A failed snapshot is deleted along with the sandbox.
  - `warm-failed`: wait 6 hours (`warmRetryAfter`, or the `interval` if shorter), then delete the sandbox and start again.
  - otherwise: `EnsureWarmSandbox`, then `runRecipe("warm", …, run name from warm-run)` with abort-on-cancel off. On success, `SnapshotWarmSandbox` suspends the sandbox, waits for its pod to go, creates `warm-<repo>-<yyyymmdd-hhmm>` (class `warm-workspace`) and records it.
  - It clones as `selectUserForTask(issue-rule, warm)`.
- **runRecipe** routes the `warm` recipe on a repository to `EnsureWarmSandbox`, and skips `MarkResearchReady` for it. `recipe list` (the board's catalog) leaves `warm` out; `factory recipe warm --url <repo>` still runs it by hand.
- **The recipe** writes `warm-head` (the commit) and `warm-go` (`go version`) to its task directory. The hook copies them onto the snapshot with `warm-script` (provenance). For `scriptPath` the provenance is `path <p>@<commit>`.
- **Not done as designed.**
  - **The task directory is not deleted before the snapshot.** The task API has no delete, and a step can't remove the directory its runner still writes to. What is left in it is `task.json`, the recipe, the inputs (the script, no tokens) and step logs. `env.json` and `secrets.json` were deleted when the task started. So a restored sandbox's `task list` shows the warm task.
  - The engine key still reaches the recipe's `run` steps, as it does every recipe's; the last step greps `.home` for it.
- **Script per cycle.** The script is resolved, and `scriptURL` downloaded, on every call. Only the call that starts the run uses it. Provenance is recorded from the call that snapshots, so pin URLs to a commit.

### Step 4: overseer

- `spec.warmWorkspace {interval, keep, script | scriptURL | scriptPath}`. `interval` is a duration. `keep` is at least 1: in `.factory.cfg`, 0 means the default. Two CEL rules: exactly one script source, and `scriptPath` relative without `..`. `scriptURL` must start with `https://`. The rules were checked with the apiextensions CEL validator, not against a live apiserver.
- `overseer.go` passes `WARM_WORKSPACE_*`, in a fixed order, so the manifest doesn't change between reconciles.
- `run.sh` writes an inline script to `/workspaces/warm-workspace.sh`, and writes `scriptURL`/`scriptPath` as JSON strings, which YAML reads unchanged.
- **RBAC.** The overseer sandbox runs as the ServiceAccount `overseer`, not `overseer-sandbox`, so the rule is in `overseer-rbac.yaml`. That role already had pods get/list, which the snapshot step needs to wait for the warm pod to go.

### Verified on autopush (2026-10-09/10)

The `overseer` Overseer on autopush (`repo-agent-1`; sandboxes in `overseer-overseer`) got `overseer/examples/repo-agent.yaml`'s `warmWorkspace` (24h, keep 2) and the `warm-workspace` VolumeSnapshotClass. With no other change, the whole cycle ran:

| Step | What happened |
|---|---|
| Warm pass | Created `warm-gemini-for-kubernetes-development` about a tick after the overseer started, cloning as a coder account. |
| Warm run | Built and test-compiled the three Go modules, `dev/tools` and the review UI's `npm install`; about 10 minutes on a 2-CPU request. Then the clean-tree and credential checks passed: `::done warm`. |
| Snapshot | `warm-gemini-for-kubernetes-development-20261010-0024`, readyToUse about a minute after the suspend; 40Gi; `warm-head` 2886c7ad, `warm-go-version` go1.26.3, `warm-expires` +72h, `warm-script` inline. |
| Finish | The next pass deleted the warm sandbox. The snapshot outlived its source disk. |
| Restore | Issue #684 was labelled `overseer`. `fix-gemini-for-kubernetes-development-684` was created with `warm-restored-from` set and its claim's `dataSource` the snapshot. |
| The fix | It found the repository at 2886c7ad, the module cache (1.8G), the build cache (2.3G) and `node_modules` (477M). `setupGitRepos` fetched instead of cloning. `checkoutDefaultBranch` reset to upstream main. The task started at 00:28:23 and gemini was running at 00:28:32. The pod was running about 1.5 minutes after the Sandbox was created. |

**What the test found:**

- **The CRD failed to apply.** The `scriptPath` CEL rule's estimated cost was 2× the budget, because the field had no `maxLength`. Fixed in #1862, which also adds `pkg/api/crd_test.go`. It runs the apiserver's CRD validation, cost included, so the note under step 4 about a live apiserver no longer applies.
- **The controller could not bind the sandbox's role.** Kubernetes only lets a controller grant permissions it holds itself, so `overseer-controller` needs the volumesnapshots rule too. Fixed in #1864, with a test that the controller holds every rule it grants.
- **The example script left a dirty tree.** `go mod download` rewrites `go.work.sum`, so the clean-tree check refused the snapshot (#1866).
- **npm's download cache tripped the credential check.** The check matched token-shaped strings in `~/.npm/_cacache` (registry metadata), so the script now deletes `~/.npm` after `npm install` (#1867). Both script fixes belong in the script: the recipe cannot tell a repository's useful caches from its leftovers, and a strict check that fails with file names is what found both.

**Follow-ups:**

- **`warm-image` is the tag** (`factory-golang:latest`), as step 2 chose. A rebuilt image restores the old snapshot until the next warm. Go's cache keys on the toolchain, so it misses rather than breaks. The pod's resolved image ID would fix that. Since #1952 a pinned overseer runs its sandboxes on `factory-golang:<its sha>`, so for overseers the tag no longer moves: an overseer upgrade instead leaves no matching snapshot until the next warm.
- **A failed warm keeps its backoff** for 6 hours (or the `interval`) even after the script is fixed; deleting the warm sandbox starts it at once. Keying the failure on a hash of the warm config would restart it at once.
- **Changing `spec.warmWorkspace` does not reach a running overseer.** The controller updates the Sandbox's template, but the pod keeps its env until the sandbox is recreated. The controller also does not recreate a deleted overseer Sandbox until the Overseer changes (`recreate-timestamp`). Both apply to every Overseer field, not just this one.
- **Not measured here:** the agent's build and test times on the restored disk against a cold one. Step 5 measures that on the KCC fan-out, where the builds are long.
