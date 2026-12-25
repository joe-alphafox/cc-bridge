#!/usr/bin/env bash
# CC-Bridge installer for Linux: installs or upgrades CC-Bridge as a systemd
# user service, with the bubblewrap sandbox and everything it needs.
#
#   curl -fsSL https://raw.githubusercontent.com/joe-alphafox/cc-bridge/main/install.sh | bash
#   ... | bash -s -- --tunnel bridge.example.com   # fixed URL on your domain
#   ... | bash -s -- --tunnel t1.example.com --tunnel-token-file FILE
#                    # a tunnel created in the Cloudflare dashboard or by
#                    # deploy/deploy-fleet.py: no Cloudflare login here
#   ./install.sh [options]          # from a checkout: builds that checkout
#
# Steps (each one is skipped when already done, so running it again upgrades):
#   1. system packages: bubblewrap, git, curl, tar, ca-certificates (sudo)
#   2. check that bubblewrap can create its namespaces
#   3. source: this checkout, or a clone in ~/.local/share/cc-bridge/src
#   4. Go toolchain (go.mod version) in ~/.local/share/cc-bridge/go if needed
#   5. build, and check the new binary runs the Claude CLI in the sandbox
#   6. Claude Code CLI (official installer) and its login
#   7. ~/.local/bin/ccbridge, ~/.config/cc-bridge/env (random API key),
#      systemd user unit, lingering (start at boot), restart, health check
#   8. Cloudflare Tunnel as a second user service: an anonymous quick tunnel by
#      default, a named tunnel on your domain with --tunnel HOSTNAME, or none
# At the end it prints the local, LAN and tunnel URLs and the API key.
set -euo pipefail

REPO_URL="${CC_BRIDGE_REPO:-https://github.com/joe-alphafox/cc-bridge.git}"
REF="main"
PREFIX="$HOME/.local"
SRC_DIR=""
HOST=""
PORT=""
SKIP_PACKAGES=0
NO_SERVICE=0
NO_LOGIN=0
TUNNEL=""
TUNNEL_NAME="cc-bridge"
TUNNEL_TOKEN_FILE=""
TUNNEL_UNIT="cc-bridge-tunnel.service"
TUNNEL_MARK="# Managed by cc-bridge install.sh"
BACKEND=""
NODE=""
NPM=""
SDK_HOST_PATH=""

usage() {
  cat <<'EOF'
Usage: install.sh [options]

  --host ADDR        bind address written to the env file (default for a new
                     install: 0.0.0.0, reachable on the LAN with the API key;
                     127.0.0.1 for this machine only)
  --port PORT        port written to the env file (default for a new install: 8321)
  --ref REF          branch or tag to build when cloning (default: main)
  --repo URL         repository to clone (default: joe-alphafox/cc-bridge)
  --src-dir DIR      build this checkout instead of cloning
  --backend BACKEND  how Claude Code runs: cli (default) or sdk (Claude Agent
                     SDK; installs sdk-host and needs Node 20+)
  --prefix DIR       install under DIR/bin and DIR/share/cc-bridge (default: ~/.local)
  --skip-packages    do not install system packages (only check them)
  --no-service       build, check and install the binary only (no systemd service; not with --backend sdk)
  --no-login         do not start the Claude login when the CLI is logged out
  --tunnel VALUE     Cloudflare Tunnel for a public HTTPS URL:
                       quick     anonymous trycloudflare.com URL, no account
                                 needed (the default). For testing: Cloudflare
                                 does not support streaming (SSE) on it and
                                 gives no uptime guarantee; the URL changes
                                 when the tunnel restarts
                       HOSTNAME  e.g. bridge.example.com on a domain in your
                                 Cloudflare account: fixed URL, streaming works;
                                 the first run asks you to authorize cloudflared
                                 in a browser
                       none      no tunnel (removes one set up by this script)
                     Default: the tunnel chosen before (CC_BRIDGE_TUNNEL in the
                     env file), else an existing tunnel service, else quick.
  --tunnel-name NAME name of the Cloudflare tunnel (default: cc-bridge)
  --tunnel-token-file FILE
                     run a tunnel that already exists in Cloudflare (created
                     in the dashboard, or by deploy/deploy-fleet.py) with its
                     token, read from FILE: no cloudflared login on this
                     machine, and the machine can only run that tunnel. Its
                     public hostname is set in Cloudflare; pass it with
                     --tunnel HOSTNAME. The token is kept in
                     ~/.config/cc-bridge/tunnel-token and used on later runs
                     with the same hostname
  -h, --help         show this help
EOF
}

if [ -t 1 ]; then
  C_B=$'\e[1m' C_G=$'\e[32m' C_Y=$'\e[33m' C_R=$'\e[31m' C_0=$'\e[0m'
else
  C_B="" C_G="" C_Y="" C_R="" C_0=""
fi
step() { printf '\n%s==> %s%s\n' "$C_B" "$*" "$C_0"; }
info() { printf '    %s\n' "$*"; }
ok()   { printf '    %s✓%s %s\n' "$C_G" "$C_0" "$*"; }
warn() { printf '    %s!%s %s\n' "$C_Y" "$C_0" "$*" >&2; }
die()  { printf '\n%sError:%s %s\n' "$C_R" "$C_0" "$*" >&2; exit 1; }

have() { command -v "$1" >/dev/null 2>&1; }

