#!/usr/bin/env python3
"""Zero-token Orca automation --precheck gate for MOEX C4 Post Dividend+Hedge (account 2306508045).

Exit code contract (Orca --precheck):
  0 -> wake the Orca trading bot / automation run
  1 -> skip the run (skipped_precheck, 0 Orca LLM tokens consumed)

Stage 1 (0 LLM tokens):
  GET <INVEST_DADDY_URL>/dividend/check with Authorization: Bearer <MCP_SECRET>.
  - If market_open == false -> exit 1 (skip).
  - Urgent actions (DIV_ROLL_HEDGE, DIV_EXIT_PAIR, DIV_HEDGE_REPAIR, DIV_ACTIVE_ORDER,
    or urgency in {"high", "critical", "urgent"}) ALWAYS exit 0 immediately.
  - If actionable == false -> exit 1 (skip, 0 tokens).
  - If trading_allowed == false (with no urgent actions or open orders) -> exit 1.
  - Otherwise (DIV_ENTRY_PAIR, DIV_CASH_PARK) -> exit 0.

Network resilience for open risk:
  - If NAS /dividend/check fails while the local cache recorded open_share_slots > 0,
    open_futures > 0, or open_orders > 0 within the last 12 hours during MOEX weekday
    main hours (09:50-19:00 MSK), fails OPEN (exit 0) so roll/exit/hedge alerts are
    never missed.

Security:
  - Never prints or writes MCP_SECRET to stdout, stderr, or cache.
  - Writes local snapshot cache atomically with 0600 file / 0700 directory mode.
"""

from __future__ import annotations

import argparse
import datetime as dt
import ipaddress
import json
import os
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Dict, Iterable, List, Optional, Tuple

DEFAULT_BASE_URL = "http://192.168.30.104:18080"
DEFAULT_ENV_FILE = "/Users/vadimkorolev/Documents/GitHub/invest-daddy/.env"
DEFAULT_NAS_TIMEOUT = 15.0
OPEN_RISK_CACHE_TTL_SEC = 12 * 3600

URGENT_ACTION_TYPES = {"DIV_ROLL_HEDGE", "DIV_EXIT_PAIR", "DIV_HEDGE_REPAIR", "DIV_ACTIVE_ORDER"}
URGENT_LEVELS = {"high", "critical", "urgent"}
MSK_TZ = dt.timezone(dt.timedelta(hours=3))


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
    """Bypass proxies for LAN/loopback hosts (e.g. NAS)."""
    if is_private_or_loopback_host(req.full_url):
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        return opener.open(req, timeout=timeout)
    return urllib.request.urlopen(req, timeout=timeout)


def default_cache_path() -> Path:
    xdg = os.environ.get("XDG_CACHE_HOME", "").strip()
    base = Path(xdg) if xdg else (Path.home() / ".cache")
    return base / "invest-daddy" / "last_dividend_signal.json"


def load_dotenv(path: Path) -> Dict[str, str]:
    """Parse a .env file safely without shell execution."""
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
            for idx in range(len(val) - 1):
                if val[idx].isspace() and val[idx + 1] == "#":
                    val = val[:idx].rstrip()
                    break
        values[key] = val
    return values


def sanitize_text(text: str, secrets: Iterable[str]) -> str:
    """Strip any secret values and collapse newlines for single-line Orca logs."""
    out = str(text)
    for sec in secrets:
        if sec and len(sec) >= 6:
            out = out.replace(sec, "[REDACTED]")
    out = " ".join(out.split())
    return out[:300]


