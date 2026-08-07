#!/usr/bin/env bash
set -euo pipefail

# ============================================================
# go-dbms server bootstrap
#
# Prerequisites (must already be true before running this):
#   1. The server has internet access (netplan/DHCP or static IP
#      already configured and verified — this script cannot fix
#      networking, since it needs the internet itself to run).
#   1a. The office router has a DHCP reservation pinning this
#       server's LAN IP to its MAC address, so it never changes
#       and doesn't need re-adding to main.go's CORS allowlist.
#   2. This repo is cloned on the server and you're running the
#      script from inside it. On a totally fresh box with nothing
#      installed yet, scripts/bootstrap.sh does that part for you:
#        curl -fsSL https://raw.githubusercontent.com/JpUnique/go-dbms/main/scripts/bootstrap.sh | bash
#      Otherwise, clone it yourself and run this directly:
#        git clone https://github.com/JpUnique/go-dbms.git
#        cd go-dbms
#        chmod +x scripts/server-setup.sh
#        ./scripts/server-setup.sh
#
# Safe to re-run: every step checks whether it already happened
# and skips it if so. If it stops asking you to edit .env, just
# fill that in and run it again — it picks up where it left off.
# ============================================================

REACT_REPO_URL="https://github.com/JpUnique/react-dbms.git"
FRONTEND_DIR="../react-dbms"
SERVICE_USER="$(whoami)"
REPO_DIR="$(pwd)"

log()  { printf '\n\033[1;32m==> %s\033[0m\n' "$1"; }
warn() { printf '\033[1;33m!! %s\033[0m\n' "$1"; }

# ---- 0. sanity: internet must already be up ----
log "Checking internet connectivity"
if ! ping -c1 -W3 8.8.8.8 >/dev/null 2>&1; then
  echo "No internet connectivity detected. Configure netplan first, verify with 'ping 8.8.8.8', then re-run this script." >&2
  exit 1
fi

# ---- 1. base packages ----
log "Updating apt and installing base packages"
sudo apt-get update -y
sudo apt-get install -y git curl ufw ca-certificates gnupg

# ---- 2. Docker ----
# Uses the official apt repo directly with an explicit package list, rather
# than the get.docker.com convenience script — that script once tried to
# install an optional "docker-model-plugin" package that didn't exist for
# an EOL Ubuntu release and aborted the whole install. This is more
# predictable across Ubuntu versions.
if ! command -v docker >/dev/null 2>&1; then
  log "Installing Docker"
  sudo install -m 0755 -d /etc/apt/keyrings
  sudo curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
  sudo chmod a+r /etc/apt/keyrings/docker.asc
  echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo "$VERSION_CODENAME") stable" \
    | sudo tee /etc/apt/sources.list.d/docker.list >/dev/null
  sudo apt-get update
  sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
  sudo usermod -aG docker "$SERVICE_USER"
  warn "Added $SERVICE_USER to the docker group — log out/in later for non-sudo docker to work. This script uses 'sudo docker' throughout, so it works regardless."
else
  log "Docker already installed, skipping"
fi
# Belt-and-suspenders: make sure the daemon itself is enabled to start on
# boot, regardless of whether this is a fresh install or a re-run. Combined
# with docker-compose.yml's "restart: unless-stopped" on every service, this
# is what makes the whole stack come back up on its own after a reboot.
sudo systemctl enable --now docker

# ---- 3. Node.js + pnpm ----
if ! command -v node >/dev/null 2>&1; then
  log "Installing Node.js 20.x"
  curl -fsSL https://deb.nodesource.com/setup_20.x | sudo bash -
  sudo apt-get install -y nodejs
else
  log "Node.js already installed ($(node --version)), skipping"
fi

if ! command -v pnpm >/dev/null 2>&1; then
  log "Enabling corepack / pnpm"
  sudo corepack enable
  corepack prepare pnpm@8.10.0 --activate
else
  log "pnpm already installed ($(pnpm --version)), skipping"
fi

# ---- 4. Tailscale ----
if ! command -v tailscale >/dev/null 2>&1; then
  log "Installing Tailscale"
  curl -fsSL https://tailscale.com/install.sh | sh
