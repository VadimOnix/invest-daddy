#!/usr/bin/env python3
"""Two-stage Orca automation --precheck gate for MOEX intraday trading.

Exit code contract (Orca --precheck):
  0 -> wake the Orca trading bot / automation run
  1 -> skip the run (skipped_precheck, 0 Orca LLM tokens consumed)

Stage 1 (0 LLM tokens):
  GET <INVEST_DADDY_URL>/signals/check with Authorization: Bearer <MCP_SECRET>.
  - If market_open == false -> exit 1 (skip).
  - If market_open == true and eod_flatten_window == true with open_positions/open_orders > 0
    -> exit 0 unconditionally (emergency EOD flatten override).
  - If actionable == false -> exit 1 (skip).
  - If open_positions > 0 OR any urgent/non-BUY_CANDIDATE signal exists
    (STOP_LOSS, TAKE_PROFIT, TIME_STOP_EOD, STALE_ORDER, sell, high/critical urgency)
    -> exit 0 unconditionally, ALWAYS bypassing DeepSeek triage.

Stage 2 (Optional DeepSeek API triage, <$0.0002/call, ONLY for pure BUY_CANDIDATE
when open_positions == 0):
  - If DEEPSEEK_API_KEY is unset -> exit 0 immediately (hand off to Orca's cheap
    antigravity gemini-4-hydrogen model).
  - If DEEPSEEK_API_KEY is set -> POST https://api.deepseek.com/chat/completions
    (deepseek-chat, temperature=0, max_tokens=150, response_format=json_object).
    act=false -> exit 1; act=true -> exit 0; API error -> fail-open by default (exit 0).

Network resilience for open risk:
  - If NAS /signals/check fails while the local cache recorded open_positions > 0 or
    open_orders > 0 within the last 12 hours during MOEX weekday hours (06:50-23:55 MSK),
    fails OPEN (exit 0) and preserves last_known_open_positions/open_orders in cache so
    subsequent ticks never drop risk protection.

Security:
  - Never prints or writes MCP_SECRET or DEEPSEEK_API_KEY to stdout, stderr, or cache.
  - Writes local signal snapshot cache atomically with 0600 file / 0700 directory mode.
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
DEFAULT_DEEPSEEK_ENV_FILE = str(Path.home() / ".config" / "invest-daddy" / "deepseek.env")
DEFAULT_DEEPSEEK_URL = "https://api.deepseek.com/chat/completions"
DEFAULT_DEEPSEEK_MODEL = "deepseek-chat"
DEFAULT_NAS_TIMEOUT = 10.0
DEFAULT_DEEPSEEK_TIMEOUT = 10.0
OPEN_RISK_CACHE_TTL_SEC = 12 * 3600

ENTRY_ONLY_SIGNAL_TYPES = {"BUY_CANDIDATE"}
URGENT_LEVELS = {"high", "critical", "urgent"}
MSK_TZ = dt.timezone(dt.timedelta(hours=3))

DEEPSEEK_SYSTEM_PROMPT = (
    "You are a strict MOEX intraday long-only equities trade filter (deposit ~50k RUB, "
    "idle cash parked in TMON@ money-market ETF and auto-unparked on entry, "
    "limit orders only, Premium tariff 8 bps round-trip + spread, MTF VWAP/EMA21 Pullback). "
    "Evaluate BUY_CANDIDATE signals and decide whether it is worth waking the execution bot. "
    "Reject weak/noisy setups: spread_bps > 6.0, imbalance < -0.15, price <= vwap_session, "
    "rsi14 outside [35, 52], volume_ratio < 0.80, atr14_15m_pct (15m ATR14%) outside [0.15, 1.20], "
    "entry_window_open == false or minutes_to_main_close < 55 (main close 18:55 MSK), "
    "or insufficient remaining daily order/turnover budget for entry+exit. "
    "Note: free_rub may be low when cash is parked in TMON@ (check effective_free_rub / unpark_lots). "
    "Respond ONLY with a JSON object: "
    '{"act": true|false, "confidence": 0.0-1.0, "ticker": "TICKER", "reason": "<=100 chars"}.'
)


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
    """Bypass proxies for LAN/loopback hosts (e.g. NAS), keep default proxy for public APIs."""
    if is_private_or_loopback_host(req.full_url):
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        return opener.open(req, timeout=timeout)
    return urllib.request.urlopen(req, timeout=timeout)


def default_cache_path() -> Path:
    xdg = os.environ.get("XDG_CACHE_HOME", "").strip()
    base = Path(xdg) if xdg else (Path.home() / ".cache")
    return base / "invest-daddy" / "last_signal.json"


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


def parse_bool_str(value: str, default: bool) -> bool:
    v = (value or "").strip().lower()
    if not v:
        return default
    if v in ("1", "true", "yes", "on"):
        return True
    if v in ("0", "false", "no", "off"):
        return False
    return default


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
    ds_env_path = Path(os.environ.get("DEEPSEEK_ENV_FILE") or DEFAULT_DEEPSEEK_ENV_FILE)

    file_vars = load_dotenv(env_path)
    ds_file_vars = load_dotenv(ds_env_path)

    def get_var(name: str, default: str = "") -> str:
        ev = os.environ.get(name)
        if ev is not None and ev.strip() != "":
            return ev.strip()
        if name in file_vars and file_vars[name].strip() != "":
            return file_vars[name].strip()
        if name in ds_file_vars and ds_file_vars[name].strip() != "":
            return ds_file_vars[name].strip()
        return default

    base_url = (args.url or get_var("INVEST_DADDY_URL", DEFAULT_BASE_URL)).strip().rstrip("/")
    if base_url.endswith("/signals/check"):
        base_url = base_url[: -len("/signals/check")].rstrip("/")
    elif base_url.endswith("/mcp"):
        base_url = base_url[: -len("/mcp")].rstrip("/")

    cache_raw = args.cache_file or get_var("PRECHECK_CACHE_FILE", "")
    cache_path = Path(cache_raw) if cache_raw else default_cache_path()

    ds_fail_open = parse_bool_str(get_var("DEEPSEEK_FAIL_OPEN", "true"), True)
    if args.deepseek_fail_closed:
        ds_fail_open = False

    return {
        "base_url": base_url,
        "mcp_secret": get_var("MCP_SECRET", ""),
        "deepseek_api_key": "" if args.skip_deepseek else get_var("DEEPSEEK_API_KEY", ""),
        "deepseek_url": get_var("DEEPSEEK_API_URL", DEFAULT_DEEPSEEK_URL),
        "deepseek_model": get_var("DEEPSEEK_MODEL", DEFAULT_DEEPSEEK_MODEL),
        "deepseek_fail_open": ds_fail_open,
        "fail_open_on_nas_error": bool(args.fail_open_on_nas_error),
        "nas_timeout": float(args.nas_timeout),
        "deepseek_timeout": float(args.deepseek_timeout),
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
    fd, tmp_name = tempfile.mkstemp(prefix=".last_signal.", suffix=".tmp", dir=str(parent))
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


def is_moex_active_hours(now_utc: dt.datetime) -> bool:
    """Weekday 06:50-23:55 MSK window (covers morning, main, evening MOEX sessions)."""
    msk = now_utc.astimezone(MSK_TZ)
    if msk.weekday() >= 5:
        return False
    hhmm = msk.hour * 60 + msk.minute
    return (6 * 60 + 50) <= hhmm <= (23 * 60 + 55)


def cached_has_recent_open_risk(
    cached: Optional[Dict[str, Any]], now_utc: dt.datetime, ttl_sec: int = OPEN_RISK_CACHE_TTL_SEC
) -> Tuple[bool, int, int]:
    """Return (has_open_risk, open_positions, open_orders) from a fresh cache snapshot."""
    if not cached:
        return False, 0, 0

    open_pos = int(cached.get("last_known_open_positions", 0) or 0)
    open_ord = int(cached.get("last_known_open_orders", 0) or 0)
    if open_pos <= 0 and open_ord <= 0:
        payload = cached.get("payload")
        if isinstance(payload, dict):
            open_pos = int(payload.get("open_positions", 0) or 0)
            open_ord = int(payload.get("open_orders", 0) or 0)

    if open_pos <= 0 and open_ord <= 0:
        return False, 0, 0

    ts_raw = cached.get("last_known_risk_at_utc") or cached.get("fetched_at_utc")
    if not isinstance(ts_raw, str):
        return False, open_pos, open_ord
    try:
        ts = dt.datetime.fromisoformat(ts_raw.replace("Z", "+00:00"))
        if ts.tzinfo is None:
            ts = ts.replace(tzinfo=dt.timezone.utc)
    except ValueError:
        return False, open_pos, open_ord

    age = (now_utc - ts).total_seconds()
    return (-60 <= age <= ttl_sec), open_pos, open_ord


def fetch_signals(base_url: str, mcp_secret: str, timeout: float) -> Dict[str, Any]:
    if not mcp_secret:
        raise RuntimeError("MCP_SECRET is missing")
    url = f"{base_url}/signals/check"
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
        raise RuntimeError("signals payload is not a JSON object")
    if parsed.get("ok") is False:
        err = parsed.get("error") or "ok=false"
        raise RuntimeError(f"nas error: {err}")
    return parsed


def classify_signals(signals: List[Any]) -> Tuple[List[Dict[str, Any]], List[Dict[str, Any]]]:
    """Split signals into (urgent_signals, entry_only_buy_signals).

    Fail-safe: anything not explicitly a normal-urgency BUY_CANDIDATE is treated as urgent.
    """
    urgent: List[Dict[str, Any]] = []
    buy_only: List[Dict[str, Any]] = []
    for sig in signals:
        if not isinstance(sig, dict):
            urgent.append({"type": "UNKNOWN", "raw": str(sig)[:80]})
            continue
        sig_type = str(sig.get("type") or sig.get("kind") or "").strip().upper()
        direction = str(sig.get("direction") or "").strip().lower()
        urgency = str(sig.get("urgency") or "normal").strip().lower()
        if sig_type in ENTRY_ONLY_SIGNAL_TYPES and direction != "sell" and urgency not in URGENT_LEVELS:
            buy_only.append(sig)
        else:
            urgent.append(sig)
    return urgent, buy_only


def compact_buy_context(payload: Dict[str, Any], buy_signals: List[Dict[str, Any]]) -> Dict[str, Any]:
    """Build a minimal token-efficient JSON summary for DeepSeek Stage-2 triage."""
    fields = (
        "type",
        "ticker",
        "price",
        "suggested_limit_price",
        "suggested_lots",
        "stop_price",
        "take_profit_price",
        "spread_bps",
        "imbalance",
        "vwap_session",
        "ema9",
        "ema21",
        "ema50",
        "rsi14",
        "volume_ratio",
        "required_cash_rub",
        "unpark_ticker",
        "unpark_lots",
        "reason",
    )
    compact_signals = []
    for sig in buy_signals[:10]:
        item = {k: sig[k] for k in fields if k in sig}
        # Signal.ATR14 / Signal.ATRPct in invest-daddy scanner.go are 15m ATR14 values;
        # expose under explicit 15m names so DeepSeek never confuses them with 5m ATR.
        if "atr14_15m" in sig:
            item["atr14_15m"] = sig["atr14_15m"]
        elif "atr14" in sig:
            item["atr14_15m"] = sig["atr14"]
        if "atr14_15m_pct" in sig:
            item["atr14_15m_pct"] = sig["atr14_15m_pct"]
        elif "atr_pct" in sig:
            item["atr14_15m_pct"] = sig["atr_pct"]
        compact_signals.append(item)
    return {
        "msk_time": payload.get("msk_time"),
        "session_phase": payload.get("session_phase"),
        "entry_window_open": payload.get("entry_window_open"),
        "minutes_to_main_close": payload.get("minutes_to_main_close"),
        "orders_remaining_today": payload.get("orders_remaining_today"),
        "turnover_remaining_today_rub": payload.get("turnover_remaining_today_rub"),
        "free_rub": payload.get("free_rub"),
        "parked_cash_rub": payload.get("parked_cash_rub"),
        "effective_free_rub": payload.get("effective_free_rub"),
        "signals": compact_signals,
    }


def call_deepseek_triage(
    api_url: str,
    api_key: str,
    model: str,
    context_obj: Dict[str, Any],
    timeout: float,
) -> Dict[str, Any]:
    """Call DeepSeek Chat Completions in strict JSON mode."""
    body = {
        "model": model,
        "temperature": 0,
        "max_tokens": 150,
        "response_format": {"type": "json_object"},
        "messages": [
            {"role": "system", "content": DEEPSEEK_SYSTEM_PROMPT},
            {"role": "user", "content": json.dumps(context_obj, ensure_ascii=False, separators=(",", ":"))},
        ],
    }
    req = urllib.request.Request(
        api_url,
        data=json.dumps(body, ensure_ascii=False).encode("utf-8"),
        headers={
            "Authorization": f"Bearer {api_key}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
        method="POST",
    )
    try:
        with open_url(req, timeout=timeout) as resp:
            raw = resp.read()
    except urllib.error.HTTPError as exc:
        err_body = exc.read().decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"DeepSeek HTTP {exc.code}: {err_body[:200]}") from exc
    except urllib.error.URLError as exc:
        raise RuntimeError(f"DeepSeek network error: {exc.reason}") from exc

    parsed = json.loads(raw.decode("utf-8", errors="replace"))
    choices = parsed.get("choices")
    if not isinstance(choices, list) or not choices:
        raise RuntimeError("DeepSeek response missing choices")
    msg = choices[0].get("message") if isinstance(choices[0], dict) else None
    content = msg.get("content") if isinstance(msg, dict) else None
    if not isinstance(content, str) or not content.strip():
        raise RuntimeError("DeepSeek response missing message content")

    verdict = json.loads(content)
    if not isinstance(verdict, dict) or not isinstance(verdict.get("act"), bool):
        raise RuntimeError("DeepSeek JSON missing boolean 'act' field")
    return verdict


def run_precheck(
    settings: Dict[str, Any],
    *,
    now_utc: Optional[dt.datetime] = None,
    signals_fetcher=fetch_signals,
    deepseek_caller=call_deepseek_triage,
) -> Tuple[int, str]:
    """Execute Stage 1 + Stage 2 precheck and return (exit_code, single_line_summary)."""
    now = now_utc or dt.datetime.now(dt.timezone.utc)
    now_iso = now.isoformat().replace("+00:00", "Z")
    secrets = [settings["mcp_secret"], settings["deepseek_api_key"]]
    cache_path: Path = settings["cache_path"]
    previous_cache = read_cache(cache_path)

    # --- Stage 1: Fetch NAS /signals/check ---
    try:
        payload = signals_fetcher(settings["base_url"], settings["mcp_secret"], settings["nas_timeout"])
    except Exception as exc:
        err_clean = sanitize_text(str(exc), secrets)
        has_open_risk, prev_pos, prev_ord = cached_has_recent_open_risk(previous_cache, now)
        active_hours = is_moex_active_hours(now)
        should_wake = settings["fail_open_on_nas_error"] or (has_open_risk and active_hours)

        record = {
            "fetched_at_utc": now_iso,
            "stage": "stage1_nas_error",
            "decision": "wake" if should_wake else "skip",
            "error": err_clean,
            "last_known_open_positions": prev_pos,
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
                f"wake: nas_error_fail_open (open_positions={prev_pos}, open_orders={prev_ord}, err={err_clean})",
            )
        return 1, f"skip: nas_error_no_open_risk (err={err_clean})"

    market_open = bool(payload.get("market_open", False))
    session_phase = str(payload.get("session_phase") or "unknown")
    eod_flatten_window = bool(payload.get("eod_flatten_window", False))
    trading_allowed = bool(payload.get("trading_allowed", True))
    daily_loss_halted = bool(payload.get("daily_loss_halted", False))
    actionable = bool(payload.get("actionable", False))
    open_positions = int(payload.get("open_positions", 0) or 0)
    open_orders = int(payload.get("open_orders", 0) or 0)
    msk_time = str(payload.get("msk_time") or "")
    reasons = payload.get("reasons") if isinstance(payload.get("reasons"), list) else []
    signals = payload.get("signals") if isinstance(payload.get("signals"), list) else []
    urgent_signals, buy_signals = classify_signals(signals)

    def save_state(decision: str, stage: str, triage: Optional[Dict[str, Any]] = None, note: str = "") -> None:
        rec: Dict[str, Any] = {
            "fetched_at_utc": now_iso,
            "stage": stage,
            "decision": decision,
            "note": sanitize_text(note, secrets),
            "last_known_open_positions": open_positions,
            "last_known_open_orders": open_orders,
            "last_known_risk_at_utc": now_iso,
            "deepseek_triage": triage,
            "payload": payload,
        }
        try:
            write_cache_atomic(cache_path, rec)
        except OSError:
            pass

    # --- Stage 1 Gate: Market closed ---
    if not market_open:
        msg = f"skip: market_closed (phase={session_phase}, msk={msk_time}, open_positions={open_positions}, open_orders={open_orders})"
        save_state("skip", "stage1_market_closed", note=msg)
        return 1, msg

    # --- Stage 1 Safety Override: EOD flatten window (or evening fail-safe) with open exposure ---
    if (eod_flatten_window or session_phase == "evening") and (open_positions > 0 or open_orders > 0):
        msg = (
            f"wake: eod_flatten_override (phase={session_phase}, open_positions={open_positions}, "
            f"open_orders={open_orders}, msk={msk_time})"
        )
        save_state("wake", "stage1_eod_override", note=msg)
        return 0, msg

    # --- Stage 1 Defense-in-Depth: Urgent signals ALWAYS wake BEFORE actionable check ---
    if urgent_signals:
        sig_types = sorted(
            {
                str(s.get("type") or s.get("kind") or "UNKNOWN").upper()
                for s in urgent_signals
                if isinstance(s, dict)
            }
        )
        reason_str = ",".join(str(r) for r in reasons[:4]) or "urgent"
        msg = (
            f"wake: urgent_risk_bypass (types={','.join(sig_types) or 'UNKNOWN'}, "
            f"open_positions={open_positions}, open_orders={open_orders}, reasons={reason_str})"
        )
        save_state("wake", "stage1_urgent_bypass", note=msg)
        return 0, sanitize_text(msg, secrets)

    # --- Stage 1 Gate: Nothing actionable ---
    if not actionable:
        msg = f"skip: not_actionable (phase={session_phase}, msk={msk_time}, open_positions={open_positions}, open_orders={open_orders})"
        save_state("skip", "stage1_not_actionable", note=msg)
        return 1, msg

    # --- Stage 1 Unconditional Risk Bypass (NEVER let DeepSeek block risk management/exits) ---
    if open_positions > 0 or not buy_signals:
        sig_types = sorted(
            {
                str(s.get("type") or s.get("kind") or "UNKNOWN").upper()
                for s in signals
                if isinstance(s, dict)
            }
        )
        reason_str = ",".join(str(r) for r in reasons[:4]) or "open_risk"
        msg = (
            f"wake: urgent_risk_bypass (types={','.join(sig_types) or 'NONE'}, "
            f"open_positions={open_positions}, open_orders={open_orders}, reasons={reason_str})"
        )
        save_state("wake", "stage1_urgent_bypass", note=msg)
        return 0, sanitize_text(msg, secrets)

    # --- Stage 1 Gate: Pure BUY_CANDIDATE when trading halted/disabled ---
    if not trading_allowed or daily_loss_halted:
        if open_orders > 0:
            msg = (
                f"wake: halted_with_open_orders (trading_allowed={trading_allowed}, "
                f"daily_loss_halted={daily_loss_halted}, open_orders={open_orders}, phase={session_phase})"
            )
            save_state("wake", "stage1_halted_open_orders", note=msg)
            return 0, msg
        msg = (
            f"skip: entry_blocked (trading_allowed={trading_allowed}, "
            f"daily_loss_halted={daily_loss_halted}, phase={session_phase})"
        )
        save_state("skip", "stage1_entry_blocked", note=msg)
        return 1, msg

    # --- Stage 2: Optional DeepSeek API Triage (pure BUY_CANDIDATE, open_positions == 0) ---
    tickers = ",".join(str(s.get("ticker") or s.get("uid") or "?") for s in buy_signals[:5])
    if not settings["deepseek_api_key"]:
        msg = f"wake: buy_candidate_no_deepseek (tickers={tickers}, phase={session_phase})"
        save_state("wake", "stage1_pass_no_deepseek", note=msg)
        return 0, sanitize_text(msg, secrets)

    triage_ctx = compact_buy_context(payload, buy_signals)
    try:
        verdict = deepseek_caller(
            settings["deepseek_url"],
            settings["deepseek_api_key"],
            settings["deepseek_model"],
            triage_ctx,
            settings["deepseek_timeout"],
        )
    except Exception as exc:
        err_clean = sanitize_text(str(exc), secrets)
        if settings["deepseek_fail_open"]:
            msg = f"wake: deepseek_error_fail_open (tickers={tickers}, err={err_clean})"
            save_state("wake", "stage2_deepseek_error_fail_open", triage={"error": err_clean}, note=msg)
            return 0, msg
        msg = f"skip: deepseek_error_fail_closed (tickers={tickers}, err={err_clean})"
        save_state("skip", "stage2_deepseek_error_fail_closed", triage={"error": err_clean}, note=msg)
        return 1, msg

    act = verdict["act"]
    conf = verdict.get("confidence", "")
    v_ticker = str(verdict.get("ticker") or tickers)
    v_reason = sanitize_text(str(verdict.get("reason") or ""), secrets)
    if act:
        msg = f"wake: deepseek_approved (ticker={v_ticker}, conf={conf}, reason={v_reason})"
        save_state("wake", "stage2_deepseek_approved", triage=verdict, note=msg)
        return 0, msg

    msg = f"skip: deepseek_rejected (ticker={v_ticker}, conf={conf}, reason={v_reason})"
    save_state("skip", "stage2_deepseek_rejected", triage=verdict, note=msg)
    return 1, msg


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="intraday_precheck.py",
        description="Zero-token NAS signal gate + optional DeepSeek API triage for Orca --precheck.",
    )
    p.add_argument("--url", help=f"Base URL of invest-daddy (default: {DEFAULT_BASE_URL})")
    p.add_argument("--env-file", help=f"Path to .env file (default: {DEFAULT_ENV_FILE})")
    p.add_argument("--cache-file", help="Path to 0600 local signal snapshot cache JSON")
    p.add_argument("--nas-timeout", type=float, default=DEFAULT_NAS_TIMEOUT, help="Stage 1 HTTP timeout (default: 10s)")
    p.add_argument("--deepseek-timeout", type=float, default=DEFAULT_DEEPSEEK_TIMEOUT, help="Stage 2 HTTP timeout (default: 10s)")
    p.add_argument("--skip-deepseek", action="store_true", help="Skip Stage 2 DeepSeek triage even if DEEPSEEK_API_KEY is set")
    p.add_argument("--deepseek-fail-closed", action="store_true", help="Exit 1 instead of 0 when DeepSeek API errors")
    p.add_argument("--fail-open-on-nas-error", action="store_true", help="Always exit 0 when NAS /signals/check fails")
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
