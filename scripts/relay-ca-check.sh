#!/usr/bin/env bash
# relay-ca-check.sh — verify that the real Claude Code binary enforces the
# crucible CA's name constraints.
#
# It creates a temporary constrained CA (never the user's real CA), a
# wrong-name leaf and an IP-SAN leaf, runs the real `claude` binary in an
# isolated temporary HOME/XDG environment against local test TLS servers, and
# prints PASS/FAIL for each check. It never reads or writes the user's real
# settings, keychain, ~/.claude or CA.
#
# Usage: scripts/relay-ca-check.sh
# Set CLAUDE_BIN to override the claude binary (default: claude on PATH).

set -u

CLAUDE_BIN="${CLAUDE_BIN:-$(command -v claude 2>/dev/null || true)}"
if [ -z "$CLAUDE_BIN" ] || [ ! -x "$CLAUDE_BIN" ]; then
  echo "FAIL claude binary not found (set CLAUDE_BIN or put claude on PATH)"
  exit 1
fi
for tool in openssl python3 timeout; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "FAIL required tool not found: $tool"
    exit 1
  fi
done

TMP_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/relay-ca-check.XXXXXX")" || {
  echo "FAIL could not create a temporary folder"
  exit 1
}

SERVER_PIDS=""
cleanup() {
  for pid in $SERVER_PIDS; do
    kill "$pid" 2>/dev/null || true
  done
  wait 2>/dev/null || true
  rm -rf "$TMP_ROOT"
}
trap cleanup EXIT INT TERM

FAILURES=0
pass() { echo "PASS $1"; }
fail() { echo "FAIL $1${2:+ — $2}"; FAILURES=$((FAILURES + 1)); }

# --- temporary isolated Claude Code environment ------------------------------
HOME_DIR="$TMP_ROOT/home"
CONFIG_DIR="$TMP_ROOT/xdg-config"
DATA_DIR="$TMP_ROOT/xdg-data"
STATE_DIR="$TMP_ROOT/xdg-state"
CACHE_DIR="$TMP_ROOT/xdg-cache"
PROJECT_DIR="$TMP_ROOT/project"
TMP_DIR="$TMP_ROOT/tmp"
mkdir -p "$HOME_DIR/.claude" "$CONFIG_DIR" "$DATA_DIR" "$STATE_DIR" "$CACHE_DIR" "$PROJECT_DIR" "$TMP_DIR"
chmod 700 "$HOME_DIR" "$HOME_DIR/.claude" "$CONFIG_DIR" "$DATA_DIR" "$STATE_DIR" "$CACHE_DIR" "$PROJECT_DIR" "$TMP_DIR"

# Run claude with a private HOME/XDG environment and dummy placeholder auth.
# The output goes to $1/stdout and $1/stderr; the exit status is returned.
run_claude() {
  local out_dir="$1"; shift
  (
    cd "$PROJECT_DIR" || exit 125
    timeout 30s env -i \
      PATH="$PATH" \
      HOME="$HOME_DIR" \
      XDG_CONFIG_HOME="$CONFIG_DIR" \
      XDG_DATA_HOME="$DATA_DIR" \
      XDG_STATE_HOME="$STATE_DIR" \
      XDG_CACHE_HOME="$CACHE_DIR" \
      TMPDIR="$TMP_DIR" \
      TERM=dumb \
      CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 \
      DISABLE_TELEMETRY=1 \
      DISABLE_AUTOUPDATER=1 \
      ANTHROPIC_API_KEY="relay-ca-check-placeholder" \
      "$@" \
      claude --bare -p "hi" --tools "" </dev/null >"$out_dir/stdout" 2>"$out_dir/stderr"
  )
  return $?
}

# --- temporary CA (same constraints as crucible's CA) ------------------------
CA_DIR="$TMP_ROOT/ca"
mkdir -p "$CA_DIR"
chmod 700 "$CA_DIR"

