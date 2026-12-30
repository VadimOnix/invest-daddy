#!/usr/bin/env python3
"""Self-contained Streamable HTTP MCP & Signals CLI client for invest-daddy.

Uses only the Python 3 standard library so Orca Bots / Antigravity sessions
can reliably invoke all invest-daddy read & trade tools from bash even when
a native MCP connector is unavailable.

Never prints or logs MCP_SECRET or broker tokens.
"""

from __future__ import annotations

import argparse
import ipaddress
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Dict, Iterable, List, Optional, Tuple

DEFAULT_BASE_URL = "http://192.168.30.104:18080"
DEFAULT_ENV_FILE = "/Users/vadimkorolev/Documents/GitHub/invest-daddy/.env"
DEFAULT_ACCOUNT_ID = "2306508045"
DEFAULT_TIMEOUT = 20.0
MCP_PROTOCOL_VERSION = "2025-06-18"
TRADE_TOOLS = {"post_limit_order", "cancel_order"}


class MCPCLIError(Exception):
    """Structured client error safe to display without secret leakage."""


def load_dotenv(path: Path) -> Dict[str, str]:
    """Parse a .env file safely without shell evaluation."""
    values: Dict[str, str] = {}
    if not path.is_file():
        return values
    try:
        raw = path.read_text(encoding="utf-8")
    except OSError:
        return values
    for line in raw.splitlines():
        s = line.strip()
        if not s or s.startswith("#"):
            continue
        if s.startswith("export "):
            s = s[len("export ") :].strip()
        if "=" not in s:
            continue
        key, val = s.split("=", 1)
        key = key.strip()
        val = val.strip()
        if not key:
            continue
        if len(val) >= 2 and val[0] == val[-1] and val[0] in ("'", '"'):
            val = val[1:-1]
        else:
            # Strip inline comment only when preceded by whitespace.
            for idx in range(len(val) - 1):
                if val[idx].isspace() and val[idx + 1] == "#":
                    val = val[:idx].rstrip()
                    break
        values[key] = val
    return values


def resolve_config(
    env_file: Optional[str] = None,
    url_override: Optional[str] = None,
    account_override: Optional[str] = None,
) -> Dict[str, str]:
    """Resolve URL, secret, and allowed account from os.environ -> .env -> defaults."""
    env_path = Path(env_file or os.environ.get("INVEST_DADDY_ENV_FILE") or DEFAULT_ENV_FILE)
    file_vars = load_dotenv(env_path)

    def get_var(name: str, default: str = "") -> str:
        val = os.environ.get(name)
        if val is not None and val.strip() != "":
            return val.strip()
        fval = file_vars.get(name, "")
        if fval.strip() != "":
            return fval.strip()
        return default

    raw_url = (url_override or get_var("INVEST_DADDY_URL", DEFAULT_BASE_URL)).strip().rstrip("/")
    if raw_url.endswith("/mcp"):
        raw_url = raw_url[:-4].rstrip("/")

    allowed_account = get_var("ALLOWED_TRADE_ACCOUNT_ID", DEFAULT_ACCOUNT_ID)
    allowed_dfa_account = get_var("ALLOWED_DFA_ACCOUNT_ID", "")
    dfa_allow_sell = get_var("DFA_ALLOW_SELL", "false").strip().lower() in ("1", "true", "yes", "on")
    account_id = (account_override or allowed_account or DEFAULT_ACCOUNT_ID).strip()

    return {
        "base_url": raw_url,
        "mcp_secret": get_var("MCP_SECRET", ""),
        "allowed_account_id": allowed_account,
        "allowed_dfa_account_id": allowed_dfa_account,
        "dfa_allow_sell": "true" if dfa_allow_sell else "false",
        "account_id": account_id,
    }


def is_private_or_loopback_host(url: str) -> bool:
    """Return True for loopback/LAN/private hosts that must bypass system/VPN proxies."""
    host = (urllib.parse.urlparse(url).hostname or "").strip().lower()
    if not host:
        return False
    if host in ("localhost", "::1") or host.endswith(".local"):
        return True
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        return False
    return bool(ip.is_private or ip.is_loopback or ip.is_link_local)


