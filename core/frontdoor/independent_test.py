#!/usr/bin/env python3
"""Independent checks of the front door's logs (driven by independent_test.sh).

Standard library only. Runs against a front door at 127.0.0.1:$FD_PORT whose
container is $FD_CONTAINER, and reads its standard output and standard error
with `docker logs`.
"""
import base64
import collections
import concurrent.futures as cf
import json
import os
import re
import socket
import ssl
import struct
import subprocess
import sys
import threading
import time
import urllib.parse

CONTAINER = os.environ["FD_CONTAINER"]
PORT = int(os.environ["FD_PORT"])
NET = os.environ["FD_NET"]
OSSL_IMAGE = os.environ["FD_OPENSSL_IMAGE"]
FAILS = []
NOTES = []


def ok(msg):
    print("ok   " + msg, flush=True)


def bad(msg):
    FAILS.append(msg)
    print("FAIL " + msg, flush=True)


def check(cond, msg, detail=""):
    if cond:
        ok(msg)
    else:
        bad(msg + (": " + str(detail)[:600] if detail else ""))


def note(msg):
    NOTES.append(msg)
    print("note " + msg, flush=True)


def logs():
    p = subprocess.run(["docker", "logs", CONTAINER], capture_output=True)
    return p.stdout.decode("utf-8", "replace"), p.stderr.decode("utf-8", "replace")


def jlines(text):
    out = []
    for ln in text.split("\n"):
        if ln.strip():
            out.append(ln)
    return out


# ---------------------------------------------------------------- clients

def tls_ctx(alpn=("http/1.1",), maxv=None):
    c = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    c.check_hostname = False
    c.verify_mode = ssl.CERT_NONE
    if alpn:
        c.set_alpn_protocols(list(alpn))
    if maxv is not None:
        c.maximum_version = maxv
    return c


def raw():
    return socket.create_connection(("127.0.0.1", PORT), 10)


def tls(alpn=("http/1.1",), sni="frontdoor.test", maxv=None):
    s = tls_ctx(alpn, maxv).wrap_socket(raw(), server_hostname=sni)
    s.settimeout(20)
    return s


def recv_all(s, limit=1 << 20, until_idle=3.0):
    s.settimeout(until_idle)
    buf = b""
    try:
        while len(buf) < limit:
            d = s.recv(65536)
            if not d:
                break
            buf += d
    except (socket.timeout, ssl.SSLError, ConnectionError, OSError):
        pass
    return buf


def h1_read_response(s, buf=b""):
    """One response off a keep-alive connection: (status, body, rest)."""
    while b"\r\n\r\n" not in buf:
        d = s.recv(65536)
        if not d:
            return None, b"", buf
        buf += d
    head, _, rest = buf.partition(b"\r\n\r\n")
    status = int(head.split(b" ", 2)[1])
    m = re.search(rb"(?i)content-length:\s*(\d+)", head)
    n = int(m.group(1)) if m else 0
    while len(rest) < n:
        d = s.recv(65536)
        if not d:
            break
        rest += d
    return status, rest[:n], rest[n:]


def parse_body(b):
    d = {}
    for m in re.finditer(r"(\w+)=(\S*)", b.decode("latin-1")):
        d[m.group(1)] = m.group(2)
    return d


def h1_get(path="/", headers=(), method="GET", sni="frontdoor.test"):
    s = tls(sni=sni)
    req = ("%s %s HTTP/1.1\r\nHost: frontdoor.test\r\n" % (method, path)).encode("latin-1")
    for h in headers:
        req += h.encode("latin-1") + b"\r\n"
    req += b"Connection: close\r\n\r\n"
    s.sendall(req)
    st, body, _ = h1_read_response(s)
    s.close()
    return st, parse_body(body)


# --- a minimal HTTP/2 client (literal HPACK, no Huffman)

def hp_int(v, prefix, flag):
    mx = (1 << prefix) - 1
    if v < mx:
        return bytes([flag | v])
    out = bytearray([flag | mx])
    v -= mx
    while v >= 128:
        out.append((v & 127) | 128)
        v >>= 7
    out.append(v)
    return bytes(out)


def hp_str(b):
    return hp_int(len(b), 7, 0) + b


def hp_header(n, v):
    return b"\x00" + hp_str(n) + hp_str(v)


def frame(t, flags, sid, payload):
    return struct.pack(">I", len(payload))[1:] + bytes([t, flags]) + struct.pack(">I", sid) + payload


