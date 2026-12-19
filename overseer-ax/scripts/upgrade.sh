#!/bin/bash

# Copyright 2026 The Gemini For Kubernetes Development Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit
set -o nounset
set -o pipefail

# Upgrades an existing overseer-ax installation using digest-pinned images.
# Preserves runtime settings in ConfigMap/overseer-ax-config and never touches
# Kubernetes Secrets or AX Gateways/WorkerPools.
#
# Required env vars:
#   CONTROLLER_IMAGE  Digest-pinned controller image (...@sha256:...)
#   RUNNER_IMAGE      Digest-pinned runner image (...@sha256:...; required by AX)
#
# Optional env vars:
#   NAMESPACE         Kubernetes namespace (must be "overseer-ax" to match deploy/overseer-ax.yaml)
#   DEPLOYMENT        Deployment name (default: overseer-ax)
#   CONFIGMAP         ConfigMap name (default: overseer-ax-config)
#   ROLLOUT_TIMEOUT   kubectl rollout status timeout (default: 180s)

: "${CONTROLLER_IMAGE:?CONTROLLER_IMAGE must be set (digest-pinned @sha256:...)}"
: "${RUNNER_IMAGE:?RUNNER_IMAGE must be set (digest-pinned @sha256:...)}"

NAMESPACE="${NAMESPACE:-overseer-ax}"
if [[ "$NAMESPACE" != "overseer-ax" ]]; then
  echo "ERROR: NAMESPACE must be 'overseer-ax' (deploy/overseer-ax.yaml hardcodes namespace: overseer-ax)" >&2
  exit 1
fi
DEPLOYMENT="${DEPLOYMENT:-overseer-ax}"
CONFIGMAP="${CONFIGMAP:-overseer-ax-config}"
ROLLOUT_TIMEOUT="${ROLLOUT_TIMEOUT:-180s}"

validate_digest_ref() {
  local name="$1"
  local value="$2"
  if [[ ! "$value" =~ ^[A-Za-z0-9./:@_-]+@sha256:[a-f0-9]{64}$ ]]; then
    echo "ERROR: ${name} must be a digest-pinned image reference (...@sha256:<64 hex chars>), got: ${value}" >&2
    exit 1
  fi
}

validate_digest_ref "CONTROLLER_IMAGE" "$CONTROLLER_IMAGE"
validate_digest_ref "RUNNER_IMAGE" "$RUNNER_IMAGE"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MANIFEST="${SCRIPT_DIR}/../deploy/overseer-ax.yaml"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

echo "--- Updating agent.image in ConfigMap/${CONFIGMAP} (namespace: ${NAMESPACE}) ---"
kubectl -n "$NAMESPACE" get configmap "$CONFIGMAP" -o go-template='{{with index .data "config.yaml"}}{{.}}{{end}}' > "${TMPDIR}/config.yaml"
if [[ ! -s "${TMPDIR}/config.yaml" ]]; then
  echo "ERROR: ConfigMap/${CONFIGMAP} in namespace ${NAMESPACE} is missing data[\"config.yaml\"]" >&2
  exit 1
fi

CONFIG_CHANGED="$(
  RUNNER_IMAGE="$RUNNER_IMAGE" python3 - "${TMPDIR}/config.yaml" "${TMPDIR}/config.updated.yaml" <<'PY'
import os, re, sys

src, dst = sys.argv[1], sys.argv[2]
new_image = os.environ["RUNNER_IMAGE"]

with open(src, "r", encoding="utf-8") as f:
    lines = f.readlines()

in_agent = False
agent_indent = 0
matches = 0
changed = False
out = []

for line in lines:
    raw = line.rstrip("\r\n")
    stripped = raw.lstrip(" ")
    indent = len(raw) - len(stripped)

    if stripped and not stripped.startswith("#"):
        if indent == 0:
            in_agent = stripped.startswith("agent:")
            agent_indent = indent
        elif in_agent and indent <= agent_indent:
            in_agent = False

    if in_agent and indent == 2:
        m = re.match(r"^(  image:\s*)(\S+)(.*)$", line.rstrip("\r\n"))
        if m:
            matches += 1
            old_val = m.group(2).strip("\"'")
            if old_val != new_image:
                changed = True
            eol = "\r\n" if line.endswith("\r\n") else "\n"
            line = f"{m.group(1)}{new_image}{m.group(3)}{eol}"

    out.append(line)

if matches != 1:
    sys.stderr.write(f"ERROR: expected exactly 1 top-level agent.image entry, found {matches}\n")
    sys.exit(1)

with open(dst, "w", encoding="utf-8") as f:
    f.writelines(out)

print("true" if changed else "false")
PY
)"

if [[ "$CONFIG_CHANGED" == "true" ]]; then
  kubectl -n "$NAMESPACE" create configmap "$CONFIGMAP" \
    --from-file=config.yaml="${TMPDIR}/config.updated.yaml" \
    --dry-run=client -o yaml | kubectl apply -f -
  echo "Updated agent.image to ${RUNNER_IMAGE}"
else
  echo "agent.image already matches ${RUNNER_IMAGE}"
fi

echo "--- Applying ${MANIFEST} with CONTROLLER_IMAGE=${CONTROLLER_IMAGE} ---"
OLD_IMAGE="$(kubectl -n "$NAMESPACE" get deployment "$DEPLOYMENT" -o jsonpath='{.spec.template.spec.containers[?(@.name=="overseer-ax")].image}' 2>/dev/null || true)"

CONTROLLER_IMAGE="$CONTROLLER_IMAGE" python3 - "$MANIFEST" <<'PY' | kubectl apply -f -
import os, sys

with open(sys.argv[1], "r", encoding="utf-8") as f:
    content = f.read()

placeholder = "OVERSEER_AX_IMAGE"
if placeholder not in content:
    sys.stderr.write(f"ERROR: placeholder {placeholder!r} not found in {sys.argv[1]}\n")
    sys.exit(1)

sys.stdout.write(content.replace(placeholder, os.environ["CONTROLLER_IMAGE"]))
PY

if [[ "$OLD_IMAGE" == "$CONTROLLER_IMAGE" && "$CONFIG_CHANGED" == "true" ]]; then
  echo "--- Restarting Deployment/${DEPLOYMENT} to reload updated agent.image ---"
  kubectl -n "$NAMESPACE" rollout restart "deployment/${DEPLOYMENT}"
fi

echo "--- Waiting for Deployment/${DEPLOYMENT} rollout ---"
kubectl -n "$NAMESPACE" rollout status "deployment/${DEPLOYMENT}" --timeout="$ROLLOUT_TIMEOUT"
echo "Upgrade completed successfully!"