def open_url(req: urllib.request.Request, timeout: float):
    """Open URL, bypassing HTTP(S)_PROXY/system proxies for LAN/loopback endpoints."""
    if is_private_or_loopback_host(req.full_url):
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        return opener.open(req, timeout=timeout)
    return urllib.request.urlopen(req, timeout=timeout)


def sanitize_text(text: str, secrets: Iterable[str]) -> str:
    """Redact any secret values before emitting text to stdout/stderr."""
    out = text
    for sec in secrets:
        if sec and len(sec) >= 6:
            out = out.replace(sec, "[REDACTED]")
    return out


def parse_mcp_http_body(content_type: str, raw_body: bytes, expected_id: Optional[int]) -> Dict[str, Any]:
    """Parse either application/json or text/event-stream Streamable HTTP response."""
    text = raw_body.decode("utf-8", errors="replace").strip()
    if not text:
        return {}

    ct = (content_type or "").lower()
    if "text/event-stream" in ct or text.startswith("event:") or text.startswith("data:"):
        events: List[Dict[str, Any]] = []
        data_lines: List[str] = []

        def flush() -> None:
            if not data_lines:
                return
            payload = "\n".join(data_lines).strip()
            data_lines.clear()
            if not payload or payload == "[DONE]":
                return
            try:
                parsed = json.loads(payload)
                if isinstance(parsed, dict):
                    events.append(parsed)
            except json.JSONDecodeError:
                pass

        for line in text.splitlines():
            if line.strip() == "":
                flush()
            elif line.startswith("data:"):
                data_lines.append(line[5:].lstrip())
        flush()

        if not events:
            raise MCPCLIError("Empty or unparseable SSE response from MCP server")
        if expected_id is not None:
            for ev in events:
                if ev.get("id") == expected_id:
                    return ev
        for ev in reversed(events):
            if "result" in ev or "error" in ev:
                return ev
        return events[-1]

    try:
        parsed = json.loads(text)
    except json.JSONDecodeError as exc:
        raise MCPCLIError(f"Invalid JSON from MCP server: {exc}") from exc
    if not isinstance(parsed, dict):
        raise MCPCLIError(f"Unexpected JSON payload type from MCP server: {type(parsed).__name__}")
    return parsed


def extract_tool_payload(result: Dict[str, Any]) -> Tuple[Any, bool]:
    """Extract clean payload and isError flag from an MCP tools/call result."""
    is_error = bool(result.get("isError"))
    if result.get("structuredContent") is not None:
        return result["structuredContent"], is_error

    content = result.get("content")
    if isinstance(content, list):
        texts = [
            item.get("text", "")
            for item in content
            if isinstance(item, dict) and item.get("type") == "text"
        ]
        joined = "\n".join(t for t in texts if t != "").strip()
        if joined:
            try:
                return json.loads(joined), is_error
            except json.JSONDecodeError:
                return {"text": joined}, is_error
    return result, is_error