def resolve_settings(args: argparse.Namespace) -> Dict[str, Any]:
    env_path = Path(args.env_file or os.environ.get("INVEST_DADDY_ENV_FILE") or DEFAULT_ENV_FILE)
    file_vars = load_dotenv(env_path)

    def get_var(name: str, default: str = "") -> str:
        ev = os.environ.get(name)
        if ev is not None and ev.strip() != "":
            return ev.strip()
        if name in file_vars and file_vars[name].strip() != "":
            return file_vars[name].strip()
        return default

    base_url = (args.url or get_var("INVEST_DADDY_URL", DEFAULT_BASE_URL)).strip().rstrip("/")
    for suffix in ("/dividend/check", "/signals/check", "/mcp"):
        if base_url.endswith(suffix):
            base_url = base_url[: -len(suffix)].rstrip("/")

    cache_raw = args.cache_file or get_var("DIVIDEND_PRECHECK_CACHE_FILE", "")
    cache_path = Path(cache_raw) if cache_raw else default_cache_path()

    return {
        "base_url": base_url,
        "mcp_secret": get_var("MCP_SECRET", ""),
        "fail_open_on_nas_error": bool(args.fail_open_on_nas_error),
        "nas_timeout": float(args.nas_timeout),
        "cache_path": cache_path,
    }


def read_cache(cache_path: Path) -> Optional[Dict[str, Any]]:
    if not cache_path.is_file():
        return None
    try:
        data = json.loads(cache_path.read_text(encoding="utf-8"))
        return data if isinstance(data, dict) else None
    except (OSError, json.JSONDecodeError):
        return None


def write_cache_atomic(cache_path: Path, record: Dict[str, Any]) -> None:
    """Atomically write JSON cache with strict 0700 dir and 0600 file permissions."""
    parent = cache_path.parent
    parent.mkdir(parents=True, exist_ok=True)
    try:
        os.chmod(parent, 0o700)
    except OSError:
        pass

    payload_bytes = (json.dumps(record, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
    fd, tmp_name = tempfile.mkstemp(prefix=".last_dividend_signal.", suffix=".tmp", dir=str(parent))
    tmp_path = Path(tmp_name)
    try:
        os.chmod(tmp_path, 0o600)
        with os.fdopen(fd, "wb") as fh:
            fh.write(payload_bytes)
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp_path, 0o600)
        os.replace(tmp_path, cache_path)
    except Exception:
        try:
            tmp_path.unlink(missing_ok=True)
        except OSError:
            pass
        raise


def is_moex_dividend_hours(now_utc: dt.datetime) -> bool:
    """Weekday 09:50-19:00 MSK main MOEX + FORTS window."""
    msk = now_utc.astimezone(MSK_TZ)
    if msk.weekday() >= 5:
        return False
    hhmm = msk.hour * 60 + msk.minute
    return (9 * 60 + 50) <= hhmm <= (19 * 60)


def cached_has_recent_open_risk(
    cached: Optional[Dict[str, Any]], now_utc: dt.datetime, ttl_sec: int = OPEN_RISK_CACHE_TTL_SEC
) -> Tuple[bool, int, int, int]:
    """Return (has_open_risk, open_shares, open_futures, open_orders) from fresh cache."""
    if not cached:
        return False, 0, 0, 0

    open_shares = int(cached.get("last_known_open_shares", 0) or 0)
    open_futs = int(cached.get("last_known_open_futures", 0) or 0)
    open_ord = int(cached.get("last_known_open_orders", 0) or 0)
    if open_shares <= 0 and open_futs <= 0 and open_ord <= 0:
        payload = cached.get("payload")
        if isinstance(payload, dict):
            open_shares = int(payload.get("open_share_slots", 0) or 0)
            open_futs = int(payload.get("open_futures", 0) or 0)
            open_ord = int(payload.get("open_orders", 0) or 0)

    if open_shares <= 0 and open_futs <= 0 and open_ord <= 0:
        return False, 0, 0, 0

    ts_raw = cached.get("last_known_risk_at_utc") or cached.get("fetched_at_utc")
    if not isinstance(ts_raw, str):
        return False, open_shares, open_futs, open_ord
    try:
        ts = dt.datetime.fromisoformat(ts_raw.replace("Z", "+00:00"))
        if ts.tzinfo is None:
            ts = ts.replace(tzinfo=dt.timezone.utc)
    except ValueError:
        return False, open_shares, open_futs, open_ord

    age = (now_utc - ts).total_seconds()
    return (-60 <= age <= ttl_sec), open_shares, open_futs, open_ord


def fetch_dividend_check(base_url: str, mcp_secret: str, timeout: float) -> Dict[str, Any]:
    if not mcp_secret:
        raise RuntimeError("MCP_SECRET is missing")
    url = f"{base_url}/dividend/check"
    req = urllib.request.Request(
        url,
        headers={
            "Authorization": f"Bearer {mcp_secret}",
            "Accept": "application/json",
        },
        method="GET",
    )
    try:
        with open_url(req, timeout=timeout) as resp:
            raw = resp.read()
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"HTTP {exc.code}: {body[:200]}") from exc
    except urllib.error.URLError as exc:
        raise RuntimeError(f"network error: {exc.reason}") from exc

    try:
        parsed = json.loads(raw.decode("utf-8", errors="replace"))
    except json.JSONDecodeError as exc:
        raise RuntimeError(f"invalid JSON: {exc}") from exc
    if not isinstance(parsed, dict):
        raise RuntimeError("dividend check payload is not a JSON object")
    if parsed.get("ok") is False:
        err = parsed.get("error") or "ok=false"
        raise RuntimeError(f"nas error: {err}")
    return parsed


