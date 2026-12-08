# tailbox

A zero-dependency Go CLI (stdlib only, Go 1.23+) that spins up disposable [Fly.io Firecracker microVMs](https://docs.fly.io/api/machines) with **zero public ports**, joined privately to your [Tailscale](https://tailscale.com/) tailnet over [Tailscale SSH](https://tailscale.com/docs/features/tailscale-ssh).

Built for running AI coding agents, untrusted builds, and throwaway debugging sessions without exposing port 22 to the internet, managing SSH keys, or leaking orphaned cloud VMs when something fails mid-boot.

```sh
# Build (no external Go dependencies)
go build -o tailbox ./cmd/tailbox

# Spin up a sandbox and drop straight into a Tailscale SSH shell
./tailbox up -ssh

# One-shot ephemeral run (provision -> execute -> destroy)
./tailbox exec -rm -- sh -c "git --version && jq --version"

# Tear down everything managed by tailbox
./tailbox down
```

## Architecture

```text
+------------------------+         1. POST /api/v2/oauth/token          +---------------------------+
|                        |         2. POST /api/v2/tailnet/-/keys       |                           |
|   Operator / Agent     | -------------------------------------------> |   Tailscale Control API   |
|     `tailbox up`       |    (1-use, ephemeral, preauth, tag:sandbox)  |    (api.tailscale.com)    |
|                        |                                              +-------------+-------------+
+-----------+------------+                                                            ^
            |                                                                         |
            | 3. POST /apps/<app>/machines                                            | 4. Outbound WireGuard
            |    - services: OMITTED (0 public ports)                                 |    + Tailscale SSH
            |    - auto_destroy: true, restart: "no"                                  |    (--state=mem:)
            v                                                                         |
+------------------------+      +-----------------------------------------------------+-----+
|   Fly Machines API     | ---> |  Fly.io Firecracker MicroVM ("tbx-4f8a2b")                |
| (api.machines.dev/v1)  |      |  - Dedicated Firecracker microVM boundary                 |
+------------------------+      |  - ZERO public IPv4 / IPv6 ports exposed                  |
                                |  - Unsets TS_AUTHKEY immediately after tailnet join       |
            +-----------------> |  - Logs out on INT/TERM or SANDBOX_TTL_SECONDS expiry     |
            |                   +-----------------------------------------------------------+
            |
            +--- 5. Private Tailscale SSH (`ssh root@tbx-4f8a2b`)
                    authenticated via Tailscale identity & ACLs (zero SSH keys on disk)
```

## Design & Security Model

- **Zero public attack surface:** `services` is omitted from the Fly Machine creation struct, so no public IPv4/IPv6 ports or Fly proxy listeners are allocated. Each sandbox runs in its own Firecracker microVM.
- **No SSH key sprawl:** Access is handled by Tailscale SSH over WireGuard identity and ACLs—no `authorized_keys`, bastion hosts, or static keys on disk.
- **One-way tailnet isolation:** Sandboxes join as `tag:sandbox`, which accepts inbound SSH from operators/agents but has no ACL rules allowing outbound connections to your internal tailnet devices.
- **Ephemeral state & crash-safe rollback:** Auth keys are single-use (`reusable: false`), `ephemeral: true`, `preauthorized: true`, and expire after 300s. `tailscaled` runs with `--tun=userspace-networking --state=mem:`, `entrypoint.sh` unsets `TS_AUTHKEY` immediately after join and logs out on `INT`/`TERM` or `SANDBOX_TTL_SECONDS`, and Fly enforces `auto_destroy: true` + `restart.policy: "no"`. If `tailbox up` times out or gets `Ctrl+C` mid-boot, cleanup runs in a detached `context.WithoutCancel` context so orphan Fly Machines aren't left behind.
- **Secret redaction & blast-radius limits:** `TS_OAUTH_CLIENT_SECRET`, OAuth `access_token`, `TS_AUTHKEY`, and `FLY_API_TOKEN` are redacted in `String()`, `GoString()`, JSON output, and errors. `ls` and `down` scope strictly to `tag:sandbox` devices and `tailbox_managed` Fly Machines—personal tailnet devices are never touched. Non-2xx upstream error bodies are capped with `io.LimitReader(resp.Body, 4096)`, path params use `url.PathEscape`, and sandbox names are validated against `^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`.

## Setup

### 1. Tailscale ACL & SSH Policy

Add `tag:sandbox` to your Tailscale **Access Controls** policy so operators can SSH in without giving sandboxes lateral access back to your tailnet:

```jsonc
{
  "tagOwners": {
    "tag:sandbox": ["autogroup:admin"]
  },
  "acls": [
    {
      "action": "accept",
      "src":    ["autogroup:admin"],
      "dst":    ["tag:sandbox:*"]
    }
  ],
  "ssh": [
    {
      "action": "accept",
      "src":    ["autogroup:admin"],
      "dst":    ["tag:sandbox"],
      "users":  ["root", "autogroup:nonroot"]
    }
  ]
}
```

### 2. Tailscale OAuth Client

Create an [OAuth client](https://tailscale.com/docs/features/oauth-clients) in **Settings -> OAuth clients** scoped to `tag:sandbox` with write permissions for:
- `devices:core` (list devices for readiness/correlation and delete on teardown)
- `auth_keys` (mint single-use ephemeral preauth keys)

### 3. Fly.io App & Environment Variables

Create a Fly app (no public IPs needed) and optionally build your own image from `./sandbox`:

```sh
fly apps create my-tailbox-pool

# Optional custom sandbox image
docker build -t ghcr.io/ultran1te/tailbox-sandbox:latest ./sandbox
docker push ghcr.io/ultran1te/tailbox-sandbox:latest
```

Credentials are read from environment variables only (never CLI flags, so they don't show up in `ps` / `/proc/<pid>/cmdline`):

| Variable | Required | Default | Description |
| :--- | :---: | :--- | :--- |
| `TS_OAUTH_CLIENT_ID` | **Yes** | — | Tailscale OAuth client ID |
| `TS_OAUTH_CLIENT_SECRET` | **Yes** | — | Tailscale OAuth client secret |
| `FLY_API_TOKEN` | **Yes** | — | Fly.io API token |
| `FLY_APP_NAME` | **Yes** | — | Fly.io app hosting sandbox machines |
| `TS_TAILNET` | No | `"-"` | Tailscale tailnet name (`"-"` uses the OAuth client's default) |
| `TS_TAG` | No | `"tag:sandbox"` | Tailscale ACL tag assigned to sandboxes |
| `TAILBOX_IMAGE` | No | `"ghcr.io/ultran1te/tailbox-sandbox:latest"` | Default container image for `tailbox up` |

## CLI Reference

### `tailbox up`
```sh
tailbox up [name] [-ssh] [-u root] [-region iad] [-cpus 1] [-memory 256] [-ttl 30m] [-image <ref>] [-timeout 60s] [-json]
```
```sh
./tailbox up                                                     # Auto-named "tbx-<6hex>" in iad (1 CPU, 256 MiB, 30m TTL)
./tailbox up -ssh                                                # Provision and open interactive Tailscale SSH
./tailbox up build-42 -region ord -cpus 2 -memory 1024 -ttl 1h -json
```

Progress logs to `stderr`; connection info prints to `stdout`:
```text
Name:         tbx-9f2c1a
Region:       iad
MachineID:    148ed69a0b1289
TailscaleIP:  100.101.42.18
DNSName:      tbx-9f2c1a.tailnet-name.ts.net
SSH:          ssh root@tbx-9f2c1a
```

### `tailbox ls`
Correlates Fly Machines (`metadata["tailbox_managed"] == "true"`) and Tailscale `tag:sandbox` devices concurrently, reporting `started`, `pending` (VM up, awaiting tailnet join), or `orphan` (VM exited, tailnet node lingering):

```sh
./tailbox ls
./tailbox ls -json
```
```text
NAME        STATE    REGION  TAILSCALE IP   DNS NAME                         MACHINE ID
tbx-9f2c1a  started  iad     100.101.42.18  tbx-9f2c1a.tailnet-name.ts.net   148ed69a0b1289
```

### `tailbox ssh`
```sh
./tailbox ssh                 # Interactive selector (↑/↓ or j/k, 1-9 quick-pick, q/Esc cancel)
./tailbox ssh tbx-9f2c1a      # Direct connect (supports tab completion)
./tailbox ssh -u root tbx-9f2c1a
```

### `tailbox exec`
```sh
./tailbox exec tbx-9f2c1a -- uname -a                           # Non-interactive command
./tailbox exec -t tbx-9f2c1a -- bash                            # Interactive TTY
./tailbox exec -rm -- sh -c "git --version && jq --version"     # One-shot sandbox (auto-destroyed)
./tailbox exec -json tbx-9f2c1a -- uname -a                     # Capture stdout, stderr, exit_code, duration_ms
```

### `tailbox down`
```sh
./tailbox down tbx-9f2c1a                      # Destroy one
./tailbox down tbx-9f2c1a tbx-8ae137           # Destroy multiple
./tailbox down                                 # Destroy all active + orphaned sandboxes
./tailbox down -all -json
```

### `tailbox completion`
Dynamic tab-completion for subcommands, flags, Fly regions, and live sandbox names:
```sh
eval "$(./tailbox completion bash)"   # Bash
eval "$(./tailbox completion zsh)"    # Zsh
./tailbox completion fish | source    # Fish
```

## Testing

```sh
gofmt -s -w .
go vet ./...
go test -race -cover ./...
```

## License

MIT — Copyright (c) 2026 Max Walker. See [LICENSE](LICENSE).
