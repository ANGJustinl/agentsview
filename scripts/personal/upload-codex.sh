#!/bin/sh
set -eu
base="$HOME/.local/share/agentsview-device"
exec 9>"$base/sync.lock"
flock -n 9 || exit 75
. "$base/identity.env"
test -d "$HOME/.codex" || exit 75
cd "$HOME/.codex"
set --
for root in sessions archived_sessions; do
    if test -d "$root"; then set -- "$@" "$root"; fi
done
test "$#" -gt 0 || exit 75
exec rsync -rt --no-links --chmod='Du=rwx,Dg=rx,Do=,Fu=rw,Fg=r,Fo=' --timeout=300 --include='*/' --include='rollout-*.jsonl' --include='rollout-*.jsonl.zst' --exclude='*' -e "ssh -F /dev/null -i $base/device_key -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=$base/known_hosts" -- "$@" "${AV_UPLOADER:?}@${AV_UPLOAD_HOST:?}:."