else
  log "Tailscale already installed, skipping"
fi

if ! sudo tailscale status >/dev/null 2>&1; then
  log "Bringing up Tailscale"
  if [ -n "${TAILSCALE_AUTHKEY:-}" ]; then
    sudo tailscale up --authkey "$TAILSCALE_AUTHKEY"
  else
    warn "No TAILSCALE_AUTHKEY set — open the login URL this prints in a browser to authorize this machine."
    sudo tailscale up
  fi
else
  log "Tailscale already connected, skipping"
fi

TAILSCALE_IP="$(tailscale ip -4)"
log "Tailscale IP: $TAILSCALE_IP"

# ---- 5. Firewall ----
log "Configuring ufw"
sudo ufw allow 22/tcp
sudo ufw allow in on tailscale0

# Open the frontend/backend ports to this server's own LAN so in-office
# staff can reach the app directly, without exposing them to the wider
# internet. Detected from the default-route interface rather than
# hardcoded, so this is correct on any subnet this ends up deployed on.
LAN_IFACE="$(ip route show default | awk '{print $5; exit}')"
LAN_SUBNET="$(ip -o -4 addr show dev "$LAN_IFACE" 2>/dev/null | awk '{print $4; exit}')"
if [ -n "$LAN_SUBNET" ]; then
  log "Allowing frontend/backend ports from local subnet $LAN_SUBNET"
  sudo ufw allow from "$LAN_SUBNET" to any port 3000 proto tcp comment 'frontend (LAN)'
  sudo ufw allow from "$LAN_SUBNET" to any port 4000 proto tcp comment 'backend (LAN)'
else
  warn "Could not detect this server's LAN subnet — ports 3000/4000 are only reachable via Tailscale until a ufw rule is added manually."
fi

sudo ufw --force enable

# ---- 6. Ollama (local embeddings + chat for the RAG feature) ----
# Set SKIP_OLLAMA=true to skip this if you're using Gemini/Groq/Anthropic
# instead (see RAG_EMBED_PROVIDER / RAG_CHAT_PROVIDER in .env).
# Pick up OLLAMA_EMBED_MODEL/OLLAMA_CHAT_MODEL from .env if it exists yet,
# so a rerun after customizing those values pulls the right models.
if [ -f .env ]; then
  set -a
  # shellcheck disable=SC1091
  source .env
  set +a
fi

if [ "${SKIP_OLLAMA:-false}" = "true" ]; then
  log "SKIP_OLLAMA=true — skipping Ollama install"
else
  if ! command -v ollama >/dev/null 2>&1; then
    log "Installing Ollama"
    curl -fsSL https://ollama.com/install.sh | sh
  else
    log "Ollama already installed, skipping"
  fi

  log "Waiting for the Ollama service to accept connections"
  for i in $(seq 1 30); do
    curl -fsS http://localhost:11434/ >/dev/null 2>&1 && break
    sleep 1
  done

  log "Pulling Ollama models (large first-time download — several GB, can take a while)"
  ollama pull "${OLLAMA_EMBED_MODEL:-nomic-embed-text}"
  ollama pull "${OLLAMA_CHAT_MODEL:-llama3.2}"
fi

# ---- 7. Backend .env ----
if [ ! -f .env ]; then
  log "No .env found — creating from .env.example"
  cp .env.example .env
  warn "Edit .env now and fill in every CHANGE_ME value (JWT secrets via 'openssl rand -hex 32', admin credentials), then re-run this script."
  exit 0
fi

if grep -q "CHANGE_ME" .env; then
  warn ".env still has CHANGE_ME placeholders. Edit .env and fill them in, then re-run this script."
  exit 1
fi

# ---- 8. Backend containers ----
log "Starting backend containers (postgres, minio, clamd, backend)"
sudo docker compose up -d --build

log "Container status:"
sudo docker ps -a

# ---- 9. Frontend source ----
if [ ! -d "$FRONTEND_DIR" ]; then
  log "Cloning react-dbms"
  git clone "$REACT_REPO_URL" "$FRONTEND_DIR"
fi

log "Building frontend (auto-detects the backend host from the browser URL — no fixed VITE_API_URL needed)"
(
  cd "$FRONTEND_DIR"
  rm -f .env.production
  pnpm install
  pnpm build
)

