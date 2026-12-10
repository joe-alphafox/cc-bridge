#!/usr/bin/env python3
"""Deploy CC-Bridge to several machines, each with its own Cloudflare Tunnel.

For each machine in the hosts file (NAME and SSH target per line), with a
domain in your Cloudflare account:

  1. Cloudflare (API, from this machine): tunnel "cc-bridge-NAME", its route
     NAME.DOMAIN -> http://localhost:PORT, and the DNS record NAME.DOMAIN
     (each created, or reused when it is already there)
  2. the machine (SSH): its tunnel token, then install.sh with
     --tunnel NAME.DOMAIN --tunnel-token-file: the machine needs no
     Cloudflare login and can only run its own tunnel
  3. checks from here: https://NAME.DOMAIN/health, and that a request
     without the API key is refused

Running it again upgrades the machines and changes nothing in Cloudflare
that is already right. Only Python 3 (standard library) and ssh are needed.

The Cloudflare API token (Account: Cloudflare Tunnel Edit; Zone: DNS Edit
and Zone Read for the domain) is read from --cf-token-file (default
~/.config/cc-bridge/cf-api-token) or CLOUDFLARE_API_TOKEN. It stays here.

  deploy/deploy-fleet.py --domain example.com --hosts hosts.txt
  deploy/deploy-fleet.py --domain example.com --hosts hosts.txt --only t3 --dry-run
  deploy/deploy-fleet.py --domain example.com --hosts hosts.txt --only t9 --remove

hosts.txt:
  # NAME  SSH target (anything ssh accepts, incl. aliases from ~/.ssh/config)
  t1  ubuntu@10.0.0.11
  t2  gpu-box-2

Results (URL and API key of each machine) go to --out (default
./fleet-out/results.tsv), and the full log of each machine to
--out/NAME.log; both are readable by you only, as they hold API keys.
"""

import argparse
import concurrent.futures
import http.client
import json
import os
import re
import shlex
import socket
import ssl
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

