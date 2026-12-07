#!/opt/homebrew/bin/python3
"""Zero-token 24/7 Orca --precheck & deterministic tick driver for Bybit All-Weather strategy.

Runs `bin/bybit-runner --once --json` directly (no external HTTP server required!) so:
  - Every 15 minutes (24/7), real Bybit prices update mark-to-market, paper/live fills,
    trailing catastrophe stops, stale order cancels, and regime/rebalance signals strictly
    through the server-side Go risk engine & audit log.
  - On quiet ticks (no new actions, no new fills/positions change, no regime flip, no alert):
    exits 1 -> Orca logs `skipped_precheck` (0 LLM tokens consumed!).
  - On meaningful events (executed trades/cancels/stops, new fills/closed PnL, regime change,
    drawdown >= alert threshold or circuit breaker, or runner error):
    exits 0 -> wakes the Orca Bot (`bybit-allweather-trader`) to inspect & report in chat!

Security:
  - Never prints or writes API keys, secrets, or MCP_SECRET to stdout, stderr, or cache.
  - Writes snapshot cache atomically with 0600 permissions inside 0700 directory.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

DEFAULT_REPO = Path("/Users/vadimkorolev/orca/workspaces/invest-daddy/bybit-plugin")
DEFAULT_CACHE = Path.home() / ".cache" / "invest-daddy" / "bybit_last_tick.json"
DEFAULT_TIMEOUT = 45.0
DEFAULT_DD_ALERT_PCT = 3.0


def load_env_file(path: Path) -> Dict[str, str]:
    env: Dict[str, str] = {}
    if not path.is_file():
        return env
    for raw in path.read_text(encoding="utf-8", errors="ignore").splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("export "):
            line = line[7:].strip()
        if "=" not in line:
            continue
        k, v = line.split("=", 1)
        val = v.strip()
        if len(val) >= 2 and val[0] == val[-1] and val[0] in ("'", '"'):
            val = val[1:-1]
        env[k.strip()] = val
    return env


def read_json_safe(path: Path) -> Dict[str, Any]:
    try:
        if path.is_file():
            data = json.loads(path.read_text(encoding="utf-8"))
            if isinstance(data, dict):
                return data
    except Exception:
        pass
    return {}


def write_json_atomic(path: Path, payload: Dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    try:
        os.chmod(path.parent, 0o700)
    except OSError:
        pass
    fd, tmp_name = tempfile.mkstemp(prefix=".bybit_tick_", suffix=".tmp", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(payload, f, ensure_ascii=False, indent=2)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp_name, 0o600)
        os.replace(tmp_name, path)
    except Exception:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def extract_paper_fingerprint(data_dir: Path) -> Dict[str, Any]:
    st = read_json_safe(data_dir / "bybit_paper_state.json")
    if not st:
        return {}
    positions = st.get("positions") or {}
    pos_summary = {
        sym: {
            "side": p.get("side"),
            "size": round(float(p.get("size") or 0), 8),
            "avg_price": float(p.get("avg_price") or 0),
            "mark_price": float(p.get("mark_price") or 0),
            "stop_loss": float(p.get("stop_loss") or 0),
        }
        for sym, p in sorted(positions.items())
    }
    open_orders = st.get("open_orders") or {}
    execs = st.get("executions") or []
    closed = st.get("closed_pnls") or []
    return {
        "positions": pos_summary,
        "open_orders_count": len(open_orders),
        "executions_count": len(execs),
        "closed_pnls_count": len(closed),
        "realised_pnl": round(float(st.get("realised_pnl") or 0), 4),
        "fees_paid": round(float(st.get("fees_paid") or 0), 4),
        "last_execution": execs[-1] if execs else None,
        "last_closed_pnl": closed[-1] if closed else None,
    }


def decide_wake(
    prev: Dict[str, Any],
    cur_output: Dict[str, Any],
    paper_fp: Dict[str, Any],
    dd_alert_pct: float = DEFAULT_DD_ALERT_PCT,
) -> Tuple[int, List[str]]:
    """Return (exit_code, reasons). exit_code=0 wakes the Orca bot; 1 skips (0 tokens)."""
    reasons: List[str] = []
    plan = cur_output.get("plan") or {}
    reports = cur_output.get("reports") or []

    # 1. Any action attempted/executed/errored on this tick
    if reports:
        executed = [r for r in reports if r.get("status") == "executed"]
        errored = [r for r in reports if r.get("status") == "error"]
        dry = [r for r in reports if r.get("status") == "dry_run"]
        if executed:
            reasons.append(f"executed_actions={len(executed)}")
        if errored:
            reasons.append(f"action_errors={len(errored)}")
        if dry:
            reasons.append(f"dry_run_actions={len(dry)}")

    # 2. New fills, closed PnLs, or position changes (e.g. PostOnly maker fill or SL hit!)
    prev_fp = prev.get("paper") or {}
    if paper_fp:
        prev_exec = int(prev_fp.get("executions_count") or 0)
        cur_exec = int(paper_fp.get("executions_count") or 0)
        if prev and cur_exec > prev_exec:
            reasons.append(f"new_fills={cur_exec - prev_exec}")

        prev_closed = int(prev_fp.get("closed_pnls_count") or 0)
        cur_closed = int(paper_fp.get("closed_pnls_count") or 0)
        if prev and cur_closed > prev_closed:
            reasons.append(f"new_closed_pnls={cur_closed - prev_closed}")

        if prev and prev_fp.get("positions") != paper_fp.get("positions"):
            reasons.append("positions_changed")

    # 3. Market regime flip (BULL / ROTATION / BEAR)
    prev_regime = (prev.get("plan") or {}).get("regime")
    cur_regime = plan.get("regime")
    if prev_regime and cur_regime and prev_regime != cur_regime:
        reasons.append(f"regime_changed:{prev_regime}->{cur_regime}")

    # 4. Drawdown alert or circuit breaker transition
    cur_dd = float(plan.get("drawdown_pct") or 0.0)
    prev_dd = float((prev.get("plan") or {}).get("drawdown_pct") or 0.0)
    if plan.get("circuit_breaker_hit") and not (prev.get("plan") or {}).get("circuit_breaker_hit"):
        reasons.append(f"circuit_breaker_triggered(dd={cur_dd:.2f}%)")
    elif cur_dd >= dd_alert_pct and (not prev or cur_dd - prev_dd >= 1.0 or prev_dd < dd_alert_pct):
        reasons.append(f"drawdown_alert({cur_dd:.2f}%)")

    # 5. Live mode: directional/carry weights changed while holding positions
    if not paper_fp and prev:
        prev_pos = {
            a.get("symbol"): round(float(a.get("current_dir_weight") or 0), 3)
            for a in ((prev.get("plan") or {}).get("assets") or [])
        }
        cur_pos = {
            a.get("symbol"): round(float(a.get("current_dir_weight") or 0), 3)
            for a in (plan.get("assets") or [])
        }
        if prev_pos != cur_pos:
            reasons.append("live_positions_changed")

    return (0, reasons) if reasons else (1, ["quiet_tick"])


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(description="Bybit 24/7 zero-token Orca tick & precheck")
    parser.add_argument("--repo", default=str(DEFAULT_REPO), help="Path to invest-daddy bybit-plugin repo")
    parser.add_argument("--env-file", default="", help="Path to .env (defaults to <repo>/.env)")
    parser.add_argument("--cache-file", default=str(DEFAULT_CACHE), help="Snapshot cache JSON path")
    parser.add_argument("--dry-run", action="store_true", help="Pass --dry-run to bybit-runner")
    parser.add_argument("--timeout", type=float, default=DEFAULT_TIMEOUT, help="Runner timeout seconds")
    parser.add_argument("--dd-alert-pct", type=float, default=DEFAULT_DD_ALERT_PCT, help="Drawdown wake threshold %%")
    args = parser.parse_args(argv)

    repo = Path(args.repo).resolve()
    env_file = Path(args.env_file).resolve() if args.env_file else (repo / ".env")
    cache_file = Path(args.cache_file).expanduser()
    runner_bin = repo / "bin" / "bybit-runner"

    if not runner_bin.is_file():
        print(f"bybit_orca_tick: binary missing: {runner_bin} (run go build ./cmd/bybit-runner)", file=sys.stderr)
        return 0  # wake bot to notify owner!

    child_env = os.environ.copy()
    child_env.update(load_env_file(env_file))

    cmd = [str(runner_bin), "--once", "--json"]
    if args.dry_run:
        cmd.append("--dry-run")

    prev = read_json_safe(cache_file)
    try:
        proc = subprocess.run(
            cmd,
            cwd=str(repo),
            env=child_env,
            capture_output=True,
            text=True,
            timeout=args.timeout,
            check=False,
        )
    except Exception as e:
        err_payload = {
            "ts": dt.datetime.now(dt.timezone.utc).isoformat(),
            "ok": False,
            "error": f"runner invocation failed: {e}",
            "wake_reasons": ["runner_exception"],
        }
        write_json_atomic(cache_file, err_payload)
        print(f"wake(error): {e}")
        return 0

    stdout_lines = [ln.strip() for ln in (proc.stdout or "").splitlines() if ln.strip()]
    parsed: Dict[str, Any] = {}
    for ln in reversed(stdout_lines):
        if ln.startswith("{") and ln.endswith("}"):
            try:
                parsed = json.loads(ln)
                break
            except Exception:
                continue

    if proc.returncode != 0 or not parsed:
        err_tail = (proc.stderr or "").strip().splitlines()[-3:]
        err_msg = " | ".join(err_tail) if err_tail else f"exit={proc.returncode}"
        write_json_atomic(cache_file, {
            "ts": dt.datetime.now(dt.timezone.utc).isoformat(),
            "ok": False,
            "returncode": proc.returncode,
            "error": err_msg,
            "wake_reasons": ["runner_error"],
        })
        print(f"wake(runner_error): rc={proc.returncode} {err_msg}")
        return 0

    cache_dir = Path(child_env.get("CACHE_DIR") or "./data")
    if not cache_dir.is_absolute():
        cache_dir = (repo / cache_dir).resolve()
    paper_fp = extract_paper_fingerprint(cache_dir) if parsed.get("mode") == "paper" else {}

    code, reasons = decide_wake(prev, parsed, paper_fp, dd_alert_pct=args.dd_alert_pct)
    plan = parsed.get("plan") or {}

    snapshot = {
        "ts": dt.datetime.now(dt.timezone.utc).isoformat(),
        "ok": True,
        "mode": parsed.get("mode"),
        "dry_run": args.dry_run,
        "wake_code": code,
        "wake_reasons": reasons,
        "plan": {
            "timestamp": plan.get("timestamp"),
            "regime": plan.get("regime"),
            "breadth": plan.get("breadth"),
            "breadth_above_ema50": plan.get("breadth_above_ema50"),
            "breadth_total": plan.get("breadth_total"),
            "equity_usdt": plan.get("equity_usdt"),
            "drawdown_pct": plan.get("drawdown_pct"),
            "daily_return_pct": plan.get("daily_return_pct"),
            "risk_throttle_scale": plan.get("risk_throttle_scale"),
            "circuit_breaker_hit": plan.get("circuit_breaker_hit"),
            "target_gross_directional": plan.get("target_gross_directional"),
            "target_net_directional": plan.get("target_net_directional"),
            "target_carry_alloc": plan.get("target_carry_alloc"),
            "actionable": plan.get("actionable"),
            "actions_count": len(plan.get("actions") or []),
            "assets": [
                {
                    "symbol": a.get("symbol"),
                    "eligibility": a.get("eligibility"),
                    "current_dir_weight": a.get("current_dir_weight"),
                    "target_dir_weight": a.get("target_dir_weight"),
                    "current_carry_weight": a.get("current_carry_weight"),
                    "target_carry_weight": a.get("target_carry_weight"),
                    "suggested_stop_loss": a.get("suggested_stop_loss"),
                }
                for a in (plan.get("assets") or [])
                if (a.get("current_dir_weight") or 0) != 0
                or (a.get("target_dir_weight") or 0) != 0
                or (a.get("current_carry_weight") or 0) != 0
                or (a.get("target_carry_weight") or 0) != 0
            ],
        },
        "reports": parsed.get("reports") or [],
        "paper": paper_fp,
    }
    write_json_atomic(cache_file, snapshot)

    eq = float(plan.get("equity_usdt") or 0)
    dd = float(plan.get("drawdown_pct") or 0)
    regime = plan.get("regime") or "UNKNOWN"
    tag = "wake" if code == 0 else "skip"
    print(f"{tag}({','.join(reasons)}): mode={parsed.get('mode')} regime={regime} eq=${eq:.2f} dd={dd:.2f}%")
    return code


if __name__ == "__main__":
    raise SystemExit(main())
