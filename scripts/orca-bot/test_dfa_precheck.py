#!/usr/bin/env python3
"""Unit tests for dfa_precheck.py and DFA subcommands/guards in mcp_cli.py."""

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

import dfa_precheck
import mcp_cli


def make_dfa_payload(**overrides: Any) -> Dict[str, Any]:
    base: Dict[str, Any] = {
        "ok": True,
        "account_id": "2303902779",
        "timestamp": "2026-12-07T10:20:00Z",
        "msk_time": "2026-12-07T13:20:00+03:00",
        "active_window": True,
        "night_cancel_window": False,
        "trading_allowed": True,
        "total_rub": 164627.23,
        "gross_free_rub": 43716.63,
        "reserved_orders_rub": 0.0,
        "unallocated_free_rub": 43716.63,
        "bbb_share": 0.1228,
        "bbb_remaining_rub": 12714.85,
        "held_count": 2,
        "open_orders": 0,
        "orders_remaining_today": 16,
        "turnover_remaining_today_rub": 180000.0,
        "actionable": True,
        "reasons": ["DFA_PASSIVE_BUY:Медскан 4"],
        "signals": [
            {
                "type": "DFA_PASSIVE_BUY",
                "direction": "buy",
                "urgency": "normal",
                "uid": "8795bf14-9ee4-4878-9092-977bc22abd0a",
                "ticker": "NDM_MDSN-PP-FIXPRCNT-04.27",
                "name": "Медскан 4",
                "issuer_key": "MDSN",
                "tier": "IG",
                "rating": "ruA",
                "maturity_date": "2027-04-26",
                "days_to_maturity": 140,
                "coupon_rate_pct": 17.5,
                "fair_dirty_price_rub": 1012.47,
                "best_bid": 1003.0,
                "best_ask": 1020.0,
                "spread_bps": 168.0,
                "suggested_limit_price": 1003.01,
                "suggested_lots": 17,
                "expected_net_ytm_pct": 19.3,
                "expected_effective_ytm_pct": 21.1,
                "required_cash_rub": 17085.27,
                "reason": "passive top-bid collector",
            }
        ],
    }
    base.update(overrides)
    return base


class TestDFAPrecheckAndCLI(unittest.TestCase):
    def setUp(self) -> None:
        self.tmpdir = tempfile.TemporaryDirectory()
        self.cache_path = Path(self.tmpdir.name) / "cache" / "last_dfa_signal.json"
        self.secret_mcp = "super_secret_dfa_mcp_token_1234567890"
        self.secret_ds = "sk-deepseek-dfa-secret-9876543210"
        self.weekday_now = dt.datetime(2026, 12, 7, 10, 20, 0, tzinfo=dt.timezone.utc)

    def tearDown(self) -> None:
        self.tmpdir.cleanup()

    def base_settings(self, **overrides: Any) -> Dict[str, Any]:
        s: Dict[str, Any] = {
            "base_url": "http://127.0.0.1:18080",
            "mcp_secret": self.secret_mcp,
            "deepseek_api_key": "",
            "deepseek_url": "https://api.deepseek.com/chat/completions",
            "deepseek_model": "deepseek-chat",
            "deepseek_fail_open": True,
            "fail_open_on_nas_error": False,
            "nas_timeout": 5.0,
            "deepseek_timeout": 5.0,
            "cache_path": self.cache_path,
        }
        s.update(overrides)
        return s

    def test_idle_outside_window_skips_with_0600_cache(self) -> None:
        code, summary = dfa_precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            dfa_fetcher=lambda *_: make_dfa_payload(
                active_window=False, actionable=False, signals=[], reasons=["outside_dfa_window"]
            ),
            deepseek_caller=lambda *_: (_ for _ in ()).throw(AssertionError("DeepSeek must not run")),
        )
        self.assertEqual(code, 1)
        self.assertIn("not_actionable", summary)
        self.assertEqual(stat.S_IMODE(self.cache_path.stat().st_mode), 0o600)

    def test_snipe_stale_and_distress_always_bypass_deepseek(self) -> None:
        for sig_type, urg in (
            ("DFA_DISTRESS_ALERT", "critical"),
            ("DFA_STALE_ORDER", "high"),
            ("DFA_SNIPE_BUY", "high"),
        ):
            code, summary = dfa_precheck.run_precheck(
                self.base_settings(deepseek_api_key=self.secret_ds),
                now_utc=self.weekday_now,
                dfa_fetcher=lambda *_, st=sig_type, u=urg: make_dfa_payload(
                    signals=[{"type": st, "urgency": u, "name": "Яндекс Финтех"}]
                ),
                deepseek_caller=lambda *_: (_ for _ in ()).throw(AssertionError("DeepSeek must be bypassed")),
            )
            self.assertEqual(code, 0)
            self.assertIn("urgent_dfa_bypass", summary)

    def test_passive_buy_uses_deepseek_when_configured(self) -> None:
        code, summary = dfa_precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            dfa_fetcher=lambda *_: make_dfa_payload(),
            deepseek_caller=lambda *_: {"act": True, "confidence": 0.92, "ticker": "MDSN", "reason": "strong ruA YTM"},
        )
        self.assertEqual(code, 0)
        self.assertIn("deepseek_approved_dfa", summary)

    def test_night_nas_error_fails_open_when_resting_buy_orders_cached(self) -> None:
        # First populate cache with open_orders = 2 at 17:00 UTC (20:00 MSK).
        t1 = dt.datetime(2026, 12, 7, 17, 0, 0, tzinfo=dt.timezone.utc)
        dfa_precheck.run_precheck(
            self.base_settings(),
            now_utc=t1,
            dfa_fetcher=lambda *_: make_dfa_payload(open_orders=2, actionable=False, signals=[]),
        )
        # At 17:30 UTC (20:30 MSK, night sweep hours), NAS error must fail OPEN so orders aren't stranded overnight!
        t2 = dt.datetime(2026, 12, 7, 17, 30, 0, tzinfo=dt.timezone.utc)
        code, summary = dfa_precheck.run_precheck(
            self.base_settings(),
            now_utc=t2,
            dfa_fetcher=lambda *_: (_ for _ in ()).throw(RuntimeError(f"boom {self.secret_mcp}")),
        )
        self.assertEqual(code, 0)
        self.assertIn("nas_error_fail_open_with_resting_orders", summary)
        self.assertNotIn(self.secret_mcp, summary)

    def test_mcp_cli_guard_allows_dfa_buy_blocks_dfa_sell_and_blocks_iis(self) -> None:
        # BUY on DFA account 2303902779 passes
        mcp_cli.guard_trade_account(
            "post_limit_order",
            {"account_id": "2303902779", "direction": "buy"},
            allowed_account="2306508045",
            allowed_dfa_account="2303902779",
            dfa_allow_sell=False,
        )
        # SELL on DFA account 2303902779 is refused on client side too
        with self.assertRaises(mcp_cli.MCPCLIError):
            mcp_cli.guard_trade_account(
                "post_limit_order",
                {"account_id": "2303902779", "direction": "sell"},
                allowed_account="2306508045",
                allowed_dfa_account="2303902779",
                dfa_allow_sell=False,
            )
        # IIS account 2289015430 is refused
        with self.assertRaises(mcp_cli.MCPCLIError):
            mcp_cli.guard_trade_account(
                "post_limit_order",
                {"account_id": "2289015430", "direction": "buy"},
                allowed_account="2306508045",
                allowed_dfa_account="2303902779",
                dfa_allow_sell=False,
            )


if __name__ == "__main__":
    unittest.main()