def classify_actions(actions: List[Any]) -> Tuple[List[Dict[str, Any]], List[Dict[str, Any]]]:
    """Split actions into (urgent_actions, normal_actions)."""
    urgent: List[Dict[str, Any]] = []
    normal: List[Dict[str, Any]] = []
    for act in actions:
        if not isinstance(act, dict):
            urgent.append({"type": "UNKNOWN", "raw": str(act)[:80]})
            continue
        act_type = str(act.get("type") or "").strip().upper()
        urgency = str(act.get("urgency") or "normal").strip().lower()
        if act_type in URGENT_ACTION_TYPES or urgency in URGENT_LEVELS:
            urgent.append(act)
        else:
            normal.append(act)
    return urgent, normal


def run_precheck(
    settings: Dict[str, Any],
    *,
    now_utc: Optional[dt.datetime] = None,
    fetcher=fetch_dividend_check,
) -> Tuple[int, str]:
    """Execute zero-token C4 Post precheck and return (exit_code, single_line_summary)."""
    now = now_utc or dt.datetime.now(dt.timezone.utc)
    now_iso = now.isoformat().replace("+00:00", "Z")
    secrets = [settings["mcp_secret"]]
    cache_path: Path = settings["cache_path"]
    previous_cache = read_cache(cache_path)

    try:
        payload = fetcher(settings["base_url"], settings["mcp_secret"], settings["nas_timeout"])
    except Exception as exc:
        err_clean = sanitize_text(str(exc), secrets)
        has_open_risk, prev_sh, prev_fut, prev_ord = cached_has_recent_open_risk(previous_cache, now)
        active_hours = is_moex_dividend_hours(now)
        should_wake = settings["fail_open_on_nas_error"] or (has_open_risk and active_hours)

        record = {
            "fetched_at_utc": now_iso,
            "stage": "stage1_nas_error",
            "decision": "wake" if should_wake else "skip",
            "error": err_clean,
            "last_known_open_shares": prev_sh,
            "last_known_open_futures": prev_fut,
            "last_known_open_orders": prev_ord,
            "last_known_risk_at_utc": (
                previous_cache.get("last_known_risk_at_utc") or previous_cache.get("fetched_at_utc")
                if previous_cache
                else None
            ),
            "payload": previous_cache.get("payload") if previous_cache else None,
        }
        try:
            write_cache_atomic(cache_path, record)
        except OSError:
            pass

        if should_wake:
            return (
                0,
                f"wake: nas_error_fail_open (shares={prev_sh}, futures={prev_fut}, orders={prev_ord}, err={err_clean})",
            )
        return 1, f"skip: nas_error_no_open_risk (err={err_clean})"

    market_open = bool(payload.get("market_open", False))
    session_phase = str(payload.get("session_phase") or "unknown")
    trading_allowed = bool(payload.get("trading_allowed", True))
    actionable = bool(payload.get("actionable", False))
    open_shares = int(payload.get("open_share_slots", 0) or 0)
    open_futures = int(payload.get("open_futures", 0) or 0)
    open_orders = int(payload.get("open_orders", 0) or 0)
    msk_time = str(payload.get("msk_time") or "")
    reasons = payload.get("reasons") if isinstance(payload.get("reasons"), list) else []
    actions = payload.get("actions") if isinstance(payload.get("actions"), list) else []
    urgent_actions, normal_actions = classify_actions(actions)

    def save_state(decision: str, stage: str, note: str = "") -> None:
        rec: Dict[str, Any] = {
            "fetched_at_utc": now_iso,
            "stage": stage,
            "decision": decision,
            "note": sanitize_text(note, secrets),
            "last_known_open_shares": open_shares,
            "last_known_open_futures": open_futures,
            "last_known_open_orders": open_orders,
            "last_known_risk_at_utc": now_iso,
            "payload": payload,
        }
        try:
            write_cache_atomic(cache_path, rec)
        except OSError:
            pass

    if not market_open:
        msg = f"skip: market_closed (phase={session_phase}, msk={msk_time}, shares={open_shares}, futures={open_futures}, orders={open_orders})"
        save_state("skip", "market_closed", note=msg)
        return 1, msg

    if urgent_actions:
        act_types = sorted({str(a.get("type") or "UNKNOWN").upper() for a in urgent_actions})
        reason_str = ",".join(str(r) for r in reasons[:4]) or "urgent"
        msg = (
            f"wake: urgent_dividend_action (types={','.join(act_types)}, "
            f"shares={open_shares}, futures={open_futures}, orders={open_orders}, reasons={reason_str})"
        )
        save_state("wake", "urgent_action", note=msg)
        return 0, sanitize_text(msg, secrets)

    if not actionable:
        msg = (
            f"skip: not_actionable (phase={session_phase}, msk={msk_time}, "
            f"shares={open_shares}, futures={open_futures}, parked={payload.get('parked_value_rub', 0)})"
        )
        save_state("skip", "not_actionable", note=msg)
        return 1, msg

    if not trading_allowed:
        if open_orders > 0 or open_shares > 0 or open_futures > 0:
            msg = (
                f"wake: trading_blocked_with_exposure (reason={payload.get('trading_blocked_reason', '')}, "
                f"shares={open_shares}, futures={open_futures}, orders={open_orders})"
            )
            save_state("wake", "trading_blocked_exposure", note=msg)
            return 0, sanitize_text(msg, secrets)
        msg = f"skip: trading_disabled (reason={payload.get('trading_blocked_reason', '')}, phase={session_phase})"
        save_state("skip", "trading_disabled", note=msg)
        return 1, sanitize_text(msg, secrets)

    act_types = sorted({str(a.get("type") or "ACTION").upper() for a in normal_actions})
    reason_str = ",".join(str(r) for r in reasons[:4]) or "actionable"
    msg = f"wake: dividend_action (types={','.join(act_types) or 'ACTION'}, phase={session_phase}, reasons={reason_str})"
    save_state("wake", "actionable", note=msg)
    return 0, sanitize_text(msg, secrets)


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="dividend_precheck.py",
        description="Zero-token NAS /dividend/check gate for MOEX C4 Post Orca automation --precheck.",
    )
    p.add_argument("--url", help=f"Base URL of invest-daddy (default: {DEFAULT_BASE_URL})")
    p.add_argument("--env-file", help=f"Path to .env file (default: {DEFAULT_ENV_FILE})")
    p.add_argument("--cache-file", help="Path to 0600 local dividend signal snapshot cache JSON")
    p.add_argument("--nas-timeout", type=float, default=DEFAULT_NAS_TIMEOUT, help="HTTP timeout in seconds (default: 15s)")
    p.add_argument("--fail-open-on-nas-error", action="store_true", help="Always exit 0 when NAS /dividend/check fails")
    return p


def main(argv: Optional[List[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    settings = resolve_settings(args)
    code, summary = run_precheck(settings)
    print(summary)
    return code


if __name__ == "__main__":
    sys.exit(main())
