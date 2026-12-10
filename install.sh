#!/usr/bin/env bash
# CC-Bridge installer for Linux: installs or upgrades CC-Bridge as a systemd
# user service, with the bubblewrap sandbox and everything it needs.
#
#   curl -fsSL https://raw.githubusercontent.com/joe-alphafox/cc-bridge/main/install.sh | bash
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

usage() {
  cat <<'EOF'
Usage: install.sh [options]

  --host ADDR        bind address written to the env file (default for a new
                     install: 127.0.0.1; use 0.0.0.0 to listen on the network)
  --port PORT        port written to the env file (default for a new install: 8321)
  --ref REF          branch or tag to build when cloning (default: main)
  --repo URL         repository to clone (default: joe-alphafox/cc-bridge)
  --src-dir DIR      build this checkout instead of cloning
  --prefix DIR       install under DIR/bin and DIR/share/cc-bridge (default: ~/.local)
  --skip-packages    do not install system packages (only check them)
  --no-service       build, check and install the binary only (no systemd service)
  --no-login         do not start the Claude login when the CLI is logged out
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
      --prefix) PREFIX="${2:?--prefix needs a value}"; shift 2 ;;
      --skip-packages) SKIP_PACKAGES=1; shift ;;
      --no-service) NO_SERVICE=1; shift ;;
      --no-login) NO_LOGIN=1; shift ;;
      -h|--help) usage; exit 0 ;;
      *) usage >&2; die "unknown option: $1" ;;
    esac
  done
  if [ -n "$PORT" ] && ! [[ "$PORT" =~ ^[0-9]+$ && "$PORT" -ge 1 && "$PORT" -le 65535 ]]; then
    die "--port must be a number between 1 and 65535"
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
env_get() { [ -f "$ENV_FILE" ] && sed -n "s/^$1=//p" "$ENV_FILE" | tail -n1; }

# env_set KEY VALUE replaces or appends KEY in the env file.
env_set() {
  if grep -q "^$1=" "$ENV_FILE"; then
    sed -i "s|^$1=.*|$1=$2|" "$ENV_FILE"
  else
    printf '%s=%s\n' "$1" "$2" >> "$ENV_FILE"
  fi
}

check_binary() {
  step "Checking the new binary"
  local out
  # Same settings as the service: the env file decides the sandbox mode.
  if ! out=$( (set -a; [ -f "$ENV_FILE" ] && . "$ENV_FILE"; set +a; "$BUILD_DIR/ccbridge" -check) 2>&1); then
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

write_env() {
  mkdir -p "$CONFIG_DIR"
  chmod 700 "$CONFIG_DIR"
  if [ ! -f "$ENV_FILE" ]; then
    local key
    key="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
    (umask 077; printf 'CC_BRIDGE_HOST=%s\nCC_BRIDGE_PORT=%s\nCC_BRIDGE_API_KEY=%s\n' "${HOST:-127.0.0.1}" "${PORT:-8321}" "$key" > "$ENV_FILE")
    NEW_KEY=1
    ok "created $ENV_FILE with a random API key"
  else
    [ -z "$HOST" ] || env_set CC_BRIDGE_HOST "$HOST"
    [ -z "$PORT" ] || env_set CC_BRIDGE_PORT "$PORT"
    ok "kept $ENV_FILE$([ -n "$HOST$PORT" ] && echo ' (host/port updated)')"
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

summary() {
  step "Done"
  info "$NEW_VERSION"
  if [ "$NO_SERVICE" -eq 1 ]; then
    info "binary: $BIN_DIR/ccbridge (no service installed; run it with: $BIN_DIR/ccbridge)"
  else
    info "endpoint:  $SERVICE_URL (Anthropic Messages API: /v1/messages)"
    info "settings:  $ENV_FILE"
    if [ "${NEW_KEY:-0}" -eq 1 ]; then
      info "API key:   $(env_get CC_BRIDGE_API_KEY)"
    else
      info "API key:   in $ENV_FILE (CC_BRIDGE_API_KEY)"
    fi
    info "logs:      journalctl --user -u cc-bridge -f"
    info "upgrade:   run this installer again"
  fi
  [ "${LOGGED_IN:-0}" -eq 1 ] || warn "log in before use: claude auth login"
}

main() {
  trap 'rm -rf "${BUILD_DIR:-}"' EXIT
  parse_args "$@"
  preflight
  install_packages
  check_bwrap
  get_source
  ensure_go
  build
  ensure_claude
  check_binary
  install_binary
  [ "$NO_SERVICE" -eq 1 ] || install_service
  summary
}

main "$@"