# version_ge A B: A >= B (dotted versions).
version_ge() { [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -n1)" = "$2" ]; }

parse_args() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --host) HOST="${2:?--host needs a value}"; shift 2 ;;
      --port) PORT="${2:?--port needs a value}"; shift 2 ;;
      --ref) REF="${2:?--ref needs a value}"; shift 2 ;;
      --repo) REPO_URL="${2:?--repo needs a value}"; shift 2 ;;
      --src-dir) SRC_DIR="${2:?--src-dir needs a value}"; shift 2 ;;
      --backend) BACKEND="${2:?--backend needs a value}"; shift 2 ;;
      --prefix) PREFIX="${2:?--prefix needs a value}"; shift 2 ;;
      --skip-packages) SKIP_PACKAGES=1; shift ;;
      --no-service) NO_SERVICE=1; shift ;;
      --no-login) NO_LOGIN=1; shift ;;
      --tunnel) TUNNEL="${2:?--tunnel needs a value}"; shift 2 ;;
      --tunnel-name) TUNNEL_NAME="${2:?--tunnel-name needs a value}"; shift 2 ;;
      --tunnel-token-file) TUNNEL_TOKEN_FILE="${2:?--tunnel-token-file needs a value}"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) usage >&2; die "unknown option: $1" ;;
    esac
  done
  if [ -n "$PORT" ] && ! [[ "$PORT" =~ ^[0-9]+$ && "$PORT" -ge 1 && "$PORT" -le 65535 ]]; then
    die "--port must be a number between 1 and 65535"
  fi
  if [ -n "$TUNNEL" ]; then
    [ "$NO_SERVICE" -eq 0 ] || die "--tunnel needs the service (drop --no-service)"
    validate_tunnel
  fi
  [[ "$TUNNEL_NAME" =~ ^[A-Za-z0-9._-]+$ ]] || die "--tunnel-name: use letters, digits, '.', '_' and '-'"
  case "$BACKEND" in ""|cli|sdk) ;; *) die "--backend: use cli or sdk" ;; esac
  if [ -n "$TUNNEL_TOKEN_FILE" ]; then
    case "$TUNNEL" in
      ""|none|quick) die "--tunnel-token-file needs --tunnel HOSTNAME (the public hostname of that tunnel)" ;;
    esac
    [ -r "$TUNNEL_TOKEN_FILE" ] || die "--tunnel-token-file: cannot read $TUNNEL_TOKEN_FILE"
  fi
  BIN_DIR="$PREFIX/bin"
  DATA_DIR="$PREFIX/share/cc-bridge"
  CONFIG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/cc-bridge"
  ENV_FILE="$CONFIG_DIR/env"
  UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
  # The service and the checks find the Claude CLI here.
  export PATH="$HOME/.local/bin:$BIN_DIR:$PATH"
}

preflight() {
  step "Checking the system"
  [ "$(uname -s)" = "Linux" ] || die "this installer is for Linux. On macOS use the menu bar app or build from source (see README); the sandbox is Linux only."
  case "$(uname -m)" in
    x86_64|amd64) GOARCH=amd64 ;;
    aarch64|arm64) GOARCH=arm64 ;;
    *) die "unsupported architecture $(uname -m) (amd64 and arm64 are supported)" ;;
  esac
  if [ "$(id -u)" -eq 0 ]; then
    SUDO=""
    warn "running as root: CC-Bridge will run as root's user service. A normal user account is recommended."
  elif have sudo; then
    SUDO="sudo"
  else
    SUDO=""
  fi
  if [ "$NO_SERVICE" -eq 0 ] && ! have systemctl; then
    die "systemd is required for the service (or use --no-service)"
  fi
  ok "Linux $GOARCH, user $(id -un)"
}

# as_root runs a command as root (directly, or with sudo).
as_root() {
  if [ "$(id -u)" -eq 0 ]; then
    "$@"
  elif [ -n "$SUDO" ]; then
    sudo "$@"
  else
    return 1
  fi
}

install_packages() {
  step "System packages"
  local missing=() cmd
  for cmd in bwrap git curl tar sha256sum; do
    have "$cmd" || missing+=("$cmd")
  done
  [ -e /etc/ssl/certs/ca-certificates.crt ] || [ -e /etc/pki/tls/certs/ca-bundle.crt ] || missing+=("ca-certificates")

  local pm=""
  for p in apt-get dnf yum pacman zypper; do
    if have "$p"; then pm="$p"; break; fi
  done

  if [ ${#missing[@]} -eq 0 ]; then
    ok "bubblewrap $(bwrap --version 2>/dev/null | awk '{print $2}'), git, curl, tar present"
    # Installed as a dependency of desktop packages, bubblewrap could be
    # removed by "apt autoremove"; mark it as wanted.
    if [ "$pm" = "apt-get" ] && [ "$SKIP_PACKAGES" -eq 0 ] && apt-mark showauto 2>/dev/null | grep -qx bubblewrap; then
      if as_root apt-mark manual bubblewrap >/dev/null 2>&1; then
        ok "bubblewrap marked as manually installed (kept by apt autoremove)"
      else
        warn "bubblewrap could be removed by 'apt autoremove'; run: sudo apt-mark manual bubblewrap"
      fi
    fi
    return
  fi

  local pkgs=() m
  for m in "${missing[@]}"; do
    case "$m" in
      bwrap) pkgs+=(bubblewrap) ;;
      sha256sum) pkgs+=(coreutils) ;;
      *) pkgs+=("$m") ;;
    esac
  done
  info "missing: ${missing[*]}"
  [ "$SKIP_PACKAGES" -eq 0 ] || die "missing packages: ${pkgs[*]} (install them, or run without --skip-packages)"
  [ -n "$pm" ] || die "no supported package manager found; install these packages: ${pkgs[*]}"
  if [ "$(id -u)" -ne 0 ] && [ -z "$SUDO" ]; then
    die "sudo is needed to install: ${pkgs[*]} (install them as root, then run this again)"
  fi
  info "installing ${pkgs[*]} with $pm (may ask for your sudo password)"
  case "$pm" in
    apt-get)
      as_root env DEBIAN_FRONTEND=noninteractive apt-get update -qq
      as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${pkgs[@]}" ;;
    dnf|yum) as_root "$pm" install -y -q "${pkgs[@]}" ;;
    pacman) as_root pacman -S --needed --noconfirm "${pkgs[@]}" ;;
    zypper) as_root zypper --non-interactive install "${pkgs[@]}" ;;
  esac
  for cmd in "${missing[@]}"; do
    [ "$cmd" = "ca-certificates" ] || have "$cmd" || die "$cmd still missing after installing packages"
  done
  ok "installed ${pkgs[*]}"
}

