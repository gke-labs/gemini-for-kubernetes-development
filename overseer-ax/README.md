# overseer-ax (PoC)

A lightweight, layered proof-of-concept of [Overseer](../overseer/) orchestrated by **AX (Agent eXecutor) `v0.4.0`** on **Agent Substrate `v1.0.0`** (targeting **GKE Standard 1.37+**).

## Key Design Highlights

- **Zero GitHub write credentials inside the sandbox:** Agents never receive a GitHub write token or `api.github.com` access. On write turns, `overseer-wrap` exports commits as a `git bundle` and uploads it (with `output.json`) to `overseer-ax`, which verifies the bundle and performs a compare-and-swap push (`--force-with-lease`) and all forge mutations itself.
- **Forge-neutral VCS abstraction (`pkg/vcs`):** Isolates `go-github` inside `pkg/vcs/github/` behind `vcs.Provider` (opaque string IDs, unified `Comment`, normalized Checks + Commit Statuses, no emoji-reaction state). Auth uses a generic `vcs.TokenSource` (PAT via `StaticTokenSource` today; swap in a GitHub App later without touching the adapter).
- **Pure YAML rule engine (`pkg/rules`):** Embedded default rules for issues (`triage`, `plan`, `implement`, `fix`) and PR convergence (`comments` → `conflict` → `ci` → `review` → sticky `ready`), with global gates (`stop`, `closed`, `min-number`), `dedupe`, cooldowns, `give-up`, and pre-dispatch `Redecide`.
- **Single SQLite WAL store (`pkg/store/sqlite`):** Replaces force-pushed git queue branches and emoji reactions with turns, run history, acknowledged comment IDs, pause resets, and atomic per-item leases.
- **1 `Task` per turn on AX (`pkg/runtime/ax` + `cmd/overseer-wrap`):** Works around AX `v0.4.0` gaps—run-once guard on cold resume, `git fetch` on wakeup, wall-clock timeout, exit status & structured output callback, and the `31 KiB` Task YAML cap (prompts are fetched via `GET /v1/turns/{id}/prompt`).

## Quick Start (Local Build & Tests)

This module is standalone (pass `GOWORK=off` so Go ignores the parent workspace):

```bash
make all        # go vet, go test -race ./..., and build bin/overseer-ax + bin/overseer-wrap
```

## Dry-Run Against a GitHub Repo

```bash
cp config.example.yaml config.yaml
# Edit config.yaml (configure bots, roles, and repos[]; token env vars are optional for -dry-run)
export GITHUB_TOKEN_WATCHER=<your-github-token>
GOWORK=off go run ./cmd/overseer-ax -config config.yaml -dry-run -once
```

## Deploying on GKE Standard 1.37+

1. Install **Agent Substrate `v1.0.0`** and **AX `v0.4.0`** on your GKE Standard cluster (include `spiffe://cluster.local/ns/ax-system/sa/ax-server` in Substrate's ingress allowlist).
2. Create a `WorkerPool` and tighten `ax-server`'s `NetworkPolicy`:
   ```bash
   kubectl apply -f deploy/workerpool.yaml
   kubectl apply -f deploy/networkpolicy-ax-server.yaml
   ```
3. Build and push the controller (`images/overseer-ax/Dockerfile`) and runner (`images/runner/Dockerfile`, which embeds `overseer-wrap` onto `ghcr.io/agentexecutor/agy-cli`) images to a registry (e.g. Artifact Registry or GHCR), and pin their `@sha256` digests in `deploy/overseer-ax.yaml` and `config.yaml`.
4. Apply the AX egress gateways (create your LLM API key Secret labeled `ax.io/credential: "true"` first):
   ```bash
   ax apply -f deploy/gateways.yaml
   ```
5. Deploy `overseer-ax`:
   ```bash
   kubectl apply -f deploy/overseer-ax.yaml
   ```
