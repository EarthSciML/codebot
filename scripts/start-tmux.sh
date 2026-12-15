#!/usr/bin/env bash
# Build codebot and start the daemon in a new tmux window named "codebot".
# Stop it with Ctrl-C in that window (running codex tasks are aborted and
# retried on the next start). Logs: <data_dir>/logs/codebot.log.
set -euo pipefail
cd "$(dirname "$0")/.."
if [ -z "${TMUX:-}" ]; then
  echo "run this from inside tmux" >&2
  exit 1
fi
if tmux list-windows -F '#W' | grep -qx codebot; then
  echo "a tmux window named 'codebot' already exists; stop it first (Ctrl-C there, then close it)" >&2
  exit 1
fi
go build -o bin/codebot ./cmd/codebot
bin/codebot config check
tmux new-window -d -n codebot -c "$PWD" \
  "bin/codebot run; status=\$?; echo; echo \"codebot exited with status \$status; press Enter to close\"; read"
echo "codebot started in tmux window 'codebot' (on $(hostname))"
