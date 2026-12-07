#!/usr/bin/env python3
"""Unit and local-HTTP integration tests for intraday_precheck.py and mcp_cli.py."""

from __future__ import annotations

import datetime as dt
import http.server
import json
import os
import stat
import sys
import tempfile
import threading
import unittest
from pathlib import Path
from typing import Any, Dict, List

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import intraday_precheck as precheck
import mcp_cli


def make_signal_payload(**overrides: Any) -> Dict[str, Any]:
    base: Dict[str, Any] = {
        "ok": True,
        "timestamp": "2026-12-07T09:20:00Z",
        "msk_time": "2026-12-07T12:20:00+03:00",
        "market_open": True,
        "session_phase": "main",
        "entry_window_open": True,
        "eod_flatten_window": False,
        "minutes_to_main_close": 380,
        "minutes_to_evening_close": 690,
        "trading_allowed": True,
        "daily_loss_halted": False,
        "actionable": True,
        "reasons": ["BUY_CANDIDATE:SBER"],
        "open_positions": 0,
        "open_orders": 0,
        "orders_remaining_today": 10,
        "turnover_remaining_today_rub": 50000,
        "signals": [
            {
                "type": "BUY_CANDIDATE",
                "direction": "buy",
                "urgency": "normal",
                "uid": "e6123145-9665-43e0-8413-cd61b8aa9b13",
                "ticker": "SBER",
                "lot": 10,
                "price": 280.5,
                "suggested_limit_price": 280.5,
                "suggested_lots": 3,
                "stop_price": 278.8,
                "take_profit_price": 283.4,
                "spread_bps": 3.56,
                "imbalance": 0.24,
                "vwap_session": 279.9,
                "rsi14": 54.2,
                "atr_pct": 0.303,
                "volume_ratio": 1.45,
                "reason": "pullback to VWAP",
            }
        ],
    }
    base.update(overrides)
    return base


