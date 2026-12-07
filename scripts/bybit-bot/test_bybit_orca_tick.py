#!/opt/homebrew/bin/python3
import unittest
from bybit_orca_tick import decide_wake


class TestBybitOrcaTick(unittest.TestCase):
    def _base_out(self, regime="BEAR", dd=0.0, cb=False, reports=None):
        return {
            "mode": "paper",
            "plan": {
                "regime": regime,
                "drawdown_pct": dd,
                "circuit_breaker_hit": cb,
                "assets": [],
            },
            "reports": reports or [],
        }

    def test_quiet_tick_skips_zero_tokens(self):
        prev = {
            "plan": {"regime": "BEAR", "drawdown_pct": 0.5, "circuit_breaker_hit": False},
            "paper": {"executions_count": 2, "closed_pnls_count": 0, "positions": {"LINKUSDT": {"size": 11.4}}},
        }
        code, reasons = decide_wake(
            prev,
            self._base_out(regime="BEAR", dd=0.6),
            {"executions_count": 2, "closed_pnls_count": 0, "positions": {"LINKUSDT": {"size": 11.4}}},
        )
        self.assertEqual(code, 1)
        self.assertEqual(reasons, ["quiet_tick"])

    def test_wakes_on_executed_action(self):
        code, reasons = decide_wake(
            {},
            self._base_out(reports=[{"status": "executed", "action": {"type": "OPEN_DIRECTIONAL"}}]),
            {"executions_count": 0, "closed_pnls_count": 0, "positions": {}},
        )
        self.assertEqual(code, 0)
        self.assertIn("executed_actions=1", reasons)

    def test_wakes_on_new_maker_fill(self):
        prev = {
            "plan": {"regime": "BEAR", "drawdown_pct": 0.0},
            "paper": {"executions_count": 2, "closed_pnls_count": 0, "positions": {"LINKUSDT": {"size": 11.4}}},
        }
        cur_fp = {
            "executions_count": 3,
            "closed_pnls_count": 0,
            "positions": {"LINKUSDT": {"size": 11.4}, "BTCUSDT": {"size": 0.001}},
        }
        code, reasons = decide_wake(prev, self._base_out(), cur_fp)
        self.assertEqual(code, 0)
        self.assertIn("new_fills=1", reasons)
        self.assertIn("positions_changed", reasons)

    def test_wakes_on_regime_flip(self):
        prev = {"plan": {"regime": "BEAR", "drawdown_pct": 0.0}, "paper": {"executions_count": 2, "closed_pnls_count": 0, "positions": {}}}
        code, reasons = decide_wake(prev, self._base_out(regime="ROTATION"), {"executions_count": 2, "closed_pnls_count": 0, "positions": {}})
        self.assertEqual(code, 0)
        self.assertIn("regime_changed:BEAR->ROTATION", reasons)

    def test_wakes_on_drawdown_alert_once_and_circuit_breaker(self):
        prev = {"plan": {"regime": "BEAR", "drawdown_pct": 2.5, "circuit_breaker_hit": False}, "paper": {"executions_count": 2, "closed_pnls_count": 0, "positions": {}}}
        code, reasons = decide_wake(prev, self._base_out(dd=3.2), {"executions_count": 2, "closed_pnls_count": 0, "positions": {}})
        self.assertEqual(code, 0)
        self.assertTrue(any("drawdown_alert" in r for r in reasons))

        prev2 = {"plan": {"regime": "BEAR", "drawdown_pct": 3.2, "circuit_breaker_hit": False}, "paper": {"executions_count": 2, "closed_pnls_count": 0, "positions": {}}}
        code2, _ = decide_wake(prev2, self._base_out(dd=3.4), {"executions_count": 2, "closed_pnls_count": 0, "positions": {}})
        self.assertEqual(code2, 1)  # no alert spam for 0.2% wiggle!

        code3, reasons3 = decide_wake(prev2, self._base_out(dd=12.1, cb=True), {"executions_count": 2, "closed_pnls_count": 0, "positions": {}})
        self.assertEqual(code3, 0)
        self.assertTrue(any("circuit_breaker" in r for r in reasons3))


if __name__ == "__main__":
    unittest.main()