API = "https://api.cloudflare.com/client/v4"
NAME_RE = re.compile(r"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
TOKEN_PATH = "~/.config/cc-bridge/tunnel-token"  # on the machine; install.sh keeps it there
HERE = os.path.dirname(os.path.abspath(__file__))

# What "install.sh --tunnel none" does to the tunnel, without rebuilding:
# stop and remove the tunnel service set up by install.sh, forget the token.
REMOVE_TUNNEL = r"""
u=~/.config/systemd/user/cc-bridge-tunnel.service e=~/.config/cc-bridge/env
systemctl --user disable --now cc-bridge-tunnel.service >/dev/null 2>&1 || true
if [ -f "$u" ] && grep -q 'Managed by cc-bridge install.sh' "$u"; then
  rm -f "$u" ~/.local/bin/cc-bridge-url; systemctl --user daemon-reload || true
fi
rm -f ~/.config/cc-bridge/tunnel-token
if [ -f "$e" ]; then
  sed -i -e '/^CC_BRIDGE_TUNNEL_TOKEN_HOST=/d' -e 's/^CC_BRIDGE_TUNNEL=.*/CC_BRIDGE_TUNNEL=none/' "$e"
fi
"""

print_lock = threading.Lock()


def say(name, msg):
    with print_lock:
        print(f"[{name}] {msg}", flush=True)


class Fail(Exception):
    pass


class Cloudflare:
    """The few Cloudflare API calls this needs."""

    def __init__(self, token, api=API):
        self.token = token
        self.api = api.rstrip("/")

    def call(self, method, path, body=None, query=None):
        url = self.api + path
        if query:
            url += "?" + urllib.parse.urlencode(query)
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(url, data=data, method=method)
        req.add_header("Authorization", "Bearer " + self.token)
        req.add_header("Content-Type", "application/json")
        req.add_header("User-Agent", "cc-bridge-deploy-fleet")
        for attempt in range(4):
            try:
                with urllib.request.urlopen(req, timeout=30) as resp:
                    out = json.load(resp)
                break
            except urllib.error.HTTPError as e:
                try:
                    out = json.load(e)
                except Exception:
                    out = {"errors": [{"message": f"HTTP {e.code}"}]}
                if e.code in (429, 502, 503, 504) and attempt < 3:
                    time.sleep(2 + 3 * attempt)
                    continue
                break
            except (urllib.error.URLError, TimeoutError) as e:
                if attempt < 3:
                    time.sleep(2 + 3 * attempt)
                    continue
                raise Fail(f"Cloudflare API {method} {path}: {e}")
        if not out.get("success"):
            msgs = "; ".join(f"{x.get('code', '')} {x.get('message', '')}".strip() for x in out.get("errors") or []) or "failed"
            raise Fail(f"Cloudflare API {method} {path}: {msgs}")
        return out.get("result")

    def zone(self, domain):
        zones = self.call("GET", "/zones", query={"name": domain})
        if not zones:
            raise Fail(f"zone {domain} not found: is it in your Cloudflare account, and does the token include it (Zone: Zone Read)?")
        return zones[0]["id"], zones[0]["account"]["id"]

    def find_tunnel(self, account, name):
        found = self.call("GET", f"/accounts/{account}/cfd_tunnel", query={"name": name, "is_deleted": "false"})
        return found[0] if found else None

    def create_tunnel(self, account, name):
        return self.call("POST", f"/accounts/{account}/cfd_tunnel", {"name": name, "config_src": "cloudflare"})

    def tunnel_config(self, account, tid):
        res = self.call("GET", f"/accounts/{account}/cfd_tunnel/{tid}/configurations")
        return (res or {}).get("config") or {}

    def put_tunnel_config(self, account, tid, config):
        self.call("PUT", f"/accounts/{account}/cfd_tunnel/{tid}/configurations", {"config": config})

    def tunnel_token(self, account, tid):
        return self.call("GET", f"/accounts/{account}/cfd_tunnel/{tid}/token")

    def delete_tunnel(self, account, tid):
        self.call("DELETE", f"/accounts/{account}/cfd_tunnel/{tid}/connections")
        self.call("DELETE", f"/accounts/{account}/cfd_tunnel/{tid}")

    def dns_records(self, zone, hostname):
        return self.call("GET", f"/zones/{zone}/dns_records", query={"name": hostname})

    def create_cname(self, zone, hostname, target, comment):
        self.call("POST", f"/zones/{zone}/dns_records",
                  {"type": "CNAME", "name": hostname, "content": target, "proxied": True, "comment": comment})

    def delete_dns(self, zone, rid):
        self.call("DELETE", f"/zones/{zone}/dns_records/{rid}")


class Machine:
    def __init__(self, name, target, args, cf, zone, account):
        self.name, self.target, self.args = name, target, args
        self.cf, self.zone, self.account = cf, zone, account
        self.hostname = f"{name}.{args.domain}"
        self.tunnel_name = f"{args.tunnel_prefix}{name}"
        self.log_path = os.path.join(args.out, f"{name}.log")
        self.notes = []
        self.url = args.public_url.format(hostname=self.hostname)
        self.result = {"name": name, "target": target, "url": self.url, "api_key": "", "status": "failed", "note": ""}

    def log(self, text):
        with open(self.log_path, "a") as f:
            f.write(text if text.endswith("\n") else text + "\n")

    def step(self, msg):
        say(self.name, msg)
        self.log("== " + msg)

    def ssh(self, command, stdin=None, timeout=None):
        cmd = [self.args.ssh, "-o", "BatchMode=yes", "-o", "ConnectTimeout=15"]
        for opt in self.args.ssh_option:
            cmd += ["-o", opt]
        cmd += [self.target, command]
        try:
            p = subprocess.run(cmd, input=stdin, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)
        except subprocess.TimeoutExpired:
            raise Fail(f"ssh {self.target}: no result after {timeout}s")
        return p.returncode, p.stdout.decode(errors="replace")

    # --- Cloudflare ---------------------------------------------------------

    def find_tunnel(self):
        t = self.cf.find_tunnel(self.account, self.tunnel_name)
        if t and (t.get("remote_config") is False or t.get("config_src") == "local"):
            raise Fail(f"tunnel {self.tunnel_name} exists but is configured locally (created with \"cloudflared tunnel create\"), so this cannot set its route; delete it in the dashboard or use --tunnel-prefix")
        return t["id"] if t else None

    def check_dns(self, tid):
        """True when NAME.DOMAIN points at tunnel tid; fails on any other record."""
        records = self.cf.dns_records(self.zone, self.hostname)
        if tid and any(r["type"] == "CNAME" and r["content"] == f"{tid}.cfargotunnel.com" for r in records):
            return True
        if records:
            r = records[0]
            raise Fail(f"{self.hostname} already has a DNS record ({r['type']} {r['content']}); not overwritten. Delete it in the Cloudflare dashboard (or use another name), then run again")
        return False

    def ensure_tunnel(self, tid, dry):
        if tid:
            self.step(f"tunnel {self.tunnel_name} exists ({tid})")
            return tid
        if dry:
            self.step(f"would create tunnel {self.tunnel_name}")
            return None
        t = self.cf.create_tunnel(self.account, self.tunnel_name)
        self.step(f"created tunnel {self.tunnel_name} ({t['id']})")
        return t["id"]

    def ensure_route(self, tid, dry):
        want = [{"hostname": self.hostname, "service": f"http://localhost:{self.args.port}"},
                {"service": "http_status:404"}]
        if tid:
            have = self.cf.tunnel_config(self.account, tid).get("ingress") or []
            strip = lambda rules: [{k: r[k] for k in ("hostname", "service") if r.get(k)} for r in rules]
            if strip(have) == want:
                self.step(f"route {self.hostname} -> localhost:{self.args.port} is set")
                return
        if dry:
            self.step(f"would set route {self.hostname} -> localhost:{self.args.port}")
            return
        self.cf.put_tunnel_config(self.account, tid, {"ingress": want})
        self.step(f"set route {self.hostname} -> localhost:{self.args.port}")

    def ensure_dns(self, tid, dns_ok, dry):
        target = f"{tid}.cfargotunnel.com" if tid else "(new tunnel).cfargotunnel.com"
        if dns_ok:
            self.step(f"DNS {self.hostname} -> tunnel is set")
            return
        if dry:
            self.step(f"would add DNS {self.hostname} -> {target}")
            return
        self.cf.create_cname(self.zone, self.hostname, target, f"cc-bridge {self.name} (deploy-fleet.py)")
        self.step(f"added DNS {self.hostname} -> tunnel")

    # --- the machine --------------------------------------------------------

    def check_ssh(self):
        rc, out = self.ssh("uname -sm; id -un", timeout=60)
        self.log(out)
        if rc != 0:
            raise Fail(f"ssh {self.target} failed: {out.strip().splitlines()[-1] if out.strip() else 'exit ' + str(rc)} (key-based login is needed: BatchMode)")
        self.step(f"ssh ok: {' '.join(out.split())}")

    def install(self, tid):
        token = self.cf.tunnel_token(self.account, tid)
        rc, out = self.ssh(f"umask 077 && mkdir -p ~/.config/cc-bridge && cat > {TOKEN_PATH}.new && mv -f {TOKEN_PATH}.new {TOKEN_PATH}",
                           stdin=token.encode(), timeout=60)
        if rc != 0:
            raise Fail(f"could not copy the tunnel token: {out.strip()}")
        self.step("tunnel token copied (~/.config/cc-bridge/tunnel-token)")
        flags = ["--tunnel", self.hostname, "--tunnel-token-file", TOKEN_PATH, "--no-login",
                 "--port", str(self.args.port), "--ref", self.args.ref]
        if self.args.skip_packages:
            flags.append("--skip-packages")
        flags += shlex.split(self.args.install_args)
        with open(self.args.installer, "rb") as f:
            script = f.read()
        # install.sh goes to a temporary file first: run as "bash -s", the
        # commands it starts could read the rest of the script from stdin.
        # "~" in TOKEN_PATH is expanded by the remote shell.
        args = " ".join(shlex.quote(a) if a != TOKEN_PATH else a for a in flags)
        remote = f'f=$(mktemp) && cat > "$f" && {{ bash "$f" {args} </dev/null; rc=$?; rm -f "$f"; exit $rc; }}'
        self.step(f"running install.sh ({self.args.ref}); full output in {self.log_path}")
        rc, out = self.ssh(remote, stdin=script, timeout=self.args.install_timeout)
        self.log(out)
        if rc != 0:
            last = [l for l in out.strip().splitlines() if l.strip()][-3:]
            raise Fail("install.sh failed: " + " | ".join(x.strip() for x in last))
        for line in out.splitlines():
            if "logged in" in line and "not logged in" not in line:
                break
        else:
            self.notes.append("Claude CLI not logged in")
            say(self.name, "! the Claude CLI on this machine is not logged in: run claude auth login there")
        rc, out = self.ssh("sed -n 's/^CC_BRIDGE_API_KEY=//p' ~/.config/cc-bridge/env | tail -n1", timeout=60)
        self.result["api_key"] = out.strip() if rc == 0 else ""
        self.step("installed")

    def verify(self):
        url = self.url
        deadline = time.time() + self.args.verify_timeout
        health = unauth = authed = None
        via = []
        while time.time() < deadline:
            health = http_status(url + "/health", via=via)
            if health == 200:
                break
            time.sleep(5)
        if health != 200:
            raise Fail(f"{url}/health: {health or 'no answer'} after {self.args.verify_timeout}s (new DNS names can take a few minutes; run again with --verify-only later)")
        if via:
            self.step(via[0])
            self.notes.append("DNS not resolvable on this machine yet")
        unauth = http_status(url + "/v1/models")
        if self.result["api_key"]:
            authed = http_status(url + "/v1/models", {"x-api-key": self.result["api_key"]})
        self.log(f"health={health} without key={unauth} with key={authed}")
        if unauth not in (401, 403):
            raise Fail(f"{url}/v1/models without the API key answered {unauth}, expected 401")
        if self.result["api_key"] and authed != 200:
            raise Fail(f"{url}/v1/models with the API key answered {authed}, expected 200")
        self.step(f"{url}: health OK, API key required")

    def remove(self, dry):
        t = self.cf.find_tunnel(self.account, self.tunnel_name)
        rc, out = (0, "") if dry else self.ssh(REMOVE_TUNNEL, timeout=60)
        self.log(out)
        if rc != 0:
            raise Fail(f"could not stop the tunnel on {self.target}: {out.strip()}")
        self.step(("would stop" if dry else "stopped") + " the tunnel service on the machine (cc-bridge keeps running)")
        for r in self.cf.dns_records(self.zone, self.hostname):
            if t and r["type"] == "CNAME" and r["content"] == f"{t['id']}.cfargotunnel.com":
                if not dry:
                    self.cf.delete_dns(self.zone, r["id"])
                self.step(("would delete" if dry else "deleted") + f" DNS {self.hostname}")
            else:
                self.step(f"left DNS {self.hostname} ({r['type']} {r['content']}) alone: not this tunnel's")
        if t:
            if not dry:
                self.cf.delete_tunnel(self.account, t["id"])
            self.step(("would delete" if dry else "deleted") + f" tunnel {self.tunnel_name}")
        self.result["status"] = "removed" if not dry else "dry-run"

    def run(self):
        try:
            a = self.args
            if a.remove:
                self.remove(a.dry_run)
                return self.result  # (no notes on this path)
            if not a.verify_only:
                # Check the machine and the DNS name before creating anything.
                self.check_ssh()
                tid = self.find_tunnel()
                dns_ok = self.check_dns(tid)
                tid = self.ensure_tunnel(tid, a.dry_run)
                self.ensure_route(tid, a.dry_run)
                self.ensure_dns(tid, dns_ok, a.dry_run)
                if a.dry_run:
                    self.result["status"] = "dry-run"
                    return self.result
                self.install(tid)
            else:
                rc, out = self.ssh("sed -n 's/^CC_BRIDGE_API_KEY=//p' ~/.config/cc-bridge/env | tail -n1", timeout=60)
                self.result["api_key"] = out.strip() if rc == 0 else ""
            self.verify()
            self.result["status"] = "ok"
        except Exception as e:  # keep the other machines going
            msg = str(e) if isinstance(e, Fail) else f"{type(e).__name__}: {e}"
            self.notes.insert(0, msg)
            say(self.name, "FAILED: " + msg)
            self.log("FAILED: " + msg)
        self.result["note"] = "; ".join(self.notes)
        return self.result


def resolve_doh(host):
    """IPv4 addresses of host from Cloudflare's resolver (DNS over HTTPS)."""
    req = urllib.request.Request(f"https://cloudflare-dns.com/dns-query?name={urllib.parse.quote(host)}&type=A",
                                 headers={"Accept": "application/dns-json"})
    try:
        with urllib.request.urlopen(req, timeout=10) as r:
            return [a["data"] for a in json.load(r).get("Answer", []) if a.get("type") == 1]
    except Exception:
        return []


def http_status(url, headers=None, via=None):
    """HTTP status of a GET, or None. A new DNS name is often unknown to the
    local resolver for a while (or cached as missing): then the address comes
    from Cloudflare's resolver, and via (a list) gets a note."""
    headers = {"User-Agent": "cc-bridge-deploy-fleet", **(headers or {})}
    u = urllib.parse.urlsplit(url)
    if u.scheme == "https" and u.port is None:
        try:
            socket.getaddrinfo(u.hostname, 443)
        except socket.gaierror:
            ips = resolve_doh(u.hostname)
            if not ips:
                return None
            if via is not None and not via:
                via.append(f"{u.hostname} does not resolve on this machine yet; checked via 1.1.1.1 ({ips[0]})")
            conn = http.client.HTTPSConnection(u.hostname, timeout=15, context=ssl.create_default_context())
            conn.sock = ssl.create_default_context().wrap_socket(
                socket.create_connection((ips[0], 443), timeout=15), server_hostname=u.hostname)
            try:
                conn.request("GET", u.path or "/", headers=headers)
                return conn.getresponse().status
            except Exception:
                return None
            finally:
                conn.close()
    req = urllib.request.Request(url, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=15) as r:
            return r.status
    except urllib.error.HTTPError as e:
        return e.code
    except Exception:
        return None


def read_hosts(path):
    hosts = []
    with open(path) as f:
        for n, line in enumerate(f, 1):
            line = line.split("#", 1)[0].strip()
            if not line:
                continue
            parts = line.split()
            if len(parts) != 2:
                raise SystemExit(f"{path}:{n}: expected NAME SSH-TARGET, got: {line}")
            name = parts[0].lower()
            if not NAME_RE.match(name):
                raise SystemExit(f"{path}:{n}: {parts[0]!r} is not a DNS label (letters, digits, '-')")
            if any(h[0] == name for h in hosts):
                raise SystemExit(f"{path}:{n}: {name} is listed twice")
            hosts.append((name, parts[1]))
    if not hosts:
        raise SystemExit(f"{path}: no machines")
    return hosts


def read_cf_token(path):
    token = os.environ.get("CLOUDFLARE_API_TOKEN", "").strip()
    if token:
        return token
    path = os.path.expanduser(path)
    try:
        token = open(path).read().strip()
    except OSError as e:
        raise SystemExit(f"no Cloudflare API token: {e}. Put it in {path} (chmod 600) or CLOUDFLARE_API_TOKEN")
    if not token:
        raise SystemExit(f"{path} is empty")
    return token


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--domain", required=True, help="domain in your Cloudflare account; machine NAME gets NAME.DOMAIN")
    ap.add_argument("--hosts", required=True, help="file with one 'NAME SSH-TARGET' per line")
    ap.add_argument("--only", default="", help="comma-separated NAMEs to work on (default: all)")
    ap.add_argument("--cf-token-file", default="~/.config/cc-bridge/cf-api-token", help="Cloudflare API token file (or set CLOUDFLARE_API_TOKEN)")
    ap.add_argument("--tunnel-prefix", default="cc-bridge-", help="tunnel name = PREFIX + NAME (default: cc-bridge-)")
    ap.add_argument("--port", type=int, default=8321, help="CC-Bridge port on the machines (default: 8321)")
    ap.add_argument("--ref", default="main", help="branch or tag install.sh builds (default: main)")
    ap.add_argument("--installer", default=os.path.join(HERE, "..", "install.sh"), help="install.sh to run (default: the one in this checkout)")
    ap.add_argument("--install-args", default="", help="extra install.sh options, e.g. --install-args '--host 127.0.0.1'")
    ap.add_argument("--skip-packages", action="store_true", help="pass --skip-packages: no sudo on the machines (bubblewrap etc. must be installed)")
    ap.add_argument("--ssh", default="ssh", help="ssh command (default: ssh)")
    ap.add_argument("--ssh-option", action="append", default=[], help="extra ssh -o option (repeatable)")
    ap.add_argument("--jobs", type=int, default=5, help="machines in parallel (default: 5)")
    ap.add_argument("--out", default="fleet-out", help="results and logs directory (default: ./fleet-out)")
    ap.add_argument("--install-timeout", type=int, default=1800, help="seconds for install.sh per machine (default: 1800)")
    ap.add_argument("--verify-timeout", type=int, default=180, help="seconds to wait for https://NAME.DOMAIN/health (default: 180)")
    ap.add_argument("--dry-run", action="store_true", help="show what would change (also with --remove); checks Cloudflare and ssh only")
    mode = ap.add_mutually_exclusive_group()
    mode.add_argument("--verify-only", action="store_true", help="only check the public URLs (and read the API keys)")
    mode.add_argument("--remove", action="store_true", help="stop the tunnel on the machines, delete their DNS records and tunnels")
    ap.add_argument("--api", default=API, help=argparse.SUPPRESS)  # tests
    ap.add_argument("--public-url", default="https://{hostname}", help=argparse.SUPPRESS)  # tests
    args = ap.parse_args()

    if args.dry_run and args.verify_only:
        ap.error("--dry-run and --verify-only do not go together")
    args.domain = args.domain.lower().strip().rstrip(".")
    hosts = read_hosts(args.hosts)
    if args.only:
        only = {x.strip().lower() for x in args.only.split(",") if x.strip()}
        unknown = only - {h[0] for h in hosts}
        if unknown:
            raise SystemExit(f"--only: not in {args.hosts}: {', '.join(sorted(unknown))}")
        hosts = [h for h in hosts if h[0] in only]
    if not args.remove and not args.verify_only and not os.path.isfile(args.installer):
        raise SystemExit(f"installer not found: {args.installer}")

    cf = Cloudflare(read_cf_token(args.cf_token_file), args.api)
    try:
        zone, account = cf.zone(args.domain)
    except Fail as e:
        raise SystemExit(str(e))
    old = os.umask(0o077)
    os.makedirs(args.out, exist_ok=True)
    os.chmod(args.out, 0o700)
    for name, _ in hosts:
        open(os.path.join(args.out, f"{name}.log"), "w").close()
    what = ("remove" if args.remove else "verify" if args.verify_only else "deploy") + (" (dry run)" if args.dry_run else "")
    print(f"{what}: {len(hosts)} machine(s) on {args.domain}, {args.jobs} at a time", flush=True)

    machines = [Machine(n, t, args, cf, zone, account) for n, t in hosts]
    with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, args.jobs)) as ex:
        results = list(ex.map(lambda m: m.run(), machines))

    path = os.path.join(args.out, "results.tsv")
    with open(path, "w") as f:
        f.write("name\tssh\turl\tapi_key\tstatus\tnote\n")
        for r in results:
            f.write("\t".join(r[k].replace("\t", " ") for k in ("name", "target", "url", "api_key", "status", "note")) + "\n")
    os.umask(old)

    print()
    w = max(len(r["name"]) for r in results)
    for r in results:
        print(f"  {r['name']:<{w}}  {r['status']:<8} {r['url']}{'  ' + r['note'] if r['note'] else ''}")
    print(f"\nURLs and API keys: {path} (only you can read it); logs: {args.out}/NAME.log")
    sys.exit(0 if all(r["status"] in ("ok", "dry-run", "removed") for r in results) else 1)


if __name__ == "__main__":
    main()