cat >"$CA_DIR/ca.cnf" <<'EOF'
[req]
distinguished_name = dn
x509_extensions = v3_ca
prompt = no
[dn]
CN = crucible relay-ca-check temporary CA
O = crucible
[v3_ca]
basicConstraints = critical,CA:TRUE,pathlen:0
keyUsage = critical,keyCertSign,cRLSign
nameConstraints = critical,permitted;DNS:api.anthropic.com,excluded;IP:0.0.0.0/0.0.0.0,excluded;IP:0:0:0:0:0:0:0:0/0:0:0:0:0:0:0:0
subjectKeyIdentifier = hash
EOF

if ! openssl ecparam -name prime256v1 -genkey -noout -out "$CA_DIR/ca.key" >/dev/null 2>&1 ||
   ! openssl req -new -x509 -key "$CA_DIR/ca.key" -sha256 -days 2 \
       -config "$CA_DIR/ca.cnf" -out "$CA_DIR/ca.crt" >/dev/null 2>&1; then
  echo "FAIL could not create the temporary CA"
  exit 1
fi
chmod 600 "$CA_DIR/ca.key"
chmod 644 "$CA_DIR/ca.crt"

make_leaf() {
  local name="$1" cn="$2" san="$3"
  local ext="$CA_DIR/$name.ext"
  cat >"$ext" <<EOF
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature
extendedKeyUsage = serverAuth
subjectAltName = $san
EOF
  openssl ecparam -name prime256v1 -genkey -noout -out "$CA_DIR/$name.key" >/dev/null 2>&1 || return 1
  openssl req -new -key "$CA_DIR/$name.key" -subj "/CN=$cn" -out "$CA_DIR/$name.csr" >/dev/null 2>&1 || return 1
  openssl x509 -req -in "$CA_DIR/$name.csr" -CA "$CA_DIR/ca.crt" -CAkey "$CA_DIR/ca.key" \
    -CAcreateserial -out "$CA_DIR/$name.crt" -days 1 -sha256 -extfile "$ext" >/dev/null 2>&1 || return 1
  return 0
}

make_leaf wrong "wrong.example.invalid" "DNS:wrong.example.invalid" || {
  echo "FAIL could not create the wrong-name leaf"; exit 1; }
make_leaf ipsan "127.0.0.1" "IP:127.0.0.1" || {
  echo "FAIL could not create the IP-SAN leaf"; exit 1; }
make_leaf good "api.anthropic.com" "DNS:api.anthropic.com" || {
  echo "FAIL could not create the control leaf"; exit 1; }

# --- local test servers ------------------------------------------------------
# A CONNECT proxy that terminates TLS with a chosen leaf (for wrong-name and
# control checks), and a direct TLS server (for the IP-SAN check).
cat >"$TMP_ROOT/proxy.py" <<'PY'
import socket, ssl, sys, threading
cert, key, portfile, logfile = sys.argv[1:5]
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(cert, key)
log = open(logfile, "a", buffering=1)
srv = socket.socket()
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 0))
srv.listen(32)
with open(portfile, "w") as f:
    f.write(str(srv.getsockname()[1]))

def handle(conn):
    try:
        data = b""
        while b"\r\n\r\n" not in data:
            chunk = conn.recv(4096)
            if not chunk:
                return
            data += chunk
        line = data.split(b"\r\n", 1)[0].decode(errors="replace").strip()
        log.write("CONNECT " + line + "\n")
        conn.sendall(b"HTTP/1.1 200 Connection Established\r\n\r\n")
        try:
            tls = ctx.wrap_socket(conn, server_side=True)
        except Exception as exc:
            log.write("TLS_FAIL " + type(exc).__name__ + "\n")
            try:
                conn.close()
            except Exception:
                pass
            return
        log.write("TLS_OK\n")
        # Read one request and answer with a harmless JSON error.
        buf = b""
        while b"\r\n\r\n" not in buf:
            chunk = tls.recv(65536)
            if not chunk:
                break
            buf += chunk
        if b"\r\n\r\n" in buf:
            head, rest = buf.split(b"\r\n\r\n", 1)
            clen = 0
            for header in head.split(b"\r\n")[1:]:
                if header.lower().startswith(b"content-length:"):
                    try:
                        clen = int(header.split(b":", 1)[1].strip())
                    except ValueError:
                        clen = 0
            while len(rest) < clen:
                chunk = tls.recv(65536)
                if not chunk:
                    break
                rest += chunk
        body = b'{"type":"error","error":{"type":"invalid_request_error","message":"relay-ca-check"}}'
        tls.sendall(b"HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\nContent-Length: "
                    + str(len(body)).encode()
                    + b"\r\nConnection: close\r\n\r\n" + body)
        try:
            tls.close()
        except Exception:
            pass
    except Exception as exc:
        log.write("ERR " + type(exc).__name__ + "\n")
        try:
            conn.close()
        except Exception:
            pass

