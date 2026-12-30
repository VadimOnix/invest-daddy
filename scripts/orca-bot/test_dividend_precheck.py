#!/usr/bin/env python3
"""Unit tests for dividend_precheck.py and C4 Post dividend CLI commands in mcp_cli.py."""

from __future__ import annotations

import datetime as dt
import stat
import sys
import tempfile
import unittest
from pathlib import Path
from typing import Any, Dict

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import dividend_precheck
import mcp_cli


def make_dividend_payload(**overrides: Any) -> Dict[str, Any]:
    base: Dict[str, Any] = {
        "ok": True,
        "strategy": "C4_POST_DIVIDEND_HEDGE",
        "account_id": "2306508045",
        "timestamp": "2026-12-30T10:15:00Z",
        "msk_time": "2026-12-30T13:15:00+03:00",
        "market_open": True,
        "session_phase": "main",
        "entry_window_open": True,
        "trading_allowed": True,
        "allow_hedged_futures": True,
        "actionable": False,
        "reasons": [],
        "total_rub": 601447.0,
        "free_rub": 508.03,
        "parked_uid": "d608ce11-401c-4052-9aba-c72d61146337",
        "parked_ticker": "SBFR",
        "parked_lots": 37095,
        "parked_value_rub": 600939.0,
        "spot_shares_value_rub": 0.0,
        "future_short_notional_rub": 0.0,
        "required_margin_reserve_rub": 0.0,
        "open_share_slots": 0,
        "max_slots": 5,
        "open_futures": 0,
        "open_orders": 0,
        "orders_remaining_today": 32,
        "turnover_remaining_today_rub": 1500000.0,
        "actions": [],
    }
    base.update(overrides)
    return base