class InvestDaddyClient:
    """Minimal Streamable HTTP MCP + REST client for invest-daddy."""

    def __init__(self, base_url: str, mcp_secret: str, timeout: float = DEFAULT_TIMEOUT) -> None:
        self.base_url = base_url.rstrip("/")
        self.mcp_url = f"{self.base_url}/mcp"
        self.mcp_secret = mcp_secret
        self.timeout = timeout
        self.session_id: Optional[str] = None
        self._rpc_id = 0

    def _auth_headers(self) -> Dict[str, str]:
        if not self.mcp_secret:
            raise MCPCLIError("MCP_SECRET is not set (check environment or .env file)")
        return {"Authorization": f"Bearer {self.mcp_secret}"}

    def get_json(self, path: str, auth: bool = True) -> Dict[str, Any]:
        url = f"{self.base_url}{path}"
        headers = {"Accept": "application/json"}
        if auth:
            headers.update(self._auth_headers())
        req = urllib.request.Request(url, headers=headers, method="GET")
        try:
            with open_url(req, timeout=self.timeout) as resp:
                raw = resp.read()
        except urllib.error.HTTPError as exc:
            body = exc.read().decode("utf-8", errors="replace").strip()
            msg = sanitize_text(body[:400], [self.mcp_secret])
            raise MCPCLIError(f"HTTP {exc.code} on GET {path}: {msg}") from exc
        except urllib.error.URLError as exc:
            msg = sanitize_text(str(exc.reason), [self.mcp_secret])
            raise MCPCLIError(f"Network error on GET {path}: {msg}") from exc
        try:
            parsed = json.loads(raw.decode("utf-8", errors="replace"))
        except json.JSONDecodeError as exc:
            raise MCPCLIError(f"Invalid JSON from GET {path}: {exc}") from exc
        if not isinstance(parsed, dict):
            raise MCPCLIError(f"Expected JSON object from GET {path}")
        return parsed

    def _post_mcp(self, payload: Dict[str, Any], expect_response: bool = True) -> Dict[str, Any]:
        headers = {
            **self._auth_headers(),
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        if self.session_id:
            headers["Mcp-Session-Id"] = self.session_id

        data = json.dumps(payload, separators=(",", ":")).encode("utf-8")
        req = urllib.request.Request(self.mcp_url, data=data, headers=headers, method="POST")
        try:
            with open_url(req, timeout=self.timeout) as resp:
                sid = resp.headers.get("Mcp-Session-Id") or resp.headers.get("mcp-session-id")
                if sid:
                    self.session_id = sid.strip()
                raw = resp.read()
                ct = resp.headers.get("Content-Type", "")
        except urllib.error.HTTPError as exc:
            body = exc.read().decode("utf-8", errors="replace").strip()
            msg = sanitize_text(body[:400], [self.mcp_secret])
            raise MCPCLIError(f"HTTP {exc.code} on POST /mcp: {msg}") from exc
        except urllib.error.URLError as exc:
            msg = sanitize_text(str(exc.reason), [self.mcp_secret])
            raise MCPCLIError(f"Network error on POST /mcp: {msg}") from exc

        if not expect_response or not raw.strip():
            return {}
        return parse_mcp_http_body(ct, raw, payload.get("id"))

    def initialize(self) -> Dict[str, Any]:
        self._rpc_id += 1
        resp = self._post_mcp(
            {
                "jsonrpc": "2.0",
                "id": self._rpc_id,
                "method": "initialize",
                "params": {
                    "protocolVersion": MCP_PROTOCOL_VERSION,
                    "capabilities": {},
                    "clientInfo": {"name": "invest-daddy-mcp-cli", "version": "1.0.0"},
                },
            }
        )
        if "error" in resp:
            raise MCPCLIError(f"MCP initialize error: {resp['error']}")
        if not self.session_id:
            raise MCPCLIError("MCP server did not return Mcp-Session-Id header on initialize")
        # Best-effort initialized notification per Streamable HTTP spec.
        try:
            self._post_mcp({"jsonrpc": "2.0", "method": "notifications/initialized"}, expect_response=False)
        except MCPCLIError:
            pass
        return resp

    def close(self) -> None:
        if not self.session_id or not self.mcp_secret:
            return
        headers = {
            "Authorization": f"Bearer {self.mcp_secret}",
            "Mcp-Session-Id": self.session_id,
        }
        req = urllib.request.Request(self.mcp_url, headers=headers, method="DELETE")
        try:
            with open_url(req, timeout=min(self.timeout, 3.0)):
                pass
        except Exception:
            pass
        finally:
            self.session_id = None

    def list_tools(self) -> List[Dict[str, Any]]:
        self._rpc_id += 1
        resp = self._post_mcp({"jsonrpc": "2.0", "id": self._rpc_id, "method": "tools/list", "params": {}})
        if "error" in resp:
            raise MCPCLIError(f"MCP tools/list error: {resp['error']}")
        return resp.get("result", {}).get("tools", [])

    def call_tool(self, name: str, arguments: Dict[str, Any]) -> Tuple[Any, bool]:
        self._rpc_id += 1
        resp = self._post_mcp(
            {
                "jsonrpc": "2.0",
                "id": self._rpc_id,
                "method": "tools/call",
                "params": {"name": name, "arguments": arguments},
            }
        )
        if "error" in resp:
            raise MCPCLIError(f"MCP protocol error calling {name}: {resp['error']}")
        result = resp.get("result")
        if not isinstance(result, dict):
            raise MCPCLIError(f"Unexpected MCP result calling {name}")
        return extract_tool_payload(result)


def guard_trade_account(
    tool_name: str,
    arguments: Dict[str, Any],
    allowed_account: str,
    allowed_dfa_account: str = "",
    dfa_allow_sell: bool = False,
) -> None:
    """Defense-in-depth client guard ensuring trades only target configured trade/DFA accounts."""
    if tool_name not in TRADE_TOOLS:
        return
    acct = str(arguments.get("account_id", "")).strip()
    allowed = [a.strip() for a in (allowed_account, allowed_dfa_account) if a and a.strip()]
    if not allowed:
        raise MCPCLIError("Refusing trade call: ALLOWED_TRADE_ACCOUNT_ID is unknown")
    if acct not in allowed:
        raise MCPCLIError(
            f"Refusing {tool_name}: account_id={acct!r} does not match allowed trade accounts {allowed!r}"
        )
    if (
        allowed_dfa_account
        and acct == allowed_dfa_account.strip()
        and acct != (allowed_account or "").strip()
        and tool_name == "post_limit_order"
        and str(arguments.get("direction", "")).strip().lower() == "sell"
        and not dfa_allow_sell
    ):
        raise MCPCLIError(
            f"Refusing post_limit_order: SELL orders are disabled on DFA account {acct!r} (Buy-to-Maturity policy)"
        )


def add_common_flags(parser: argparse.ArgumentParser, *, suppress_defaults: bool = False) -> None:
    d_none = argparse.SUPPRESS if suppress_defaults else None
    d_timeout = argparse.SUPPRESS if suppress_defaults else DEFAULT_TIMEOUT
    d_false = argparse.SUPPRESS if suppress_defaults else False
    parser.add_argument(
        "--url", default=d_none, help="Base URL of invest-daddy (default: INVEST_DADDY_URL or http://192.168.30.104:18080)"
    )
    parser.add_argument("--env-file", default=d_none, help=f"Path to .env file (default: {DEFAULT_ENV_FILE})")
    parser.add_argument(
        "--account-id", default=d_none, help=f"Account ID override (default: ALLOWED_TRADE_ACCOUNT_ID or {DEFAULT_ACCOUNT_ID})"
    )
    parser.add_argument("--timeout", type=float, default=d_timeout, help="HTTP timeout in seconds (default: 20)")
    parser.add_argument("--compact", action="store_true", default=d_false, help="Print compact single-line JSON")


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="mcp_cli.py",
        description="CLI client for invest-daddy Streamable HTTP MCP server & /signals/check.",
    )
    add_common_flags(p, suppress_defaults=False)

    common = argparse.ArgumentParser(add_help=False)
    add_common_flags(common, suppress_defaults=True)

    sub = p.add_subparsers(dest="cmd", required=True)

    sub.add_parser("healthz", parents=[common], help="GET /healthz (no auth)")
    sub.add_parser("signals-check", parents=[common], help="GET /signals/check (Bearer MCP_SECRET)")
    sub.add_parser("dividend-check", parents=[common], help="GET /dividend/check (Bearer MCP_SECRET)")
    sub.add_parser("dfa-check", parents=[common], help="GET /dfa/check (Bearer MCP_SECRET)")
    sub.add_parser("autopilot-status", parents=[common], help="GET /autopilot/status (Bearer MCP_SECRET)")
    sub.add_parser("tools", parents=[common], help="List available MCP tools (tools/list)")

    p_call = sub.add_parser("call", parents=[common], help="Invoke an arbitrary MCP tool by name")
    p_call.add_argument("tool_name", help="Exact MCP tool name")
    p_call.add_argument("--args", default="{}", help="JSON object of tool arguments")

    sub.add_parser("list-accounts", parents=[common], help="Call list_accounts")
    sub.add_parser("trading-status", parents=[common], help="Call get_trading_status")
    sub.add_parser("portfolio", parents=[common], help="Call get_portfolio for account_id")
    sub.add_parser("positions", parents=[common], help="Call get_positions for account_id")
    sub.add_parser("orders", parents=[common], help="Call get_orders for account_id")

    p_os = sub.add_parser("order-state", parents=[common], help="Call get_order_state")
    p_os.add_argument("--order-id", required=True, help="Broker order_id")

    p_ops = sub.add_parser("operations", parents=[common], help="Call get_operations")
    p_ops.add_argument("--from", dest="date_from", required=True, help="YYYY-MM-DD or RFC3339")
    p_ops.add_argument("--to", dest="date_to", required=True, help="YYYY-MM-DD or RFC3339")
    p_ops.add_argument("--limit", type=int, default=100)
    p_ops.add_argument("--cursor", default="")

    p_ob = sub.add_parser("order-book", parents=[common], help="Call get_order_book")
    p_ob.add_argument("instrument_id", help="Ticker or UID")
    p_ob.add_argument("--depth", type=int, default=10)

    p_lp = sub.add_parser("last-prices", parents=[common], help="Call get_last_prices")
    p_lp.add_argument("instrument_ids", nargs="+", help="Tickers or UIDs")

    p_s = sub.add_parser("search", parents=[common], help="Call search_instruments")
    p_s.add_argument("--query", default="")
    p_s.add_argument("--type", dest="inst_type", default="")
    p_s.add_argument("--whitelisted-only", action="store_true")
    p_s.add_argument("--limit", type=int, default=20)

    p_bd = sub.add_parser("bond-details", parents=[common], help="Call get_bond_details")
    p_bd.add_argument("instrument_id", help="Bond ticker or UID")

    p_can = sub.add_parser("candles", parents=[common], help="Call get_candles")
    p_can.add_argument("instrument_id", help="Ticker or UID")
    p_can.add_argument("--interval", default="5m", choices=["1m", "5m", "15m", "1h", "1d"])
    p_can.add_argument("--count", type=int, default=60)

    p_ms = sub.add_parser("market-status", parents=[common], help="Call get_market_status")
    p_ms.add_argument("ids", nargs="*", help="Optional tickers/UIDs (empty = whitelist)")

    p_scan = sub.add_parser("scan-signals", parents=[common], help="Call scan_intraday_signals")
    p_scan.add_argument("ids", nargs="*", help="Optional tickers/UIDs (empty = whitelist)")

    sub.add_parser("scan-dfa", parents=[common], help="Call scan_dfa_signals for ALLOWED_DFA_ACCOUNT_ID")

    p_fm = sub.add_parser("futures-margin", parents=[common], help="Call get_futures_margin (auto-picks front MXI)")
    p_fm.add_argument("id", nargs="?", default="", help="Optional future ticker/UID (empty = all MXI + IMOEXF)")

    p_sd = sub.add_parser("scan-dividend", parents=[common], help="Call scan_dividend_signals (C4 Post / P5 Post)")
    p_sd.add_argument("--capital", type=float, default=0.0, help="Capital RUB override (0 = live trade account total)")

    p_sbd = sub.add_parser("sync-dividends", parents=[common], help="Call sync_broker_dividends (RO GetDividends sync)")
    p_sbd.add_argument("tickers", nargs="*", help="Optional share tickers/UIDs (empty = whitelisted shares)")
    p_sbd.add_argument("--lookahead-days", type=int, default=180, help="Lookahead horizon in days (default: 180)")

    p_rd = sub.add_parser("record-dividend", parents=[common], help="Call record_dividend_event")
    p_rd.add_argument("--ticker", required=True, help="MOEX share ticker (e.g. SBER, LKOH)")
    p_rd.add_argument("--dividend", required=True, type=float, help="Recommended dividend in RUB per share")
    p_rd.add_argument("--record-date", required=True, help="Record date YYYY-MM-DD")
    p_rd.add_argument("--announcement-date", default="", help="Board announcement date YYYY-MM-DD")
    p_rd.add_argument("--last-buy-date", default="", help="Official last buy date YYYY-MM-DD (optional)")
    p_rd.add_argument("--status", default="recommended", choices=["recommended", "approved", "modified", "cancelled", "expired"])
    p_rd.add_argument("--cancel-date", default="", help="GOSA cancellation date YYYY-MM-DD")
    p_rd.add_argument("--source", default="manual", help="Source label (e.g. e-disclosure, smart-lab, moex)")
    p_rd.add_argument("--source-url", default="", help="Source URL")
    p_rd.add_argument("--notes", default="", help="Optional notes")

    p_dp = sub.add_parser("dividend-paper", parents=[common], help="Call dividend_paper_step")
    p_dp.add_argument("--step", action="store_true", help="Advance paper portfolios for today")

    p_po = sub.add_parser("post-limit-order", parents=[common], help="Call post_limit_order (guarded to ALLOWED_TRADE_ACCOUNT_ID)")
    p_po.add_argument("--instrument", required=True, help="Ticker or UID from whitelist")
    p_po.add_argument("--direction", required=True, choices=["buy", "sell"])
    p_po.add_argument("--lots", required=True, type=int, help="Number of LOTS / contracts (not shares)")
    p_po.add_argument("--price", required=True, type=float, help="Limit price (RUB for spot/ETF/bonds/DFA, points for FORTS futures)")
    p_po.add_argument("--idempotency-key", default="", help="Optional idempotency_key (<= 36 chars)")

    p_co = sub.add_parser("cancel-order", parents=[common], help="Call cancel_order (guarded to ALLOWED_TRADE_ACCOUNT_ID)")
    p_co.add_argument("--order-id", required=True, help="Broker order_id")

    return p