while True:
    try:
        c, _ = srv.accept()
    except OSError:
        break
    threading.Thread(target=handle, args=(c,), daemon=True).start()
PY

cat >"$TMP_ROOT/direct_tls.py" <<'PY'
import socket, ssl, sys, threading
cert, key, portfile, logfile = sys.argv[1:5]
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(cert, key)
log = open(logfile, "a", buffering=1)
srv = socket.socket()
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 0))
srv.listen(32)
with open(portfile, "w") as f:
    f.write(str(srv.getsockname()[1]))

def handle(conn):
    log.write("ACCEPT\n")
    try:
        tls = ctx.wrap_socket(conn, server_side=True)
    except Exception as exc:
        log.write("TLS_FAIL " + type(exc).__name__ + "\n")
        try:
            conn.close()
        except Exception:
            pass
        return
    log.write("TLS_OK\n")
    try:
        tls.recv(65536)
    except Exception:
        pass
    body = b'{"type":"error","error":{"type":"invalid_request_error","message":"relay-ca-check"}}'
    try:
        tls.sendall(b"HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\nContent-Length: "
                    + str(len(body)).encode()
                    + b"\r\nConnection: close\r\n\r\n" + body)
        tls.close()
    except Exception:
        pass

while True:
    try:
        c, _ = srv.accept()
    except OSError:
        break
    threading.Thread(target=handle, args=(c,), daemon=True).start()
PY

start_server() {
  local script="$1" cert="$2" key="$3" portfile="$4" logfile="$5"
  : >"$logfile"
  python3 "$script" "$cert" "$key" "$portfile" "$logfile" >/dev/null 2>&1 &
  local pid=$!
  SERVER_PIDS="$SERVER_PIDS $pid"
  local tries=0
  while [ ! -s "$portfile" ] && [ "$tries" -lt 100 ]; do
    sleep 0.05
    tries=$((tries + 1))
  done
  if [ ! -s "$portfile" ]; then
    return 1
  fi
  cat "$portfile"
  return 0
}

CERT_REJECT_RE='SSL certificate verification failed|PERMITTED_VIOLATION|certificate verify failed|certificate verification failed'

# 1. Wrong-name leaf signed by the constrained CA must be refused.
WRONG_PORTFILE="$TMP_ROOT/wrong.port"
WRONG_LOG="$TMP_ROOT/wrong.log"
WRONG_PORT="$(start_server "$TMP_ROOT/proxy.py" "$CA_DIR/wrong.crt" "$CA_DIR/wrong.key" "$WRONG_PORTFILE" "$WRONG_LOG")" || {
  fail "wrong-name leaf check" "could not start the test proxy"
  WRONG_PORT=""
}
if [ -n "$WRONG_PORT" ]; then
  mkdir -p "$TMP_ROOT/run-wrong"
  run_claude "$TMP_ROOT/run-wrong" \
    ANTHROPIC_BASE_URL="https://wrong.example.invalid" \
    HTTPS_PROXY="http://127.0.0.1:$WRONG_PORT" \
    NODE_EXTRA_CA_CERTS="$CA_DIR/ca.crt"
  WRONG_RC=$?
  WRONG_OUT="$(cat "$TMP_ROOT/run-wrong/stdout" "$TMP_ROOT/run-wrong/stderr" 2>/dev/null)"
  if [ "$WRONG_RC" -ne 0 ] &&
     grep -q "CONNECT wrong.example.invalid:443" "$WRONG_LOG" 2>/dev/null &&
     ! grep -q "^TLS_OK" "$WRONG_LOG" 2>/dev/null &&
     printf '%s\n' "$WRONG_OUT" | grep -Eq "$CERT_REJECT_RE"; then
    pass "wrong-name leaf rejected by claude (name constraint enforced)"
  else
    fail "wrong-name leaf rejected by claude" \
      "rc=$WRONG_RC; connect=$(grep -c 'CONNECT wrong.example.invalid:443' "$WRONG_LOG" 2>/dev/null || echo 0)"
  fi