class TestIntradayPrecheck(unittest.TestCase):
    def setUp(self) -> None:
        self.tmpdir = tempfile.TemporaryDirectory()
        self.cache_path = Path(self.tmpdir.name) / "cache" / "last_signal.json"
        self.secret_mcp = "super_secret_mcp_token_1234567890abcdef"
        self.secret_ds = "sk-deepseek-secret-key-9876543210fedcba"
        # Monday 12:30 MSK = 09:30 UTC
        self.weekday_now = dt.datetime(2026, 12, 7, 9, 30, 0, tzinfo=dt.timezone.utc)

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

    def test_market_closed_skips_and_writes_0600_cache(self) -> None:
        ds_called = False

        def ds_mock(*_args: Any) -> Dict[str, Any]:
            nonlocal ds_called
            ds_called = True
            return {"act": True}

        code, summary = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(
                market_open=False, session_phase="closed", actionable=False, signals=[]
            ),
            deepseek_caller=ds_mock,
        )
        self.assertEqual(code, 1)
        self.assertIn("market_closed", summary)
        self.assertFalse(ds_called)
        self.assertTrue(self.cache_path.is_file())
        self.assertEqual(stat.S_IMODE(self.cache_path.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(self.cache_path.parent.stat().st_mode), 0o700)

    def test_not_actionable_skips(self) -> None:
        code, summary = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(actionable=False, signals=[], reasons=[]),
            deepseek_caller=lambda *_: (_ for _ in ()).throw(AssertionError("DeepSeek must not be called")),
        )
        self.assertEqual(code, 1)
        self.assertIn("not_actionable", summary)

    def test_eod_flatten_override_wakes_even_if_actionable_false(self) -> None:
        for label, overrides in (
            ("eod_window_pos", {"eod_flatten_window": True, "session_phase": "main", "open_positions": 1, "open_orders": 0}),
            ("evening_failsafe_pos", {"eod_flatten_window": False, "session_phase": "evening", "open_positions": 1, "open_orders": 0}),
            ("evening_failsafe_ord", {"eod_flatten_window": False, "session_phase": "evening", "open_positions": 0, "open_orders": 1}),
        ):
            with self.subTest(label=label):
                code, summary = precheck.run_precheck(
                    self.base_settings(deepseek_api_key=self.secret_ds),
                    now_utc=self.weekday_now,
                    signals_fetcher=lambda *_, ov=overrides: make_signal_payload(
                        market_open=True,
                        actionable=False,
                        signals=[],
                        **ov,
                    ),
                    deepseek_caller=lambda *_: (_ for _ in ()).throw(
                        AssertionError("DeepSeek must never block EOD/evening flatten")
                    ),
                )
                self.assertEqual(code, 0)
                self.assertIn("eod_flatten_override", summary)

    def test_urgent_signals_wake_even_if_actionable_false(self) -> None:
        payload = make_signal_payload(
            actionable=False,
            open_positions=1,
            signals=[{"type": "STOP_LOSS", "direction": "sell", "ticker": "SBER", "urgency": "critical"}],
        )
        code, summary = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: payload,
            deepseek_caller=lambda *_: (_ for _ in ()).throw(AssertionError("DeepSeek must be bypassed")),
        )
        self.assertEqual(code, 0)
        self.assertIn("urgent_risk_bypass", summary)

    def test_urgent_signals_always_bypass_deepseek(self) -> None:
        cases = [
            ("STOP_LOSS", "critical", 1, 0),
            ("TAKE_PROFIT", "high", 1, 0),
            ("TIME_STOP", "normal", 1, 0),
            ("TIME_STOP_EOD", "high", 1, 0),
            ("STALE_ORDER", "high", 0, 1),
        ]
        for sig_type, urgency, open_pos, open_ord in cases:
            with self.subTest(sig_type=sig_type):
                payload = make_signal_payload(
                    open_positions=open_pos,
                    open_orders=open_ord,
                    reasons=[f"{sig_type}:SBER"],
                    signals=[{"type": sig_type, "direction": "sell", "ticker": "SBER", "urgency": urgency}],
                )
                code, summary = precheck.run_precheck(
                    self.base_settings(deepseek_api_key=self.secret_ds),
                    now_utc=self.weekday_now,
                    signals_fetcher=lambda *_, p=payload: p,
                    deepseek_caller=lambda *_: (_ for _ in ()).throw(AssertionError("DeepSeek must be bypassed")),
                )
                self.assertEqual(code, 0)
                self.assertIn("urgent_risk_bypass", summary)

    def test_open_positions_with_actionable_always_bypasses_deepseek(self) -> None:
        # Even if signal is BUY_CANDIDATE, having open_positions > 0 must never be vetoed by DeepSeek.
        code, summary = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(open_positions=1),
            deepseek_caller=lambda *_: (_ for _ in ()).throw(AssertionError("DeepSeek must not run when open_positions > 0")),
        )
        self.assertEqual(code, 0)
        self.assertIn("urgent_risk_bypass", summary)

    def test_buy_candidate_without_deepseek_key_wakes_for_hydrogen(self) -> None:
        code, summary = precheck.run_precheck(
            self.base_settings(deepseek_api_key=""),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(),
        )
        self.assertEqual(code, 0)
        self.assertIn("buy_candidate_no_deepseek", summary)

    def test_buy_candidate_deepseek_reject_and_approve(self) -> None:
        # Reject -> exit 1
        code_rej, summary_rej = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(),
            deepseek_caller=lambda *_: {"act": False, "confidence": 0.25, "ticker": "SBER", "reason": "noisy pullback"},
        )
        self.assertEqual(code_rej, 1)
        self.assertIn("deepseek_rejected", summary_rej)

        # Approve -> exit 0
        code_ok, summary_ok = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(),
            deepseek_caller=lambda *_: {"act": True, "confidence": 0.82, "ticker": "SBER", "reason": "clean VWAP bounce"},
        )
        self.assertEqual(code_ok, 0)
        self.assertIn("deepseek_approved", summary_ok)
        cached = json.loads(self.cache_path.read_text(encoding="utf-8"))
        self.assertTrue(cached["deepseek_triage"]["act"])

    def test_deepseek_error_fail_open_vs_fail_closed(self) -> None:
        def failing_ds(*_args: Any) -> Dict[str, Any]:
            raise RuntimeError(f"upstream failed with key {self.secret_ds}")

        # Default fail-open -> exit 0, secret redacted
        code_open, summary_open = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds, deepseek_fail_open=True),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(),
            deepseek_caller=failing_ds,
        )
        self.assertEqual(code_open, 0)
        self.assertIn("deepseek_error_fail_open", summary_open)
        self.assertNotIn(self.secret_ds, summary_open)
        self.assertNotIn(self.secret_ds, self.cache_path.read_text(encoding="utf-8"))

        # Fail-closed -> exit 1, secret redacted
        code_closed, summary_closed = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds, deepseek_fail_open=False),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(),
            deepseek_caller=failing_ds,
        )
        self.assertEqual(code_closed, 1)
        self.assertIn("deepseek_error_fail_closed", summary_closed)
        self.assertNotIn(self.secret_ds, summary_closed)

    def test_entry_blocked_when_daily_loss_halted_and_flat(self) -> None:
        code, summary = precheck.run_precheck(
            self.base_settings(deepseek_api_key=self.secret_ds),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(daily_loss_halted=True, open_positions=0, open_orders=0),
            deepseek_caller=lambda *_: (_ for _ in ()).throw(AssertionError("DeepSeek should not be called when halted")),
        )
        self.assertEqual(code, 1)
        self.assertIn("entry_blocked", summary)

    def test_halted_with_open_orders_wakes_without_deepseek(self) -> None:
        for flag in ({"daily_loss_halted": True}, {"trading_allowed": False}):
            with self.subTest(flag=flag):
                code, summary = precheck.run_precheck(
                    self.base_settings(deepseek_api_key=self.secret_ds),
                    now_utc=self.weekday_now,
                    signals_fetcher=lambda *_, f=flag: make_signal_payload(open_positions=0, open_orders=1, **f),
                    deepseek_caller=lambda *_: (_ for _ in ()).throw(
                        AssertionError("DeepSeek must not be called when halted with open orders")
                    ),
                )
                self.assertEqual(code, 0)
                self.assertIn("halted_with_open_orders", summary)

    def test_ntp_clock_skew_backwards_preserves_open_risk(self) -> None:
        # Cache timestamp 30s in the future (NTP step back) must still count as recent open risk.
        cached = {
            "fetched_at_utc": (self.weekday_now + dt.timedelta(seconds=30)).isoformat().replace("+00:00", "Z"),
            "last_known_open_positions": 1,
            "last_known_open_orders": 0,
        }
        ok_30s, pos, _ = precheck.cached_has_recent_open_risk(cached, self.weekday_now)
        self.assertTrue(ok_30s)
        self.assertEqual(pos, 1)

        # 120s in the future exceeds -60s skew tolerance.
        cached_far = {
            "fetched_at_utc": (self.weekday_now + dt.timedelta(seconds=120)).isoformat().replace("+00:00", "Z"),
            "last_known_open_positions": 1,
            "last_known_open_orders": 0,
        }
        ok_120s, _, _ = precheck.cached_has_recent_open_risk(cached_far, self.weekday_now)
        self.assertFalse(ok_120s)

    def test_compact_buy_context_exposes_explicit_15m_atr_fields(self) -> None:
        payload = make_signal_payload()
        ctx = precheck.compact_buy_context(payload, payload["signals"])
        sig = ctx["signals"][0]
        self.assertEqual(sig["atr14_15m_pct"], 0.303)
        self.assertNotIn("atr_pct", sig)

    def test_private_host_detection_for_proxy_bypass(self) -> None:
        for lan_url in (
            "http://192.168.30.104:18080/signals/check",
            "http://127.0.0.1:18080/mcp",
            "http://localhost:8080/mcp",
            "http://10.0.0.5:8080/mcp",
            "http://172.16.0.1:8080/mcp",
            "http://172.31.255.254:8080/mcp",
            "http://[::1]:8080/mcp",
            "http://asustore.local:18080/mcp",
        ):
            self.assertTrue(precheck.is_private_or_loopback_host(lan_url), lan_url)
            self.assertTrue(mcp_cli.is_private_or_loopback_host(lan_url), lan_url)
        for pub_url in (
            "https://api.deepseek.com/chat/completions",
            "https://172.32.0.1/mcp",
            "https://8.8.8.8/test",
        ):
            self.assertFalse(precheck.is_private_or_loopback_host(pub_url), pub_url)
            self.assertFalse(mcp_cli.is_private_or_loopback_host(pub_url), pub_url)

    def test_nas_error_preserves_open_risk_across_multiple_failures(self) -> None:
        # Step 1: Successful fetch records open_positions = 1.
        code1, _ = precheck.run_precheck(
            self.base_settings(),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: make_signal_payload(actionable=False, open_positions=1, signals=[]),
        )
        self.assertEqual(code1, 1)

        # Step 2: NAS goes down 5 minutes later (weekday active hours) -> MUST fail-open (exit 0)!
        def broken_nas(*_args: Any) -> Dict[str, Any]:
            raise RuntimeError(f"502 bad gateway bearer={self.secret_mcp}")

        t2 = self.weekday_now + dt.timedelta(minutes=5)
        code2, summary2 = precheck.run_precheck(
            self.base_settings(),
            now_utc=t2,
            signals_fetcher=broken_nas,
        )
        self.assertEqual(code2, 0)
        self.assertIn("nas_error_fail_open", summary2)
        self.assertNotIn(self.secret_mcp, summary2)
        self.assertNotIn(self.secret_mcp, self.cache_path.read_text(encoding="utf-8"))

        # Step 3: NAS STILL down 5 minutes later -> MUST STILL fail-open (exit 0)!
        t3 = self.weekday_now + dt.timedelta(minutes=10)
        code3, summary3 = precheck.run_precheck(
            self.base_settings(),
            now_utc=t3,
            signals_fetcher=broken_nas,
        )
        self.assertEqual(code3, 0)
        self.assertIn("open_positions=1", summary3)

        # Step 4: On Sunday (non-trading day), NAS down should skip (no weekend spam).
        sunday_now = dt.datetime(2026, 12, 6, 10, 0, 0, tzinfo=dt.timezone.utc)
        code4, _ = precheck.run_precheck(
            self.base_settings(),
            now_utc=sunday_now,
            signals_fetcher=broken_nas,
        )
        self.assertEqual(code4, 1)

    def test_nas_error_when_flat_skips(self) -> None:
        code, summary = precheck.run_precheck(
            self.base_settings(),
            now_utc=self.weekday_now,
            signals_fetcher=lambda *_: (_ for _ in ()).throw(RuntimeError("connection refused")),
        )
        self.assertEqual(code, 1)
        self.assertIn("nas_error_no_open_risk", summary)