# ---- 10. Frontend systemd service ----
log "Installing systemd service for the frontend (survives reboots/crashes)"
FRONTEND_ABS_PATH="$(cd "$FRONTEND_DIR" && pwd)"
sudo tee /etc/systemd/system/react-dbms.service >/dev/null <<EOF
[Unit]
Description=React DBMS Frontend (vite preview)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$SERVICE_USER
WorkingDirectory=$FRONTEND_ABS_PATH
ExecStart=$(command -v npx) vite preview --host 0.0.0.0 --port 3000
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl daemon-reload
sudo systemctl enable --now react-dbms

# ---- 11. SoftEther VPN (remote/home access — Tailscale's free plan caps at 3 users) ----
# Fully self-configuring: all passwords/keys are generated on first run and
# persisted in $SOFTETHER_SECRETS_FILE (root-only) so re-runs reuse them
# instead of rotating credentials already handed out to staff. Placeholder
# accounts (staff01..staff10) are created since real staff usernames aren't
# known yet — rename/replace them later via vpncmd once people are onboarding,
# or override with SOFTETHER_USERS="realname1 realname2 ..." before running.
# In-office staff don't need this at all — they already reach the app directly
# over the LAN at the server's static IP; this is only for staff working from
# home.
log "Setting up SoftEther VPN for remote/home access"

VPNDIR=/usr/local/vpnserver
SOFTETHER_HUB_NAME="${SOFTETHER_HUB_NAME:-OfficeVPN}"
SOFTETHER_PORT="${SOFTETHER_PORT:-443}"
SOFTETHER_SECRETS_FILE="/root/softether-vpn-secrets.env"
SOFTETHER_CREDS_FILE="/root/softether-vpn-credentials.txt"
SOFTETHER_USERS_RECORD="/root/softether-vpn-users-created.txt"
SOFTETHER_USERS="${SOFTETHER_USERS:-staff01 staff02 staff03 staff04 staff05 staff06 staff07 staff08 staff09 staff10}"

if sudo test -f "$SOFTETHER_SECRETS_FILE"; then
  log "Reusing previously generated SoftEther secrets"
  # shellcheck disable=SC1090
  source <(sudo cat "$SOFTETHER_SECRETS_FILE")
else
  log "Generating SoftEther admin/hub passwords and IPsec PSK"
  SOFTETHER_ADMIN_PASSWORD="$(openssl rand -hex 20)"
  SOFTETHER_HUB_PASSWORD="$(openssl rand -hex 20)"
  SOFTETHER_IPSEC_PSK="$(openssl rand -hex 20)"
  sudo tee "$SOFTETHER_SECRETS_FILE" >/dev/null <<EOF
SOFTETHER_ADMIN_PASSWORD=$SOFTETHER_ADMIN_PASSWORD
SOFTETHER_HUB_PASSWORD=$SOFTETHER_HUB_PASSWORD
SOFTETHER_IPSEC_PSK=$SOFTETHER_IPSEC_PSK
EOF
  sudo chmod 600 "$SOFTETHER_SECRETS_FILE"
fi

