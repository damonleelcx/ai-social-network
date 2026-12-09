#!/usr/bin/env bash
# Sourced by deploy.sh and secrets.sh: defines `node <command>`, which runs a command as root on
# the AWS k3s node over SSH, with stdin passed through (so images and manifests can be streamed).
#
#   US_SSH=user@host [US_SSH_KEY=~/.ssh/key]   plain SSH, if you have it; nothing from AWS is used.
#   INSTANCE=i-...  [US_SSH_USER=root]           otherwise: the node has no key pair, so a one-time
#                                                key is put in place over SSM, SSH goes through an
#                                                SSM port forward with the node's host key pinned
#                                                (read over SSM), and the key is removed on exit.
#                                                Needs the AWS CLI and its session-manager-plugin.
set -euo pipefail
_here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
_dir=$(mktemp -d)
_cleanup() {
  if [ -n "${_ssm_pid:-}" ]; then kill "$_ssm_pid" 2>/dev/null || true; fi
  if [ -n "${_tag:-}" ]; then
    "$_here/../ssm.sh" "for f in /root/.ssh/authorized_keys /home/*/.ssh/authorized_keys; do [ -f \"\$f\" ] && sed -i '/ $_tag\$/d' \"\$f\"; done; true" >/dev/null || echo "warning: remove the deploy key tagged $_tag from the node by hand" >&2
  fi
  rm -rf "$_dir"
}
trap _cleanup EXIT

if [ -n "${US_SSH:-}" ]; then
  _ssh=(ssh -o BatchMode=yes ${US_SSH_KEY:+-i "$US_SSH_KEY"} "$US_SSH")
  _sudo=""
  [[ "$US_SSH" == root@* ]] || _sudo="sudo -n"
else
  : "${INSTANCE:?set INSTANCE (or US_SSH)}"
  user=${US_SSH_USER:-root}
  [[ "$user" =~ ^[a-z_][a-z0-9_-]*$ ]] || { echo "bad US_SSH_USER" >&2; exit 2; }
  _tag="synagent-relay-deploy-$$-$RANDOM"
  ssh-keygen -q -t ed25519 -N '' -C "$_tag" -f "$_dir/key"
  pub=$(cat "$_dir/key.pub")
  hostkey=$("$_here/../ssm.sh" "set -e; h=\$(getent passwd $user | cut -d: -f6); install -d -m 700 -o $user \"\$h/.ssh\";
    echo '$pub' >> \"\$h/.ssh/authorized_keys\"; chown $user \"\$h/.ssh/authorized_keys\"; chmod 600 \"\$h/.ssh/authorized_keys\";
    cut -d' ' -f1,2 /etc/ssh/ssh_host_ed25519_key.pub" | sed 's/[[:space:]]*$//' | grep -m1 '^ssh-ed25519 ' || true)  # Windows aws CLI ends lines with CR
  [[ "$hostkey" == ssh-ed25519\ * ]] || { echo "couldn't read the node's host key over SSM" >&2; exit 1; }
  port=$((20000 + RANDOM % 20000))
  echo "[127.0.0.1]:$port $hostkey" > "$_dir/known_hosts"
  aws ssm start-session --target "$INSTANCE" --document-name AWS-StartPortForwardingSession \
    --parameters "portNumber=22,localPortNumber=$port" >/dev/null &
  _ssm_pid=$!
  _ssh=(ssh -o BatchMode=yes -o IdentitiesOnly=yes -i "$_dir/key" -o UserKnownHostsFile="$_dir/known_hosts" -o StrictHostKeyChecking=yes -p "$port" "$user@127.0.0.1")
  _sudo=""
  [ "$user" = root ] || _sudo="sudo -n"
  for _ in $(seq 1 30); do "${_ssh[@]}" true 2>/dev/null && break; sleep 1; done
  "${_ssh[@]}" true
fi

# node <shell command>: runs it as root on the node, stdin passed through.
node() {
  # Base64 on the wire: no quoting rules of any remote shell apply to the command.
  local b64
  b64=$(printf '%s' "export KUBECONFIG=/etc/rancher/k3s/k3s.yaml; $1" | base64 | tr -d '\n')
  # shellcheck disable=SC2029 # expanded here on purpose: b64 is only [A-Za-z0-9+/=]
  "${_ssh[@]}" "$_sudo bash -c \"\$(echo $b64 | base64 -d)\""
}
