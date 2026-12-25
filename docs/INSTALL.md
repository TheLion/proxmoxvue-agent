# Installation

## Where to run the agent

Same binary and same enrollment flow either way. Pick whichever fits
your setup:

1. **On your Proxmox VE host itself.** Simplest path; default API URL
   is `https://127.0.0.1:8006`.
2. **On a separate Linux machine in the same network.** Any
   Debian/Ubuntu box that can reach your Proxmox API on port 8006.
   Runs fine on a Raspberry Pi 4 or 5 with 64-bit Raspberry Pi OS or
   Ubuntu (we ship an `arm64` binary). Pi 3 and 32-bit ARM (`armv7`)
   are not supported by the prebuilt binary; build from source if you
   need that. Pick the LAN address of your Proxmox host (e.g.
   `https://192.168.1.10:8006`) when the install script prompts.
3. **As a Docker container.** See [DOCKER.md](DOCKER.md). Configured
   via env vars; recommended if you already run other services in
   containers.

This document covers options 1 and 2 (the systemd-based install). Option
3 has its own dedicated guide.

## Requirements (options 1 & 2)

- Linux with systemd: Proxmox VE 8.x or 9.x, Debian 12, Ubuntu 22.04+, or
  Raspberry Pi OS 64-bit (Bookworm)
- Architecture: `amd64` or `arm64` (no `armv7` / 32-bit ARM)
- Root access on the host (the install script uses `sudo`)
- Network reachability to your Proxmox API on port 8006 (only relevant
  for option 2)

## One-line install

Run this on the machine where the agent should live (Proxmox host or a
separate Linux box in the same network), replacing `<CODE>` with the
enrollment code shown in the ProxmoxVue iPad app:

```sh
curl -sSL https://raw.githubusercontent.com/TheLion/proxmoxvue-agent/main/scripts/install.sh \
  | sudo sh -s -- <CODE>
```

The script:

