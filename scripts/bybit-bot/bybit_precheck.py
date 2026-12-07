#!/usr/bin/env python3
"""Zero-token Orca automation --precheck gate for Bybit All-Weather strategy.

Exit code contract:
  0 -> wake Orca bot / trigger execution run (actionable signals or urgent risk events)
  1 -> skip run (0 LLM tokens consumed)

Calls GET <INVEST_DADDY_URL>/bybit/signals/check with Authorization: Bearer <MCP_SECRET>.
- Urgent signals (Priority <= 2: STOP_LOSS_SYNC, CANCEL_STALE_ORDER, CARRY_DELTA_REPAIR,
  CLOSE_DIRECTIONAL, EXIT_CARRY) ALWAYS exit 0 immediately.
- Normal/low signals (OPEN_DIRECTIONAL, REBALANCE_DIRECTIONAL, ENTER_CARRY) exit 0 when
  actionable == true.
- Never prints or writes MCP_SECRET to stdout, stderr, or disk.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Dict, Optional

DEFAULT_BASE_URL = "http://127.0.0.1:8080"
DEFAULT_TIMEOUT = 25.0


def load_env_file(path: Path) -> Dict[str, str]:
    out: Dict[str, str] = {}
    if not path.is_file():
        return out
    for raw in path.read_text(encoding="utf-8", errors="ignore").splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        k, v = line.split("=", 1)
        out[k.strip()] = v.strip().strip('"').strip("'")
    return out


def fetch_signals(base_url: str, secret: str, timeout: float) -> Dict[str, Any]:
    url = base_url.rstrip("/") + "/bybit/signals/check"
    req = urllib.request.Request(
        url,
        headers={
            "Authorization": f"Bearer {secret}",
            "Accept": "application/json",
            "User-Agent": "invest-daddy-bybit-precheck/1.0",
        },
        method="GET",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def evaluate_payload(data: Dict[str, Any], urgent_only: bool = False) -> tuple[int, str]:
    if not data.get("ok"):
        return 1, f"skip: server returned ok=false ({data.get('error', 'unknown')})"

    urgent = int(data.get("urgent_count") or 0)
    actions = int(data.get("actions_count") or 0)
    actionable = bool(data.get("actionable"))
    regime = data.get("regime", "UNKNOWN")
    dd = float(data.get("drawdown_pct") or 0.0)
    eq = float(data.get("equity_usdt") or 0.0)
    cb = bool(data.get("circuit_breaker_hit"))

    summary = (
        f"mode={data.get('mode')} regime={regime} eq={eq:.2f}USDT dd={dd:.2f}% "
        f"cb={cb} actions={actions} urgent={urgent}"
    )

    if urgent > 0:
        return 0, f"wake(urgent): {summary}"
    if urgent_only:
        return 1, f"skip(urgent-only): {summary}"
    if actionable and actions > 0:
        return 0, f"wake(actionable): {summary}"
    return 1, f"skip(no-actions): {summary}"


def main(argv: Optional[list[str]] = None) -> int:
    parser = argparse.ArgumentParser(description="Zero-token Bybit strategy precheck gate")
    parser.add_argument("--url", default=os.environ.get("INVEST_DADDY_URL", ""), help="Base URL of invest-daddy server")
    parser.add_argument("--env-file", default=os.environ.get("INVEST_DADDY_ENV_FILE", ".env"), help="Optional .env file")
    parser.add_argument("--timeout", type=float, default=DEFAULT_TIMEOUT, help="HTTP timeout in seconds")
    parser.add_argument("--urgent-only", action="store_true", help="Wake only on Priority<=2 risk/exit signals")
    parser.add_argument("--quiet", action="store_true", help="Suppress status line")
    args = parser.parse_args(argv)

    env_map = load_env_file(Path(args.env_file)) if args.env_file else {}
    secret = (os.environ.get("MCP_SECRET") or env_map.get("MCP_SECRET") or "").strip()
    if not secret:
        print("bybit_precheck: MCP_SECRET not set", file=sys.stderr)
        return 1

    base_url = (args.url or env_map.get("INVEST_DADDY_URL") or "").strip()
    if not base_url:
        listen = (os.environ.get("LISTEN_ADDR") or env_map.get("LISTEN_ADDR") or "127.0.0.1:8080").strip()
        if listen.startswith("0.0.0.0:"):
            listen = "127.0.0.1:" + listen.split(":", 1)[1]
        base_url = f"http://{listen}"

    try:
        data = fetch_signals(base_url, secret, args.timeout)
    except urllib.error.HTTPError as e:
        print(f"bybit_precheck: HTTP {e.code} from /bybit/signals/check", file=sys.stderr)
        return 1
    except Exception as e:
        print(f"bybit_precheck: request failed: {e}", file=sys.stderr)
        return 1

    code, msg = evaluate_payload(data, urgent_only=args.urgent_only)
    if not args.quiet:
        print(msg)
    return code


if __name__ == "__main__":
    raise SystemExit(main())
