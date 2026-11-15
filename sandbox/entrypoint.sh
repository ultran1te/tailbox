#!/bin/sh
# Security invariant: NEVER enable shell trace logging (set -x), as TS_AUTHKEY
# is present during bootstrap before being scrubbed from the environment.
set -eu

if [ -z "${TS_AUTHKEY:-}" ]; then
  echo "tailbox-entrypoint: TS_AUTHKEY is required" >&2
  exit 1
fi

if [ -z "${SANDBOX_NAME:-}" ]; then
  echo "tailbox-entrypoint: SANDBOX_NAME is required" >&2
  exit 1
fi

ttl_seconds="${SANDBOX_TTL_SECONDS:-1800}"
case "${ttl_seconds}" in
  ''|*[!0-9]*|0)
    echo "tailbox-entrypoint: SANDBOX_TTL_SECONDS must be a positive integer" >&2
    exit 1
    ;;
esac

TS_SOCKET="/var/run/tailscale/tailscaled.sock"
mkdir -p /var/run/tailscale

# Launch tailscaled with RAM-only node state (--state=mem:) plus --statedir so
# Tailscale SSH has a directory to generate ephemeral SSH host keys (#11039),
# scrubbing TS_AUTHKEY from its inherited environment.
env -u TS_AUTHKEY tailscaled \
  --tun=userspace-networking \
  --state=mem: \
  --statedir=/var/lib/tailscale \
  --socket=/var/run/tailscale/tailscaled.sock &
tailscaled_pid=$!

attempts=0
while [ ! -S "${TS_SOCKET}" ]; do
  if ! kill -0 "${tailscaled_pid}" 2>/dev/null; then
    echo "tailbox-entrypoint: tailscaled exited before socket became ready" >&2
    exit 1
  fi
  attempts=$((attempts + 1))
  if [ "${attempts}" -ge 50 ]; then
    echo "tailbox-entrypoint: timed out waiting for tailscaled socket" >&2
    exit 1
  fi
  sleep 0.2
done

tailscale --socket=/var/run/tailscale/tailscaled.sock up \
  --auth-key="${TS_AUTHKEY}" \
  --hostname="${SANDBOX_NAME}" \
  --ssh

# Immediately scrub TS_AUTHKEY so workloads inside the sandbox cannot read it.
unset TS_AUTHKEY

sleep_pid=""
cleaned_up=0

cleanup() {
  if [ "${cleaned_up}" -eq 1 ]; then
    return
  fi
  cleaned_up=1

  if [ -n "${sleep_pid}" ]; then
    kill "${sleep_pid}" 2>/dev/null || true
  fi
  tailscale --socket=/var/run/tailscale/tailscaled.sock logout || true
  kill "${tailscaled_pid}" 2>/dev/null || true
}

trap 'cleanup; exit 0' INT TERM

echo "tailbox-entrypoint: ${SANDBOX_NAME} online via Tailscale SSH (TTL: ${SANDBOX_TTL_SECONDS:-1800}s)"

sleep "${SANDBOX_TTL_SECONDS:-1800}" &
sleep_pid=$!
wait $! || true

cleanup