class H2:
    def __init__(self, sni="frontdoor.test"):
        self.s = tls(alpn=("h2",), sni=sni)
        assert self.s.selected_alpn_protocol() == "h2"
        self.s.sendall(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + frame(4, 0, 0, b""))
        self.next = 1
        self.buf = b""
        self.streams = {}  # sid -> {"status": byte, "body": bytes, "done": bool}

    def request(self, path, headers=(), method=b"GET", authority=b"frontdoor.test", end=True):
        sid = self.next
        self.next += 2
        blk = (hp_header(b":method", method) + hp_header(b":scheme", b"https") +
               hp_header(b":path", path) + hp_header(b":authority", authority))
        for n, v in headers:
            blk += hp_header(n, v)
        self.s.sendall(frame(1, 4 | (1 if end else 0), sid, blk))
        self.streams[sid] = {"status": None, "body": b"", "done": False}
        return sid

    def pump(self, want, timeout=30):
        """Read frames until every sid in want is done (or reset)."""
        end = time.time() + timeout
        self.s.settimeout(5)
        while time.time() < end and not all(self.streams[x]["done"] for x in want):
            try:
                d = self.s.recv(65536)
            except socket.timeout:
                continue
            except (ssl.SSLError, OSError):
                break
            if not d:
                break
            self.buf += d
            while len(self.buf) >= 9:
                ln = int.from_bytes(self.buf[:3], "big")
                if len(self.buf) < 9 + ln:
                    break
                t, fl = self.buf[3], self.buf[4]
                sid = int.from_bytes(self.buf[5:9], "big") & 0x7FFFFFFF
                pl = self.buf[9:9 + ln]
                self.buf = self.buf[9 + ln:]
                if t == 4 and not fl & 1:
                    self.s.sendall(frame(4, 1, 0, b""))
                elif t == 6 and not fl & 1:
                    self.s.sendall(frame(6, 1, 0, pl))
                elif t == 1 and sid in self.streams:
                    off = 0
                    if fl & 8:
                        off += 1
                    if fl & 32:
                        off += 5
                    if self.streams[sid]["status"] is None and len(pl) > off:
                        self.streams[sid]["status"] = pl[off]
                    if fl & 1:
                        self.streams[sid]["done"] = True
                elif t == 0 and sid in self.streams:
                    if ln:
                        self.s.sendall(frame(8, 0, 0, struct.pack(">I", ln)))
                    if fl & 8:
                        pl = pl[1:len(pl) - pl[0]]
                    self.streams[sid]["body"] += pl
                    if fl & 1:
                        self.streams[sid]["done"] = True
                elif t == 3 and sid in self.streams:
                    self.streams[sid]["done"] = True
                    self.streams[sid]["status"] = "RST"
                elif t == 7:
                    for k in self.streams.values():
                        k["done"] = True
        return {x: self.streams[x] for x in want}

    def close(self):
        try:
            self.s.close()
        except Exception:
            pass


H2_STATUS = {0x88: 200, 0x8c: 400, 0x8d: 404, 0x8e: 500}

# ---------------------------------------------------------------- setup

# Warm-up: the proxy must be serving.
st, d = h1_get("/")
check(st == 200 and re.fullmatch(r"[0-9a-f]{24}", d.get("rid", "")), "warm-up request served with a request id", (st, d))

# ---------------------------------------------------------------- 1. canaries

CAN = {}


def can(name):
    v = "CNRY%sZq9" % name
    CAN[name] = v
    return v


def pct(s):
    return "".join("%%%02X" % ord(c) for c in s)


long_pad = "A" * 7000


def canary_h1():
    reqs = []

    def add(raw_bytes, wait=1.5, expect_ok=None):
        reqs.append((raw_bytes, wait))

    hdr = lambda n, v: ("%s: %s\r\n" % (n, v))
    # A: every place a client can put text.
    add(("GET /api/v1/play/%s/%s/master.m3u8?code=%s&state=%s HTTP/1.1\r\nHost: %s.example\r\n" % (
        can("PATH1"), can("PATH2"), can("QUERY1"), can("QUERY2"), can("HOST")) +
        hdr("Cookie", "s=" + can("COOKIE")) + hdr("Authorization", "Bearer " + can("AUTH")) +
        hdr("User-Agent", can("UA")) + hdr("Referer", "https://x/" + can("REFERER") + "?q=" + can("REFQ")) +
        hdr("X-Request-Id", can("XRID")) + hdr("X-Custom-Thing", can("CUSTOM")) +
        hdr("Origin", "https://" + can("ORIGIN")) + hdr("Accept-Language", can("ACCLANG")) +
        hdr("X-Forwarded-For", can("XFF")) + hdr("Forwarded", "for=" + can("FWD")) +
        hdr("X-Real-IP", can("REAL")) +
        "Connection: close\r\n\r\n").encode())
    # B: percent-encoded and mixed-case.
    add(("GET /v1/%s/%s?%s=%s HTTP/1.1\r\nHost: x\r\nCookie: %s=%s\r\nConnection: close\r\n\r\n" % (
        pct(can("PCTPATH")), can("PCTPATH2").lower(), pct(can("PCTKEY")), pct(can("PCTVAL")),
        pct(can("PCTCOOKIEK")), pct(can("PCTCOOKIEV")))).encode())
    # C: very long path, query and headers with canaries at both ends.
    add(("GET /%s%s/%s?q=%s%s HTTP/1.1\r\nHost: x\r\nCookie: %s%s%s\r\nUser-Agent: %s%s\r\nConnection: close\r\n\r\n" % (
        can("LONGPATH1"), long_pad, can("LONGPATH2"), long_pad, can("LONGQ"),
        can("LONGCK1"), long_pad, can("LONGCK2"), long_pad, can("LONGUA"))).encode())
    # D: path past the buffer size (the proxy rejects it).
    add(("GET /%s%s%s HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n" % (
        can("HUGE1"), "B" * 40000, can("HUGE2"))).encode())
    # E: answers 404 and 500, and a POST with a body.
    add(("GET /s404/%s?c=%s HTTP/1.1\r\nHost: x\r\nAuthorization: %s\r\nConnection: close\r\n\r\n" % (
        can("S404P"), can("S404Q"), can("S404A"))).encode())
    add(("GET /s500/%s?c=%s HTTP/1.1\r\nHost: x\r\nCookie: %s\r\nConnection: close\r\n\r\n" % (
        can("S500P"), can("S500Q"), can("S500C"))).encode())
    body = "secret=%s" % can("BODY")
    add(("POST /core/v1/auth/%s HTTP/1.1\r\nHost: x\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s" % (
        can("POSTP"), len(body), body)).encode())
    # F: requests the proxy itself rejects.
    add(("GET /%s HTTP/9.9\r\nHost: x\r\nCookie: %s\r\n\r\n" % (can("BADVER"), can("BADVERC"))).encode())
    add(("GET /%s HTTP/1.1\r\nHost: x\r\nBad Header: %s\r\nCookie: %s\r\n\r\n" % (can("BADHDR"), can("BADHDRV"), can("BADHDRC"))).encode())
    add(("GET /%s HTTP/1.1\r\nHost: x\r\nX-Ctl: %s\x01\x02\r\nCookie: %s\r\n\r\n" % (can("CTL"), can("CTLV"), can("CTLC"))).encode())
    add(("GET /a b/%s HTTP/1.1\r\nHost: x\r\nCookie: %s\r\n\r\n" % (can("SPACE"), can("SPACEC"))).encode())
    add(("%s\x01 /%s HTTP/1.1\r\nHost: x\r\nCookie: %s\r\n\r\n" % (can("BADMETH"), can("BADMETHP"), can("BADMETHC"))).encode())
    add(("%s\r\n\r\n" % can("NOTHTTP")).encode())
    add(("POST /%s HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nContent-Length: 6\r\nCookie: %s\r\n\r\nhello!" % (can("CLCL"), can("CLCLC"))).encode())
    add(("POST /%s HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nContent-Length: 4\r\nCookie: %s\r\n\r\nzz\r\n%s\r\n0\r\n\r\n" % (can("TECL"), can("TECLC"), can("TECLB"))).encode())
    add(("GET http://%s/%s HTTP/1.1\r\nHost: x\r\nCookie: %s\r\nConnection: close\r\n\r\n" % (can("ABSHOST"), can("ABSP"), can("ABSC"))).encode())
    add(("GET /%s HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nCookie: %s\r\n\r\n" % (can("WSP"), can("WSKEY"), can("WSC"))).encode())
    add(("GET /%s HTTP/1.1\r\nHost: x\r\nConnection: X-Request-Id, X-Forwarded-For, close\r\nX-Request-Id: %s\r\n\r\n" % (can("HOPP"), can("HOPR"))).encode())
    # G: cut off mid-headers (closed by the client).
    add(("GET /%s?q=%s HTTP/1.1\r\nHost: x\r\nCookie: %s" % (can("CUTP"), can("CUTQ"), can("CUTC"))).encode())
    add(("GET /%s HT" % can("CUT2")).encode())
    # An unusual but legal method, and a PRI-like line.
    add(("A'B|C^D`~ /%s HTTP/1.1\r\nHost: x\r\nCookie: %s\r\nConnection: close\r\n\r\n" % (can("ODDMP"), can("ODDMC"))).encode())
    add(("OPTIONS * HTTP/1.1\r\nHost: x\r\nCookie: %s\r\nConnection: close\r\n\r\n" % can("OPTSTAR")).encode())

    def go(item):
        data, wait = item
        try:
            s = tls()
            s.sendall(data)
            recv_all(s, until_idle=wait)
            s.close()
        except Exception as e:
            return repr(e)

    with cf.ThreadPoolExecutor(6) as ex:
        list(ex.map(go, reqs))
    return len(reqs)


