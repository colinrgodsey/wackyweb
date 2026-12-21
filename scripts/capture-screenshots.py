#!/usr/bin/env python3
"""Capture reproducible desktop and phone screenshots of wacky-web.

Starts the real wacky-web binary against a wackypub workspace (default: the
committed generic fixture in testdata/sample-workspace), logs in with a
temporary 0600 token file via headless Chrome DevTools Protocol, verifies zero
CSP or console/page errors, and writes PNG screenshots.

Requires only Python 3 standard library and a local Chromium/Chrome binary.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import json
import os
import re
import secrets
import select
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path
from typing import Any


class CDPClient:
    """Minimal stdlib-only WebSocket client for Chrome DevTools Protocol."""

    def __init__(self, ws_url: str, timeout: float = 15.0) -> None:
        if not ws_url.startswith("ws://"):
            raise ValueError(f"unsupported websocket URL: {ws_url}")
        rest = ws_url[len("ws://") :]
        hostport, path = rest.split("/", 1)
        host, port_s = hostport.split(":", 1)
        self.sock = socket.create_connection((host, int(port_s)), timeout=timeout)
        self.sock.settimeout(timeout)
        key = base64.b64encode(os.urandom(16)).decode("ascii")
        req = (
            f"GET /{path} HTTP/1.1\r\n"
            f"Host: {hostport}\r\n"
            "Upgrade: websocket\r\n"
            "Connection: Upgrade\r\n"
            f"Sec-WebSocket-Key: {key}\r\n"
            "Sec-WebSocket-Version: 13\r\n\r\n"
        )
        self.sock.sendall(req.encode("ascii"))
        buf = b""
        while b"\r\n\r\n" not in buf:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise RuntimeError("CDP websocket handshake closed early")
            buf += chunk
        header, self._buf = buf.split(b"\r\n\r\n", 1)
        if b"101 " not in header.splitlines()[0]:
            raise RuntimeError(f"CDP websocket upgrade failed: {header!r}")
        self._id = 0
        self.events: list[dict[str, Any]] = []

    def close(self) -> None:
        try:
            self.sock.close()
        except OSError:
            pass

    def _recv_exact(self, n: int) -> bytes:
        while len(self._buf) < n:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise RuntimeError("CDP websocket closed")
            self._buf += chunk
        out, self._buf = self._buf[:n], self._buf[n:]
        return out

    def _send_frame(self, payload: bytes, opcode: int = 0x1) -> None:
        mask = os.urandom(4)
        length = len(payload)
        hdr = bytearray([0x80 | opcode])
        if length < 126:
            hdr.append(0x80 | length)
        elif length < (1 << 16):
            hdr.append(0x80 | 126)
            hdr.extend(struct.pack("!H", length))
        else:
            hdr.append(0x80 | 127)
            hdr.extend(struct.pack("!Q", length))
        hdr.extend(mask)
        masked = bytes(b ^ mask[i & 3] for i, b in enumerate(payload))
        self.sock.sendall(bytes(hdr) + masked)

    def _recv_message(self) -> dict[str, Any]:
        chunks: list[bytes] = []
        while True:
            b0, b1 = self._recv_exact(2)
            fin = (b0 & 0x80) != 0
            opcode = b0 & 0x0F
            masked = (b1 & 0x80) != 0
            length = b1 & 0x7F
            if length == 126:
                length = struct.unpack("!H", self._recv_exact(2))[0]
            elif length == 127:
                length = struct.unpack("!Q", self._recv_exact(8))[0]
            mask = self._recv_exact(4) if masked else b""
            data = self._recv_exact(length)
            if masked:
                data = bytes(b ^ mask[i & 3] for i, b in enumerate(data))
            if opcode == 0x9:  # ping -> pong
                self._send_frame(data, opcode=0xA)
                continue
            if opcode == 0xA:  # pong
                continue
            if opcode == 0x8:  # close
                raise RuntimeError("CDP closed connection")
            chunks.append(data)
            if fin:
                return json.loads(b"".join(chunks).decode("utf-8"))

    def call(self, method: str, params: dict[str, Any] | None = None) -> dict[str, Any]:
        self._id += 1
        req_id = self._id
        msg: dict[str, Any] = {"id": req_id, "method": method}
        if params:
            msg["params"] = params
        self._send_frame(json.dumps(msg).encode("utf-8"))
        while True:
            resp = self._recv_message()
            if "id" in resp and resp["id"] == req_id:
                if "error" in resp:
                    raise RuntimeError(f"CDP {method} failed: {resp['error']}")
                return resp.get("result", {})
            self.events.append(resp)

    def eval_js(self, expr: str) -> Any:
        res = self.call(
            "Runtime.evaluate",
            {
                "expression": expr,
                "returnByValue": True,
                "awaitPromise": True,
            },
        )
        if "exceptionDetails" in res:
            raise RuntimeError(f"JS exception: {res['exceptionDetails']}")
        return res.get("result", {}).get("value")


def pick_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def wait_http(url: str, timeout: float = 15.0) -> None:
    deadline = time.monotonic() + timeout
    last_err: Exception | None = None
    while time.monotonic() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=1.0) as resp:
                if resp.status < 500:
                    return
        except Exception as err:
            last_err = err
        time.sleep(0.1)
    raise RuntimeError(f"timed out waiting for {url}: {last_err}")


def wait_js(cdp: CDPClient, expr: str, timeout: float = 20.0) -> Any:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        val = cdp.eval_js(expr)
        if val:
            return val
        time.sleep(0.15)
    raise RuntimeError(f"timed out waiting for JS condition: {expr}")


def find_chrome(preferred: str | None) -> str:
    candidates = [preferred] if preferred else []
    candidates.extend(
        [
            shutil.which("google-chrome"),
            shutil.which("chromium"),
            shutil.which("chromium-browser"),
            "/usr/bin/google-chrome",
            "/usr/bin/chromium",
        ]
    )
    for c in candidates:
        if c and os.path.isfile(c) and os.access(c, os.X_OK):
            return c
    raise RuntimeError("no headless Chrome/Chromium binary found (pass --chrome)")


def wait_chrome_port(proc: subprocess.Popen[bytes], timeout: float = 15.0) -> int:
    assert proc.stderr is not None
    fd = proc.stderr.fileno()
    deadline = time.monotonic() + timeout
    buf = b""
    pat = re.compile(rb"DevTools listening on ws://127\.0\.0\.1:(\d+)/")
    while time.monotonic() < deadline:
        rem = max(0.05, deadline - time.monotonic())
        r, _, _ = select.select([fd], [], [], min(0.25, rem))
        if r:
            chunk = os.read(fd, 4096)
            if chunk:
                buf += chunk
                m = pat.search(buf)
                if m:
                    return int(m.group(1))
            elif proc.poll() is not None:
                break
        elif proc.poll() is not None:
            break
    detail = buf.decode("utf-8", errors="replace").strip()
    raise RuntimeError(f"Chrome did not expose DevTools port (rc={proc.poll()}): {detail}")


def capture_view(
    chrome_bin: str,
    url: str,
    token: str,
    out_path: Path,
    *,
    width: int,
    height: int,
    scale: float,
    mobile: bool,
    agent: str | None,
    pins: list[str],
    open_scratchpad: bool,
    open_sidebar_phone: bool,
    standalone: bool,
    reduced_motion: bool,
    busy_agents: list[str],
    check_pwa: bool,
    user_data_dir: Path,
) -> tuple[list[str], dict[str, Any]]:
    user_data_dir.mkdir(parents=True, exist_ok=True)
    chrome_cmd = [
        chrome_bin,
        "--headless=new",
        "--no-sandbox",
        "--disable-gpu",
        "--no-first-run",
        "--no-default-browser-check",
        "--remote-debugging-port=0",
        f"--user-data-dir={user_data_dir}",
        f"--window-size={width},{height}",
        "about:blank",
    ]
    chrome_proc = subprocess.Popen(
        chrome_cmd,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
    )
    cdp: CDPClient | None = None
    try:
        debug_port = wait_chrome_port(chrome_proc, timeout=15.0)
        targets_url = f"http://127.0.0.1:{debug_port}/json/list"
        wait_http(targets_url, timeout=15.0)
        with urllib.request.urlopen(targets_url, timeout=5.0) as resp:
            targets = json.loads(resp.read().decode("utf-8"))
        page_ws = next(t["webSocketDebuggerUrl"] for t in targets if t.get("type") == "page")

        cdp = CDPClient(page_ws)
        cdp.call("Page.enable")
        cdp.call("Runtime.enable")
        cdp.call("Log.enable")
        cdp.call("Network.enable")
        cdp.call(
            "Emulation.setDeviceMetricsOverride",
            {
                "width": width,
                "height": height,
                "deviceScaleFactor": scale,
                "mobile": mobile,
            },
        )
        emulated_features: list[dict[str, str]] = []
        if standalone:
            emulated_features.append({"name": "display-mode", "value": "standalone"})
        if reduced_motion:
            emulated_features.append({"name": "prefers-reduced-motion", "value": "reduce"})
        if emulated_features:
            cdp.call("Emulation.setEmulatedMedia", {"features": emulated_features})

        cdp.call("Page.navigate", {"url": url})
        wait_js(
            cdp,
            "document.readyState === 'complete' && document.getElementById('login') && !document.getElementById('login').hidden",
        )

        cdp.eval_js(
            f"""(() => {{
                const input = document.getElementById('token');
                input.value = {json.dumps(token)};
                document.getElementById('login-form').requestSubmit();
                return true;
            }})()"""
        )

        wait_js(
            cdp,
            "document.getElementById('app') && !document.getElementById('app').hidden && document.querySelectorAll('#pinned-list .agent-row, #agent-list .agent-row').length > 0",
        )

        for pin_id in pins:
            pinned = cdp.eval_js(
                f"""(() => {{
                    const rows = document.querySelectorAll('#pinned-list .agent-row, #agent-list .agent-row');
                    for (const row of rows) {{
                        if (row.dataset.agentId === {json.dumps(pin_id)}) {{
                            const btn = row.querySelector('.pin-btn');
                            if (btn && !btn.classList.contains('pinned')) btn.click();
                            return true;
                        }}
                    }}
                    return false;
                }})()"""
            )
            if not pinned:
                raise RuntimeError(f"pin target {pin_id!r} not found in sidebar")

        if agent:
            clicked = cdp.eval_js(
                f"""(() => {{
                    const rows = document.querySelectorAll('#pinned-list .agent-row, #agent-list .agent-row');
                    for (const row of rows) {{
                        if (row.dataset.agentId === {json.dumps(agent)}) {{
                            row.querySelector('.nav-item-btn').click();
                            return true;
                        }}
                    }}
                    return false;
                }})()"""
            )
            if not clicked:
                raise RuntimeError(f"agent {agent!r} not found in sidebar")
        elif mobile:
            cdp.eval_js(
                "(() => { const b = document.querySelector('#pinned-list .nav-item-btn, #agent-list .nav-item-btn'); if (b) b.click(); return !!b; })()"
            )

        wait_js(
            cdp,
            "document.getElementById('chat-area') && !document.getElementById('chat-area').hidden && document.querySelectorAll('#transcript > li').length > 0",
            timeout=30.0,
        )

        if open_scratchpad and not mobile:
            cdp.eval_js(
                """(() => {
                    const btn = document.getElementById('toggle-scratchpad');
                    if (btn && !btn.hidden && btn.getAttribute('aria-expanded') !== 'true') {
                        btn.click();
                    }
                    return true;
                })()"""
            )
            wait_js(
                cdp,
                "document.getElementById('scratchpad-panel') && !document.getElementById('scratchpad-panel').hidden && document.querySelectorAll('#scratchpad-list > li').length > 0",
                timeout=15.0,
            )

        if open_sidebar_phone and mobile:
            cdp.eval_js(
                """(() => {
                    const btn = document.getElementById('toggle-sidebar');
                    if (btn) btn.click();
                    return true;
                })()"""
            )
            time.sleep(0.25)

        for busy_id in busy_agents:
            wait_js(
                cdp,
                f"!!document.querySelector('.agent-row[data-agent-id=\"' + {json.dumps(busy_id)} + '\"] .status-dot.busy')",
                timeout=10.0,
            )
        if agent and agent in busy_agents:
            wait_js(
                cdp,
                "!!document.getElementById('typing-indicator')",
                timeout=10.0,
            )

        pwa_info: dict[str, Any] = {}
        if check_pwa:
            wait_js(
                cdp,
                "navigator.serviceWorker && navigator.serviceWorker.getRegistration().then(r => !!(r && r.active))",
                timeout=15.0,
            )
            pwa_info = cdp.eval_js(
                """(async () => {
                    const reg = await navigator.serviceWorker.getRegistration();
                    const manifest = await fetch('/manifest.webmanifest').then(r => r.json());
                    const keys = await caches.keys();
                    let cachedUrls = [];
                    for (const k of keys) {
                        const c = await caches.open(k);
                        const reqs = await c.keys();
                        cachedUrls.push(...reqs.map(r => new URL(r.url).pathname));
                    }
                    const pcfg = await fetch('/api/push/config', { credentials: 'same-origin' }).then(r => r.json());
                    return {
                        secureContext: window.isSecureContext,
                        standalone: window.matchMedia('(display-mode: standalone)').matches,
                        swActive: !!(reg && reg.active),
                        swScope: reg ? reg.scope : '',
                        manifestName: manifest.name,
                        manifestDisplay: manifest.display,
                        manifestIcons: (manifest.icons || []).length,
                        cacheNames: keys,
                        cachedPaths: cachedUrls.sort(),
                        cachedApiCount: cachedUrls.filter(p => p.startsWith('/api/') || p === '/login').length,
                        pushEnabled: !!pcfg.enabled,
                        notifyToggleDisabled: document.getElementById('notify-toggle').disabled,
                        notifyHint: document.getElementById('notify-hint').textContent,
                    };
                })()"""
            )

        time.sleep(0.4)

        shot = cdp.call("Page.captureScreenshot", {"format": "png", "fromSurface": True})
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_bytes(base64.b64decode(shot["data"]))

        errors: list[str] = []
        for ev in cdp.events:
            m = ev.get("method")
            p = ev.get("params", {})
            if m == "Runtime.exceptionThrown":
                errors.append(f"JS exception: {p.get('exceptionDetails', {}).get('text', p)}")
            elif m == "Log.entryAdded":
                entry = p.get("entry", {})
                if entry.get("level") == "error":
                    txt = str(entry.get("text", ""))
                    entry_url = str(entry.get("url", ""))
                    if "401" in txt or entry_url.endswith("/favicon.ico") or "favicon.ico" in txt:
                        continue
                    errors.append(f"Log error ({entry.get('source')}): {txt} [{entry_url}]")
            elif m == "Runtime.consoleAPICalled" and p.get("type") == "error":
                errors.append(f"Console error: {p.get('args')}")
        return errors, pwa_info
    finally:
        if cdp is not None:
            cdp.close()
        chrome_proc.terminate()
        try:
            chrome_proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            chrome_proc.kill()


def main() -> int:
    repo_root = Path(__file__).resolve().parent.parent
    parser = argparse.ArgumentParser(description="Capture desktop and phone screenshots of wacky-web.")
    parser.add_argument("--bin", default=str(repo_root / "wackyweb"), help="Path to wackyweb binary")
    parser.add_argument(
        "--ws",
        default=str(repo_root / "testdata" / "sample-workspace"),
        help="Path to wackypub workspace containing WACKYPUB_ROOT",
    )
    parser.add_argument("--wackypub-bin", default="wackypub", help="Path or name of wackypub binary")
    parser.add_argument("--out-dir", default=".", help="Directory to write PNG files")
    parser.add_argument("--prefix", default="wacky-web", help="Filename prefix (<prefix>-desktop.png / -phone.png)")
    parser.add_argument("--agent", default=None, help="Agent ID to open before capturing")
    parser.add_argument("--pin", default="", help="Comma-separated agent IDs to pre-pin in localStorage")
    parser.add_argument("--open-scratchpad", action="store_true", help="Open the right Scratchpad panel on desktop")
    parser.add_argument("--open-sidebar-phone", action="store_true", help="Open the left sidebar drawer on phone")
    parser.add_argument("--standalone", action="store_true", help="Emulate display-mode: standalone (PWA mode)")
    parser.add_argument("--reduced-motion", action="store_true", help="Emulate prefers-reduced-motion: reduce")
    parser.add_argument(
        "--busy-agent",
        default="",
        help="Comma-separated agent IDs to hold a real live session.lock for during capture (uses temp workspace copy)",
    )
    parser.add_argument("--check-pwa", action="store_true", help="Verify service worker, manifest, shell cache, and push config")
    parser.add_argument("--vapid-subject", default=None, help="VAPID subject URI (mailto: or https://) to enable Web Push during capture")
    parser.add_argument("--desktop-only", action="store_true", help="Capture only the desktop view (1440x900)")
    parser.add_argument("--phone-only", action="store_true", help="Capture only the phone view (390x844 @2x)")
    parser.add_argument("--chrome", default=None, help="Path to Chrome/Chromium binary")
    parser.add_argument(
        "--external-links-json",
        default=None,
        help='Optional JSON array of {"label","url"} entries to include in the temporary server config',
    )
    args = parser.parse_args()

    if args.desktop_only and args.phone_only:
        parser.error("--desktop-only and --phone-only are mutually exclusive")

    bin_path = Path(args.bin).resolve()
    ws_path = Path(args.ws).resolve()
    out_dir = Path(args.out_dir).resolve()
    chrome_bin = find_chrome(args.chrome)

    if not bin_path.is_file():
        raise SystemExit(f"wacky-web binary not found: {bin_path} (build with: go build -o wacky-web .)")
    if not (ws_path / "WACKYPUB_ROOT").exists():
        raise SystemExit(f"workspace missing WACKYPUB_ROOT: {ws_path}")

    pins = [p.strip() for p in args.pin.split(",") if p.strip()]
    busy_agents = [b.strip() for b in args.busy_agent.split(",") if b.strip()]
    ext_links: list[dict[str, str]] = []
    if args.external_links_json:
        ext_links = json.loads(args.external_links_json)
    elif ws_path == (repo_root / "testdata" / "sample-workspace").resolve():
        ext_links = [{"label": "Local Docs", "url": "http://127.0.0.1:8080"}]

    tmp_root = Path(tempfile.mkdtemp(prefix="wacky-web-shots-"))
    server_proc: subprocess.Popen[bytes] | None = None
    lock_holder: subprocess.Popen[bytes] | None = None
    try:
        effective_ws = ws_path
        if busy_agents or any((parent / "WACKYPUB_ROOT").exists() for parent in ws_path.parents):
            effective_ws = tmp_root / "ws"
            shutil.copytree(ws_path, effective_ws)
        if busy_agents:
            lock_holder = subprocess.Popen(["sleep", "120"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            held_since = time.time() - 125.0
            for b_id in busy_agents:
                b_dir = effective_ws / b_id
                if not b_dir.is_dir():
                    raise SystemExit(f"--busy-agent {b_id!r} not found in workspace {effective_ws}")
                lock_file = b_dir / "session.lock"
                lock_file.write_text(f"{lock_holder.pid}\n", encoding="utf-8")
                os.utime(lock_file, (held_since, held_since))

        token = secrets.token_urlsafe(33)
        token_file = tmp_root / "token"
        token_file.write_text(token + "\n", encoding="utf-8")
        os.chmod(token_file, 0o600)

        port = pick_free_port()
        cfg = {
            "listen": f"127.0.0.1:{port}",
            "token_file": str(token_file),
            "workspace": str(effective_ws),
            "wackypub_bin": args.wackypub_bin,
        }
        vapid_sub = args.vapid_subject
        if vapid_sub is None and ws_path == (repo_root / "testdata" / "sample-workspace").resolve():
            vapid_sub = "mailto:ops@example.test"
        if vapid_sub:
            cfg["vapid_subject"] = vapid_sub
        if ext_links:
            cfg["external_links"] = ext_links
        cfg_file = tmp_root / "config.json"
        cfg_file.write_text(json.dumps(cfg, indent=2) + "\n", encoding="utf-8")
        os.chmod(cfg_file, 0o600)

        env = os.environ.copy()
        env.pop("AGENT2AGENT", None)
        env.pop("WACKYPUB_CALL_CHAIN", None)

        server_log = tmp_root / "server.log"
        with server_log.open("wb") as log_f:
            server_proc = subprocess.Popen(
                [str(bin_path), "--config", str(cfg_file)],
                stdout=log_f,
                stderr=subprocess.STDOUT,
                env=env,
            )

        base_url = f"http://127.0.0.1:{port}"
        wait_http(base_url + "/", timeout=15.0)

        all_errors: list[str] = []
        if not args.phone_only:
            out_desktop = out_dir / f"{args.prefix}-desktop.png"
            errs, pwa_info = capture_view(
                chrome_bin,
                base_url,
                token,
                out_desktop,
                width=1440,
                height=900,
                scale=1.0,
                mobile=False,
                agent=args.agent,
                pins=pins,
                open_scratchpad=args.open_scratchpad,
                open_sidebar_phone=False,
                standalone=args.standalone,
                reduced_motion=args.reduced_motion,
                busy_agents=busy_agents,
                check_pwa=args.check_pwa,
                user_data_dir=tmp_root / "chrome-desktop",
            )
            all_errors.extend(f"[desktop] {e}" for e in errs)
            print(f"wrote {out_desktop} ({out_desktop.stat().st_size} bytes)")
            if pwa_info:
                print("PWA check [desktop]:", json.dumps(pwa_info))

        if not args.desktop_only:
            out_phone = out_dir / f"{args.prefix}-phone.png"
            errs, pwa_info = capture_view(
                chrome_bin,
                base_url,
                token,
                out_phone,
                width=390,
                height=844,
                scale=2.0,
                mobile=True,
                agent=args.agent,
                pins=pins,
                open_scratchpad=False,
                open_sidebar_phone=args.open_sidebar_phone,
                standalone=args.standalone,
                reduced_motion=args.reduced_motion,
                busy_agents=busy_agents,
                check_pwa=args.check_pwa,
                user_data_dir=tmp_root / "chrome-phone",
            )
            all_errors.extend(f"[phone] {e}" for e in errs)
            print(f"wrote {out_phone} ({out_phone.stat().st_size} bytes)")
            if pwa_info:
                print("PWA check [phone]:", json.dumps(pwa_info))

        if all_errors:
            for e in all_errors:
                print(f"ERROR: {e}", file=sys.stderr)
            return 1
        return 0
    finally:
        if lock_holder is not None:
            lock_holder.terminate()
            try:
                lock_holder.wait(timeout=5)
            except subprocess.TimeoutExpired:
                lock_holder.kill()
        if server_proc is not None:
            server_proc.terminate()
            try:
                server_proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                server_proc.kill()
        shutil.rmtree(tmp_root, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
