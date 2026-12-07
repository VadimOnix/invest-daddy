#!/usr/bin/env python3
import unittest
from bybit_precheck import evaluate_payload


class TestBybitPrecheck(unittest.TestCase):
    def test_skip_when_not_ok(self):
        code, msg = evaluate_payload({"ok": False, "error": "timeout"})
        self.assertEqual(code, 1)
        self.assertIn("skip", msg)

    def test_wake_on_urgent_even_in_urgent_only(self):
        code, msg = evaluate_payload({
            "ok": True, "mode": "paper", "regime": "BEAR", "equity_usdt": 10000,
            "drawdown_pct": 4.2, "actionable": True, "actions_count": 1, "urgent_count": 1,
        }, urgent_only=True)
        self.assertEqual(code, 0)
        self.assertIn("wake(urgent)", msg)

    def test_skip_normal_in_urgent_only(self):
        code, _ = evaluate_payload({
            "ok": True, "mode": "paper", "regime": "BULL", "equity_usdt": 10000,
            "drawdown_pct": 0.0, "actionable": True, "actions_count": 2, "urgent_count": 0,
        }, urgent_only=True)
        self.assertEqual(code, 1)

    def test_wake_on_actionable(self):
        code, msg = evaluate_payload({
            "ok": True, "mode": "live_demo", "regime": "BULL", "equity_usdt": 10000,
            "drawdown_pct": 0.5, "actionable": True, "actions_count": 2, "urgent_count": 0,
        })
        self.assertEqual(code, 0)
        self.assertIn("wake(actionable)", msg)

    def test_skip_when_idle(self):
        code, _ = evaluate_payload({
            "ok": True, "mode": "live_demo", "regime": "ROTATION", "equity_usdt": 10000,
            "drawdown_pct": 1.0, "actionable": False, "actions_count": 0, "urgent_count": 0,
        })
        self.assertEqual(code, 1)


if __name__ == "__main__":
    unittest.main()