check_bwrap() {
  step "Bubblewrap sandbox"
  local err
  if err=$(bwrap --unshare-pid --unshare-ipc --unshare-uts --ro-bind / / true 2>&1); then
    ok "bwrap can create namespaces"
    return
  fi
  warn "bwrap failed: $err"
  if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = "1" ]; then
    die "AppArmor blocks unprivileged user namespaces and bwrap has no AppArmor profile. Install bubblewrap from your distribution's packages (sudo apt install --reinstall bubblewrap), which brings the profile."
  fi
  if [ "$(cat /proc/sys/kernel/unprivileged_userns_clone 2>/dev/null)" = "0" ]; then
    die "unprivileged user namespaces are disabled. Enable them: sudo sysctl -w kernel.unprivileged_userns_clone=1 (and add it to /etc/sysctl.d to keep it)."
  fi
  if [ "$(cat /proc/sys/user/max_user_namespaces 2>/dev/null)" = "0" ]; then
    die "user namespaces are disabled (user.max_user_namespaces=0). Enable them: sudo sysctl -w user.max_user_namespaces=15000"
  fi
  if [ -f /.dockerenv ] || grep -qa container= /proc/1/environ 2>/dev/null; then
    die "this looks like a container, which usually forbids the namespaces bwrap needs. Install on the host, or set CC_BRIDGE_SANDBOX=off in $ENV_FILE and use --skip-packages."
  fi
  die "bubblewrap cannot create its sandbox on this system (see the error above)."
}

get_source() {
  step "Source"
  if [ -z "$SRC_DIR" ]; then
    local self="${BASH_SOURCE[0]:-}"
    if [ -n "$self" ] && [ -f "$self" ]; then
      local dir
      dir="$(cd "$(dirname "$self")" && pwd)"
      if [ -f "$dir/go.mod" ] && [ -f "$dir/src/main.go" ]; then
        SRC_DIR="$dir"
      fi
    fi
  fi
  if [ -n "$SRC_DIR" ]; then
    [ -f "$SRC_DIR/go.mod" ] && [ -f "$SRC_DIR/src/main.go" ] || die "$SRC_DIR is not a CC-Bridge checkout"
    ok "building $SRC_DIR$(git -C "$SRC_DIR" rev-parse --short HEAD 2>/dev/null | sed 's/^/ @ /')"
    return
  fi
  SRC_DIR="$DATA_DIR/src"
  if [ -d "$SRC_DIR/.git" ]; then
    git -C "$SRC_DIR" remote set-url origin "$REPO_URL"
    git -C "$SRC_DIR" fetch -q --depth 1 origin "$REF"
    git -C "$SRC_DIR" checkout -q --force FETCH_HEAD
  else
    rm -rf "$SRC_DIR"
    mkdir -p "$DATA_DIR"
    git clone -q --depth 1 --branch "$REF" "$REPO_URL" "$SRC_DIR"
  fi
  ok "$REPO_URL $REF @ $(git -C "$SRC_DIR" rev-parse --short HEAD)"
}

# go_version prints the version of the go binary $1 (e.g. 1.25.5), or nothing.
go_version() {
  "$1" env GOVERSION 2>/dev/null | sed -n 's/^go\([0-9][0-9.]*\).*/\1/p'
}

ensure_go() {
  step "Go toolchain"
  local need g v
  need="$(sed -n 's/^go \([0-9][0-9.]*\).*/\1/p' "$SRC_DIR/go.mod" | head -n1)"
  [ -n "$need" ] || die "cannot read the Go version from go.mod"
  for g in "$(command -v go 2>/dev/null || true)" "$HOME/.local/go/bin/go" "/usr/local/go/bin/go" "$DATA_DIR/go/bin/go"; do
    [ -n "$g" ] && [ -x "$g" ] || continue
    v="$(go_version "$g")"
    if [ -n "$v" ] && version_ge "$v" "$need"; then
      GO="$g"
      ok "go $v ($g)"
      return
    fi
  done
  info "go >= $need not found; downloading go $need to $DATA_DIR/go"
  local url="https://dl.google.com/go/go${need}.linux-${GOARCH}.tar.gz" tmp sum
  tmp="$(mktemp -d)"
  sum="$(curl -fsSL "$url.sha256")" || { rm -rf "$tmp"; die "cannot get the checksum of $url"; }
  curl -fsSL -o "$tmp/go.tar.gz" "$url" || { rm -rf "$tmp"; die "cannot download $url"; }
  if ! echo "${sum%% *}  $tmp/go.tar.gz" | sha256sum -c --quiet -; then
    rm -rf "$tmp"
    die "checksum mismatch for $url"
  fi
  mkdir -p "$DATA_DIR"
  rm -rf "$DATA_DIR/go"
  tar -C "$DATA_DIR" -xzf "$tmp/go.tar.gz"
  rm -rf "$tmp"
  GO="$DATA_DIR/go/bin/go"
  ok "go $(go_version "$GO") ($GO, checksum verified)"
}

build() {
  step "Building CC-Bridge"
  local version
  version="$(tr -d '[:space:]' < "$SRC_DIR/VERSION")"
  BUILD_DIR="$(mktemp -d)"
  (cd "$SRC_DIR" && GOTOOLCHAIN=local CGO_ENABLED=0 "$GO" build -trimpath -ldflags "-X main.Version=$version" -o "$BUILD_DIR/ccbridge" ./src)
  NEW_VERSION="$("$BUILD_DIR/ccbridge" -version)"
  ok "$NEW_VERSION"
}

# ensure_node finds a Node.js 20+ for the SDK backend, downloading a
# checksum-verified Node release into $DATA_DIR/node when none is installed.
ensure_node() {
  step "Node.js"
  local c v
  for c in "${CC_BRIDGE_NODE:-}" "$(command -v node 2>/dev/null || true)" \
      "$DATA_DIR/node/bin/node" "$HOME/.local/bin/node" "/usr/local/bin/node"; do
    [ -n "$c" ] && [ -x "$c" ] || continue
    v="$("$c" -v 2>/dev/null | sed 's/^v//')"
    if [ -n "$v" ] && version_ge "$v" "20.0.0"; then
      NODE="$c"
      NPM="$(dirname "$c")/npm"
      [ -x "$NPM" ] || NPM="$(command -v npm 2>/dev/null || true)"
      [ -n "$NPM" ] || die "found node $c but no npm beside it; install npm"
      ok "node $v ($c)"
      return
    fi
  done

  local nodever="${CC_BRIDGE_NODE_VERSION:-22.22.1}" narch name url tmp sum
  case "$GOARCH" in
    amd64) narch=x64 ;;
    arm64) narch=arm64 ;;
    *) die "no Node.js build for $GOARCH" ;;
  esac
  name="node-v${nodever}-linux-${narch}"
  url="https://nodejs.org/dist/v${nodever}/${name}.tar.gz"
  info "node >= 20 not found; downloading $nodever to $DATA_DIR/node"
  tmp="$(mktemp -d)"
  curl -fsSL -o "$tmp/$name.tar.gz" "$url" || { rm -rf "$tmp"; die "cannot download $url"; }
  sum="$(curl -fsSL "https://nodejs.org/dist/v${nodever}/SHASUMS256.txt" | awk -v f="$name.tar.gz" '$2 == f { print $1 }')"
  [ -n "$sum" ] || { rm -rf "$tmp"; die "cannot read the Node checksum for $name.tar.gz"; }
  if ! echo "$sum  $tmp/$name.tar.gz" | sha256sum -c --quiet -; then
    rm -rf "$tmp"
    die "checksum mismatch for $url"
  fi
  rm -rf "$DATA_DIR/node"
  mkdir -p "$DATA_DIR/node"
  tar -xzf "$tmp/$name.tar.gz" -C "$DATA_DIR/node" --strip-components=1 || { rm -rf "$tmp"; die "cannot unpack $name"; }
  rm -rf "$tmp"
  NODE="$DATA_DIR/node/bin/node"
  NPM="$DATA_DIR/node/bin/npm"
  ok "node $("$NODE" -v) ($NODE, checksum verified)"
}

