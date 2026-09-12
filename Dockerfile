# chuckpi sandbox image: pi + chuckpi with egress firewalled to chuck
# only (see entrypoint.sh). Built automatically by `chuckpi --docker`.

FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -o /out/chuckpi .

FROM node:24-bookworm-slim
ARG PI_VERSION=latest
RUN apt-get update && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gosu iptables procps ripgrep \
        python3 fd-find jq \
    && ln -s "$(which fdfind)" /usr/local/bin/fd \
    && rm -rf /var/lib/apt/lists/*
RUN npm install -g "@earendil-works/pi-coding-agent@${PI_VERSION}" prettier

# Egress is locked to chuck only (see entrypoint.sh), so `npx <pkg>`
# can't fetch anything at runtime — prettier is installed globally
# above specifically so `npx prettier` resolves locally offline.

# Non-root user the agent runs as; the entrypoint drops to it after
# installing the firewall. (Replaces the base image's uid-1000 user.)
RUN userdel -r node \
    && useradd -m -u 1000 -s /bin/bash agent \
    && mkdir -p /home/agent/.pi/agent/sessions /workspace \
    && chown -R agent:agent /home/agent /workspace \
    && git config --system user.name "chuckpi" \
    && git config --system user.email "chuckpi@sandbox.invalid"

COPY --from=build /out/chuckpi /usr/local/bin/chuckpi
COPY entrypoint.sh /usr/local/bin/chuckpi-entrypoint
RUN chmod 755 /usr/local/bin/chuckpi-entrypoint

# Bundled pi extensions loaded via -e at runtime (e.g. chuck-wake, the
# wake-on-send extension). chuckWakeExtensionPath() in main.go looks here.
COPY extensions/ /usr/local/share/chuckpi/extensions/

WORKDIR /workspace
ENTRYPOINT ["chuckpi-entrypoint"]