if [ ! -x "$VPNDIR/vpnserver" ]; then
  log "Installing SoftEther build dependencies"
  sudo apt-get install -y build-essential libncurses-dev libssl-dev libreadline-dev linux-libc-dev zlib1g-dev

  log "Fetching and building SoftEther VPN from source (this takes a few minutes)"
  SOFTETHER_BUILD_DIR="$(mktemp -d)"
  git clone --depth 1 https://github.com/SoftEtherVPN/SoftEtherVPN_Stable.git "$SOFTETHER_BUILD_DIR/src"
  (
    cd "$SOFTETHER_BUILD_DIR/src"
    ./configure
    yes '1' | make
  )

  log "Installing to $VPNDIR"
  sudo mkdir -p "$VPNDIR"
  sudo cp -r "$SOFTETHER_BUILD_DIR/src/bin/vpnserver/." "$VPNDIR/"
  sudo cp "$SOFTETHER_BUILD_DIR/src/bin/vpncmd/vpncmd" "$VPNDIR/"
  sudo chmod 600 "$VPNDIR"/*
  sudo chmod 700 "$VPNDIR/vpnserver" "$VPNDIR/vpncmd"
  rm -rf "$SOFTETHER_BUILD_DIR"
else
  log "SoftEther already built at $VPNDIR, skipping build"
fi

if [ ! -f /etc/systemd/system/softether-vpnserver.service ]; then
  log "Installing SoftEther systemd service"
  sudo tee /etc/systemd/system/softether-vpnserver.service >/dev/null <<EOF
[Unit]
Description=SoftEther VPN Server
After=network.target

[Service]
Type=forking
WorkingDirectory=$VPNDIR
ExecStart=$VPNDIR/vpnserver start
ExecStop=$VPNDIR/vpnserver stop
KillMode=process
Restart=on-failure

[Install]
WantedBy=multi-user.target
EOF
  sudo systemctl daemon-reload
  sudo systemctl enable --now softether-vpnserver
else
  log "SoftEther systemd service already installed, restarting to pick up any changes"
  sudo systemctl restart softether-vpnserver
fi

log "Waiting for vpncmd to be able to reach the server"
for i in $(seq 1 15); do
  "$VPNDIR/vpncmd" localhost /SERVER /PASSWORD: /CMD ServerInfoGet >/dev/null 2>&1 && break
  "$VPNDIR/vpncmd" localhost /SERVER "/PASSWORD:$SOFTETHER_ADMIN_PASSWORD" /CMD ServerInfoGet >/dev/null 2>&1 && break
  sleep 1
done

# Fresh install has a blank admin password; a re-run already has it set.
if "$VPNDIR/vpncmd" localhost /SERVER /PASSWORD: /CMD ServerInfoGet >/dev/null 2>&1; then
  log "Fresh SoftEther install detected — setting admin password"
  "$VPNDIR/vpncmd" localhost /SERVER /PASSWORD: /CMD ServerPasswordSet "$SOFTETHER_ADMIN_PASSWORD"
  SOFTETHER_ADMIN_AUTH="/PASSWORD:$SOFTETHER_ADMIN_PASSWORD"
elif "$VPNDIR/vpncmd" localhost /SERVER "/PASSWORD:$SOFTETHER_ADMIN_PASSWORD" /CMD ServerInfoGet >/dev/null 2>&1; then
  log "SoftEther admin password already configured, reusing it"
  SOFTETHER_ADMIN_AUTH="/PASSWORD:$SOFTETHER_ADMIN_PASSWORD"
else
  warn "Could not authenticate to vpncmd with a blank or with the stored admin password — skipping hub/user setup."
  SOFTETHER_ADMIN_AUTH=""
fi

if [ -n "$SOFTETHER_ADMIN_AUTH" ]; then
  sudo touch "$SOFTETHER_USERS_RECORD"

  # SecureNAT (not a Local Bridge) is used deliberately: it runs entirely
  # inside the VPN Server process and NATs client traffic out through this
  # box's real NIC, so VPN clients can reach the office LAN without
  # touching this server's own network interface config — a bridge setup
  # risks breaking this server's own connectivity if misconfigured.
  SOFTETHER_CMDFILE="$(mktemp)"
  {
    echo "HubCreate $SOFTETHER_HUB_NAME /PASSWORD:$SOFTETHER_HUB_PASSWORD"
    echo "Hub $SOFTETHER_HUB_NAME"
    echo "SecureNatEnable"
    echo "IPsecEnable /L2TP:yes /L2TPRAW:no /ETHERIP:no /PSK:$SOFTETHER_IPSEC_PSK"
    # Only ever create a user once — re-running this script must never
    # silently rotate the password of an account already handed to staff.
    for u in $SOFTETHER_USERS; do
      if sudo grep -qx "$u" "$SOFTETHER_USERS_RECORD" 2>/dev/null; then
        continue
      fi
      pw="$(openssl rand -base64 12)"
      echo "UserCreate $u /GROUP:none /REALNAME:none /NOTE:none"
      echo "UserPasswordSet $u /PASSWORD:$pw"
      echo "$u:$pw" | sudo tee -a "$SOFTETHER_CREDS_FILE" >/dev/null
      echo "$u" | sudo tee -a "$SOFTETHER_USERS_RECORD" >/dev/null
    done
  } > "$SOFTETHER_CMDFILE"

  log "Applying SoftEther hub/user configuration"
  "$VPNDIR/vpncmd" localhost /SERVER "$SOFTETHER_ADMIN_AUTH" /IN:"$SOFTETHER_CMDFILE" || true
  rm -f "$SOFTETHER_CMDFILE"
  [ -f "$SOFTETHER_CREDS_FILE" ] && sudo chmod 600 "$SOFTETHER_CREDS_FILE"

  log "Opening SoftEther VPN ports in ufw"
  sudo ufw allow "$SOFTETHER_PORT"/tcp comment 'SoftEther VPN (SSL)'
  sudo ufw allow 500/udp comment 'SoftEther L2TP/IPsec'
  sudo ufw allow 4500/udp comment 'SoftEther L2TP/IPsec NAT-T'
  sudo ufw allow 1701/udp comment 'SoftEther L2TP/IPsec'
  sudo ufw reload
fi

# ---- 12. Auto-deploy (keeps the server current with origin/main on its own) ----
# A systemd timer checks for new commits every 5 minutes and right after
# boot; if there are any, it pulls and re-runs this same script, which
# rebuilds/restarts the Docker containers and frontend as needed. Combined
# with docker-compose.yml's restart policies and `docker` being enabled on
# boot (step 2), this means: server powers on -> stack comes up on its own
# -> stays current with main without anyone SSHing in.
#
# Runs as root (not $SERVICE_USER) so the 'sudo' calls throughout this
# script never block on an interactive password prompt when fired
# unattended by systemd.
log "Installing auto-deploy timer"
sudo tee /etc/systemd/system/go-dbms-autodeploy.service >/dev/null <<EOF
[Unit]
Description=go-dbms auto-deploy (pull + re-run bootstrap on new commits)

[Service]
Type=oneshot
ExecStart=$REPO_DIR/scripts/auto-deploy.sh
EOF

sudo tee /etc/systemd/system/go-dbms-autodeploy.timer >/dev/null <<'EOF'
[Unit]
Description=Run go-dbms auto-deploy on boot and every 5 minutes

[Timer]
OnBootSec=1min
OnUnitActiveSec=5min
Persistent=true

[Install]
WantedBy=timers.target
EOF

sudo systemctl daemon-reload
sudo systemctl enable --now go-dbms-autodeploy.timer

log "Done"
echo "Backend:  http://$TAILSCALE_IP:4000/dbms/v1"
echo "Frontend: http://$TAILSCALE_IP:3000"
echo
echo "In-office staff: reach the app directly on the LAN — no VPN needed —"
echo "as long as the router has a DHCP reservation pinning this server's IP."
echo
echo "Auto-deploy is active: this server checks origin/main every 5 minutes"
echo "(and right after boot) and pulls + re-applies any new commits on its"
echo "own. Check status with: sudo systemctl status go-dbms-autodeploy.timer"
echo "and logs with: sudo journalctl -u go-dbms-autodeploy.service -n 50"
echo "Disable any time with: sudo systemctl disable --now go-dbms-autodeploy.timer"
echo
echo "Tailscale (this admin device): http://$TAILSCALE_IP:3000"
echo
if [ -n "${SOFTETHER_ADMIN_AUTH:-}" ]; then
  echo "SoftEther VPN (home/remote staff, up to 10 users):"
  echo "  Hub: $SOFTETHER_HUB_NAME | SSL-VPN port: $SOFTETHER_PORT/tcp | L2TP/IPsec: udp/500, udp/4500, udp/1701"
  [ -f "$SOFTETHER_CREDS_FILE" ] && echo "  User credentials: $SOFTETHER_CREDS_FILE (root-only — distribute securely, then delete it)"
  echo
  warn "This only works from outside the office once the office router has (1) a DHCP"
  warn "reservation for this server's LAN IP and (2) a port-forward to it on tcp/$SOFTETHER_PORT"
  warn "(and udp/500, udp/4500, udp/1701 if using L2TP/IPsec)."
else
  echo "SoftEther VPN setup hit an error — check the log above and re-run this script."
fi
