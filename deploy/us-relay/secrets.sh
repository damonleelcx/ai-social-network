#!/usr/bin/env bash
# The relay's secrets, as plain Kubernetes Secrets on the AWS node. No value is ever printed,
# put on a command line, or kept on this machine.
#
#   deploy/us-relay/secrets.sh init
#       Makes namespace synagent-relay and, if missing, secret relay with a new SYN_RELAY_SECRET
#       (openssl rand -hex 32, on the node). With MAIL_SECRET and MAIL_KEY, also secret
#       relay-mail: SYN_RELAY_SMTP_PASSWORD copied in-cluster from key MAIL_KEY of secret
#       MAIL_SECRET in namespace heros (the mail server's own secret holding
#       support@heros-agent.space's password). Without them it lists heros' secret names to
#       choose from. ROTATE=1 replaces an existing relay secret (then copy it to China again).
#
#   CN_HOST=root@121.43.114.65 CN_KEY=~/.ssh/suki_cn deploy/us-relay/secrets.sh copy-to-cn
#       Streams SYN_RELAY_SECRET from the AWS node into the China copy's synagent secret,
#       node to node through this machine's pipes, then restarts the China web and worker pods.
#
# Reaches the AWS node like deploy.sh does (INSTANCE=... or US_SSH=..., see node.sh).
set -euo pipefail
cd "$(dirname "$0")/../.."
cmd=${1:-}
[ "$cmd" = init ] || [ "$cmd" = copy-to-cn ] || { echo "usage: secrets.sh init|copy-to-cn" >&2; exit 2; }

# shellcheck source=deploy/us-relay/node.sh
source deploy/us-relay/node.sh

if [ "$cmd" = init ]; then
  node "set -e; K='k3s kubectl'
    \$K create namespace synagent-relay --dry-run=client -o yaml | \$K apply -f - >/dev/null
    if \$K -n synagent-relay get secret relay >/dev/null 2>&1 && [ '${ROTATE:-}' != 1 ]; then
      echo 'secret relay: already there (ROTATE=1 replaces it)'
    else
      umask 077; f=\$(mktemp)
      openssl rand -hex 32 | tr -d '\n' > \"\$f\"
      \$K -n synagent-relay create secret generic relay --from-file=SYN_RELAY_SECRET=\"\$f\" --dry-run=client -o yaml | \$K apply -f - >/dev/null
      shred -u \"\$f\" 2>/dev/null || rm -f \"\$f\"
      echo 'secret relay: made a new SYN_RELAY_SECRET'
    fi"
  if [ -n "${MAIL_SECRET:-}" ] && [ -n "${MAIL_KEY:-}" ]; then
    [[ "$MAIL_SECRET" =~ ^[a-z0-9.-]+$ && "$MAIL_KEY" =~ ^[A-Za-z0-9._-]+$ ]] || { echo "bad MAIL_SECRET or MAIL_KEY" >&2; exit 2; }
    # The value stays base64 from one Secret's data to the other's: never decoded, never shown.
    node "set -e; K='k3s kubectl'
      v=\$(\$K -n heros get secret '$MAIL_SECRET' -o jsonpath='{.data.$MAIL_KEY}')
      [ -n \"\$v\" ] || { echo 'heros/$MAIL_SECRET has no key $MAIL_KEY' >&2; exit 1; }
      printf 'apiVersion: v1\nkind: Secret\nmetadata: {name: relay-mail, namespace: synagent-relay}\ndata:\n  SYN_RELAY_SMTP_PASSWORD: %s\n' \"\$v\" | \$K apply -f - >/dev/null
      echo 'secret relay-mail: copied from heros/$MAIL_SECRET'"
  else
    echo "Mail: set MAIL_SECRET and MAIL_KEY to the mail server's secret and the key that holds"
    echo "support@heros-agent.space's password, and run init again. Secrets in namespace heros:"
    node 'k3s kubectl -n heros get secrets -o custom-columns=NAME:.metadata.name,KEYS:.data --no-headers | sed -E "s/map\[//; s/:[^ ]+( |\])/ /g"' || true
  fi
  echo
  echo "Next, once: copy the relay secret into the China copy (nothing is shown):"
  echo "  CN_HOST=root@121.43.114.65 CN_KEY=~/.ssh/suki_cn $( [ -n "${US_SSH:-}" ] && echo "US_SSH=$US_SSH" || echo "INSTANCE=$INSTANCE") deploy/us-relay/secrets.sh copy-to-cn"
  exit 0
fi

: "${CN_HOST:?set CN_HOST}"
CN=(ssh -o BatchMode=yes ${CN_KEY:+-i "$CN_KEY"} "$CN_HOST")
# Base64 in, base64 kept: the China node writes it into the Secret's data from a 0600 file.
node "k3s kubectl -n synagent-relay get secret relay -o jsonpath='{.data.SYN_RELAY_SECRET}'" \
  | "${CN[@]}" 'set -e; umask 077; f=$(mktemp); v=$(cat); [ -n "$v" ] || { echo "got nothing from the AWS node" >&2; exit 1; }
      printf "{\"data\":{\"SYN_RELAY_SECRET\":\"%s\"}}" "$v" > "$f"
      k3s kubectl -n synagent patch secret synagent --type merge --patch-file "$f" >/dev/null
      shred -u "$f" 2>/dev/null || rm -f "$f"
      k3s kubectl -n synagent rollout restart deploy/synagent-web deploy/synagent-worker >/dev/null
      echo "China: SYN_RELAY_SECRET set in the synagent secret; web and worker restarting"'
