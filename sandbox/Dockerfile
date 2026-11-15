# syntax=docker/dockerfile:1
FROM tailscale/tailscale:stable AS tailscale

FROM alpine:3.20

RUN apk add --no-cache \
    ca-certificates \
    bash \
    git \
    curl \
    jq \
    openssh-client \
    && mkdir -p /var/run/tailscale /var/lib/tailscale /workspace

COPY --from=tailscale /usr/local/bin/tailscale /usr/local/bin/tailscale
COPY --from=tailscale /usr/local/bin/tailscaled /usr/local/bin/tailscaled

COPY entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod 0755 /usr/local/bin/entrypoint.sh

WORKDIR /workspace

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