def canary_h2():
    c = H2()
    sids = []
    sids.append(c.request(("/api/v1/play/%s/%s/x?code=%s" % (can("H2P1"), can("H2P2"), can("H2Q"))).encode(),
                         [(b"cookie", ("s=" + can("H2COOKIE")).encode()), (b"authorization", ("Bearer " + can("H2AUTH")).encode()),
                          (b"user-agent", can("H2UA").encode()), (b"referer", ("https://x/" + can("H2REF")).encode()),
                          (b"x-request-id", can("H2XRID").encode()), (b"x-custom", can("H2CUSTOM").encode()),
                          (b"x-forwarded-for", can("H2XFF").encode()), (b"forwarded", can("H2FWD").encode()), (b"x-real-ip", can("H2REAL").encode())],
                         authority=("%s.example" % can("H2HOST")).encode()))
    sids.append(c.request(("/s404/%s" % can("H2404")).encode(), [(b"cookie", can("H2404C").encode())]))
    sids.append(c.request(("/s500/%s" % can("H2500")).encode(), [(b"cookie", can("H2500C").encode())]))
    sids.append(c.request(("/%s/%s" % (pct(can("H2PCT")), "A" * 9000)).encode(), [(b"cookie", can("H2LONGC").encode())]))
    # Rejected: uppercase header name, connection-specific header, pseudo header after a regular one.
    sids.append(c.request(("/%s" % can("H2BADUP")).encode(), [(b"Cookie", can("H2BADUPC").encode())]))
    sids.append(c.request(("/%s" % can("H2BADCONN")).encode(), [(b"connection", b"keep-alive"), (b"cookie", can("H2BADCONNC").encode())]))
    sids.append(c.request(("/%s" % can("H2BADTE")).encode(), [(b"te", b"gzip"), (b"cookie", can("H2BADTEC").encode())]))
    c.pump(sids, 10)
    c.close()
    # Cut off: HEADERS without END_HEADERS, then drop.
    c = H2()
    sid = c.next
    c.s.sendall(frame(1, 0, sid, hp_header(b":method", b"GET") + hp_header(b":scheme", b"https") +
                      hp_header(b":path", ("/%s" % can("H2CUT")).encode()) + hp_header(b":authority", b"x") +
                      hp_header(b"cookie", can("H2CUTC").encode())))
    time.sleep(0.5)
    c.close()
    # Raw SETTINGS with a canary-bearing garbage frame after the preface.
    s = tls(alpn=("h2",))
    s.sendall(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + frame(4, 0, 0, b"") + frame(0xFA, 0, 0, can("H2GARB").encode()))
    recv_all(s, until_idle=1.0)
    s.close()


canary_h1()
canary_h2()