# prepare_sdk_host installs the Node Agent SDK host under $DATA_DIR/sdk-host.
prepare_sdk_host() {
  step "SDK host"
  SDK_HOST_PATH="$DATA_DIR/sdk-host/host.mjs"
  local new="$DATA_DIR/sdk-host.new" old="$DATA_DIR/sdk-host"
  # Install beside the old host and swap only after npm ci succeeds; a failed
  # upgrade must leave the working SDK host in place.
  rm -rf "$new"
  mkdir -p "$new"
  cp "$SRC_DIR/sdk-host/package.json" "$SRC_DIR/sdk-host/package-lock.json" "$SRC_DIR/sdk-host/host.mjs" "$new/"
  info "installing the Agent SDK (npm ci)"
  if ! (cd "$new" && PATH="$(dirname "$NODE"):$PATH" "$NPM" ci --no-audit --no-fund); then
    rm -rf "$new"
    die "npm ci failed in $new (the previous SDK host was left in place)"
  fi
  rm -rf "$old"
  mv "$new" "$old"
  ok "$SDK_HOST_PATH"
}

find_claude() {
  CLAUDE="$(command -v claude 2>/dev/null || true)"
  [ -n "$CLAUDE" ] || { [ -x "$HOME/.local/bin/claude" ] && CLAUDE="$HOME/.local/bin/claude"; } || true
}

ensure_claude() {
  step "Claude Code CLI"
  find_claude
  if [ -z "$CLAUDE" ]; then
    info "not found; installing with the official installer (https://claude.ai/install.sh)"
    curl -fsSL https://claude.ai/install.sh | bash
    find_claude
    [ -n "$CLAUDE" ] || die "the Claude CLI is still not found after installing it"
  fi
  # The native installer puts it in ~/.local/bin, where the service looks.
  ok "$("$CLAUDE" --version 2>/dev/null | head -n1) ($CLAUDE)"

  if "$CLAUDE" auth status --json 2>/dev/null | grep -Eq '"loggedIn": *true'; then
    ok "logged in"
    LOGGED_IN=1
    return
  fi
  LOGGED_IN=0
  if [ "$NO_LOGIN" -eq 0 ] && (: </dev/tty >/dev/tty) 2>/dev/null; then
    info "not logged in; starting the Claude login (follow the link it shows)"
    if "$CLAUDE" auth login </dev/tty >/dev/tty 2>&1 && "$CLAUDE" auth status --json 2>/dev/null | grep -Eq '"loggedIn": *true'; then
      ok "logged in"
      LOGGED_IN=1
      return
    fi
  fi
  warn "the Claude CLI is not logged in; requests will fail until you run: claude auth login"
}

# env_get KEY prints KEY's value from the env file.
env_get() { [ -f "$ENV_FILE" ] || return 0; sed -n "s/^$1=//p" "$ENV_FILE" | tail -n1; }

# env_set KEY VALUE replaces or appends KEY in the env file.
env_set() {
  if grep -q "^$1=" "$ENV_FILE"; then
    sed -i "s|^$1=.*|$1=$2|" "$ENV_FILE"
  else
    printf '%s=%s\n' "$1" "$2" >> "$ENV_FILE"
  fi
}

# validate_tunnel normalizes and checks $TUNNEL.
validate_tunnel() {
  TUNNEL="$(printf '%s' "$TUNNEL" | tr '[:upper:]' '[:lower:]')"
  TUNNEL="${TUNNEL#https://}"; TUNNEL="${TUNNEL%/}"
  case "$TUNNEL" in
    none|quick) ;;
    *) [[ "$TUNNEL" =~ ^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$ ]] || die "--tunnel: \"$TUNNEL\" is not a hostname (e.g. bridge.example.com), quick or none" ;;
  esac
}

# existing_tunnel prints the tunnel of an existing cc-bridge-tunnel unit (also
# one set up by hand): its hostname, "quick", or nothing.
existing_tunnel() {
  local unit="$UNIT_DIR/$TUNNEL_UNIT" cfg
  [ -f "$unit" ] || return 0
  if grep -q -- '--url ' "$unit"; then
    echo quick
    return
  fi
  cfg="$(sed -n 's/.*--config \([^ ]*\).*/\1/p' "$unit" | head -n1)"
  cfg="${cfg//%h/$HOME}"
  if [ -n "$cfg" ] && [ -f "$cfg" ]; then
    sed -n 's/^[ -]*hostname: *\([^ #]*\).*/\1/p' "$cfg" | head -n1
  fi
}

# choose_tunnel decides the tunnel: --tunnel, else the previous choice
# (CC_BRIDGE_TUNNEL in the env file), else an existing tunnel service, else
# an anonymous quick tunnel.
choose_tunnel() {
  [ "$NO_SERVICE" -eq 0 ] || { TUNNEL=none; return; }
  if [ -z "$TUNNEL" ]; then
    TUNNEL="$(env_get CC_BRIDGE_TUNNEL || true)"
  fi
  if [ -z "$TUNNEL" ]; then
    TUNNEL="$(existing_tunnel)"
  fi
  TUNNEL="${TUNNEL:-quick}"
  validate_tunnel
}

