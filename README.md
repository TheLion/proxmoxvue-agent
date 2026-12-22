<p align="center">
  <img src="https://apps.mjconsultancy.nl/proxmoxvue/app-icon.svg" width="120" alt="ProxmoxVue logo">
</p>

<h1 align="center">proxmoxvue-agent</h1>

<p align="center">
  On-host daemon for <strong><a href="https://apps.mjconsultancy.nl/proxmoxvue/">ProxmoxVue</a></strong>,
  the iPad-first Proxmox VE management app.
</p>

<p align="center">
  <a href="https://apps.mjconsultancy.nl/proxmoxvue/">Website</a> ·
  <a href="https://apps.mjconsultancy.nl/proxmoxvue/faq/">FAQ</a> ·
  <a href="https://apps.mjconsultancy.nl/support/?app=proxmoxvue">Support</a>
</p>

<p align="center">
  <a href="https://apps.apple.com/app/proxmoxvue/id6762568065" target="_blank" rel="noopener">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://tools.applemediaservices.com/api/badges/download-on-the-app-store/white/en-us?size=250x83">
      <img alt="Download on the App Store" src="https://tools.applemediaservices.com/api/badges/download-on-the-app-store/black/en-us?size=250x83" height="50">
    </picture>
  </a>
</p>

<p align="center">
  <a href="https://github.com/TheLion/proxmoxvue-agent/releases"><img alt="Release" src="https://img.shields.io/github/v/release/TheLion/proxmoxvue-agent?color=blue"></a>
  <a href="https://github.com/TheLion/proxmoxvue-agent/commits/main"><img alt="Last commit" src="https://img.shields.io/github/last-commit/TheLion/proxmoxvue-agent"></a>
  <a href="https://github.com/TheLion/proxmoxvue-agent"><img alt="Code size" src="https://img.shields.io/github/languages/code-size/TheLion/proxmoxvue-agent"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-MIT-green"></a>
</p>

---

The agent bridges your Proxmox VE cluster to the ProxmoxVue Supabase
backend so the iPad app can manage VMs, containers and snapshots from
anywhere, without opening the Proxmox web-UI to the internet. It runs
on your Proxmox host or anywhere on the same network: any Linux machine
that can reach the Proxmox API on port 8006.

## Where to run it

Same binary either way. Pick whichever fits your setup:

- **On the Proxmox host itself.** Simplest path; defaults to
  `127.0.0.1:8006`, one less machine to maintain.
- **On a separate Linux machine in your network.** Keeps your hypervisor
  pristine, easy to audit and replace. Runs fine on a small always-on
  box: a NUC, a tiny VM, or a Raspberry Pi 4 or 5 (64-bit Raspberry Pi
  OS or Ubuntu; we ship an `arm64` binary). Older Pi 3 and 32-bit ARM
  (`armv7`) are not supported out of the box; build from source if you
  need it.
- **As a Docker container.** Same binary in a small image, configured
  via env vars. See [docs/DOCKER.md](docs/DOCKER.md).

## Install

### One-line install (Proxmox host or any Linux machine)

```sh
curl -sSL https://raw.githubusercontent.com/TheLion/proxmoxvue-agent/main/scripts/install.sh \
  | sudo sh -s -- <CODE>
```

Replace `<CODE>` with the enrollment code shown in the iPad app's *Add
host* screen. The interactive prompt asks for your Proxmox API URL:
enter `https://127.0.0.1:8006` if the agent is on the Proxmox host
itself, or the LAN address (e.g. `https://192.168.1.10:8006`) otherwise.

To review the script before running it, see [`scripts/install.sh`](scripts/install.sh).
For a manual install, see [docs/INSTALL.md](docs/INSTALL.md).

### Docker

```sh
docker run -d --name proxmoxvue-agent \
  --restart unless-stopped \
  -e PROXMOXVUE_ENROLLMENT_CODE=<CODE> \
  -e PROXMOX_API_URL=https://192.168.1.10:8006 \
  -e PROXMOX_API_TOKEN_ID=root@pam!proxmoxvue-agent \
  -e PROXMOX_API_TOKEN_SECRET=00000000-0000-0000-0000-000000000000 \
  -v proxmoxvue-agent-config:/etc/proxmoxvue-agent \
  ghcr.io/thelion/proxmoxvue-agent:latest
```