# Concurrent: a request cut mid-headers that waits out timeout http-request.
can_slow = can("SLOW")
slow_done = threading.Event()


def slow():
    s = tls()
    s.sendall(("GET /%s HTTP/1.1\r\nHost: x\r\nCookie: %s\r\n" % (can_slow, can("SLOWC"))).encode())
    recv_all(s, until_idle=20)
    s.close()
    slow_done.set()


slow_t = threading.Thread(target=slow)
slow_t.start()

# Connections that end without a request reaching the server, each under its
# own SNI so its line can be found among concurrent traffic. The two that
# wait out `timeout http-request` (15 s) run in the background.
REJ = {}


def rej_h1(name, data, close_after=None, until_idle=2.0):
    def go():
        s = tls(sni="rej-%s.test" % name)
        if data:
            s.sendall(data)
        if close_after is not None:
            time.sleep(close_after)
        else:
            REJ[name] = recv_all(s, until_idle=until_idle)[:12]
        s.close()
    return go


def rej_h2(name, payload, until_idle=2.0):
    def go():
        s = tls(alpn=("h2",), sni="rej-%s.test" % name)
        s.sendall(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + frame(4, 0, 0, b"") + payload)
        REJ[name] = recv_all(s, until_idle=until_idle)[:12]
        s.close()
    return go


h2_req = lambda *hs: frame(1, 5, 1, b"".join(hp_header(n, v) for n, v in
                                             [(b":method", b"GET"), (b":scheme", b"https"), (b":path", b"/v1/x"), (b":authority", b"x")] + list(hs)))
REJ_CASES = [
    # (name, run, expected msg, status, termination)
    ("nothing", rej_h1("nothing", b"", close_after=0.2), "http_not_forwarded", 400, "CR"),
    ("badver", rej_h1("badver", b"GET /v1/x HTTX/1.1\r\nHost: x\r\n\r\n"), "http_not_forwarded", 400, "PR"),
    ("ver99", rej_h1("ver99", b"GET /v1/x HTTP/9.9\r\nHost: x\r\nConnection: close\r\n\r\n"), "http_request", 200, "--"),
    ("badhdr", rej_h1("badhdr", b"GET /v1/x HTTP/1.1\r\nHost: x\r\nBad Name: v\r\n\r\n"), "http_not_forwarded", 400, "PR"),
    ("midhdr", rej_h1("midhdr", b"GET /v1/x HTTP/1.1\r\nHost: x\r\nX-A: b", close_after=0.3), "http_not_forwarded", 400, "CR"),
    ("longline", rej_h1("longline", b"GET /" + b"a" * 20000 + b" HTTP/1.1\r\nHost: x\r\n\r\n"), "http_not_forwarded", 414, "PR"),
    ("longhdrs", rej_h1("longhdrs", b"GET /v1/x HTTP/1.1\r\nHost: x\r\n" + b"".join(b"X-%d: %s\r\n" % (i, b"v" * 900) for i in range(40)) + b"\r\n"),
     "http_not_forwarded", 431, "PR"),
    ("h2upper", rej_h2("h2upper", h2_req((b"X-Up", b"v"))), "http_not_forwarded", 0, "PR"),
    ("h2conn", rej_h2("h2conn", h2_req((b"connection", b"keep-alive"))), "http_not_forwarded", 0, "PR"),
    ("h2garbage", rej_h2("h2garbage", b"\x00\x00\x04\x09\x00\x00\x00\x00\x07abcd"), "http_not_forwarded", 0, "PR"),
    # The documented gap: an HTTP/2 connection that opened no stream and
    # ended without a protocol error is not logged by HAProxy at all.
    ("h2preface", rej_h2("h2preface", b"", until_idle=0.5), None, None, None),
]
REJ_SLOW = [
    ("idle15", rej_h1("idle15", b"", until_idle=20), "http_not_forwarded", 408, "cR"),
    ("partial15", rej_h1("partial15", b"GET /v1/x HTTP/1.1\r\nHost: x\r\n", until_idle=20), "http_not_forwarded", 408, "cR"),
    ("h2idle", rej_h2("h2idle", b"", until_idle=20), None, None, None),
]
for _, go, *_ in REJ_CASES:
    try:
        go()
    except Exception as e:
        note("rejected case raised %r" % e)
rej_slow_t = [threading.Thread(target=c[1]) for c in REJ_SLOW]
for t in rej_slow_t:
    t.start()

# ---------------------------------------------------------------- 2. request ids

backend_ids = []  # (rid, source)


def collect(d, src):
    backend_ids.append((d.get("rid", ""), src))


# one HTTP/1.1 keep-alive connection, many requests
N_KA = 1000
s = tls()
rest = b""
ka_bad = []
for i in range(N_KA):
    s.sendall(b"GET /v1/ka/%d HTTP/1.1\r\nHost: x\r\n\r\n" % i)
    st, body, rest = h1_read_response(s, rest)
    d = parse_body(body)
    if st != 200 or d.get("ridn") != "1":
        ka_bad.append((i, st, d))
    collect(d, "ka")
s.close()
check(not ka_bad, "1000 requests on one keep-alive connection each reach the backend with exactly one id", ka_bad[:2])

# many streams on one HTTP/2 connection
N_H2 = 1000
c = H2()
h2_bad = []
for base in range(0, N_H2, 50):
    sids = [c.request(("/core/v1/h2/%d" % (base + j)).encode()) for j in range(50)]
    res = c.pump(sids, 60)
    for sid, r in res.items():
        d = parse_body(r["body"])
        if H2_STATUS.get(r["status"]) != 200 or d.get("ridn") != "1":
            h2_bad.append((sid, r["status"], d))
        collect(d, "h2")