check_binary() {
  step "Checking the new binary"
  local out
  # Same settings as the service: the env file decides the sandbox mode. The
  # selected backend is applied inline (not written to the env file until the
  # check succeeds, so a failed upgrade cannot change the old service).
  if ! out=$( (set -a; [ -f "$ENV_FILE" ] && . "$ENV_FILE"; set +a;
      export CC_BRIDGE_BACKEND="$BACKEND"
      if [ "$BACKEND" = sdk ]; then
        export CC_BRIDGE_SDK_HOST="$SDK_HOST_PATH" CC_BRIDGE_NODE="$NODE"
      fi
      "$BUILD_DIR/ccbridge" -check) 2>&1); then
    printf '%s\n' "$out" >&2
    die "the new binary cannot run the Claude CLI (nothing was replaced)"
  fi
  ok "$(printf '%s\n' "$out" | grep -o 'Sandbox: .*' | tail -n1)"
  if [ "$(env_get CC_BRIDGE_SANDBOX)" = "off" ]; then
    warn "CC_BRIDGE_SANDBOX=off in $ENV_FILE: the CLI runs without the sandbox (remove that line to use it)"
  fi
}

install_binary() {
  step "Installing the binary"
  mkdir -p "$BIN_DIR"
  if [ -f "$BIN_DIR/ccbridge" ]; then
    cp -p "$BIN_DIR/ccbridge" "$BIN_DIR/ccbridge.prev"
    info "previous version kept as $BIN_DIR/ccbridge.prev ($("$BIN_DIR/ccbridge.prev" -version 2>/dev/null || echo unknown))"
  fi
  install -m 755 "$BUILD_DIR/ccbridge" "$BIN_DIR/.ccbridge.new"
  mv -f "$BIN_DIR/.ccbridge.new" "$BIN_DIR/ccbridge"
  rm -rf "$BUILD_DIR"
  ok "$BIN_DIR/ccbridge"
}

new_key() { head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n'; }

write_env() {
  mkdir -p "$CONFIG_DIR"
  chmod 700 "$CONFIG_DIR"
  if [ ! -f "$ENV_FILE" ]; then
    (umask 077; printf 'CC_BRIDGE_HOST=%s\nCC_BRIDGE_PORT=%s\nCC_BRIDGE_API_KEY=%s\n' "${HOST:-0.0.0.0}" "${PORT:-8321}" "$(new_key)" > "$ENV_FILE")
    ok "created $ENV_FILE with a random API key"
  else
    [ -z "$HOST" ] || env_set CC_BRIDGE_HOST "$HOST"
    [ -z "$PORT" ] || env_set CC_BRIDGE_PORT "$PORT"
    ok "kept $ENV_FILE$([ -n "$HOST$PORT" ] && echo ' (host/port updated)')"
  fi
  # Anything reachable from outside needs the key.
  if [ -z "$(env_get CC_BRIDGE_API_KEY)" ]; then
    case "$(env_get CC_BRIDGE_HOST)" in
      127.*|localhost|::1|"") [ "$TUNNEL" = none ] || { env_set CC_BRIDGE_API_KEY "$(new_key)"; ok "added a random API key (the tunnel makes the bridge public)"; } ;;
      *) env_set CC_BRIDGE_API_KEY "$(new_key)"; ok "added a random API key (the bridge listens on the network)" ;;
    esac
  fi
}

# user_systemctl runs systemctl --user, pointing it at the user manager when
# the session has no XDG_RUNTIME_DIR (e.g. sudo -i or some SSH setups).
user_systemctl() {
  if [ -z "${XDG_RUNTIME_DIR:-}" ] && [ -d "/run/user/$(id -u)" ]; then
    XDG_RUNTIME_DIR="/run/user/$(id -u)" systemctl --user "$@"
  else
    systemctl --user "$@"
  fi
}

install_service() {
  step "Service"
  write_env

  mkdir -p "$UNIT_DIR"
  if [ "$BIN_DIR" = "$HOME/.local/bin" ]; then
    cp "$SRC_DIR/deploy/cc-bridge.service" "$UNIT_DIR/cc-bridge.service"
  else
    sed -e "s|%h/.local/bin/ccbridge|$BIN_DIR/ccbridge|" "$SRC_DIR/deploy/cc-bridge.service" > "$UNIT_DIR/cc-bridge.service"
  fi
  ok "$UNIT_DIR/cc-bridge.service"

  if [ "$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null)" != "yes" ]; then
    if loginctl enable-linger "$(id -un)" 2>/dev/null || as_root loginctl enable-linger "$(id -un)" 2>/dev/null; then
      ok "lingering enabled: the service starts at boot without logging in"
    else
      warn "could not enable lingering; the service only runs while you are logged in (sudo loginctl enable-linger $(id -un))"
    fi
  else
    ok "lingering already enabled (starts at boot)"
  fi

  user_systemctl daemon-reload || die "cannot reach the systemd user manager (log in directly as $(id -un), not via su)"
  user_systemctl enable -q cc-bridge.service
  if user_systemctl is-active -q cc-bridge.service; then
    info "restarting (running requests may take up to 2 minutes to finish first)"
  fi
  user_systemctl restart cc-bridge.service

  local host port url i
  host="$(env_get CC_BRIDGE_HOST)"; port="$(env_get CC_BRIDGE_PORT)"
  case "${host:-127.0.0.1}" in 0.0.0.0|::|"") host=127.0.0.1 ;; esac
  case "$host" in *:*) host="[$host]" ;; esac
  url="http://$host:${port:-8321}"
  for i in $(seq 1 30); do
    if curl -fsS -m 2 "$url/health" >/dev/null 2>&1; then
      ok "running: $url/health is OK"
      HEALTH_OK=1
      break
    fi
    sleep 1
  done
  if [ "${HEALTH_OK:-0}" -ne 1 ]; then
    user_systemctl --no-pager status cc-bridge.service | tail -n 15 >&2 || true
    die "the service did not become healthy; see: journalctl --user -u cc-bridge -e"
  fi
  SERVICE_URL="$url"
}