See [docs/DOCKER.md](docs/DOCKER.md) for the full env-var reference and
a `docker-compose.yml` example.

## What it does

- Authenticates outbound-only to the ProxmoxVue Supabase backend (no
  inbound ports opened on your host or firewall)
- Reports cluster status every 30 seconds so the iOS app can show live
  metrics
- Listens for VM/LXC commands (start, stop, reboot, snapshot, create,
  delete) and executes them against the Proxmox REST API
- Optionally sends event notifications (node offline, backup failed,
  VM down) to Slack, Teams, OpsGenie, Discord, Pushover, ntfy and any
  generic webhook (Apprise, PagerDuty incoming, n8n, etc.). See
  [docs/INSTALL.md → Notifications](docs/INSTALL.md#notifications-optional).
  Works with or without a Cloud account: configure only `proxmox:` and
  `webhooks:` to run the agent as a stand-alone notification daemon.
- Fetches a small startup-config from `https://apps.mjconsultancy.nl/proxmoxvue/config/v1.json`
  (Supabase URL + publishable key, refreshed every 6 h, cached locally so
  offline starts work). This lets us rotate the backend without shipping
  a new binary.

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the full data-flow
and security model.

## HTTP observability (optional)

The agent can expose two read-only HTTP endpoints for monitoring and
remote debugging: `/health` for tools like Prometheus or Uptime Kuma,
and `/logs` to tail the rotated log file without SSH. Both are disabled
by default and bearer-token authenticated.

Enable them in `config.yml`:

```yaml
agent:
  http:
    enabled: true
    bind: "127.0.0.1:9123"          # localhost-only default
    bearer_token: "<generate one>"  # required when enabled
```

Generate a token with `openssl rand -hex 32`, then query the endpoints:

```sh
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:9123/health | jq
curl -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:9123/logs?level=debug&limit=200"
```

`/health` returns JSON with the agent version, uptime, last Proxmox
call, last Supabase push, per-table refresh times, realtime channel
states, and a computed `healthy` boolean plus a `status` reason. It
responds HTTP 503 when the agent has not completed a successful Proxmox
poll within ~3× the poll interval — and, on a Cloud-coupled agent, when
no snapshot push has landed inside that same window — and 200
otherwise. Poll and push run on one tick, so a push that keeps failing
while the poll succeeds (a rejected token, a backend outage) is a
fault, not a healthy agent. Stand-alone agents never push and are not
held to the push deadline. That way a plain HTTP monitor catches a
wedged poll loop without inspecting the body, while a content-aware
check (e.g. an Uptime Kuma JSON query on `status`) can surface the
reason in its alert.

`last_refresh_per_table` is worth knowing about when something looks
stuck: it moves every time the agent re-queries the command tables, which
happens on every Realtime (re)join and every 5 minutes. Timestamps that
sit still mean the agent is no longer catching up, and that is the one
outside signal that a subscription has gone quiet without disconnecting —
the channels keep reporting `joined` in that state. See
[docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md).

`/logs` returns plain
text; `level` (debug|info|warn|error, default info) and `limit`
(1–1000, default 100) filter the output.

**Security:**

- The default bind is `127.0.0.1`, localhost only. For remote access,
  prefer an SSH tunnel over exposing the port directly.
- For LAN exposure, bind to the LAN address and put a reverse proxy
  with TLS termination in front; the agent itself speaks plain HTTP.
- `/logs` output can contain your `cluster_id` and fragments of JWT
  tokens. Treat the bearer token as a secret; on any suspected
  compromise rotate it (edit `config.yml`, restart) and audit access.
- Token rotation has no hot-reload: change `bearer_token` and restart.

## Supported platforms

Linux with systemd (Debian, Ubuntu, Raspberry Pi OS 64-bit), built for
`amd64` and `arm64`. Tested against Proxmox VE 8.x and 9.x (up to 9.3). One agent enrollment
maps to one Proxmox host; for multiple hosts, run multiple instances
(separate machines, or one machine with multiple containers).

## Documentation

- [FAQ](https://apps.mjconsultancy.nl/proxmoxvue/faq/): common questions about the app and agent
- [Support](https://apps.mjconsultancy.nl/support/?app=proxmoxvue): get in touch
- [docs/INSTALL.md](docs/INSTALL.md): manual install steps
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md): data-flow and security model
- [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md): what to check when the app stops seeing updates

## License

[MIT](LICENSE)