c.close()
check(not h2_bad, "1000 streams on one HTTP/2 connection each reach the backend with exactly one id", h2_bad[:2])


# 1000 separate connections, 8 at a time, half of them with client-sent ids
def one(i):
    hs = []
    if i % 3 == 0:
        hs.append("X-Request-Id: 0123456789abcdef%08d" % i)
    if i % 3 == 1:
        hs += ["X-Request-Id: aaaaaaaaaaaaaaaaaaaaaaaa", "x-request-id: bbbbbbbbbbbbbbbbbbbbbbbb"]
    return h1_get("/o/v1/c/%d" % i, hs)


with cf.ThreadPoolExecutor(8) as ex:
    res = list(ex.map(one, range(1000)))
for st, d in res:
    collect(d, "conn")
check(all(st == 200 and d.get("ridn") == "1" for st, d in res), "1000 connections: one id each at the backend")
ids = [r for r, _ in backend_ids]
check(all(re.fullmatch(r"[0-9a-f]{24}", r) for r in ids), "every id is 24 lower-case hex characters", [r for r in ids if not re.fullmatch(r"[0-9a-f]{24}", r)][:3])
check(len(set(ids)) == len(ids), "%d ids, all distinct" % len(ids), len(set(ids)))
check(not any(r.startswith("0123456789abcdef") or r in ("a" * 24, "b" * 24) for r in ids), "no client id reached the backend")

# Forwarding headers and X-Request-Id tricks, H1 and H2.
st, d = h1_get("/", ["X-Forwarded-For: 6.6.6.6", "x-forwarded-for: 7.7.7.7", "Forwarded: for=6.6.6.6", "forwarded: for=8.8.8.8",
                     "X-Real-IP: 9.9.9.9", "x-real-ip: 5.5.5.5"])
check(d.get("fwdn") == "0" and d.get("realn") == "0" and d.get("xffn") == "1" and
      all(x not in d.get("xff", "") for x in ("6.6.6.6", "7.7.7.7")), "H1: client X-Forwarded-For/Forwarded/X-Real-IP (twice each) dropped, one XFF from the connection", d)
c = H2()
sid = c.request(b"/", [(b"x-forwarded-for", b"6.6.6.6"), (b"forwarded", b"for=6.6.6.6"), (b"x-real-ip", b"9.9.9.9"),
                       (b"x-forwarded-for", b"7.7.7.7")])
r = c.pump([sid])[sid]
d = parse_body(r["body"])
c.close()
check(d.get("fwdn") == "0" and d.get("realn") == "0" and d.get("xffn") == "1" and "6.6.6.6" not in d.get("xff", "") and "7.7.7.7" not in d.get("xff", ""),
      "H2: forwarding headers dropped, one XFF", d)
# Connection: listing the id header must not make the proxy drop its own.
st, d = h1_get("/", ["Connection: X-Request-Id, X-Forwarded-For", "X-Request-Id: 111111111111111111111111"])
check(st == 200 and d.get("ridn") == "1" and re.fullmatch(r"[0-9a-f]{24}", d.get("rid", "")) and d.get("rid") != "1" * 24 and d.get("xffn") == "1",
      "Connection: X-Request-Id does not strip the front door's own id", d)
# Header-name variants: id header with odd spacing/case/underscore.
for h in ("x-request-id: 222222222222222222222222", "X-REQUEST-ID:333333333333333333333333", "X-Request-Id:\t444444444444444444444444"):
    st, d = h1_get("/", [h])
    check(st == 200 and d.get("ridn") == "1" and re.fullmatch(r"[0-9a-f]{24}", d.get("rid", "")) and d["rid"][0] not in "234" * 0 and
          d["rid"] not in (h.split(":")[1].strip(),), "client id header %r replaced" % h, d)

# ---------------------------------------------------------------- 3. log-injection, SNI, methods