ensure_cloudflared() {
  CLOUDFLARED="$(command -v cloudflared 2>/dev/null || true)"
  if [ -z "$CLOUDFLARED" ]; then
    local url="https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-$GOARCH"
    info "cloudflared not found; downloading $url"
    mkdir -p "$BIN_DIR"
    curl -fsSL -o "$BIN_DIR/.cloudflared.new" "$url" || die "cannot download cloudflared"
    chmod 755 "$BIN_DIR/.cloudflared.new"
    if ! "$BIN_DIR/.cloudflared.new" --version >/dev/null 2>&1; then
      rm -f "$BIN_DIR/.cloudflared.new"
      die "the downloaded cloudflared does not run"
    fi
    mv -f "$BIN_DIR/.cloudflared.new" "$BIN_DIR/cloudflared"
    CLOUDFLARED="$BIN_DIR/cloudflared"
  fi
  ok "$("$CLOUDFLARED" --version 2>/dev/null | head -n1) ($CLOUDFLARED)"
}

# named_tunnel sets up tunnel $TUNNEL_NAME for hostname $TUNNEL to port $1:
# authorization (once), tunnel (created or reused), DNS record, config file.
named_tunnel() {
  local port="$1" cfdir="$HOME/.cloudflared" id out
  if [ ! -f "$cfdir/cert.pem" ]; then
    info "authorize cloudflared for your Cloudflare account: open the link below,"
    info "choose the domain of $TUNNEL and click Authorize (this is needed once)"
    "$CLOUDFLARED" tunnel login || die "Cloudflare authorization failed"
  fi
  id="$("$CLOUDFLARED" tunnel list --name "$TUNNEL_NAME" --output json 2>/dev/null | grep -m1 -oE '"id": *"[0-9a-f-]{36}"' | grep -oE '[0-9a-f-]{36}' || true)"
  if [ -z "$id" ]; then
    out="$("$CLOUDFLARED" tunnel create "$TUNNEL_NAME" 2>&1)" || { printf '%s\n' "$out" >&2; die "cannot create tunnel $TUNNEL_NAME"; }
    id="$(printf '%s\n' "$out" | grep -oE 'with id [0-9a-f-]{36}' | grep -oE '[0-9a-f-]{36}')"
    ok "created tunnel $TUNNEL_NAME ($id)"
  else
    ok "using tunnel $TUNNEL_NAME ($id)"
  fi
  [ -f "$cfdir/$id.json" ] || die "the credentials of tunnel $TUNNEL_NAME ($cfdir/$id.json) are not on this machine: it was created elsewhere. Use --tunnel-name with another name."
  # Never overwrites an existing record. A hostname outside the authorized
  # domain would get that domain appended; catch it.
  out="$("$CLOUDFLARED" tunnel route dns "$TUNNEL_NAME" "$TUNNEL" 2>&1)" || {
    printf '%s\n' "$out" >&2
    die "cannot point $TUNNEL at the tunnel. If $TUNNEL already has a DNS record, delete it in the Cloudflare dashboard (or choose another hostname) and run this again."
  }
  if ! printf '%s\n' "$out" | grep -qF " $TUNNEL "; then
    printf '%s\n' "$out" >&2
    die "Cloudflare created a different record than $TUNNEL: the hostname is not on the domain you authorized ($cfdir/cert.pem). Delete that record, then remove cert.pem and run this again to authorize the right domain."
  fi
  ok "DNS: $TUNNEL -> tunnel $TUNNEL_NAME"
  TUNNEL_CONFIG="$CONFIG_DIR/cloudflared.yml"
  cat > "$TUNNEL_CONFIG" <<EOF
# Cloudflare Tunnel for CC-Bridge, written by install.sh
tunnel: $id
credentials-file: $cfdir/$id.json

ingress:
  - hostname: $TUNNEL
    service: http://localhost:$port
  - service: http_status:404
EOF
  "$CLOUDFLARED" tunnel --config "$TUNNEL_CONFIG" ingress validate >/dev/null 2>&1 || die "invalid tunnel config $TUNNEL_CONFIG"
  ok "$TUNNEL_CONFIG"
}

# token_tunnel_id prints the tunnel ID inside the tunnel token in file $1
# (base64 of {"a": account, "t": tunnel, "s": secret}), or nothing.
token_tunnel_id() {
  tr -d ' \r\n' < "$1" | base64 -d 2>/dev/null | grep -oE '"t": *"[0-9a-f-]{36}"' | grep -oE '[0-9a-f-]{36}' || true
}

# use_token_tunnel tells whether $TUNNEL runs with a tunnel token: one given
# now (--tunnel-token-file), or the one kept for this hostname before.
use_token_tunnel() {
  [ -n "$TUNNEL_TOKEN_FILE" ] && return 0
  [ -f "$CONFIG_DIR/tunnel-token" ] && [ "$(env_get CC_BRIDGE_TUNNEL_TOKEN_HOST)" = "$TUNNEL" ]
}

# forget_tunnel_token removes a kept tunnel token (another tunnel is used now).
forget_tunnel_token() {
  if [ -f "$CONFIG_DIR/tunnel-token" ]; then
    rm -f "$CONFIG_DIR/tunnel-token"
    ok "removed the tunnel token of $(env_get CC_BRIDGE_TUNNEL_TOKEN_HOST) ($CONFIG_DIR/tunnel-token)"
  fi
  if [ -f "$ENV_FILE" ] && grep -q '^CC_BRIDGE_TUNNEL_TOKEN_HOST=' "$ENV_FILE"; then
    sed -i '/^CC_BRIDGE_TUNNEL_TOKEN_HOST=/d' "$ENV_FILE"
  fi
}

# token_tunnel keeps the tunnel token in $CONFIG_DIR/tunnel-token and
# writes an empty cloudflared config (so ~/.cloudflared/config.yml is not
# loaded; the tunnel's routes are set in Cloudflare).
token_tunnel() {
  local token="$CONFIG_DIR/tunnel-token" id
  if [ -n "$TUNNEL_TOKEN_FILE" ]; then
    id="$(token_tunnel_id "$TUNNEL_TOKEN_FILE")"
    [ -n "$id" ] || die "$TUNNEL_TOKEN_FILE does not hold a Cloudflare tunnel token (the long base64 string from the dashboard's \"Install connector\" command, or from deploy-fleet.py)"
    if [ "$(cd "$(dirname "$TUNNEL_TOKEN_FILE")" && pwd -P)/$(basename "$TUNNEL_TOKEN_FILE")" != "$(cd "$CONFIG_DIR" && pwd -P)/tunnel-token" ]; then
      (umask 077; tr -d ' \r\n' < "$TUNNEL_TOKEN_FILE" > "$token.new") && mv -f "$token.new" "$token"
    fi
    chmod 600 "$token"
    env_set CC_BRIDGE_TUNNEL_TOKEN_HOST "$TUNNEL"
  else
    id="$(token_tunnel_id "$token")"
    [ -n "$id" ] || die "$token does not hold a Cloudflare tunnel token; run again with --tunnel-token-file FILE"
  fi
  ok "tunnel $id with its token ($token); its routes are set in Cloudflare"
  "$CLOUDFLARED" tunnel run --help 2>/dev/null | grep -q -- '--token-file' \
    || die "$CLOUDFLARED is too old for --token-file; update cloudflared (or remove it, and this script downloads the latest)"
  TUNNEL_CONFIG="$CONFIG_DIR/cloudflared-token.yml"
  printf '# Tunnel run with its token (written by install.sh): a config of its own,\n# so that ~/.cloudflared/config.yml is not used; routes are set in Cloudflare\nno-autoupdate: true\n' > "$TUNNEL_CONFIG"
}