class TestHTTPIntegration(unittest.TestCase):
    """Real urllib HTTP tests against local mock NAS + DeepSeek + Streamable HTTP MCP server."""

    def setUp(self) -> None:
        self.tmpdir = tempfile.TemporaryDirectory()
        self.mcp_secret = "test_mcp_secret_abcdefghijklmnopqrstuvwxyz"
        self.ds_key = "sk-test-deepseek-key-1234567890"
        self.state: Dict[str, Any] = {
            "signals_payload": make_signal_payload(),
            "deepseek_reply": {"act": True, "confidence": 0.9, "ticker": "SBER", "reason": "ok"},
            "mcp_sse_mode": False,
            "deleted_sessions": [],
            "seen_auth": [],
        }
        state = self.state
        expected_mcp_auth = f"Bearer {self.mcp_secret}"
        expected_ds_auth = f"Bearer {self.ds_key}"

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                pass

            def do_GET(self) -> None:
                if self.path == "/healthz":
                    body = json.dumps({"status": "ok", "version": "test"}).encode()
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if self.path == "/signals/check":
                    auth = self.headers.get("Authorization", "")
                    state["seen_auth"].append(auth)
                    if auth != expected_mcp_auth:
                        self.send_response(401)
                        self.end_headers()
                        self.wfile.write(b"unauthorized")
                        return
                    body = json.dumps(state["signals_payload"]).encode()
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(body)
                    return
                self.send_response(404)
                self.end_headers()

            def do_DELETE(self) -> None:
                if self.path == "/mcp":
                    sid = self.headers.get("Mcp-Session-Id", "")
                    state["deleted_sessions"].append(sid)
                    self.send_response(204)
                    self.end_headers()
                    return
                self.send_response(404)
                self.end_headers()

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                req_json = json.loads(self.rfile.read(length).decode("utf-8"))
                if self.path == "/chat/completions":
                    if self.headers.get("Authorization") != expected_ds_auth:
                        self.send_response(401)
                        self.end_headers()
                        return
                    resp = {
                        "choices": [
                            {"message": {"role": "assistant", "content": json.dumps(state["deepseek_reply"])}}
                        ]
                    }
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(json.dumps(resp).encode())
                    return

                if self.path == "/mcp":
                    if self.headers.get("Authorization") != expected_mcp_auth:
                        self.send_response(401)
                        self.end_headers()
                        return
                    method = req_json.get("method")
                    rpc_id = req_json.get("id")
                    if method == "initialize":
                        body = json.dumps(
                            {"jsonrpc": "2.0", "id": rpc_id, "result": {"protocolVersion": "2025-06-18"}}
                        ).encode()
                        self.send_response(200)
                        self.send_header("Content-Type", "application/json")
                        self.send_header("Mcp-Session-Id", "sess-test-1")
                        self.end_headers()
                        self.wfile.write(body)
                        return
                    if method == "notifications/initialized":
                        self.send_response(202)
                        self.end_headers()
                        return
                    if self.headers.get("Mcp-Session-Id") != "sess-test-1":
                        self.send_response(400)
                        self.end_headers()
                        return
                    if method == "tools/call":
                        tool = req_json["params"]["name"]
                        if tool == "get_trading_status":
                            rpc_resp = {
                                "jsonrpc": "2.0",
                                "id": rpc_id,
                                "result": {
                                    "structuredContent": {"mode": "live", "allowed_account_id": "2306508045"},
                                    "content": [{"type": "text", "text": "{}"}],
                                },
                            }
                        elif tool == "post_limit_order":
                            rpc_resp = {
                                "jsonrpc": "2.0",
                                "id": rpc_id,
                                "result": {
                                    "isError": True,
                                    "structuredContent": {
                                        "idempotency_key": "idem-123",
                                        "status": "UNKNOWN",
                                        "message": "ambiguous timeout",
                                    },
                                },
                            }
                        else:
                            rpc_resp = {"jsonrpc": "2.0", "id": rpc_id, "result": {"structuredContent": {"ok": True}}}

                        if state["mcp_sse_mode"]:
                            sse = f"event: message\ndata: {json.dumps(rpc_resp)}\n\n".encode()
                            self.send_response(200)
                            self.send_header("Content-Type", "text/event-stream")
                            self.end_headers()
                            self.wfile.write(sse)
                        else:
                            self.send_response(200)
                            self.send_header("Content-Type", "application/json")
                            self.end_headers()
                            self.wfile.write(json.dumps(rpc_resp).encode())
                        return

                self.send_response(404)
                self.end_headers()

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self.server.server_address[1]
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.base_url = f"http://127.0.0.1:{self.port}"

    def tearDown(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.tmpdir.cleanup()

    def test_precheck_end_to_end_with_deepseek(self) -> None:
        cache_path = Path(self.tmpdir.name) / "last_signal.json"
        settings = {
            "base_url": self.base_url,
            "mcp_secret": self.mcp_secret,
            "deepseek_api_key": self.ds_key,
            "deepseek_url": f"{self.base_url}/chat/completions",
            "deepseek_model": "deepseek-chat",
            "deepseek_fail_open": True,
            "fail_open_on_nas_error": False,
            "nas_timeout": 5.0,
            "deepseek_timeout": 5.0,
            "cache_path": cache_path,
        }
        code, summary = precheck.run_precheck(settings)
        self.assertEqual(code, 0)
        self.assertIn("deepseek_approved", summary)
        self.assertEqual(self.state["seen_auth"], [f"Bearer {self.mcp_secret}"])

        self.state["deepseek_reply"] = {"act": False, "confidence": 0.1, "ticker": "SBER", "reason": "weak"}
        code2, summary2 = precheck.run_precheck(settings)
        self.assertEqual(code2, 1)
        self.assertIn("deepseek_rejected", summary2)

    def test_mcp_cli_sse_and_session_cleanup_and_account_guard(self) -> None:
        self.state["mcp_sse_mode"] = True
        client = mcp_cli.InvestDaddyClient(self.base_url, self.mcp_secret, timeout=5.0)
        client.initialize()
        try:
            payload, is_err = client.call_tool("get_trading_status", {})
            self.assertFalse(is_err)
            self.assertEqual(payload["allowed_account_id"], "2306508045")

            err_payload, is_err2 = client.call_tool("post_limit_order", {})
            self.assertTrue(is_err2)
            self.assertEqual(err_payload["idempotency_key"], "idem-123")
            self.assertEqual(err_payload["status"], "UNKNOWN")
        finally:
            client.close()
        self.assertEqual(self.state["deleted_sessions"], ["sess-test-1"])

        # Defense-in-depth account guard must reject any foreign account_id.
        with self.assertRaises(mcp_cli.MCPCLIError):
            mcp_cli.guard_trade_account("post_limit_order", {"account_id": "9999999999"}, "2306508045")
        mcp_cli.guard_trade_account("post_limit_order", {"account_id": "2306508045"}, "2306508045")

    def test_lan_requests_bypass_dead_http_proxy(self) -> None:
        old_hp = os.environ.get("HTTP_PROXY")
        old_lhp = os.environ.get("http_proxy")
        os.environ["HTTP_PROXY"] = "http://127.0.0.1:1"
        os.environ["http_proxy"] = "http://127.0.0.1:1"
        try:
            # Both intraday_precheck.fetch_signals and mcp_cli.InvestDaddyClient must succeed against 127.0.0.1
            data = precheck.fetch_signals(self.base_url, self.mcp_secret, timeout=5.0)
            self.assertTrue(data["ok"])
            client = mcp_cli.InvestDaddyClient(self.base_url, self.mcp_secret, timeout=5.0)
            hz = client.get_json("/healthz", auth=False)
            self.assertEqual(hz["status"], "ok")
        finally:
            if old_hp is None:
                os.environ.pop("HTTP_PROXY", None)
            else:
                os.environ["HTTP_PROXY"] = old_hp
            if old_lhp is None:
                os.environ.pop("http_proxy", None)
            else:
                os.environ["http_proxy"] = old_lhp

    def test_cash_park_bypasses_deepseek_while_parked_buy_uses_deepseek(self) -> None:
        # 1. CASH_PARK is deterministic treasury management -> must wake bot directly without calling DeepSeek.
        self.state["signals_payload"] = {
            "ok": True,
            "market_open": True,
            "session_phase": "main",
            "entry_window_open": True,
            "eod_flatten_window": False,
            "trading_allowed": True,
            "daily_loss_halted": False,
            "actionable": True,
            "open_positions": 0,
            "open_orders": 0,
            "free_rub": 50126.0,
            "parked_cash_rub": 0.0,
            "effective_free_rub": 50126.0,
            "orders_remaining_today": 32,
            "turnover_remaining_today_rub": 300000.0,
            "reasons": ["CASH_PARK:TMON@"],
            "signals": [
                {
                    "type": "CASH_PARK",
                    "direction": "buy",
                    "urgency": "normal",
                    "uid": "498ec3ff-ef27-4729-9703-a5aac48d5789",
                    "ticker": "TMON@",
                    "suggested_lots": 295,
                    "suggested_limit_price": 169.18,
                }
            ],
        }
        ds_calls = []

        def fake_ds(*args, **kwargs):
            ds_calls.append(args)
            return {"act": False, "confidence": 0.0, "ticker": "TMON@", "reason": "should not be called"}

        settings = {
            "base_url": self.base_url,
            "mcp_secret": self.mcp_secret,
            "deepseek_api_key": "sk-test-secret-key",
            "deepseek_url": f"{self.base_url}/deepseek",
            "deepseek_model": "deepseek-chat",
            "deepseek_fail_open": True,
            "fail_open_on_nas_error": False,
            "nas_timeout": 5.0,
            "deepseek_timeout": 5.0,
            "cache_path": Path(self.tmpdir.name) / "cash_park_cache.json",
        }
        code, summary = precheck.run_precheck(settings, deepseek_caller=fake_ds)
        self.assertEqual(code, 0)
        self.assertIn("CASH_PARK", summary)
        self.assertEqual(len(ds_calls), 0)

        # 2. BUY_CANDIDATE when cash is parked in TMON@ (open_positions == 0) -> MUST pass through DeepSeek Stage 2.
        self.state["signals_payload"] = {
            "ok": True,
            "market_open": True,
            "session_phase": "main",
            "entry_window_open": True,
            "eod_flatten_window": False,
            "trading_allowed": True,
            "daily_loss_halted": False,
            "actionable": True,
            "open_positions": 0,
            "open_orders": 0,
            "free_rub": 217.90,
            "parked_cash_rub": 49905.15,
            "effective_free_rub": 50073.15,
            "orders_remaining_today": 31,
            "turnover_remaining_today_rub": 250091.90,
            "reasons": ["BUY_CANDIDATE:SBER"],
            "signals": [
                {
                    "type": "BUY_CANDIDATE",
                    "direction": "buy",
                    "urgency": "normal",
                    "uid": "e6123145-9665-43e0-8413-cd61b8aa9b13",
                    "ticker": "SBER",
                    "suggested_lots": 42,
                    "suggested_limit_price": 281.60,
                    "required_cash_rub": 11831.93,
                    "unpark_ticker": "TMON@",
                    "unpark_lots": 69,
                }
            ],
        }

        def approve_ds(_url, _key, _model, ctx, _timeout):
            ds_calls.append(ctx)
            return {"act": True, "confidence": 0.85, "ticker": "SBER", "reason": "clean pullback"}

        code2, summary2 = precheck.run_precheck(settings, deepseek_caller=approve_ds)
        self.assertEqual(code2, 0)
        self.assertIn("deepseek_approved", summary2)
        self.assertEqual(len(ds_calls), 1)
        self.assertAlmostEqual(ds_calls[0]["effective_free_rub"], 50073.15)
        self.assertEqual(ds_calls[0]["signals"][0]["unpark_lots"], 69)


if __name__ == "__main__":
    unittest.main(verbosity=2)
