# AGENTS.md — Engineering Rules & Security Invariants for `tailbox`

`tailbox` (`github.com/ultran1te/tailbox`) is an idiomatic, zero-dependency Go CLI and library that provisions disposable, zero-public-port Linux sandboxes on Fly.io Firecracker microVMs joined privately to a Tailscale tailnet with Tailscale SSH.

## Repository Layout

- `AGENTS.md` — Engineering rules, security invariants, and verification commands
- `LICENSE` — MIT License (Copyright 2026 Max Walker)
- `README.md` — Architecture diagram, Tailscale ACL/OAuth setup, configuration, CLI usage, and security model
- `cmd/tailbox/main.go`, `cmd/tailbox/ssh.go`, `cmd/tailbox/exec.go`, `cmd/tailbox/completion.go`, `cmd/tailbox/main_test.go` — CLI entrypoint (`up`, `ls`, `ssh`, `exec`, `down`, `completion` via `flag.NewFlagSet`, `signal.NotifyContext`, `-json`, and dynamic shell tab-completion)
- `internal/ui/ui.go`, `internal/ui/picker.go`, `internal/ui/term_*.go` & `internal/ui/ui_test.go` — Zero-dependency TrueColor terminal palette, ASCII/Unicode logo, animated spinners, progress bars, status badges, aligned cards/tables, and raw cbreak arrow-key selector
- `internal/tailscale/client.go` & `internal/tailscale/client_test.go` — Tailscale v2 REST API client (OAuth token caching, ephemeral auth keys, device discovery/deletion)
- `internal/fly/client.go` & `internal/fly/client_test.go` — Fly.io Machines API client (zero-port Firecracker microVM lifecycle)
- `internal/orchestrator/orchestrator.go` & `internal/orchestrator/orchestrator_test.go` — Sandbox provisioning, readiness polling, listing, rollback, and teardown
- `sandbox/Dockerfile` & `sandbox/entrypoint.sh` — Ephemeral sandbox image and self-destructing Tailscale SSH entrypoint

## Non-Negotiable Engineering & Security Guardrails

1. **Zero External Dependencies**: `go.mod` MUST contain zero third-party dependencies (`require` blocks are forbidden). Use only the Go 1.23+ standard library (`net/http`, `context`, `os/signal`, `syscall`, `encoding/json`, `net/url`, `flag`, `text/tabwriter`, `crypto/rand`, `errors`, `sync`, `time`, `io`, `net/http/httptest`, etc.).
2. **Context Propagation**: Every network and orchestrator method MUST accept `ctx context.Context` as its first parameter and construct outbound HTTP requests with `http.NewRequestWithContext`.
3. **Explicit HTTP Client & Testability**: Never use `http.DefaultClient` or package-level `http.Get`/`http.Post`. Always inject a configured `*http.Client` (default `Timeout: 15 * time.Second`) via functional options or configuration structs, with an overridable `BaseURL` so `httptest.NewServer` unit tests never touch external networks.
4. **Bounded Response Handling**: Always `defer resp.Body.Close()` immediately after checking `Do(req)` errors. When reading non-2xx error responses, always wrap `resp.Body` in `io.LimitReader(resp.Body, 4096)` so a misbehaving upstream or proxy cannot exhaust memory.
5. **Strict Secret Redaction**: Never log, print, or interpolate secrets (`TS_OAUTH_CLIENT_SECRET`, OAuth `access_token`, `TS_AUTHKEY`, `FLY_API_TOKEN`) into error strings, structs using default `fmt` formatting, or debug output. Sensitive types (`AuthKey`, client structs, token holders) MUST implement safe `String()`, `GoString()`, and/or `Redacted()` methods. Inside the sandbox container, unset `TS_AUTHKEY` before launching workload processes and never enable shell trace logging (`set -x`) while secrets are in scope.
6. **Idiomatic Error Wrapping & Typed API Errors**: Wrap errors with lowercase context and `%w` (e.g., `fmt.Errorf("creating fly machine: %w", err)`). Define typed `*APIError` values exposing `StatusCode` and bounded `Body` so callers can inspect HTTP status codes (such as `404 Not Found` for idempotent teardown) cleanly via `errors.As`.
7. **Input Validation & Path Escaping**: Escape every URL path segment interpolation with `url.PathEscape`. Validate all sandbox names strictly against `^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$` (1–32 chars, lowercase alphanumeric and interior hyphens) so names are guaranteed safe as DNS labels, Tailscale hostnames, and Fly machine names.
8. **Zero Public Attack Surface**: Fly Machine specifications MUST omit `services` completely so zero public IPv4/IPv6 ports are allocated or exposed. Machines MUST set `auto_destroy: true` and `restart.policy: "no"`, and Tailscale auth keys MUST be single-use (`reusable: false`), `ephemeral: true`, `preauthorized: true`, and ACL-tagged.

## Verification Commands

Run all three verification commands after completing every milestone and fix any warnings or failures before advancing:

```sh
gofmt -s -w .
go vet ./...
go test -race -v ./...
```
