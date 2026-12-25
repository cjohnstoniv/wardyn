#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Image gate for the shipped desktop (issue #3397, part 0), run against the noVNC
# UI-sandbox image (deploy/images/novnc): its launcher binds the port the policy
# declares and nothing listens on the old fixed ports, TCP 6080 and TCP 5900.
#
# It runs the image with the runner's hardening (no capabilities, no-new-privileges,
# /tmp tmpfs) and no network, and drives the launcher as the agent, one docker exec
# per step:
#   L1. WARDYN_UI_PORT=7000: the launcher listens on 7000 and the LISTEN set is only
#       that port (read from /proc/net/tcp*, which is world-readable), also with x11vnc running;
#   L2. no variable: it listens on 6080, and still nothing on 5900; a value that is
#       not a port (abc, 0, 65536) exits 2 and starts nothing;
#   L4. a TCP connect to 5900 is refused, the unix socket answers the RFB
#       banner, and a WebSocket through the declared port reaches it;
#   L5. a viewer whose pixel format says depth 24 at 8 bits per pixel gets whole screens
#       and the server lives (CVE-2026-157866, patched in the Dockerfile).
#
# Usage: scripts/test-image-novnc.sh   (exit 0 = PASS, non-zero = FAIL)
#   IMAGE (default wardyn/agent-novnc:local), DOCKER_HOST (default the
#   wardyn-docker daemon, unix:///run/wardyn-docker.sock).
set -euo pipefail

IMAGE="${IMAGE:-wardyn/agent-novnc:local}"
export DOCKER_HOST="${DOCKER_HOST:-unix:///run/wardyn-docker.sock}"
fail() { echo "test-image-novnc: FAIL: $*" >&2; exit 1; }
pass() { echo "test-image-novnc: ok: $*"; }
CONTAINERS=()
trap 'for c in "${CONTAINERS[@]}"; do docker rm -f "$c" >/dev/null 2>&1 || true; done' EXIT

# start NAME: a hardened, networkless container idling as pid 1's child.
start() {
	CONTAINERS+=("$1")
	docker run -d --name "$1" --network none --memory 2g \
		--cap-drop ALL --security-opt no-new-privileges \
		--tmpfs /tmp:rw,nosuid,nodev,noexec,size=256m \
		"$IMAGE" sh -c 'while :; do sleep 3600; done' >/dev/null
}

# listening C: the TCP ports in LISTEN state, one hex port per line, sorted.
listening() {
	# tcp6 is read only where it exists (a kernel with IPv6 off has none); a failed read of either is fatal.
	docker exec -u 1000:1000 "$1" sh -c 'cat /proc/net/tcp && { [ ! -e /proc/net/tcp6 ] || cat /proc/net/tcp6; }' |
		awk '$4 == "0A" { n = split($2, a, ":"); print toupper(a[n]) }' | sort -u
}
hex() { printf '%04X' "$1"; }
has() { grep -qx "$(hex "$2")" <<<"$1"; }
# only SET PORT: SET is exactly the one listener PORT.
only() { [ "$1" = "$(hex "$2")" ]; }

# wait_port C PORT: the launcher is up when PORT is listening, within the gateway's 20 s.
wait_port() {
	local i=0
	while [ "$i" -lt 40 ]; do # 40 half-second polls: the gateway's 20 x 2 (internal/api/uigateway.go)
		has "$(listening "$1")" "$2" && return 0
		i=$((i + 1))
		sleep 0.5
	done
	return 1
}

# L1: the declared port, and no fixed port.
start wardyn-novnc-gate-l1-$$
docker exec -d -u 1000:1000 -e WARDYN_UI_PORT=7000 wardyn-novnc-gate-l1-$$ /usr/local/bin/wardyn-ui-novnc
wait_port wardyn-novnc-gate-l1-$$ 7000 || fail "L1: nothing listens on 7000 after 20s"
L=$(listening wardyn-novnc-gate-l1-$$)
only "$L" 7000 || fail "L1: the LISTEN set is [$(tr '\n' ' ' <<<"$L")], want only 1B58 (7000)"
pass "L1: WARDYN_UI_PORT=7000 listens on 7000 and on nothing else"

# L4: the TCP RFB port answers nothing; the unix socket answers the RFB banner.
if docker exec -u 1000:1000 wardyn-novnc-gate-l1-$$ socat -u /dev/null TCP:127.0.0.1:5900 2>/dev/null; then
	fail "L4: a TCP connect to 127.0.0.1:5900 succeeded"
fi
if docker exec -u 1000:1000 wardyn-novnc-gate-l1-$$ socat -u /dev/null TCP:127.0.0.1:6080 2>/dev/null; then
	fail "L4: a TCP connect to 127.0.0.1:6080 succeeded"
fi
BANNER=$(docker exec -u 1000:1000 wardyn-novnc-gate-l1-$$ sh -c \
	'sleep 0.5 | socat - UNIX-CONNECT:/tmp/wardyn-novnc-$(id -u)/vnc.sock' 2>/dev/null | head -c 12 || true)
[ "$BANNER" = "RFB 003.008" ] || fail "L4: the unix socket answered '$BANNER', want 'RFB 003.008'"
PAGE=$(docker exec -u 1000:1000 wardyn-novnc-gate-l1-$$ sh -c \
	'printf "GET /vnc.html HTTP/1.0\r\n\r\n" | socat - TCP:127.0.0.1:7000' 2>/dev/null | head -n 1 || true)