setup_tunnel() {
  step "Cloudflare Tunnel"
  local unit="$UNIT_DIR/$TUNNEL_UNIT"
  if [ "$TUNNEL" = none ]; then
    if [ -f "$unit" ] && grep -qF "$TUNNEL_MARK" "$unit"; then
      user_systemctl disable --now -q "$TUNNEL_UNIT" || true
      rm -f "$unit" "$BIN_DIR/cc-bridge-url"
      user_systemctl daemon-reload
      ok "tunnel service removed"
    elif [ -f "$unit" ]; then
      warn "left $unit alone (not set up by this script)"
    else
      info "none (--tunnel quick or --tunnel HOSTNAME gives the bridge a public HTTPS URL)"
    fi
    env_set CC_BRIDGE_TUNNEL none
    forget_tunnel_token
    return
  fi

  ensure_cloudflared
  local port execstart restart_sec content t0 i log code keep=0
  port="$(env_get CC_BRIDGE_PORT)"; port="${port:-8321}"
  if [ "$TUNNEL" = quick ]; then
    info "anonymous quick tunnel (no Cloudflare account; --tunnel HOSTNAME for a fixed URL on your domain)"
    # A config of our own (no ingress rules): otherwise cloudflared also loads
    # ~/.cloudflared/config.yml (e.g. left by a named tunnel), whose ingress
    # rules then answer every request to the quick tunnel with 404.
    TUNNEL_CONFIG="$CONFIG_DIR/cloudflared-quick.yml"
    printf '# Quick tunnel (written by install.sh): a config of its own, so that\n# ~/.cloudflared/config.yml is not used\nno-autoupdate: true\n' > "$TUNNEL_CONFIG"
    execstart="$CLOUDFLARED tunnel --no-autoupdate --config $TUNNEL_CONFIG --url http://localhost:$port"
    # Each restart asks Cloudflare for a new quick tunnel, and those requests
    # are rate-limited (HTTP 429): retry slowly.
    restart_sec=60
    forget_tunnel_token
  elif use_token_tunnel; then
    token_tunnel
    execstart="$CLOUDFLARED tunnel --no-autoupdate --config $TUNNEL_CONFIG run --token-file $CONFIG_DIR/tunnel-token"
    restart_sec=10
  else
    forget_tunnel_token
    named_tunnel "$port"
    execstart="$CLOUDFLARED tunnel --no-autoupdate --config $TUNNEL_CONFIG run $TUNNEL_NAME"
    restart_sec=10
  fi
  content="$(cat <<EOF
$TUNNEL_MARK (--tunnel $TUNNEL)
[Unit]
Description=Cloudflare Tunnel for CC-Bridge ($TUNNEL)
After=cc-bridge.service network-online.target
Wants=cc-bridge.service network-online.target

[Service]
ExecStart=$execstart
Restart=always
RestartSec=$restart_sec

[Install]
WantedBy=default.target
EOF
)"
  # A running quick tunnel whose unit is unchanged keeps running: restarting
  # it would change its URL (and ask Cloudflare for a new one).
  if [ "$TUNNEL" = quick ] && [ -f "$unit" ] && [ "$(cat "$unit")" = "$content" ] \
    && user_systemctl is-active -q "$TUNNEL_UNIT" 2>/dev/null; then
    keep=1
  fi
  printf '%s\n' "$content" > "$unit"
  # cc-bridge-url prints the current public URL (a quick tunnel's changes).
  if [ "$TUNNEL" = quick ]; then
    printf '#!/bin/sh\n# Current public URL of the CC-Bridge quick tunnel (written by install.sh)\njournalctl --user -u %s -o cat --no-pager -n 1000 | grep -oE '"'"'https://[a-z0-9-]+\\.trycloudflare\\.com'"'"' | tail -n1\n' "$TUNNEL_UNIT" > "$BIN_DIR/cc-bridge-url"
  else
    printf '#!/bin/sh\n# Public URL of CC-Bridge (written by install.sh)\necho https://%s\n' "$TUNNEL" > "$BIN_DIR/cc-bridge-url"
  fi
  chmod 755 "$BIN_DIR/cc-bridge-url"
  env_set CC_BRIDGE_TUNNEL "$TUNNEL"

  t0="$(date +%s)"
  user_systemctl daemon-reload
  user_systemctl enable -q "$TUNNEL_UNIT"
  if [ "$keep" -eq 1 ]; then
    # Look for the URL since the running tunnel started.
    t0="$(date -d "$(user_systemctl show -p ActiveEnterTimestamp --value "$TUNNEL_UNIT")" +%s 2>/dev/null || echo 0)"
    ok "quick tunnel already running (not restarted, so its URL stays)"
  else
    user_systemctl restart "$TUNNEL_UNIT"
  fi
  for i in $(seq 1 45); do
    log="$(journalctl --user -u "$TUNNEL_UNIT" --since "@$t0" -o cat --no-pager 2>/dev/null || true)"
    if [ "$TUNNEL" = quick ]; then
      TUNNEL_URL="$(printf '%s\n' "$log" | grep -oE 'https://[a-z0-9-]+\.trycloudflare\.com' | tail -n1 || true)"
    elif printf '%s\n' "$log" | grep -q 'Registered tunnel connection'; then
      TUNNEL_URL="https://$TUNNEL"
    fi
    [ -n "${TUNNEL_URL:-}" ] && break
    if printf '%s\n' "$log" | grep -q 'status 429'; then
      break
    fi
    sleep 1
  done
  if [ -z "${TUNNEL_URL:-}" ]; then
    printf '%s\n' "$log" | tail -n 8 >&2
    if printf '%s\n' "$log" | grep -q 'status 429'; then
      warn "Cloudflare is rate-limiting new quick tunnels from this machine (HTTP 429); the service retries every minute (cc-bridge-url prints the URL once it is up), or use --tunnel HOSTNAME"
    else
      warn "the tunnel did not connect yet; see: journalctl --user -u ${TUNNEL_UNIT%.service} -e"
    fi
    return
  fi
  ok "connected: $TUNNEL_URL"
  for i in $(seq 1 15); do
    code="$(curl -s -o /dev/null -m 10 -w '%{http_code}' "$TUNNEL_URL/health" || true)"
    case "$code" in
      200) ok "$TUNNEL_URL/health is OK"; return ;;
      302|401|403) ok "$TUNNEL_URL answers (HTTP $code: protected by Cloudflare Access)"; return ;;
    esac
    sleep 2
  done
  warn "$TUNNEL_URL/health did not answer from here yet (HTTP ${code:-none}); new DNS names can take a few minutes to resolve"
}

