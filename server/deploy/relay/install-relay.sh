#!/usr/bin/env bash
set -euo pipefail

# iFlyTerm Zero-Trust Relay one-click installer (Debian/Ubuntu x86_64/arm64)
# Usage:
#   Direct TLS (:443):
#     sudo bash install-relay.sh --binary ./iflyterm-relay --public-host relay.example.com \
#       --tls-cert /etc/iflyterm-relay/certs/fullchain.pem --tls-key /etc/iflyterm-relay/certs/privkey.pem
#   Behind reverse proxy / Cloudflare Tunnel (127.0.0.1:18445):
#     sudo bash install-relay.sh --binary ./iflyterm-relay --public-host relay.example.com \
#       --listen 127.0.0.1:18445 --trusted-proxy-cidrs 127.0.0.1/32 --client-ip-header CF-Connecting-IP

BINARY="./iflyterm-relay"
LISTEN=":443"
PUBLIC_HOST=""
TLS_CERT=""
TLS_KEY=""
TRUSTED_PROXY_CIDRS=""
CLIENT_IP_HEADER=""
ADMIN_LISTEN=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --binary) BINARY="$2"; shift 2 ;;
    --listen) LISTEN="$2"; shift 2 ;;
    --public-host) PUBLIC_HOST="$2"; shift 2 ;;
    --tls-cert) TLS_CERT="$2"; shift 2 ;;
    --tls-key) TLS_KEY="$2"; shift 2 ;;
    --trusted-proxy-cidrs) TRUSTED_PROXY_CIDRS="$2"; shift 2 ;;
    --client-ip-header) CLIENT_IP_HEADER="$2"; shift 2 ;;
    --admin-listen) ADMIN_LISTEN="$2"; shift 2 ;;
    *) echo "Unknown arg: $1" >&2; exit 1 ;;
  esac
done

if [[ -z "$PUBLIC_HOST" ]]; then
  echo "ERROR: --public-host is required (e.g. relay.example.com)" >&2
  exit 1
fi
if [[ ! -f "$BINARY" && "$BINARY" == "./iflyterm-relay" && -f "./tailterm-relay" ]]; then
  BINARY="./tailterm-relay"
fi
if [[ ! -f "$BINARY" ]]; then
  echo "ERROR: binary not found: $BINARY" >&2
  exit 1
fi

if ! id -u iflyterm >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin iflyterm
fi

install -d -m 0755 /opt/iflyterm-relay
install -d -m 0750 -o root -g iflyterm /etc/iflyterm-relay
install -d -m 0750 -o root -g iflyterm /etc/iflyterm-relay/certs

install -m 0755 "$BINARY" /opt/iflyterm-relay/iflyterm-relay

TOKEN_FILE="/etc/iflyterm-relay/relay.token"
LEGACY_TOKEN_FILE="/etc/tailterm-relay/relay.token"
if [[ ! -f "$TOKEN_FILE" && -f "$LEGACY_TOKEN_FILE" ]]; then
  install -m 0640 -o root -g iflyterm "$LEGACY_TOKEN_FILE" "$TOKEN_FILE"
  echo "[OK] Migrated existing relay token from $LEGACY_TOKEN_FILE to $TOKEN_FILE"
elif [[ ! -f "$TOKEN_FILE" ]]; then
  NEW_TOKEN="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  # Create with restrictive 0640 mode BEFORE writing secret (zero world-readable window)
  install -m 0640 -o root -g iflyterm /dev/null "$TOKEN_FILE"
  cat > "$TOKEN_FILE" <<EOF
# iFlyTerm Relay access tokens (one per line; supports multi-line zero-downtime rotation + SIGHUP reload)
${NEW_TOKEN}
EOF
  echo "[OK] Generated new relay access token at $TOKEN_FILE (keep secret!)"
else
  echo "[OK] Preserved existing $TOKEN_FILE"
fi

EXTRA_ARGS=""
if [[ -n "$TLS_CERT" && -n "$TLS_KEY" ]]; then
  EXTRA_ARGS+=" --tls-cert ${TLS_CERT} --tls-key ${TLS_KEY}"
fi
if [[ -n "$TRUSTED_PROXY_CIDRS" ]]; then
  EXTRA_ARGS+=" --trusted-proxy-cidrs ${TRUSTED_PROXY_CIDRS}"
fi
if [[ -n "$CLIENT_IP_HEADER" ]]; then
  EXTRA_ARGS+=" --client-ip-header ${CLIENT_IP_HEADER}"
fi
if [[ -n "$ADMIN_LISTEN" ]]; then
  EXTRA_ARGS+=" --admin-listen ${ADMIN_LISTEN}"
fi

cat > /etc/systemd/system/iflyterm-relay.service <<EOF
[Unit]
Description=iFlyTerm Zero-Trust E2EE Relay Server
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=iflyterm
Group=iflyterm
WorkingDirectory=/opt/iflyterm-relay
Environment="GOMEMLIMIT=96MiB"
Environment="GOGC=50"
ExecStart=/opt/iflyterm-relay/iflyterm-relay --listen ${LISTEN} --public-host ${PUBLIC_HOST} --token-file ${TOKEN_FILE}${EXTRA_ARGS} --max-tcp-conns 512 --max-tcp-per-ip 16 --max-nodes 64 --max-sessions 128 --max-sessions-per-node 8 --max-pending-per-node 4 --max-pending-per-ip 2 --pending-timeout 6s --idle-timeout 90s
ExecReload=/bin/kill -HUP \$MAINPID
Restart=always
RestartSec=3
LimitNOFILE=8192
MemoryHigh=128M
MemoryMax=160M
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadOnlyPaths=/etc/iflyterm-relay

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
if systemctl list-unit-files tailterm-relay.service >/dev/null 2>&1 || systemctl is-active --quiet tailterm-relay.service; then
  systemctl disable --now tailterm-relay.service 2>/dev/null || true
  echo "[OK] Stopped & disabled legacy tailterm-relay.service to avoid port conflict"
fi
systemctl enable iflyterm-relay.service
systemctl restart iflyterm-relay.service
systemctl status --no-pager iflyterm-relay.service