def emit_json(obj: Any, compact: bool = False) -> None:
    if compact:
        print(json.dumps(obj, ensure_ascii=False, separators=(",", ":")))
    else:
        print(json.dumps(obj, ensure_ascii=False, indent=2))


def map_subcommand_to_tool(args: argparse.Namespace, account_id: str) -> Tuple[str, Dict[str, Any]]:
    cmd = args.cmd
    if cmd == "call":
        try:
            parsed = json.loads(args.args)
        except json.JSONDecodeError as exc:
            raise MCPCLIError(f"--args must be valid JSON: {exc}") from exc
        if not isinstance(parsed, dict):
            raise MCPCLIError("--args must be a JSON object")
        return args.tool_name, parsed
    if cmd == "list-accounts":
        return "list_accounts", {}
    if cmd == "trading-status":
        return "get_trading_status", {}
    if cmd == "portfolio":
        return "get_portfolio", {"account_id": account_id}
    if cmd == "positions":
        return "get_positions", {"account_id": account_id}
    if cmd == "orders":
        return "get_orders", {"account_id": account_id}
    if cmd == "order-state":
        return "get_order_state", {"account_id": account_id, "order_id": args.order_id}
    if cmd == "operations":
        params: Dict[str, Any] = {
            "account_id": account_id,
            "from": args.date_from,
            "to": args.date_to,
            "limit": args.limit,
        }
        if args.cursor:
            params["cursor"] = args.cursor
        return "get_operations", params
    if cmd == "order-book":
        return "get_order_book", {"instrument_id": args.instrument_id, "depth": args.depth}
    if cmd == "last-prices":
        return "get_last_prices", {"instrument_ids": args.instrument_ids}
    if cmd == "search":
        params = {"limit": args.limit}
        if args.query:
            params["query"] = args.query
        if args.inst_type:
            params["type"] = args.inst_type
        if args.whitelisted_only:
            params["whitelisted_only"] = True
        return "search_instruments", params
    if cmd == "bond-details":
        return "get_bond_details", {"instrument_id": args.instrument_id}
    if cmd == "candles":
        return "get_candles", {"id": args.instrument_id, "interval": args.interval, "count": args.count}
    if cmd == "market-status":
        return "get_market_status", ({"ids": args.ids} if args.ids else {})
    if cmd == "scan-signals":
        return "scan_intraday_signals", ({"ids": args.ids} if args.ids else {})
    if cmd == "scan-dfa":
        return "scan_dfa_signals", {}
    if cmd == "futures-margin":
        return "get_futures_margin", ({"id": args.id} if args.id else {})
    if cmd == "scan-dividend":
        return "scan_dividend_signals", ({"capital_rub": args.capital} if args.capital > 0 else {})
    if cmd == "sync-dividends":
        params = {"lookahead_days": args.lookahead_days}
        if args.tickers:
            params["tickers"] = args.tickers
        return "sync_broker_dividends", params
    if cmd == "record-dividend":
        params = {
            "ticker": args.ticker,
            "dividend_rub": args.dividend,
            "record_date": args.record_date,
            "status": args.status,
            "source": args.source,
        }
        if args.announcement_date:
            params["announcement_date"] = args.announcement_date
        if args.last_buy_date:
            params["last_buy_date"] = args.last_buy_date
        if args.cancel_date:
            params["cancel_date"] = args.cancel_date
        if args.source_url:
            params["source_url"] = args.source_url
        if args.notes:
            params["notes"] = args.notes
        return "record_dividend_event", params
    if cmd == "dividend-paper":
        return "dividend_paper_step", {"step": bool(args.step)}
    if cmd == "post-limit-order":
        params = {
            "account_id": account_id,
            "instrument_id": args.instrument,
            "direction": args.direction,
            "lots": args.lots,
            "price": args.price,
        }
        if args.idempotency_key:
            params["idempotency_key"] = args.idempotency_key
        return "post_limit_order", params
    if cmd == "cancel-order":
        return "cancel_order", {"account_id": account_id, "order_id": args.order_id}
    raise MCPCLIError(f"Unsupported command: {cmd}")