# lan_ip prints this machine's address on its default route.
lan_ip() {
  ip -4 -o route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p'
}

summary() {
  step "Done: $NEW_VERSION"
  if [ "$NO_SERVICE" -eq 1 ]; then
    info "binary: $BIN_DIR/ccbridge (no service installed; run it with: $BIN_DIR/ccbridge)"
    [ "${LOGGED_IN:-0}" -eq 1 ] || warn "log in before use: claude auth login"
    return
  fi
  local host port key lan base
  host="$(env_get CC_BRIDGE_HOST)"; port="$(env_get CC_BRIDGE_PORT)"; port="${port:-8321}"
  key="$(env_get CC_BRIDGE_API_KEY)"
  printf '\n'
  info "${C_B}Local:${C_0}    $SERVICE_URL"
  case "${host:-127.0.0.1}" in
    0.0.0.0|::)
      lan="$(lan_ip)"
      if [ -n "$lan" ]; then info "${C_B}LAN:${C_0}      http://$lan:$port"; else info "${C_B}LAN:${C_0}      (no network address found)"; fi ;;
    127.*|localhost|::1)
      info "${C_B}LAN:${C_0}      not reachable: listening on $host only (run again with --host 0.0.0.0)" ;;
    *)
      info "${C_B}LAN:${C_0}      http://$host:$port" ;;
  esac
  if [ -n "${TUNNEL_URL:-}" ]; then
    info "${C_B}Tunnel:${C_0}   $TUNNEL_URL$([ "$TUNNEL" = quick ] && echo '  (anonymous quick tunnel)')"
  elif [ "$TUNNEL" != none ]; then
    info "${C_B}Tunnel:${C_0}   not connected yet ($([ "$TUNNEL" = quick ] && echo 'run cc-bridge-url later; ')journalctl --user -u ${TUNNEL_UNIT%.service} -e)"
  else
    info "${C_B}Tunnel:${C_0}   none (run again with --tunnel quick or --tunnel bridge.example.com)"
  fi
  if [ -n "$key" ]; then info "${C_B}API key:${C_0}  $key"; else info "${C_B}API key:${C_0}  none (local use only)"; fi
  base="${TUNNEL_URL:-$SERVICE_URL}"
  printf '\n'
  info "Try it:"
  info "  curl $base/v1/messages $([ -n "$key" ] && printf -- '-H "x-api-key: %s" ' "$key")-H 'content-type: application/json' \\"
  info "    -d '{\"model\":\"claude-haiku-5-5\",\"max_tokens\":50,\"messages\":[{\"role\":\"user\",\"content\":\"Hello\"}]}'"
  info "SDKs: base URL $base, API key as above"
  printf '\n'
  info "settings: $ENV_FILE   logs: journalctl --user -u cc-bridge -f   upgrade: run this script again"
  if [ "$TUNNEL" = quick ]; then
    printf '\n'
    warn "${C_B}The tunnel is an anonymous Cloudflare quick tunnel, meant for testing:${C_0}"
    warn "  - streaming is not supported: Cloudflare does not support Server-Sent Events on quick"
    warn "    tunnels, so streaming requests (\"stream\": true: Claude Code, most agents) may break"
    warn "  - no uptime guarantee, and a new URL whenever the tunnel restarts (cc-bridge-url prints the current one)"
    warn "  For a fixed URL with streaming, use a domain in your Cloudflare account:"
    warn "    run this script again with --tunnel bridge.example.com (the choice is remembered)"
  fi
  [ "${LOGGED_IN:-0}" -eq 1 ] || warn "log in before use: claude auth login"
}

main() {
  trap 'rm -rf "${BUILD_DIR:-}"' EXIT
  parse_args "$@"
  if [ -z "$BACKEND" ]; then
    BACKEND="$(env_get CC_BRIDGE_BACKEND || true)"
    BACKEND="${BACKEND:-cli}"
  fi
  case "$BACKEND" in cli|sdk) ;; *) die "CC_BRIDGE_BACKEND in $ENV_FILE is not cli or sdk" ;; esac
  if [ "$BACKEND" = sdk ] && [ "$NO_SERVICE" -eq 1 ]; then
    die "--backend sdk needs the service (drop --no-service)"
  fi
  preflight
  choose_tunnel
  install_packages
  check_bwrap
  get_source
  ensure_go
  build
  if [ "$BACKEND" = sdk ]; then
    ensure_node
    prepare_sdk_host
  fi
  ensure_claude
  if [ "$NO_SERVICE" -eq 0 ]; then write_env; fi
  # Check the new binary with the selected backend before persisting the
  # backend into the env file: a failed check must leave the old service's
  # config intact. The check below applies the same values inline.
  check_binary
  if [ "$NO_SERVICE" -eq 0 ]; then
    env_set CC_BRIDGE_BACKEND "$BACKEND"
    if [ "$BACKEND" = sdk ]; then
      env_set CC_BRIDGE_SDK_HOST "$SDK_HOST_PATH"
      env_set CC_BRIDGE_NODE "$NODE"
    fi
  fi
  install_binary
  if [ "$NO_SERVICE" -eq 0 ]; then
    install_service
    setup_tunnel
  fi
  summary
}

main "$@"
