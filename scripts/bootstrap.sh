#!/usr/bin/env bash
set -euo pipefail

# ============================================================
# One-shot bootstrap for a brand-new server with nothing on it yet.
# Installs git + GitHub CLI, clones go-dbms, then hands off to
# server-setup.sh for everything else.
#
# Usage on a fresh Ubuntu box:
#   curl -fsSL https://raw.githubusercontent.com/JpUnique/go-dbms/main/scripts/bootstrap.sh | bash
#
# Safe to re-run: skips anything already done and re-execs
# server-setup.sh, which is itself idempotent.
# ============================================================

REPO_URL="https://github.com/JpUnique/go-dbms.git"
REPO_DIR="go-dbms"

log() { printf '\n\033[1;32m==> %s\033[0m\n' "$1"; }

log "Installing git"
sudo apt-get update -y
sudo apt-get install -y git curl ca-certificates gnupg

if ! command -v gh >/dev/null 2>&1; then
  log "Installing GitHub CLI"
  sudo install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg | sudo tee /etc/apt/keyrings/githubcli-archive-keyring.gpg >/dev/null
  sudo chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg
  echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
    | sudo tee /etc/apt/sources.list.d/github-cli.list >/dev/null
  sudo apt-get update -y
  sudo apt-get install -y gh
else
  log "GitHub CLI already installed, skipping"
fi

if [ ! -d "$REPO_DIR" ]; then
  log "Cloning $REPO_URL"
  git clone "$REPO_URL" "$REPO_DIR"
else
  log "$REPO_DIR already exists, skipping clone"
fi

cd "$REPO_DIR"
chmod +x scripts/server-setup.sh scripts/auto-deploy.sh

log "Handing off to server-setup.sh"
exec ./scripts/server-setup.sh
