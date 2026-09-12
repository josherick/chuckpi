#!/bin/bash
# chuckpi sandbox entrypoint. Runs as root: locks container egress down
# to the single allowed endpoint, verifies the lockdown, then drops to
# the non-root 'agent' user (which cannot modify the firewall) and runs
# chuckpi. Any failure here aborts the run — fail closed.
set -euo pipefail

: "${CHUCKPI_ALLOW_IP:?CHUCKPI_ALLOW_IP not set}"
ALLOW_PORT="${CHUCKPI_ALLOW_PORT:-443}"
ALLOW_WEB="${CHUCKPI_ALLOW_WEB:-0}"

# Default-deny everything, then allow loopback, established flows, and
# TCP to the one permitted endpoint. No DNS: the endpoint hostname is
# baked into /etc/hosts by `docker run --add-host`.
iptables -F
iptables -X
iptables -P INPUT DROP
iptables -P FORWARD DROP
iptables -P OUTPUT DROP
iptables -A INPUT -i lo -j ACCEPT
iptables -A OUTPUT -o lo -j ACCEPT
iptables -A INPUT -m state --state ESTABLISHED,RELATED -j ACCEPT
iptables -A OUTPUT -m state --state ESTABLISHED,RELATED -j ACCEPT
iptables -A OUTPUT -p tcp -d "$CHUCKPI_ALLOW_IP" --dport "$ALLOW_PORT" -j ACCEPT

if [ "$ALLOW_WEB" = "1" ]; then
    # --brave-search-unsafe: the extension needs to resolve and reach
    # arbitrary web hosts (search API + whatever pages it fetches), so
    # trade the single-endpoint lockdown for general web egress. DNS
    # (docker's embedded resolver, on loopback) is already allowed above.
    iptables -A OUTPUT -p tcp --dport 443 -j ACCEPT
    iptables -A OUTPUT -p tcp --dport 80 -j ACCEPT
    iptables -A OUTPUT -p udp --dport 53 -j ACCEPT
    iptables -A OUTPUT -p tcp --dport 53 -j ACCEPT
fi

# Endpoint is IPv4-only: block IPv6 outright if present.
if command -v ip6tables >/dev/null 2>&1; then
    ip6tables -F 2>/dev/null || true
    ip6tables -P INPUT DROP 2>/dev/null || true
    ip6tables -P FORWARD DROP 2>/dev/null || true
    ip6tables -P OUTPUT DROP 2>/dev/null || true
fi

if [ "$ALLOW_WEB" = "1" ]; then
    echo "chuckpi sandbox: egress open to $CHUCKPI_ALLOW_IP:$ALLOW_PORT + general web (80/443/53) — brave-search unsafe mode"
else
    # Verify: an unrelated address must NOT be reachable.
    if timeout 3 bash -c "exec 3<>/dev/tcp/1.1.1.1/443" 2>/dev/null; then
        echo "chuckpi sandbox: firewall verification FAILED (1.1.1.1 reachable) — refusing to run" >&2
        exit 1
    fi
    echo "chuckpi sandbox: egress locked to $CHUCKPI_ALLOW_IP:$ALLOW_PORT"
fi
if ! timeout 5 bash -c "exec 3<>/dev/tcp/$CHUCKPI_ALLOW_IP/$ALLOW_PORT" 2>/dev/null; then
    echo "chuckpi sandbox: warning — allowed endpoint $CHUCKPI_ALLOW_IP:$ALLOW_PORT is unreachable" >&2
fi

# Host pi config is mounted read-only at /host-pi; give the agent a
# disposable writable copy so pi behaves like it does on the host.
# Excluded: agent/sessions (a per-run dir is mounted there instead),
# agent/auth.json (other-provider keys — egress is locked to chuck so
# they are useless here), agent/bin (host-platform binaries).
if [ -d /host-pi ]; then
    tar -C /host-pi \
        --exclude='./agent/sessions' \
        --exclude='./agent/auth.json' \
        --exclude='./agent/bin' \
        -cf - . | tar -C /home/agent/.pi -xf -
    chown -R agent:agent /home/agent/.pi 2>/dev/null || true
fi

# Hand workspace contents to the agent, but do not recurse into
# user-mounted directories (CHUCKPI_MOUNT_NAMES, colon-separated) — the
# host's real files stay as they are.
MOUNT_NAMES="${CHUCKPI_MOUNT_NAMES:-}"
shopt -s dotglob nullglob
for f in /workspace/*; do
    base="${f##*/}"
    case ":$MOUNT_NAMES:" in
        *":$base:"*) ;;
        *) chown -R agent:agent "$f" 2>/dev/null || true ;;
    esac
done
shopt -u dotglob nullglob
chown agent:agent /workspace /home/agent/.pi/agent/sessions 2>/dev/null || true

# Debug hatch: CHUCKPI_SHELL=1 gives a shell inside the sandbox
# (still firewalled, still non-root).
if [ "${CHUCKPI_SHELL:-}" = "1" ]; then
    exec gosu agent env HOME=/home/agent /bin/bash
fi

exec gosu agent env HOME=/home/agent chuckpi "$@"