class TestDividendPrecheckAndCLI(unittest.TestCase):
    def setUp(self) -> None:
        self.tmpdir = tempfile.TemporaryDirectory()
        self.cache_path = Path(self.tmpdir.name) / "cache" / "last_dividend_signal.json"
        self.secret_mcp = "super_secret_dividend_mcp_token_1234567890"
        self.weekday_now = dt.datetime(2026, 12, 30, 10, 15, 0, tzinfo=dt.timezone.utc)

    def tearDown(self) -> None:
        self.tmpdir.cleanup()

    def base_settings(self, **overrides: Any) -> Dict[str, Any]:
        s: Dict[str, Any] = {
            "base_url": "http://127.0.0.1:18080",
            "mcp_secret": self.secret_mcp,
            "fail_open_on_nas_error": False,
            "nas_timeout": 5.0,
            "cache_path": self.cache_path,
        }
        s.update(overrides)
        return s

    def test_idle_parked_in_sbfr_skips_with_0600_cache(self) -> None:
        code, summary = dividend_precheck.run_precheck(
            self.base_settings(),
            now_utc=self.weekday_now,
            fetcher=lambda *_: make_dividend_payload(actionable=False),
        )
        self.assertEqual(code, 1)
        self.assertIn("not_actionable", summary)
        self.assertEqual(stat.S_IMODE(self.cache_path.stat().st_mode), 0o600)

    def test_market_closed_skips(self) -> None:
        code, summary = dividend_precheck.run_precheck(
            self.base_settings(),
            now_utc=self.weekday_now,
            fetcher=lambda *_: make_dividend_payload(market_open=False, session_phase="closed_weekend"),
        )
        self.assertEqual(code, 1)
        self.assertIn("market_closed", summary)

    def test_urgent_actions_always_wake(self) -> None:
        for act_type in ("DIV_ROLL_HEDGE", "DIV_EXIT_PAIR", "DIV_HEDGE_REPAIR", "DIV_ACTIVE_ORDER"):
            code, summary = dividend_precheck.run_precheck(
                self.base_settings(),
                now_utc=self.weekday_now,
                fetcher=lambda *_, at=act_type: make_dividend_payload(
                    actionable=True,
                    open_share_slots=1,
                    open_futures=1,
                    reasons=[f"{at}:SBER"],
                    actions=[{"type": at, "urgency": "high", "ticker": "SBER"}],
                ),
            )
            self.assertEqual(code, 0)
            self.assertIn("urgent_dividend_action", summary)
            self.assertIn(act_type, summary)

    def test_entry_and_cash_park_wake_when_trading_allowed(self) -> None:
        code, summary = dividend_precheck.run_precheck(
            self.base_settings(),
            now_utc=self.weekday_now,
            fetcher=lambda *_: make_dividend_payload(
                actionable=True,
                reasons=["DIV_ENTRY_PAIR:SBER"],
                actions=[{"type": "DIV_ENTRY_PAIR", "urgency": "normal", "ticker": "SBER"}],
            ),
        )
        self.assertEqual(code, 0)
        self.assertIn("DIV_ENTRY_PAIR", summary)

    def test_trading_disabled_without_exposure_skips(self) -> None:
        code, summary = dividend_precheck.run_precheck(
            self.base_settings(),
            now_utc=self.weekday_now,
            fetcher=lambda *_: make_dividend_payload(
                trading_allowed=False,
                trading_blocked_reason="kill switch active",
                actionable=True,
                actions=[{"type": "DIV_ENTRY_PAIR", "urgency": "normal"}],
            ),
        )
        self.assertEqual(code, 1)
        self.assertIn("trading_disabled", summary)

    def test_nas_error_fails_open_when_open_shares_or_futures_cached(self) -> None:
        t1 = dt.datetime(2026, 12, 30, 9, 30, 0, tzinfo=dt.timezone.utc)
        dividend_precheck.run_precheck(
            self.base_settings(),
            now_utc=t1,
            fetcher=lambda *_: make_dividend_payload(open_share_slots=1, open_futures=1, actionable=False),
        )
        t2 = dt.datetime(2026, 12, 30, 10, 0, 0, tzinfo=dt.timezone.utc)
        code, summary = dividend_precheck.run_precheck(
            self.base_settings(),
            now_utc=t2,
            fetcher=lambda *_: (_ for _ in ()).throw(RuntimeError(f"nas down {self.secret_mcp}")),
        )
        self.assertEqual(code, 0)
        self.assertIn("nas_error_fail_open", summary)
        self.assertNotIn(self.secret_mcp, summary)

    def test_nas_error_skips_when_flat_in_sbfr(self) -> None:
        code, summary = dividend_precheck.run_precheck(
            self.base_settings(),
            now_utc=self.weekday_now,
            fetcher=lambda *_: (_ for _ in ()).throw(RuntimeError(f"timeout {self.secret_mcp}")),
        )
        self.assertEqual(code, 1)
        self.assertIn("nas_error_no_open_risk", summary)
        self.assertNotIn(self.secret_mcp, summary)

    def test_mcp_cli_dividend_subcommands(self) -> None:
        parser = mcp_cli.build_parser()

        args = parser.parse_args(["futures-margin", "MMH7"])
        tool, params = mcp_cli.map_subcommand_to_tool(args, "2306508045")
        self.assertEqual(tool, "get_futures_margin")
        self.assertEqual(params, {"id": "MMH7"})

        args = parser.parse_args(["sync-dividends", "SBER", "LKOH", "--lookahead-days", "120"])
        tool, params = mcp_cli.map_subcommand_to_tool(args, "2306508045")
        self.assertEqual(tool, "sync_broker_dividends")
        self.assertEqual(params, {"tickers": ["SBER", "LKOH"], "lookahead_days": 120})

        args = parser.parse_args([
            "record-dividend",
            "--ticker", "SBER",
            "--dividend", "35.5",
            "--record-date", "2027-07-18",
            "--announcement-date", "2027-04-21",
            "--source", "e-disclosure",
        ])
        tool, params = mcp_cli.map_subcommand_to_tool(args, "2306508045")
        self.assertEqual(tool, "record_dividend_event")
        self.assertEqual(params["ticker"], "SBER")
        self.assertEqual(params["dividend_rub"], 35.5)
        self.assertEqual(params["record_date"], "2027-07-18")

        args = parser.parse_args(["dividend-paper", "--step"])
        tool, params = mcp_cli.map_subcommand_to_tool(args, "2306508045")
        self.assertEqual(tool, "dividend_paper_step")
        self.assertEqual(params, {"step": True})


if __name__ == "__main__":
    unittest.main()