case $PAGE in
"HTTP/1."*" 200"*) ;;
*) fail "L4: GET /vnc.html on 7000 answered '$PAGE', want 200" ;;
esac
# The desktop itself: a WebSocket through websockify reaches x11vnc over the unix socket and gets the RFB banner.
WS=$(docker exec -i -u 1000:1000 wardyn-novnc-gate-l1-$$ python3 - <<'PY' 2>&1 || true
import base64, os, socket
nonce = base64.b64encode(os.urandom(16))
s = socket.create_connection(("127.0.0.1", 7000), timeout=15)
s.sendall(b"GET /websockify HTTP/1.1\r\nHost: 127.0.0.1:7000\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
          b"Sec-WebSocket-Key: " + nonce + b"\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: binary\r\n\r\n")
buf = b""
while b"RFB 003." not in buf and len(buf) < 4096:
    d = s.recv(4096)
    if not d:
        break
    buf += d
ports = set()
for f in ("/proc/net/tcp", "/proc/net/tcp6"):
    try:
        rows = open(f).read().split("\n")[1:]
    except FileNotFoundError:
        continue  # IPv6 off: no tcp6 table, as listening() allows
    for line in rows:
        c = line.split()
        if len(c) > 3 and c[3] == "0A":
            ports.add(c[1].rsplit(":", 1)[1].upper())
# The connection is still open here, so x11vnc is running: its listeners are in the sample.
print("101" if b" 101 " in buf.split(b"\r\n")[0] else "no101", "RFB" if b"RFB 003." in buf else "noRFB", " ".join(sorted(ports)))
PY
)
[ "$WS" = "101 RFB 1B58" ] || fail "L4: a WebSocket on 7000 answered '$WS', want '101 RFB 1B58' (the LISTEN set with x11vnc running is only 7000)"
pass "L4: 5900 and 6080 refuse; the unix socket answers RFB 003.008; noVNC serves its page on 7000"

# L5: three full screens in Tight encoding at 8 bits per pixel, depth 24. Unpatched, the encoder overflows its heap.
TIGHT=$(docker exec -i -u 1000:1000 wardyn-novnc-gate-l1-$$ timeout 40 python3 - <<'PY' 2>&1 || true
import os, socket, struct
s = socket.socket(socket.AF_UNIX)
s.settimeout(10)
s.connect(f"/tmp/wardyn-novnc-{os.getuid()}/vnc.sock")
def rd(n):
    b = b""
    while len(b) < n:
        d = s.recv(n - len(b))
        if not d:
            raise SystemExit("closed")
        b += d
    return b
rd(12); s.sendall(b"RFB 003.008\n"); rd(rd(1)[0]); s.sendall(b"\x01"); rd(4); s.sendall(b"\x01")
w, h = struct.unpack(">HH", rd(4)); rd(16); rd(struct.unpack(">I", rd(4))[0])
s.sendall(struct.pack(">BxxxBBBBHHHBBBxxx", 0, 8, 24, 0, 1, 255, 255, 255, 16, 8, 0) + struct.pack(">BxHi", 2, 1, 7))
def length():
    v = 0
    for i in range(3):
        b = rd(1)[0]
        v |= (b & (0x7F if i < 2 else 0xFF)) << (7 * i)
        if not b & 0x80:
            break
    return v
rects = 0
for _ in range(3):
    s.sendall(struct.pack(">BBHHHH", 3, 0, 0, 0, w, h))
    kind, n = struct.unpack(">BxH", rd(4))
    if kind != 0:
        raise SystemExit(f"message {kind}")
    for _ in range(n):
        _, _, rw, rh, enc = struct.unpack(">HHHHi", rd(12))
        if enc == -224:  # LastRect
            break
        if enc != 7:
            raise SystemExit(f"encoding {enc}")
        rects += 1
        c = rd(1)[0] >> 4
        if c == 8:  # one colour
            rd(1)
            continue
        size = rw * rh
        if c == 9:  # JPEG
            rd(length())
            continue
        if c & 4 and rd(1)[0] == 1:  # palette
            colours = rd(1)[0] + 1
            rd(colours)
            size = (rw + 7) // 8 * rh if colours == 2 else size
        rd(size if size < 12 else length())
print("ok" if rects >= 3 else f"{rects} rects")
PY
)
[ "$TIGHT" = ok ] || fail "L5: an 8 bpp, depth 24 viewer got '$TIGHT', want three whole screens (libvncserver1 without the CVE-2026-157866 patches?)"
pass "L5: an 8 bpp, depth 24 viewer gets whole screens"

# L2: no variable keeps 6080, with nothing on 5900.
start wardyn-novnc-gate-l2-$$
docker exec -d -u 1000:1000 wardyn-novnc-gate-l2-$$ /usr/local/bin/wardyn-ui-novnc
wait_port wardyn-novnc-gate-l2-$$ 6080 || fail "L2: nothing listens on 6080 after 20s"
L=$(listening wardyn-novnc-gate-l2-$$)
only "$L" 6080 || fail "L2: the LISTEN set is [$(tr '\n' ' ' <<<"$L")], want only 1798 (6080)"
pass "L2: no WARDYN_UI_PORT listens on 6080 and on nothing else"

# L2: a value that is not a port exits 2 and starts nothing.
start wardyn-novnc-gate-bad-$$
for v in abc 0 65536 99999999999999999999; do
	set +e
	docker exec -u 1000:1000 -e WARDYN_UI_PORT="$v" wardyn-novnc-gate-bad-$$ /usr/local/bin/wardyn-ui-novnc >/dev/null 2>&1
	rc=$?
	set -e
	[ "$rc" -eq 2 ] || fail "L2: WARDYN_UI_PORT='$v' exited $rc, want 2"
done
[ -z "$(listening wardyn-novnc-gate-bad-$$)" ] || fail "L2: a refused launch left a TCP listener"
pass "L2: abc, 0, 65536 and a 20-digit value exit 2 and start nothing"

echo "test-image-novnc: PASS"