1. Detects your architecture (`amd64` / `arm64`)
2. Downloads the matching binary + SHA256 checksum from the latest GitHub Release
3. Verifies the checksum
4. Installs the binary to `/usr/local/bin/proxmoxvue-agent`
5. Creates `/etc/proxmoxvue-agent/` (mode `0700`, owner `root`)
6. Writes a systemd unit at `/etc/systemd/system/proxmoxvue-agent.service`
7. Runs `proxmoxvue-agent --register <CODE>`. This exchanges the code
   for Supabase credentials and interactively asks for your Proxmox
   API URL, token id, token secret, and TLS preference (see [Proxmox
   API token](#proxmox-api-token) below for how to mint a token first).
   Each field can be skipped with Enter if it is already in the config.
8. Enables and starts the service

> Headless or non-TTY installs (cloud-init, Ansible, scripted runs):
> the prompt is skipped automatically when no terminal is attached.
> In that case, populate the `proxmox:` section of
> `/etc/proxmoxvue-agent/config.yml` manually after the install (see
> [Proxmox API token](#proxmox-api-token) for the exact YAML), then
> run `sudo systemctl restart proxmoxvue-agent`.

## Proxmox API token

Create a dedicated API token so the agent never touches your root
password:

1. In the Proxmox web-UI: **Datacenter → Permissions → API Tokens → Add**
2. Pick the user (typically `root@pam` or a dedicated `proxmoxvue@pve`
   user), give the token an ID (e.g. `proxmoxvue-agent`), uncheck
   **Privilege Separation** for now, click **Add**, and copy the UUID
   it shows once (it is not recoverable)
3. Grant the token access: **Datacenter → Permissions → Add → API Token
   Permission**, path `/`, token `user@realm!tokenid`, role
   `PVEVMAdmin` (for start/stop/reboot later) or `PVEAuditor` (read-only
   for snapshot-push only)

With the token in hand, the install script's interactive prompt asks
for:

| Prompt | Example |
|---|---|
| `api_url` | `https://127.0.0.1:8006` (agent on Proxmox host) **or** `https://192.168.1.10:8006` (agent elsewhere on the LAN) |
| `api_token_id` | `root@pam!proxmoxvue-agent` |
| `api_token_secret` | `00000000-0000-0000-0000-000000000000` |
| `verify_tls (y/N)` | `N` (Proxmox uses self-signed certs by default; set `Y` if you've installed a trusted cert on the Proxmox host) |

If you skipped the prompt or are running headless, edit
`/etc/proxmoxvue-agent/config.yml` (mode `0600`) so the `proxmox:`
section looks like this:

```yaml
proxmox:
  # Use https://127.0.0.1:8006 if the agent runs on the Proxmox host itself,
  # or the LAN address of your Proxmox host (e.g. https://192.168.1.10:8006)
  # if the agent runs elsewhere in your network.
  api_url: https://127.0.0.1:8006
  api_token_id: root@pam!proxmoxvue-agent
  api_token_secret: 00000000-0000-0000-0000-000000000000
  verify_tls: false
```

(The `supabase:` block is filled in for you by `--register`.)

Then:

```sh
sudo systemctl restart proxmoxvue-agent
sudo journalctl -u proxmoxvue-agent -f
```

You should see `snapshot pushed (N bytes)` every 30 seconds.

## Configuration reference

The first run of `--register` and every restart of `--run` rewrites
`/etc/proxmoxvue-agent/config.yml` with all keys present and an
inline comment above each one; you don't need to memorize this table.
It is included here for operators who want to see the full surface
up-front, or who maintain the file via configuration management.

### `supabase:` cluster identity (don't edit manually)

| Key | Notes |
|---|---|
| `cluster_id` | Cluster UUID issued by the backend during enrollment. |
| `refresh_token` | Long-lived refresh token. Re-run `--register` if revoked. |
| `private_key` | X25519 private key (base64) used for HPKE-decrypt of LXC create-passwords. Generated at `--register`. Treat as a secret. Use `--rotate-key` to replace it. |

The Supabase URL and publishable API key are not in `config.yml`. They
are fetched at startup from `https://apps.mjconsultancy.nl/proxmoxvue/config/v1.json`
and cached at `/var/lib/proxmoxvue-agent/remote-config.json`. See
[ARCHITECTURE.md → Bootstrap (remote-config)](ARCHITECTURE.md#bootstrap-remote-config)
for the rationale and lookup priority.

### `proxmox:` direct connection to the local Proxmox VE API

| Key | Default | Description |
|---|---|---|
| `api_url` | — | Proxmox API endpoint, e.g. `https://127.0.0.1:8006` |
| `api_token_id` | — | Token ID in the form `user@realm!tokenid` |
| `api_token_secret` | — | Token secret (UUID). Treat like a password. |
| `verify_tls` | `false` | Verify the Proxmox TLS cert. Leave `false` for the default self-signed cert. |

### `agent:` agent loop and logging

| Key | Default | Description |
|---|---|---|
| `poll_interval_seconds` | `30` | Tick frequency for the snapshot push loop. |
| `log_level` | `info` | One of `debug` / `info` / `warn` / `error`. |
| `log_file_path` | `/var/log/proxmoxvue-agent.log` | Plain-text log file written via lumberjack rotation. |
| `log_max_size_mb` | `10` | Rotate the active file once it reaches this many MB. |
| `log_max_backups` | `5` | Keep this many rotated files; FIFO, oldest deleted first. |
| `log_max_age_days` | `30` | Delete rotated files older than this many days. |

### `webhooks:` optional notification destinations

A list of `{ url, events }` entries. Absent by default. See
[Notifications (optional)](#notifications-optional) for the full
syntax, supported providers, and the generic payload schema.

After editing the file, restart the service:

```sh
sudo systemctl restart proxmoxvue-agent
```

### CLI flags

| Flag | Default | Description |
|---|---|---|
| `--config PATH` | `/etc/proxmoxvue-agent/config.yml` | Path to the YAML config file. |
| `--remote-config-cache PATH` | `/var/lib/proxmoxvue-agent/remote-config.json` | Cached startup-config (Supabase URL/key/min version). Survives `apps.mjconsultancy.nl` being unreachable at boot. |
| `--register CODE` | — | One-shot enrollment. Asks for Proxmox API URL/token interactively, writes `config.yml`, exits. |
| `--rotate-key` | — | Generates a new HPKE keypair, uploads the public half, exits. |
| `--version` | — | Print version (set via ldflags in release builds). |

## Notifications (optional)

The agent can push a notification when something noteworthy happens
on the cluster. Add a `webhooks:` section to `config.yml`; each entry
has a `url` and an `events` list. Two delivery modes are routed
automatically on the URL scheme:

- **Shoutrrr-mode:** a provider URL such as `slack://…`, `teams://…`
  or `pushover://…`. The agent hands the message to
  [Shoutrrr](https://containrrr.dev/shoutrrr/), which builds the
  provider-specific payload (Slack attachment, Teams MessageCard,
  etc.).
- **Generic-mode:** an `https://` (or `http://`) endpoint. The agent
  POSTs a JSON payload itself. Use this for Apprise, n8n, or the
  incoming-webhook URL of an incident tool (PagerDuty, ServiceNow,
  Zenduty, Squadcast).

```yaml
webhooks:
  - url: "slack://hook:TOKEN@channel"
    events: [node.offline, backup.failed, vm.stopped]
  - url: "teams://group@tenant/altId/groupOwner/extra"
    events: [node.offline, backup.failed]
  - url: "pushover://shoutrrr:APP_TOKEN@USER_KEY"
    events: [node.offline]
  - url: "https://apprise.local/notify/proxmox"
    events: [node.offline, backup.failed, vm.stopped]
```

### Supported events

| Event | Fires when |
|---|---|
| `node.offline` | A cluster node transitions from `online` to not-online. |
| `backup.failed` | A `vzdump` backup task fails. A backup that finishes with warnings counts as successful. |
| `vm.stopped` | A VM or LXC transitions from `running` to `stopped`. |

An empty `events` list, an unknown event name, or an unparseable `url`
fails fast at agent startup. Each `(target, event, subject)` is
throttled to one notification per 5 minutes, so a flapping node will
not flood your channel.

> Baseline rule: the first poll after an agent start never fires
> events, even if the cluster is already in an "abnormal" state. An
> offline event that begins before the agent starts (or spans an
> agent restart) is not reported. This is a deliberate v1 limitation.

> Token scope: `backup.failed` reads `/cluster/tasks`, which requires
> `Sys.Audit` on the Proxmox API token (a `PVEAuditor` role covers
> it). A minimally-scoped token with only VM power management will
> get a 403 and silently emit no backup events; `node.offline` and
> `vm.stopped` work with the standard token.

### Shoutrrr providers

Shoutrrr-mode supports: `slack`, `teams`, `discord`, `mattermost`,
`rocketchat`, `pushover`, `ntfy`, `matrix`, `telegram`, `gotify`,
`opsgenie`, `smtp`, `zulip`, `bark`, `join`, `pushbullet`, `ifttt`,
`googlechat`, `generic`, `logger`. The exact URL syntax per provider is
documented at
[containrrr.dev/shoutrrr → Services overview](https://containrrr.dev/shoutrrr/v0.8/services/overview/).

By service category:

- **Team chat:** Slack, Teams, Discord, Mattermost, Rocket.Chat,
  Google Chat (Shoutrrr-mode).
- **Mobile push:** Pushover, Pushbullet, ntfy, Bark (Shoutrrr-mode).
- **Incident tools:** OpsGenie natively (Shoutrrr-mode); PagerDuty,
  ServiceNow, Zenduty, and Squadcast via generic-mode against their
  incoming-webhook URLs.
- **Notification hub:** Apprise via generic-mode.

### Generic webhook payload

Generic-mode POSTs `Content-Type: application/json` with this body:

```json
{
  "kind": "node.offline",
  "subject": "pve-01",
  "subject_id": "pve-01",
  "severity": "critical",
  "message": "Node pve-01 is offline",
  "occurred_at": "2026-05-21T14:30:00Z",
  "detail": { "prev_status": "online" },
  "source": "proxmoxvue-agent",
  "version": "1.2.0"
}
```

`severity` is `critical` for `node.offline`, `error` for
`backup.failed`, and `warning` for `vm.stopped`. These field names
are a stable contract; Apprise and n8n workflows can rely on them.

> Plaintext `http://` is rejected for a public host. It is allowed for
> `localhost` and RFC1918 / ULA addresses, so an Apprise sidecar on the
> same box needs no TLS.

### Stand-alone notification daemon (no Cloud account)

Webhooks do not require a ProxmoxVue Cloud account. A config with
only `proxmox:` and `webhooks:` (no `supabase:`) starts the agent in
stand-alone mode: it talks solely to your Proxmox API and your
webhook targets. Nothing leaves for our backend, no realtime channel,
no command pipeline.

```yaml
proxmox:
  api_url: "https://pve.local:8006"
  api_token_id: "root@pam!proxmoxvue-agent"
  api_token_secret: "00000000-0000-0000-0000-000000000000"
  verify_tls: false
webhooks:
  - url: "slack://hook:TOKEN@channel"
    events: [node.offline, backup.failed, vm.stopped]
```

Install it without an enrollment code: write the config above to
`/etc/proxmoxvue-agent/config.yml` (mode `0600`), install the systemd
unit from [`scripts/proxmoxvue-agent.service`](../scripts/proxmoxvue-agent.service),
and start the service. There is no `--register` step. The startup log
line shows `mode=standalone`. Adding a `supabase:` section later (via
`--register`) upgrades the same install to the full Cloud feature set.

## Manual install

If you prefer not to pipe a remote script through `sudo sh`:

```sh
# 1. Download + verify
ARCH=$(dpkg --print-architecture)   # amd64 or arm64
VERSION=$(curl -sSL https://api.github.com/repos/TheLion/proxmoxvue-agent/releases/latest \
          | grep '"tag_name"' | cut -d'"' -f4)
BASE="https://github.com/TheLion/proxmoxvue-agent/releases/download/${VERSION}"

curl -sSLO "${BASE}/proxmoxvue-agent-linux-${ARCH}.tar.gz"
curl -sSLO "${BASE}/proxmoxvue-agent-linux-${ARCH}.tar.gz.sha256"
sha256sum -c "proxmoxvue-agent-linux-${ARCH}.tar.gz.sha256"

# 2. Install binary
tar -xzf "proxmoxvue-agent-linux-${ARCH}.tar.gz"
sudo install -m 0755 proxmoxvue-agent /usr/local/bin/proxmoxvue-agent

# 3. Prepare config dir
sudo install -d -m 0700 -o root -g root /etc/proxmoxvue-agent

# 4. Enroll (writes /etc/proxmoxvue-agent/config.yml at mode 0600 and
#    interactively prompts for your Proxmox API URL + token)
sudo proxmoxvue-agent --register <CODE>

# 5. Install systemd unit (copy scripts/proxmoxvue-agent.service from this repo)
sudo cp proxmoxvue-agent.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now proxmoxvue-agent
```

## Upgrade

Re-run the one-line install command with any valid enrollment code; the
script replaces the binary and restarts the service. Your config file
is preserved.

To upgrade without re-enrolling:

```sh
curl -sSL https://raw.githubusercontent.com/TheLion/proxmoxvue-agent/main/scripts/install.sh \
  | sudo sh -s -- --upgrade-only
```

## Uninstall

```sh
sudo systemctl disable --now proxmoxvue-agent
sudo rm /etc/systemd/system/proxmoxvue-agent.service
sudo rm /usr/local/bin/proxmoxvue-agent
sudo rm -rf /etc/proxmoxvue-agent
sudo systemctl daemon-reload
```

Also remove the host from the ProxmoxVue iPad app (Settings → Hosts →
swipe-delete) so the agent-user is revoked server-side.

## Troubleshooting

**Service fails to start:**
```sh
sudo journalctl -u proxmoxvue-agent -n 50
```

**Enrollment code rejected:** codes expire after 15 minutes and are
single-use. Generate a new code in the iPad app.

**Outbound connection blocked:** the agent needs HTTPS access to
`*.supabase.co`. If your Proxmox host sits behind an outbound firewall,
allow those domains on port 443.
