#!/usr/bin/env bash
# Build the US relay image (Dockerfile target usrelay) here, import it into the AWS node's
# containerd over SSH (no registry), and apply deploy/us-relay. Independent of the full US copy
# (deploy/deploy.sh): its own namespace, so it stays when that copy is removed.
#
#   INSTANCE=i-... deploy/us-relay/deploy.sh [--dry-run]      (SSH through SSM, see node.sh)
#   US_SSH=root@host deploy/us-relay/deploy.sh [--dry-run]    (plain SSH)
#
#   RELAY_HOST   the relay's name, default relay.heros-agent.space
#   REDIRECT=1   also send match.heros-agent.space to the China copy (redirect.yaml); only once
#                the synagent namespace is gone
#
# Once, before the first deploy: deploy/us-relay/secrets.sh init, and a DNS record for
# RELAY_HOST pointing at the node (docs/play-china-relay.md).
set -euo pipefail
cd "$(dirname "$0")/../.."
DRY="${1:-}"
HOST=${RELAY_HOST:-relay.heros-agent.space}
[[ "$HOST" =~ ^[a-z0-9.-]+$ ]] || { echo "bad RELAY_HOST" >&2; exit 2; }

[ -z "$(git status --porcelain -- cmd/usrelay internal go.mod go.sum Dockerfile deploy/us-relay)" ] || { echo "commit first: the image is tagged with HEAD" >&2; exit 1; }
TAG=relay-$(git rev-parse --short HEAD)
IMAGE=docker.io/library/synagent-relay:$TAG

# shellcheck source=deploy/us-relay/node.sh
source deploy/us-relay/node.sh

if node "k3s ctr images ls -q | grep -qx '$IMAGE'"; then
  echo "image $IMAGE already on the node"
else
  # The node is a Graviton (arm64) instance.
  docker buildx build --platform linux/arm64 --target usrelay --provenance=false --sbom=false -t "synagent-relay:$TAG" --load .
  docker save "synagent-relay:$TAG" | gzip -1 | node 'gunzip | k3s ctr images import - >/dev/null'
  node "k3s ctr images ls -q | grep -qx '$IMAGE'" || { echo "the import didn't land" >&2; exit 1; }
  echo "image $IMAGE imported"
fi

OUT=$(mktemp)
trap 'rm -f "$OUT"; _cleanup' EXIT
files=(deploy/us-relay/relay.yaml)
[ "${REDIRECT:-}" = 1 ] && files+=(deploy/us-relay/redirect.yaml)
for f in "${files[@]}"; do
  printf -- '---\n'
  sed -E -e "s#^([[:space:]]*image:[[:space:]]*)SYN_RELAY_IMAGE[[:space:]]*\$#\1${IMAGE}#" -e "s#RELAY_HOST#${HOST}#g" "$f" | tr -d '\r'
  printf '\n'
done > "$OUT"
grep -v '^[[:space:]]*#' "$OUT" | grep -Eq "SYN_RELAY_IMAGE|RELAY_HOST" && { echo "unsubstituted placeholder" >&2; exit 1; }

if [ "$DRY" = "--dry-run" ]; then
  node 'k3s kubectl apply --dry-run=server -f -' < "$OUT"
  exit 0
fi
if [ "${REDIRECT:-}" = 1 ] && node 'k3s kubectl get ns synagent >/dev/null 2>&1'; then
  echo "the synagent namespace still exists: delete it before REDIRECT=1 (both would claim match.heros-agent.space)" >&2
  exit 1
fi
node 'k3s kubectl get secret -n synagent-relay relay >/dev/null 2>&1' || { echo "no relay secret on the node: run deploy/us-relay/secrets.sh init first" >&2; exit 1; }
node 'k3s kubectl apply -f -' < "$OUT"

# The mail server admits clients by namespace and label: an additive rule for the relay,
# skipped when it's there already (as deploy/deploy.sh does for the app).
node 'set -e; K="k3s kubectl"
  if ! $K -n heros get networkpolicy mail >/dev/null 2>&1; then echo "no heros/mail NetworkPolicy: nothing to admit the relay to"; exit 0; fi
  if $K -n heros get networkpolicy mail -o json | grep -q "\"kubernetes.io/metadata.name\":\"synagent-relay\""; then echo "mail policy already admits the relay"; exit 0; fi
  PEER="{\"namespaceSelector\":{\"matchLabels\":{\"kubernetes.io/metadata.name\":\"synagent-relay\"}},\"podSelector\":{\"matchLabels\":{\"app.kubernetes.io/name\":\"synagent-relay\"}}}"
  $K -n heros patch networkpolicy mail --type=json -p "[{\"op\":\"add\",\"path\":\"/spec/ingress/-\",\"value\":{\"from\":[$PEER],\"ports\":[{\"port\":587,\"protocol\":\"TCP\"}]}}]"'
node 'k3s kubectl -n synagent-relay rollout status deploy/relay --timeout=180s && k3s kubectl -n synagent-relay get pods,svc,ingress,certificate'

# Unsigned, the relay must answer its health check and refuse everything else.
code=000
for _ in $(seq 1 12); do
  code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "https://$HOST/healthz" || true)
  [ "$code" = 200 ] && break
  sleep 10
done
echo "/healthz $code"
[ "$code" = 200 ]
code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "https://$HOST/google/certs" || true)
echo "/google/certs unsigned $code"
[ "$code" = 401 ]
if [ "${REDIRECT:-}" = 1 ]; then
  loc=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' --max-time 10 "https://match.heros-agent.space/legal/terms?lang=en" || true)
  echo "match.heros-agent.space -> $loc"
fi
echo done