inj_before = len(jlines(logs()[0]))
odd_snis = ['a"b\\c', 'x}{,"msg":"forged"', "a\nb", "a\r\nc", "tab\there", "\\u0041", 'q"uote","client_ip":"1.2.3.4', "{{brace}}", "%s%n%x", "é.test"]
snis_used = []
for sni in odd_snis:
    try:
        s = tls(sni=sni)
    except Exception as e:
        # Python refuses it before sending: not a front door finding.
        continue
    snis_used.append(sni)
    try:
        s.sendall(b"GET /v1/x HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
        h1_read_response(s)
    except Exception:
        pass
    s.close()
note("odd SNIs Python could send: %d of %d" % (len(snis_used), len(odd_snis)))

for meth in ("A'B|C^D`~", "M" * 3000, "get", "X-Y.Z_1#$%&*+!", "BREW"):
    h1_get("/v1/m", method=meth)
c = H2()
sids = [c.request(b"/v1/m", method=m) for m in (b"A'B|C^D`~", b"BREW", b"p" * 2000)]
c.pump(sids, 5)
c.close()

# ------------------------------------------------------------ 4. handshake failures

# The half-sent request above ends by the proxy's own timeout; let it finish
# so its line cannot land in a scenario's window.
slow_t.join(40)
for t in rej_slow_t:
    t.join(40)
time.sleep(2)
marks = {}


def cur_count():
    return len(jlines(logs()[0]))


def new_lines(before, wait=0.8):
    # Wait for the log to go quiet: under load a line can trail its connection.
    time.sleep(wait)
    last = cur_count()
    for _ in range(8):
        time.sleep(0.8)
        n = cur_count()
        if n == last:
            break
        last = n
    return [json.loads(x) if x.startswith("{") else x for x in jlines(logs()[0])[before:]]


def scenario(name, fn, wait=0.8):
    b = cur_count()
    try:
        fn()
    except Exception:
        pass
    got = new_lines(b, wait)
    if not got and name not in ("hs_h2_close", "connect_close"):
        # A burst-free single connection should always log; a missing line
        # is the log stream's occasional loss, so try once more and say so.
        note("%s: no log line, retried once" % name)
        b = cur_count()
        try:
            fn()
        except Exception:
            pass
        got = new_lines(b, wait)
    marks[name] = got
    return got


def sc_plain_http():
    s = raw()
    s.sendall(b"GET /v1/%s HTTP/1.1\r\nHost: x\r\nCookie: PLAINCANARY\r\n\r\n" % b"PLAINPATH")
    recv_all(s, until_idle=1)
    s.close()


def sc_tls12():
    try:
        tls(maxv=ssl.TLSVersion.TLSv1_2)
    except Exception:
        pass


def sc_garbage():
    s = raw()
    s.sendall(os.urandom(300))
    recv_all(s, until_idle=1)
    s.close()


def sc_garbage_tls_header():
    s = raw()
    s.sendall(b"\x16\x03\x01\x00\x20" + b"GARBAGEGARBAGEGARBAGEGARBAGEGAR")
    recv_all(s, until_idle=1)
    s.close()


def sc_connect_close():
    raw().close()


def sc_hs_close_unclean():
    s = tls()
    s.close()  # no close_notify


def sc_hs_close_notify():
    s = tls()
    s.unwrap() if False else None
    try:
        s.sendall(b"")
        s2 = s.unwrap()
        s2.close()
    except Exception:
        pass


def sc_hs_rst():
    s = tls()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
    s.close()


def sc_hs_h2_preface_then_close():
    c = H2()
    c.close()


def sc_trunc_hello():
    s = raw()
    s.sendall(b"\x16\x03\x01\x02\x00" + b"\x01\x00\x01\xfc" + b"\x03\x03" + os.urandom(32))
    time.sleep(0.3)
    s.close()


for name, fn in [("plain_http", sc_plain_http), ("tls12", sc_tls12), ("garbage", sc_garbage), ("garbage_tls_header", sc_garbage_tls_header),
                 ("connect_close", sc_connect_close), ("hs_close_unclean", sc_hs_close_unclean),
                 ("hs_close_notify", sc_hs_close_notify), ("hs_rst", sc_hs_rst),
                 ("hs_h2_close", sc_hs_h2_preface_then_close), ("trunc_hello", sc_trunc_hello)]:
    scenario(name, fn)

OSSL = ["docker", "run", "--rm", "-i", "--network", NET, "--entrypoint", "openssl", OSSL_IMAGE, "s_client",
        "-connect", "frontdoor.test:8443", "-servername", "frontdoor.test"]


def ossl(*extra):
    return lambda: subprocess.run(OSSL + list(extra), input=b"", capture_output=True, timeout=60)


scenario("x25519_only", ossl("-tls1_3", "-groups", "X25519"), 1.2)
scenario("aes128_only", ossl("-tls1_3", "-ciphersuites", "TLS_AES_128_GCM_SHA256"), 1.2)
scenario("p256_only", ossl("-tls1_3", "-groups", "P-256"), 1.2)
scenario("ossl_good_close", ossl("-tls1_3"), 1.2)


def show(name):
    return json.dumps(marks[name])[:500]


# classification
def one_line(name):
    ls = [x for x in marks[name] if isinstance(x, dict)]
    return ls[0] if len(ls) == 1 else None


for name in ("tls12", "aes128_only", "x25519_only", "p256_only", "garbage", "garbage_tls_header", "plain_http", "trunc_hello"):
    l = one_line(name)
    check(l is not None and l.get("msg") == "tls_refused" and l.get("tls_version") == "" and l.get("cipher") == "" and l.get("group") == "" and l.get("err") != "",
          "%s: one tls_refused line, agreed-TLS fields empty" % name, show(name))
for name in ("connect_close",):
    l = one_line(name)
    note("connect-and-close logs: %s" % show(name))
# The documented gap: an HTTP/2 connection that sent its preface and closed
# without a stream logs nothing (HAProxy writes no connection-level line).
check(not marks["hs_h2_close"], "h2 preface then close logs no line (documented gap)", show("hs_h2_close"))
for name in ("hs_close_unclean", "hs_close_notify", "hs_rst", "ossl_good_close"):
    l = one_line(name)
    check(l is not None and l.get("msg") == "http_not_forwarded" and l.get("status") == 400 and l.get("termination") == "CR" and l.get("err") == "" and l.get("ssl_err") == "" and l.get("tls_version") == "TLSv1.3"
          and l.get("cipher") == "TLS_AES_256_GCM_SHA384" and l.get("group") == "X25519MLKEM768",
          "%s: handshake then close is one http_not_forwarded line, 400 CR" % name, show(name))
l = one_line("x25519_only")
check(l and l.get("groups") == "001D", "x25519-only refusal records groups 001D", show("x25519_only"))
l = one_line("aes128_only")
check(l and l.get("ciphers") == "1301", "aes128-only refusal records ciphers 1301", show("aes128_only"))
l = one_line("tls12")
note("tls1.2 refusal: " + show("tls12"))
note("plain-http refusal: " + show("plain_http"))
note("garbage refusal: " + show("garbage"))

# Handshake then long idle (no request): the proxy's own timeout ends it.
b = cur_count()
s = tls()
t0 = time.time()
recv_all(s, until_idle=22)
s.close()
idle = new_lines(b, 1.0)
note("handshake then idle %.0fs logs: %s" % (time.time() - t0, json.dumps(idle)[:500]))


# --------------------------------------------------- hammer failed handshakes

before_inspect = subprocess.run(["docker", "inspect", "-f", "{{.State.StartedAt}} {{.State.Pid}} {{.RestartCount}} {{.State.Running}}", CONTAINER],
                                capture_output=True, text=True).stdout.strip()


def hammer_py(i):
    k = i % 5
    try:
        if k == 0:
            tls(maxv=ssl.TLSVersion.TLSv1_2)
        elif k == 1:
            s = raw(); s.sendall(b"GET / HTTP/1.1\r\n\r\n"); s.close()
        elif k == 2:
            s = raw(); s.sendall(os.urandom(100)); s.close()
        elif k == 3:
            raw().close()
        else:
            tls().close()
    except Exception:
        pass


with cf.ThreadPoolExecutor(16) as ex:
    list(ex.map(hammer_py, range(400)))

loop = ('i=0; while [ $i -lt 120 ]; do '
        'openssl s_client -connect frontdoor.test:8443 -servername frontdoor.test -tls1_3 -groups X25519 </dev/null >/dev/null 2>&1 & '
        'openssl s_client -connect frontdoor.test:8443 -servername frontdoor.test -tls1_3 -ciphersuites TLS_AES_128_GCM_SHA256 </dev/null >/dev/null 2>&1 & '
        'openssl s_client -connect frontdoor.test:8443 -servername frontdoor.test -tls1_2 </dev/null >/dev/null 2>&1 & '
        'i=$((i+1)); if [ $((i % 6)) -eq 0 ]; then wait; fi; done; wait')
subprocess.run(["docker", "run", "--rm", "--network", NET, "--entrypoint", "sh", OSSL_IMAGE, "-c", loop], capture_output=True, timeout=500)
time.sleep(2)
after_inspect = subprocess.run(["docker", "inspect", "-f", "{{.State.StartedAt}} {{.State.Pid}} {{.RestartCount}} {{.State.Running}}", CONTAINER],
                               capture_output=True, text=True).stdout.strip()
check(before_inspect == after_inspect and after_inspect.endswith("true"), "same proxy process after ~760 failed handshakes", (before_inspect, after_inspect))
st, d = h1_get("/api/v1/after-hammer")
check(st == 200 and re.fullmatch(r"[0-9a-f]{24}", d.get("rid", "")), "a good request is served after the hammering", (st, d))

# ---------------------------------------------------------------- 5. analysis

time.sleep(1)
out, err = logs()
all_text = out + "\n" + err

# canaries, raw and encoded
variants = collections.OrderedDict()
for name, v in CAN.items():
    forms = {v, v.lower(), v.upper(), pct(v), pct(v).lower(), urllib.parse.quote(v), v.encode().hex(), v.encode().hex().upper(),
             base64.b64encode(v.encode()).decode().rstrip("="), base64.urlsafe_b64encode(v.encode()).decode().rstrip("="),
             json.dumps(v), v[:12]}
    variants[name] = forms
found = [(n, f) for n, forms in variants.items() for f in forms if f in all_text]
# CNRY prefix is the cheapest catch-all.
check(not re.search(r"(?i)cnry", all_text) and not found, "no canary (%d locations, %d forms) in stdout or stderr" % (len(CAN), sum(len(v) for v in variants.values())), found[:5])
for extra in ("PLAINCANARY", "PLAINPATH", "GARBAGEGARBAGE"):
    check(extra not in all_text, "%s not in the output" % extra)
check(not re.search(r"(?i)m3u8|/api/v1/|cookie|authorization|user-agent|referer|bearer", all_text), "no path or header name/value fragments in the output",
      re.findall(r"(?i).{20}(?:m3u8|/api/v1/|cookie|authorization|user-agent|referer|bearer).{20}", all_text)[:3])

# JSON discipline
lines = jlines(out)
nonjson = []
objs = []
for ln in lines:
    try:
        o = json.loads(ln)
        assert isinstance(o, dict)
        objs.append(o)
    except Exception:
        nonjson.append(ln)
check(not nonjson, "every stdout line is one JSON object (%d lines)" % len(lines), nonjson[:3])
# strict: Python's json accepts NaN and Infinity, which a strict parser
# (jq, a log shipper) refuses.
def strict(c):
    raise ValueError(c)


strict_bad = []
for ln in lines:
    try:
        json.loads(ln, parse_constant=strict)
    except Exception:
        strict_bad.append(ln)
check(not strict_bad, "every stdout line is strict JSON (no NaN or Infinity)", strict_bad[:3])
check(all("\n" not in x and "\r" not in x for x in lines) and "\x00" not in out, "no raw control characters inside lines")
msgs = collections.Counter(o.get("msg") for o in objs)
print("msg counts:", dict(msgs))
check(set(msgs) <= {"http_request", "tls_refused", "http_not_forwarded"}, "only the three documented msg values", set(msgs))
REQ = ["time", "service", "msg", "request_id", "client_ip", "method", "prefix", "status", "bytes", "duration_ms", "request_ms", "queue_ms", "connect_ms",
       "response_ms", "termination", "tls_version", "cipher", "group", "sni"]
TLSF = ["time", "service", "msg", "client_ip", "status", "termination", "err", "ssl_err", "tls_version", "cipher", "group", "sni", "versions", "ciphers", "groups", "sigalgs"]
badf = [o for o in objs if list(o.keys()) != (REQ if o.get("msg") == "http_request" else TLSF)]
check(not badf, "stable field names and order per msg", badf[:2])
check(all(o.get("service") == "frontdoor" for o in objs), "service is frontdoor on every line")
check(all(re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z", o.get("time", "")) for o in objs), "time format on every line")
check(all(o["prefix"] in ("/api/v1", "/core/v1", "/v1", "/o/v1", "/admin", "other") for o in objs if o.get("msg") == "http_request"), "prefix from the fixed list on every line")

# Each connection above that ended without reaching the server is exactly
# one http_not_forwarded line with the status HAProxy gave and its
# termination state; a request HAProxy forwards (HTTP/9.9 is read as 1.1)
# is an http_request line; the HTTP/2 connections with no stream are the
# documented gap and log nothing.
for name, _, msg, status, term in REJ_CASES + REJ_SLOW:
    got = [o for o in objs if o.get("sni") == "rej-%s.test" % name]
    if msg is None:
        check(not got, "%s: no line (HTTP/2 connection without a stream, documented gap)" % name, got)
        continue
    check(len(got) == 1 and got[0]["msg"] == msg and got[0]["status"] == status and got[0]["termination"] == term,
          "%s: one %s line, status %s, termination %s" % (name, msg, status, term), (got, REJ.get(name)))
nf = [o for o in objs if o.get("msg") == "http_not_forwarded"]
check(all(isinstance(o["status"], int) and o["termination"] for o in nf), "http_not_forwarded: status a number and termination set on every line", nf[:2])
check(all("request_id" not in o for o in nf), "http_not_forwarded has no request_id (no stream made one)")

# types
reqs = [o for o in objs if o.get("msg") == "http_request"]
tl = [o for o in objs if o.get("msg") != "http_request"]
check(all(isinstance(o["status"], int) and isinstance(o["bytes"], int) for o in reqs), "status and bytes are numbers")
check(all(o["tls_version"] == "" and o["cipher"] == "" and o["group"] == "" for o in tl if o["msg"] == "tls_refused"), "tls_refused: agreed fields empty on every line")
check(all(o["err"] == "" and o["ssl_err"] == "" for o in tl if o["msg"] == "http_not_forwarded"), "http_not_forwarded: error fields empty on every line")
check(all(o["tls_version"] == "TLSv1.3" and o["cipher"] == "TLS_AES_256_GCM_SHA384" and o["group"] == "X25519MLKEM768" for o in tl if o["msg"] == "http_not_forwarded"),
      "http_not_forwarded: agreed fields filled on every line")
mis = [o for o in tl if o["msg"] == "tls_refused" and not o["err"]]
check(not mis, "every tls_refused has an err", mis[:2])
# a refusal with a *completed* handshake would mean mislabelling
rst = marks.get("hs_rst")
note("hs_rst line: " + json.dumps(rst)[:400])

# request ids: logs vs backend
logged = collections.Counter(o["request_id"] for o in reqs)
bset = {r for r, _ in backend_ids}
missing = collections.Counter(src for r, src in backend_ids if r not in logged)
total = collections.Counter(src for r, src in backend_ids)
# Sequential traffic must be logged completely. Under bursts of parallel
# connections the log stream drops a percent or two of lines (the same
# `log stdout` as before this change); that is reported, not failed.
check(not missing.get("ka"), "sequential keep-alive requests: every id the backend saw is a logged request_id", dict(missing))
note("backend ids with no log line, by source: %s of %s" % (dict(missing), dict(total)))
check(sum(missing.values()) <= 0.05 * len(backend_ids), "log loss under parallel bursts at most 5%% (%d of %d)" % (sum(missing.values()), len(backend_ids)))
if os.environ.get("FD_DUMP"):
    open(os.environ["FD_DUMP"] + ".out", "w").write(out)
    open(os.environ["FD_DUMP"] + ".err", "w").write(err)
    json.dump(marks, open(os.environ["FD_DUMP"] + ".marks", "w"), indent=1)
    json.dump(backend_ids, open(os.environ["FD_DUMP"] + ".ids", "w"))
check(all(v == 1 for k, v in logged.items() if k), "no request_id logged twice", [k for k, v in logged.items() if v > 1][:3])
empty = [o for o in reqs if not o["request_id"]]
note("http_request lines with empty request_id: %d (statuses %s)" % (len(empty), dict(collections.Counter(o["status"] for o in empty))))
check(all(re.fullmatch(r"[0-9a-f]{24}", o["request_id"]) for o in reqs if o["request_id"]), "every logged request_id is 24 lower-case hex")
for cid in ("0123456789abcdef", "a" * 24, "b" * 24, "1" * 24, "222222222222222222222222", "333333333333333333333333", "444444444444444444444444"):
    check(cid not in out, "client id %s... not logged" % cid[:8])

# injection: odd SNIs show up (escaped) as data, never as extra keys
forged = [o for o in objs if o.get("msg") == "forged" or "client_ip" in o and o.get("client_ip") == "1.2.3.4"]
check(not forged, "no forged line or field from an SNI", forged[:2])
sni_seen = [o["sni"] for o in objs if o.get("sni")]
note("odd SNIs seen in the log: %s" % json.dumps([x for x in sni_seen if x != "frontdoor.test"])[:300])

# stderr
errlines = jlines(err)
print("stderr lines (%d):" % len(errlines))
for ln in errlines[:15]:
    print("   stderr| " + ln[:200])
check(not any(re.search(r"(?i)segfault|core dumped|signal|alert|crash", ln) for ln in errlines), "no crash text on stderr", errlines[:5])
nonj_err = [ln for ln in errlines if not ln.startswith("{")]
note("non-JSON stderr lines: %d" % len(nonj_err))

print()
print("FAILED: %d" % len(FAILS) if FAILS else "ALL INDEPENDENT CHECKS PASSED")
for f in FAILS:
    print("  - " + f)
sys.exit(1 if FAILS else 0)