def main(argv: Optional[List[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    cfg = resolve_config(args.env_file, args.url, args.account_id)
    client = InvestDaddyClient(cfg["base_url"], cfg["mcp_secret"], timeout=args.timeout)

    try:
        if args.cmd == "healthz":
            emit_json(client.get_json("/healthz", auth=False), compact=args.compact)
            return 0
        if args.cmd == "signals-check":
            emit_json(client.get_json("/signals/check", auth=True), compact=args.compact)
            return 0
        if args.cmd == "dividend-check":
            emit_json(client.get_json("/dividend/check", auth=True), compact=args.compact)
            return 0
        if args.cmd == "dfa-check":
            emit_json(client.get_json("/dfa/check", auth=True), compact=args.compact)
            return 0
        if args.cmd == "autopilot-status":
            emit_json(client.get_json("/autopilot/status", auth=True), compact=args.compact)
            return 0
        if args.cmd == "tools":
            client.initialize()
            try:
                tools = client.list_tools()
                emit_json(
                    [{"name": t.get("name"), "description": t.get("description", "")} for t in tools],
                    compact=args.compact,
                )
                return 0
            finally:
                client.close()

        tool_name, tool_args = map_subcommand_to_tool(args, cfg["account_id"])
        guard_trade_account(
            tool_name,
            tool_args,
            cfg["allowed_account_id"],
            cfg.get("allowed_dfa_account_id", ""),
            cfg.get("dfa_allow_sell", "false") == "true",
        )

        client.initialize()
        try:
            payload, is_error = client.call_tool(tool_name, tool_args)
        finally:
            client.close()

        if is_error:
            emit_json({"ok": False, "is_error": True, "tool": tool_name, "result": payload}, compact=args.compact)
            return 2

        emit_json(payload, compact=args.compact)
        return 0
    except MCPCLIError as exc:
        msg = sanitize_text(str(exc), [cfg["mcp_secret"]])
        emit_json({"ok": False, "error": msg}, compact=args.compact)
        return 1


if __name__ == "__main__":
    sys.exit(main())