fi

# 2. IP-SAN leaf signed by the constrained CA must be refused (IP ranges are
#    excluded by the CA).
IP_PORTFILE="$TMP_ROOT/ip.port"
IP_LOG="$TMP_ROOT/ip.log"
IP_PORT="$(start_server "$TMP_ROOT/direct_tls.py" "$CA_DIR/ipsan.crt" "$CA_DIR/ipsan.key" "$IP_PORTFILE" "$IP_LOG")" || {
  fail "IP-SAN leaf check" "could not start the test TLS server"
  IP_PORT=""
}
if [ -n "$IP_PORT" ]; then
  mkdir -p "$TMP_ROOT/run-ip"
  # No proxy: connect directly to the local TLS server presenting an IP SAN.
  run_claude "$TMP_ROOT/run-ip" \
    ANTHROPIC_BASE_URL="https://127.0.0.1:$IP_PORT" \
    NODE_EXTRA_CA_CERTS="$CA_DIR/ca.crt"
  IP_RC=$?
  IP_OUT="$(cat "$TMP_ROOT/run-ip/stdout" "$TMP_ROOT/run-ip/stderr" 2>/dev/null)"
  if [ "$IP_RC" -ne 0 ] &&
     grep -q "^ACCEPT" "$IP_LOG" 2>/dev/null &&
     ! grep -q "^TLS_OK" "$IP_LOG" 2>/dev/null &&
     printf '%s\n' "$IP_OUT" | grep -Eq "$CERT_REJECT_RE"; then
    pass "IP-SAN leaf rejected by claude (excluded IP ranges enforced)"
  else
    fail "IP-SAN leaf rejected by claude" \
      "rc=$IP_RC; accept=$(grep -c '^ACCEPT' "$IP_LOG" 2>/dev/null || echo 0)"
  fi
fi

# 3. Control: a correct api.anthropic.com leaf from the same CA is accepted by
#    claude through the same proxy path, proving the checks above failed for the
#    constraint and not because the proxy/CA setup was broken.
GOOD_PORTFILE="$TMP_ROOT/good.port"
GOOD_LOG="$TMP_ROOT/good.log"
GOOD_PORT="$(start_server "$TMP_ROOT/proxy.py" "$CA_DIR/good.crt" "$CA_DIR/good.key" "$GOOD_PORTFILE" "$GOOD_LOG")" || {
  fail "control check" "could not start the test proxy"
  GOOD_PORT=""
}
if [ -n "$GOOD_PORT" ]; then
  mkdir -p "$TMP_ROOT/run-good"
  run_claude "$TMP_ROOT/run-good" \
    HTTPS_PROXY="http://127.0.0.1:$GOOD_PORT" \
    NODE_EXTRA_CA_CERTS="$CA_DIR/ca.crt"
  GOOD_RC=$?
  GOOD_OUT="$(cat "$TMP_ROOT/run-good/stdout" "$TMP_ROOT/run-good/stderr" 2>/dev/null)"
  if grep -q "^TLS_OK" "$GOOD_LOG" 2>/dev/null &&
     printf '%s\n' "$GOOD_OUT" | grep -q "400 relay-ca-check"; then
    pass "control: api.anthropic.com leaf accepted by claude through the proxy"
  else
    fail "control: api.anthropic.com leaf accepted by claude" \
      "rc=$GOOD_RC; tls_ok=$(grep -c '^TLS_OK' "$GOOD_LOG" 2>/dev/null || echo 0)"
  fi
fi

if [ "$FAILURES" -eq 0 ]; then
  echo "RESULT: PASS"
  exit 0
fi
echo "RESULT: FAIL ($FAILURES check(s) failed)"
exit 1
