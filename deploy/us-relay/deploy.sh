#!/usr/bin/env bash
# Build the US relay image (Dockerfile target usrelay), push it to ECR, and deploy it to the AWS
# k3s node over SSM, pinned by digest. Independent of the full US copy (deploy/deploy.sh): it has
# its own namespace, so it stays when that copy is removed.
#
#   INSTANCE=i-... [RELAY_HOST=relay.heros-agent.space] deploy/us-relay/deploy.sh [--dry-run]
#
# Once, before the first deploy:
#   - the secret synagent/relay in AWS Secrets Manager with property SYN_RELAY_SECRET (the same
#     value as SYN_RELAY_SECRET in the China copy's synagent secret);
#   - a DNS record for RELAY_HOST pointing at the node (see docs/play-china-relay.md).
set -euo pipefail
cd "$(dirname "$0")/../.."
DRY="${1:-}"
REGION=${REGION:-us-east-1}
HOST=${RELAY_HOST:-relay.heros-agent.space}
export INSTANCE="${INSTANCE:?set INSTANCE}"
[[ "$HOST" =~ ^[a-z0-9.-]+$ ]] || { echo "bad RELAY_HOST" >&2; exit 2; }

[ -z "$(git status --porcelain -- cmd/usrelay internal/relay go.mod go.sum Dockerfile deploy/us-relay)" ] || { echo "commit first: the image is tagged with HEAD" >&2; exit 1; }
ACCOUNT=$(aws sts get-caller-identity --query Account --output text)
REG="$ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
# The same ECR repository as the app, under its own tags: the node already pulls from it.
TAG=relay-$(git rev-parse --short HEAD)
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$REG" >/dev/null
if ! aws ecr describe-images --repository-name synagent --image-ids imageTag="$TAG" --region "$REGION" >/dev/null 2>&1; then
  docker buildx build --platform linux/arm64 --target usrelay --provenance=false --sbom=false -t "$REG/synagent:$TAG" --push .
fi
DIGEST=$(aws ecr describe-images --repository-name synagent --image-ids imageTag="$TAG" --region "$REGION" --query 'imageDetails[0].imageDigest' --output text)
IMAGE="$REG/synagent@$DIGEST"
echo "image $IMAGE ($TAG)"

OUT=$(mktemp)
trap 'rm -f "$OUT"' EXIT
sed -E -e "s#^([[:space:]]*image:[[:space:]]*)SYN_RELAY_IMAGE[[:space:]]*\$#\1${IMAGE}#" -e "s#RELAY_HOST#${HOST}#g" deploy/us-relay/relay.yaml | tr -d '\r' > "$OUT"
grep -Eq "SYN_RELAY_IMAGE|RELAY_HOST" "$OUT" && { echo "unsubstituted placeholder" >&2; exit 1; }
SUM=$(sha256sum "$OUT" | cut -d' ' -f1)
PAYLOAD=$(gzip -9 < "$OUT" | base64 | tr -d '\n')

APPLY="k3s kubectl apply -f /opt/synagent-relay/relay.yaml"
[ "$DRY" = "--dry-run" ] && APPLY="k3s kubectl apply --dry-run=server -f /opt/synagent-relay/relay.yaml"

deploy/ssm.sh "$(cat <<REMOTE
set -euo pipefail
K="k3s kubectl"
mkdir -p /opt/synagent-relay
echo '${PAYLOAD}' | base64 -d | gunzip > /opt/synagent-relay/relay.yaml
got=\$(sha256sum /opt/synagent-relay/relay.yaml | cut -d' ' -f1)
[ "\$got" = "${SUM}" ] || { echo "checksum mismatch: manifest truncated in transit" >&2; exit 1; }
${APPLY}
if [ "${DRY}" != "--dry-run" ]; then
  \$K -n synagent-relay rollout status deploy/relay --timeout=180s
  \$K -n synagent-relay get pods,svc,ingress,certificate,externalsecret
fi
REMOTE
)"

if [ "$DRY" != "--dry-run" ]; then
  # Unsigned, the relay must answer its health check and refuse everything else.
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
fi
echo done
