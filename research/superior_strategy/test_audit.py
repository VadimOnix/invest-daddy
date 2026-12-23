"""Regression checks for the research engines (stdlib only)."""

import unittest
from collections import defaultdict
from types import SimpleNamespace
from unittest.mock import patch

import test_all_families as families


class ContractCalendarTest(unittest.TestCase):
    def test_prior_close_signal_excludes_execution_jump(self):
        import test_spot_strategies as spot

        days = ["2025-01-03", "2025-01-06", "2025-01-08", "2025-01-09"]
        prices = dict(zip(days, [100.0, 99.0, 200.0, 100.0]))
        cash = dict.fromkeys(days, 100.0)
        result = spot.sim_rotation(
            "lag", days, {"A": prices}, cash, days, cash, days[2], days[3], lookbacks=(1,)
        )
        self.assertAlmostEqual(result["cagr"], 0.0)

    def test_short_pays_index_dividend_once_on_overnight_position(self):
        self.assertAlmostEqual(families.short_carry(2, 3.38, 52.98), -992)

    def test_fixed_slot_cannot_force_a_short_on_small_account(self):
        from final_oos_audit import size

        self.assertIsNone(size(10_000, 270, 1, 22440, 1, 0.2, 0.0008, 0.0005))
        q, n = size(60_000, 270, 10, 22440, 1, 0.2, 0.0008, 0.0005)
        self.assertEqual((q % 10, n), (0, 2))
        self.assertGreaterEqual(270 * q, n * 22440)
        self.assertLessEqual(270 * q * 1.0008 + n * 22440 * 0.2005, 60000)

    def test_tax_on_fifo_sales_and_liquidation(self):
        from final_oos_audit import Fund

        f = Fund(0)
        self.assertEqual(f.rebalance(100, 10), (0, 0))
        f.rebalance(40, 20)
        self.assertEqual(f.rebalance(-220, 20), (0, 100))
        self.assertEqual((f.units, f.basis), (1, 20))

    def test_margin_reprices_and_roll_does_not_book_basis_as_profit(self):
        from final_oos_audit import Leg

        leg = Leg("MMM6", 2, 2700)
        self.assertEqual(leg.mark(2600), 2000)
        self.assertEqual(leg.mark(2610), -200)
        leg = Leg("MMU6", 2, 2660)
        self.assertEqual(leg.mark(2655), 100)

    def test_block_test_no_edge(self):
        from final_oos_audit import bootstrap

        self.assertEqual(bootstrap([0.0] * 260, 63, 100), (0.0, 0.0, 0.0, 1.0))

    def test_perp_payments_and_tax_attribution(self):
        from final_oos_audit import Rule, simulate, verify_ledger

        days = ["2026-03-24", "2026-03-25", "2026-03-26"]
        event = dict(
            issuer="A",
            ticker="A",
            signal="2026-03-23",
            dy=0.1,
            score=0.7,
            lot=1,
            sma=True,
            cancel=None,
            dividend=10,
            record=days[2],
            post=days[2],
        )
        m = SimpleNamespace(
            days=days,
            announcements=defaultdict(list),
            funds={"SBFR": dict.fromkeys(days, 10)},
            futures={"IMOEXF": dict.fromkeys(days, (2000, 2000, 1))},
            stock={"A": dict(zip(days, [100, 100, 90]))},
        )
        m.announcements[1, days[0]].append(event)
        m.perp = {
            d: dict(close=2000, swaprate=s, index_div=v)
            for d, s, v in zip(days, [1, 2, 100], [100, 4, 5])
        }
        r = Rule(hedge="IMOEXF", costs=0, tax=0.15)
        stats, _, trades = simulate(m, days[0], days[-1], r)
        verify_ledger(m, trades, r)
        self.assertEqual(stats["funding"], 60)
        self.assertEqual(stats["correction"], 180)
        self.assertEqual(stats["receivable"], 3400)
        self.assertEqual(stats["profit"], -720)

    def test_cash_cushion_restricts_exposure(self):
        from final_oos_audit import Rule, simulate

        days = ["2026-01-05", "2026-01-06"]
        m = SimpleNamespace(days=days, funds={"SBFR": dict(zip(days, [1, 2]))})
        r = Rule(kind="hold", costs=0, tax=0, buffer=0.05)
        self.assertEqual(simulate(m, days[0], days[-1], r)[0]["profit"], 285000)

    def test_roll_into_live_contract_at_end_of_sample(self):
        def history(name):
            if name in ("FUT_MMH7", "FUT_MMM7"):
                return {"2026-12-14": {}, "2026-12-22": {}}
            if name == "FUT_MMZ6":
                return {"2026-12-14": {}, "2026-12-17": {}}
            return {}

        with patch.object(families, "load_ma_map", history):
            book, meta = families.load_fut_series("MM", ["6", "7"])
        self.assertEqual(families.pick_front("2026-12-14", book, meta, 20), "MMH7")
        self.assertEqual(families.pick_front("2026-12-22", book, meta), "MMH7")
