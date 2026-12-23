"""Independent, chronological portfolio replay for the December 2026 handoff.

Inputs are read-only. Run collect_audit_data.py and broker_quotes.go first.
Outputs (including daily curves and trade ledgers) go to DIV_DATA_DIR/audit/results.
"""

from __future__ import annotations

import csv
import hashlib
import itertools
import json
import math
import random
import statistics
from bisect import bisect_right
from collections import Counter, defaultdict, deque
from dataclasses import asdict, dataclass, replace
from datetime import date, timedelta

import test_all_families as fam
from robustness_audit import SAME_ISSUER_PREFS

ROOT = fam.ast.DATA_DIR
EXTRA = ROOT / "audit"
OUT = EXTRA / "results"
END = "2026-12-22"
OOS = "2022-04-01"
COST = {"TMON": 0.0002, "MOEX": 0.0002, "SYN": 0.0002, "SBFR": 0.0006, "LQDT": 0.0006}


def read(path):
    return json.loads(path.read_text())


def plus(day, days):
    return (date.fromisoformat(day) + timedelta(days=days)).isoformat()


@dataclass(frozen=True)
class Rule:
    fund: str = "SBFR"
    hedge: str = "MXI"
    kind: str = "post"
    threshold: float = 0.5
    floor: float = 0
    ceiling: float = 0.15
    sma: bool = True
    index_sma: bool = False
    slots: int = 5
    ratio: float = 1.0
    margin: float = 0.2
    buffer: float = 0.0
    capital: int = 300_000
    tax: float = 0.13
    costs: float = 1.0
    lag: int = 1
    payment: int = 15
    netting: bool = True
    exclude: str = ""
    carry_scale: float = 1.0
    future_close: bool = True


def size(budget, price, lot, nominal, ratio, margin, stock_fee, fut_fee):
    """Match whole contracts with enough lots. Never force a hedge over the cap."""
    if budget <= 0:
        return None
    unit = price * lot
    if not nominal:
        lots = math.floor(budget / (unit * (1 + stock_fee)))
        return (lots * lot, 0) if lots else None
    n = math.floor(budget / (nominal * (1 / ratio + margin)))
    while n:
        target = n * nominal / ratio
        lots = math.ceil(target / unit)
        if (
            lots * unit <= 1.10 * target
            and lots * unit * (1 + stock_fee) + n * nominal * (margin + fut_fee) <= budget
        ):
            return lots * lot, n
        n -= 1
    return None


@dataclass
class Leg:
    code: str
    n: int
    mark_price: float

    def mark(self, price):
        vm = (self.mark_price - price) * self.n * 10
        self.mark_price = price
        return vm


class Fund:
    def __init__(self, fee):
        self.fee = fee
        self.units = 0
        self.basis = self.fees = 0.0
        self.queue = deque()

    def rebalance(self, surplus, price):
        """Return unused cash (or deficit) and realised FIFO profit."""
        if surplus >= 0:
            buy = price * (1 + self.fee)
            n = math.floor(surplus / buy)
            if n:
                self.queue.append([n, buy])
                self.units += n
                self.basis += n * buy
                self.fees += n * price * self.fee
            return surplus - n * buy, 0.0
        sell = price * (1 - self.fee)
        n = min(self.units, math.ceil(-surplus / sell))
        self.units -= n
        self.fees += n * price * self.fee
        remainder, cost = n, 0.0
        while remainder:
            qty, paid = self.queue[0]
            take = min(qty, remainder)
            cost += take * paid
            remainder -= take
            if qty == take:
                self.queue.popleft()
            else:
                self.queue[0][0] -= take
        self.basis -= cost
        return surplus + n * sell, n * sell - cost


def bootstrap(deltas, block=63, draws=10000):
    """Paired circular moving blocks of daily log differences. Null centered at 0."""
    n = len(deltas)
    prefix = [0.0]
    for x in deltas * 2:
        prefix.append(prefix[-1] + x)
    obs = prefix[n]
    rng = random.Random(23065)
    sizes = [block] * (n // block) + ([n % block] if n % block else [])
    sums = []
    for _ in range(draws):
        s = 0.0
        for k in sizes:
            i = rng.randrange(n)
            s += prefix[i + k] - prefix[i]
        sums.append(s)
    sums.sort()
    p = (1 + sum(s - obs >= obs for s in sums)) / (draws + 1)
    return obs, sums[int(0.025 * draws)], sums[int(0.975 * draws)], p


class Market:
    def __init__(self):
        b = fam.ast.load_benchmarks()
        rates = b["RUSFAR"]
        rd = sorted(rates)
        self.futures = {}
        self.expiry = {}
        for path in sorted(EXTRA.glob("MM??.json")):
            code = path.stem
            self.futures[code] = read(path)
            self.expiry[code] = "2027-03-18" if code == "MMH7" else max(self.futures[code])
        self.perp = fam.load_perpetual()
        self.futures["IMOEXF"] = {d: (r["close"], r["settle"], None) for d, r in self.perp.items()}
        clearing = set().union(*(book.keys() for book in self.futures.values()))
        self.days = [d for d in sorted(b["IMOEX"]) if OOS <= d <= END and d in clearing]
        if set(self.perp) - set(self.days):
            raise ValueError("Missing swap dates")
        self.front = {}
        for d in self.days:
            eligible = [code for code, expiry in self.expiry.items() if expiry >= plus(d, 12)]
            code = min(eligible, key=self.expiry.get)
            if d not in self.futures[code]:
                raise ValueError(f"{code}: missing price {d}")
            self.front[d] = code
        self.funds = {x: read(EXTRA / f"broker_{x}.json") for x in ("TMON", "SBFR", "LQDT")}
        self.funds["MOEX"] = {d: r["close"] for d, r in fam.load_ma_map("ETF_TMON").items()}
        # The supplied ETF candle exporter dropped working Saturdays.
        for day in self.days:
            if date.fromisoformat(day).weekday() == 5:
                self.funds["MOEX"][day] = self.funds["MOEX"][plus(day, -1)]
        synth = {self.days[0]: 100.0}
        for a, d in zip(self.days, self.days[1:]):
            dt = (date.fromisoformat(d) - date.fromisoformat(a)).days
            rate = fam.pb.get_rate_pct(a, rd, rates)
            synth[d] = synth[a] * (1 + (rate - 0.5) / 100 * dt / 365)
        self.funds["SYN"] = synth
        raw = read(ROOT / "verified_events.json")
        symbols = {e["ticker"] for e in raw + fam.CANCELLED_EVENTS_SPEC}
        bars = fam.ast.load_candles_map(symbols)
        self.stock = {t: {r["date"]: r["close"] for r in rows} for t, rows in bars.items()}
        volumes = {}
        for t in bars:
            rows = read(ROOT / "candles" / (t + ".json"))
            volumes[t] = {r[6][:10]: int(r[5] or 0) for r in rows}
            self.stock[t].update({r[6][:10]: r[1] for r in rows if r[1] and r[6][:10] in clearing})
        catalog = read(ROOT / "moex_tqbr_catalog.json")
        events = fam.ast.enrich_events(raw, bars, b)
        cancelled = fam.pb.build_cancelled_events(bars, b)
        if len(cancelled) != 8:
            raise ValueError("Incomplete cancellation data")
        self.announcements = defaultdict(list)
        self.lots = {}
        grouped = {}
        for e in events + cancelled:
            d, t, i = e["decl_trade_date"], e["ticker"], e["decl_idx"]
            if d < "2022-03-01" or i < 20:
                continue
            before = bars[t][i - 20 : i]
            adv = statistics.median(r["value"] for r in before)
            # Choose between classes only on the same announcement day.
            key = (d, SAME_ISSUER_PREFS.get(t, t), e["record_date"])
            if key not in grouped or adv > grouped[key][0]:
                grouped[key] = adv, e
        for (day, issuer, record), (adv, e) in sorted(grouped.items()):
            if adv < 50e6:
                continue
            t = e["ticker"]
            i = e["decl_idx"]
            div_yield = e["dividend"] / self.stock[t][day]
            ratio = div_yield * 100 / fam.pb.get_rate_pct(day, rd, rates)
            # Historical lot proxy from pre-announcement volumes, cross-checked with catalog.
            lot = math.gcd(*(volumes[t][r["date"]] for r in bars[t][i - 20 : i]))
            if not lot:
                raise ValueError((t, day, "lot"))
            self.lots[t, day] = (lot, catalog.get(t, {}).get("lotsize"))
            # Never infer the exit from the observed drop in the stock price.
            rec = bisect_right(self.days, record) - 1
            cum = rec - (1 if record >= "2023-07-31" else 2)
            if cum < 2:
                continue
            for lag in (1, 2):
                k = bisect_right(self.days, day) + lag - 1
                if k >= cum:
                    continue
                self.announcements[lag, self.days[k]].append(
                    dict(
                        ticker=t,
                        issuer=issuer,
                        signal=day,
                        record=record,
                        lot=lot,
                        dy=div_yield,
                        score=ratio,
                        sma=e["stock_above_sma50"],
                        trend=e["imoex_above_sma50"],
                        pre=self.days[cum - 2],
                        post=self.days[cum + 1],
                        dividend=e["dividend"],
                        cancel=plus(e["cum_date"], 1) if e.get("is_cancelled") else None,
                    )
                )
        for picks in self.announcements.values():
            picks.sort(key=lambda e: (-e["score"], e["ticker"]))


def tax_due(spot, futures, rule):
    taxable = max(0.0, spot + futures) if rule.netting else max(0.0, spot) + max(0.0, futures)
    return taxable * rule.tax


def allowed(e, r):
    return (
        e["issuer"] != r.exclude
        and r.floor <= e["dy"] <= r.ceiling
        and e["score"] >= r.threshold
        and (not r.sma or e["sma"])
        and (not r.index_sma or e["trend"])
    )


def simulate(m, start, end, r):
    days = [d for d in m.days if start <= d <= end]
    prices = m.funds[r.fund]
    fund = Fund(COST[r.fund] * r.costs)
    sf, ff = 0.0008 * r.costs, 0.0005 * r.costs
    cash = peak = r.capital
    holdings, pending, ledger, curve = {}, [], [], {}
    counts = Counter()
    annual_spot = annual_fut = paid = dd = fund_gross = 0.0
    attribution = Counter()
    low_buffer = 1.0
    previous, prev_cash = None, cash
    buffer_day = None
    for d in days:
        price = prices[d]
        if previous:
            fund_gross += fund.units * (price - prices[previous])
            if d[:4] != previous[:4]:
                tax = tax_due(annual_spot, annual_fut, r)
                cash -= tax
                paid += tax
                annual_spot = annual_fut = 0.0
        cash += sum(v for date_due, v in pending if date_due <= d)
        pending = [(date_due, v) for date_due, v in pending if date_due > d]
        # VM is cash. A roll closes the old leg and resets the new leg's origin.
        prior_notional = sum(p["leg"].mark_price * 10 * p["n"] for p in holdings.values())
        todays_vm = 0.0
        for issuer, p in list(holdings.items()):
            t = p["ticker"]
            stock = m.stock[t].get(d)
            if stock is not None:
                p["last"] = stock
            if r.kind == "post" and not p["cancel"] and d == p["post"]:
                p["net_div"] = p["qty"] * p["dividend"] * (1 - r.tax)
                pending.append((plus(p["record"], r.payment), p["net_div"]))
            exit_now = stock is not None and (d >= p["exit_day"] or (p["cancel"] and d >= p["cancel"]))
            leg = p["leg"]
            if leg.n:
                close, settle, _ = m.futures[leg.code][d]
                if not r.future_close:
                    close = settle
                roll = not exit_now and leg.code != "IMOEXF" and m.expiry[leg.code] <= plus(d, 5)
                vm = leg.mark(close if roll or exit_now else settle)
                fees = ff * leg.n * 10 * close if roll or exit_now else 0.0
                if roll:
                    new = m.front[d]
                    price_in, mark, _ = m.futures[new][d]
                    if not r.future_close:
                        price_in = mark
                    fees += ff * leg.n * 10 * price_in
                    p["rolls"].append([d, new, close, price_in])
                    leg = p["leg"] = Leg(new, leg.n, price_in)
                    vm += leg.mark(mark)
                fund_in = correction = 0.0
                if leg.code == "IMOEXF":
                    bar = m.perp[d]
                    correction = bar["index_div"] * leg.n * 10
                    if not exit_now:
                        fund_in = bar["swaprate"] * leg.n * 10 * r.carry_scale
                change = vm + fund_in - correction - fees
                p["vm"] += vm
                p["funding"] += fund_in
                p["correction"] += correction
                p["fut_cost"] += fees
                cash += change
                annual_fut += change
                todays_vm += change
            if exit_now:
                sale = stock * p["qty"] * (1 - sf)
                cash += sale
                p["stock_pnl"] = sale - p["basis"]
                annual_spot += p["stock_pnl"]
                p.update(exit=d, px_out=stock, f_out=leg.mark_price)
                p["pair"] = (
                    p["stock_pnl"]
                    + p["vm"]
                    + p["funding"]
                    - p["correction"]
                    - p["fut_cost"]
                    + p["net_div"]
                )
                del holdings[issuer], p["leg"]
                ledger.append(p)
        if prior_notional:
            buffer = (prev_cash + todays_vm) / prior_notional
            if buffer < low_buffer:
                low_buffer, buffer_day = buffer, d
            if buffer < 0.12:
                counts["under12"] += 1
        # The fund can be sold, but a receivable cannot be pledged or spent.
        sales = fund.units * price * (1 - fund.fee)
        locked = sum(p["leg"].mark_price * 10 * p["n"] * r.margin for p in holdings.values())
        equity = (
            cash
            + sales
            + sum(p["last"] * p["qty"] for p in holdings.values())
            + sum(v for _, v in pending)
        )
        locked += r.buffer * equity
        if r.kind != "hold":
            for e in m.announcements[r.lag, d]:
                issuer, t = e["issuer"], e["ticker"]
                if not allowed(e, r) or issuer in holdings or d >= e[r.kind]:
                    continue
                if len(holdings) >= r.slots:
                    counts["full"] += 1
                    continue
                if d not in m.stock[t]:
                    counts["no_stock"] += 1
                    continue
                ep = m.stock[t][d]
                code = m.front[d] if r.hedge == "MXI" else r.hedge
                fp, settle, _ = m.futures[code][d] if code else (0.0, 0.0, 0)
                if not r.future_close:
                    fp = settle
                cap = min(cash + sales - locked, equity / r.slots)
                deal = size(cap, ep, e["lot"], fp * 10, r.ratio, r.margin, sf, ff)
                if not deal:
                    counts["size"] += 1
                    continue
                q, n = deal
                cost = q * ep * (1 + sf)
                fee = n * fp * 10 * ff
                leg = Leg(code, n, fp)
                vm = leg.mark(settle)
                carry = m.perp[d]["swaprate"] * 10 * n * r.carry_scale if code == "IMOEXF" else 0.0
                change = vm + carry - fee
                cash += change - cost
                annual_fut += change
                locked += n * 10 * settle * r.margin
                holdings[issuer] = dict(
                    e,
                    entry=d,
                    px_in=ep,
                    qty=q,
                    basis=cost,
                    n=n,
                    code=code,
                    leg=leg,
                    f_in=fp,
                    last=ep,
                    vm=vm,
                    funding=carry,
                    correction=0.0,
                    fut_cost=fee,
                    net_div=0.0,
                    rolls=[],
                    exit_day=e[r.kind],
                )
        free, realized = fund.rebalance(cash - locked, price)
        cash = free + locked
        if free < -1e-6:
            counts["margin_deficit"] += 1
        annual_spot += realized
        # Daily after-tax liquidation with all exit fees and pending net dividends.
        fund_exit = fund.units * price * (1 - fund.fee)
        stock_exit = sum(p["qty"] * p["last"] * (1 - sf) for p in holdings.values())
        sp = (
            annual_spot
            + fund_exit
            - fund.basis
            + stock_exit
            - sum(p["basis"] for p in holdings.values())
        )
        close_fees = sum(p["n"] * 10 * p["leg"].mark_price * ff for p in holdings.values())
        deferred = tax_due(sp, annual_fut - close_fees, r)
        value = cash + fund_exit + stock_exit + sum(v for _, v in pending) - close_fees - deferred
        curve[d] = value
        peak = max(peak, value)
        dd = min(dd, value / peak - 1)
        previous, prev_cash = d, cash

    years = (date.fromisoformat(days[-1]) - date.fromisoformat(days[0])).days / 365.25
    fees = fund.fees + fund.units * price * fund.fee
    for p in ledger:
        for key in ("stock_pnl", "vm", "funding", "correction", "fut_cost", "net_div", "pair"):
            attribution[key] += p[key]
        attribution["rolls"] += len(p["rolls"])
    if not holdings:
        check = r.capital + fund_gross - fees + attribution["pair"] - paid - deferred
        if abs(check - value) > 0.01:
            raise ArithmeticError(("cash reconciliation", check, value))
    stats = dict(
        start=days[0],
        end=days[-1],
        profit=value - r.capital,
        cagr=(value / r.capital) ** (1 / years) - 1,
        ret=value / r.capital - 1,
        dd=dd,
        trades=len(ledger),
        wins=sum(p["pair"] > 0 for p in ledger),
        opened=len(holdings),
        fund_gross=fund_gross,
        fund_cost=fees,
        paid=paid,
        deferred=deferred,
        receivable=sum(v for _, v in pending),
        low_buffer=low_buffer,
        buffer_day=buffer_day,
        **counts,
        **attribution,
    )
    return stats, curve, ledger


def rules(core, perp=True, sbfr=True):
    h4 = Rule(fund=core)
    h3 = replace(h4, threshold=0, floor=0.05, sma=False, kind="pre")
    l8 = replace(h4, hedge="")
    result = {
        "Park": replace(l8, kind="hold"),
        "L8pre": replace(l8, kind="pre"),
        "L8": l8,
        "H4": h4,
        "H1": replace(h4, kind="pre"),
        "H5": replace(h4, sma=False),
        "H3": h3,
        "H3post": replace(h3, kind="post"),
        "PreSpot": replace(h3, hedge=""),
        "PostSpot": replace(h3, hedge="", kind="post"),
    }
    if sbfr:
        result.update(
            {
                "SBFR": Rule(hedge="", kind="hold"),
                "LQDT": Rule(fund="LQDT", hedge="", kind="hold"),
                "P1": Rule(hedge="", index_sma=True),
                "P2": Rule(hedge=""),
                "P3": Rule(hedge="", index_sma=True, kind="pre"),
                "P5": replace(h3, fund="SBFR", hedge=""),
                "P5post": replace(h3, fund="SBFR", hedge="", kind="post"),
                "PLpost": replace(h3, fund="LQDT", hedge="", kind="post"),
                "C1": Rule(),
                "C2": Rule(sma=False),
                "C3": Rule(kind="pre"),
                "C4": replace(h3, fund="SBFR"),
                "C4post": replace(h3, fund="SBFR", kind="post"),
                "QL": replace(h3, fund="LQDT"),
                "PL": replace(h3, fund="LQDT", hedge=""),
            }
        )
    if perp:
        for name in ("H3", "H4", "C1", "C4", "C4post"):
            result[name + "F"] = replace(result[name], hedge="IMOEXF")
    return result


WINDOWS = {
    "OOS": (OOS, END, "SYN"),
    "early": (OOS, "2024-12-30", "SYN"),
    "22": (OOS, "2022-12-31", "SYN"),
    "23": ("2023", "2023-12-31", "SYN"),
    "24": ("2024", "2024-12-31", "SYN"),
    "funds": ("2024-02-01", END, "MOEX"),
    "25": ("2025", "2025-12-31", "MOEX"),
    "25-26": ("2025", END, "MOEX"),
    "common": ("2025-02-25", END, "TMON"),
    "26": ("2026", END, "TMON"),
    "year": ("2025-12-22", END, "TMON"),
}
STRESS = {
    "double": dict(costs=2.0),
    "15pct": dict(tax=0.15),
    "both": dict(costs=2.0, tax=0.15),
    "50k": dict(capital=50_000),
    "50k_2": dict(capital=50_000, slots=2),
    "50k_1": dict(capital=50_000, slots=1),
    "1m": dict(capital=1_000_000),
    "delay": dict(lag=2, payment=30),
    "segregated": dict(netting=False),
    "no_swap": dict(carry_scale=0.0),
    "settle": dict(future_close=False),
    "go30": dict(margin=0.30),
    "buffer5": dict(buffer=0.05),
    "strict_cash": dict(buffer=0.05, margin=0.30, costs=2.0, tax=0.15),
    "joint": dict(margin=0.30, tax=0.15, costs=2.0, lag=2, payment=30, netting=False),
}


def excess(a, b):
    if a.keys() != b.keys():
        raise ValueError("unmatched calendars")
    previous = 0.0
    deltas = []
    for d in a:
        level = math.log(a[d] / b[d])
        deltas.append(level - previous)
        previous = level
    return deltas


def export_csv(name, rows):
    fields = list(dict.fromkeys(key for row in rows for key in row))
    with (OUT / name).open("w", newline="") as out:
        writer = csv.DictWriter(out, fields)
        writer.writeheader()
        writer.writerows(rows)


def verify_ledger(m, trades, r):
    # Independent endpoint reconstruction. No daily mark or cash-engine logic.
    for p in trades:
        t, d0, d1 = p["ticker"], p["entry"], p["exit"]
        assert p["signal"] < d0 < d1 and p["qty"] % p["lot"] == 0
        stock = p["qty"] * (
            m.stock[t][d1] * (1 - 0.0008 * r.costs) - m.stock[t][d0] * (1 + 0.0008 * r.costs)
        )
        amount = p["n"] * 10
        code, start = p["code"], d0
        vm = fee = carry = 0.0
        if amount:
            for stop, new, *_ in p["rolls"] + [[d1, None]]:
                a = m.futures[code][start][0]
                b = m.futures[code][stop][0]
                vm += (a - b) * amount
                fee += (a + b) * amount * 0.0005 * r.costs
                start, code = stop, new
            if r.hedge == "IMOEXF":
                carry = amount * (
                    sum(v["swaprate"] for d, v in m.perp.items() if d0 <= d < d1)
                    - sum(v["index_div"] for d, v in m.perp.items() if d0 < d <= d1)
                )
        div = p["qty"] * p["dividend"] * (1 - r.tax) if not p["cancel"] and d1 >= p["post"] else 0
        assert abs(vm - p["vm"]) < 0.01
        assert abs(stock + vm + carry - fee + div - p["pair"]) < 0.01


def paired_hedges(m, trades):
    """Reprice just the short on identical MXI dates and contract counts."""
    mx = perp = swap = div = 0.0
    for p in trades:
        start, end = p["entry"], p["exit"]
        a, b = m.perp[start]["close"], m.perp[end]["close"]
        amount = p["n"] * 10
        mx += p["vm"] - p["fut_cost"]
        perp += amount * (a - b - 0.0005 * (a + b))
        swap += amount * sum(x["swaprate"] for d, x in m.perp.items() if start <= d < end)
        div += amount * sum(x["index_div"] for d, x in m.perp.items() if start < d <= end)
    return dict(matched_mxi=mx, matched_perp=perp + swap - div, matched_swap=swap, matched_div=div)


def intraday():
    import compare_intraday_ai as ai

    low = {}
    for t in ai.WHITELIST:
        if not (ai.CACHE_DIR / f"{t}_2526_10m.json").exists():
            raise FileNotFoundError(f"Missing intraday cache for {t}")
        low[t] = ai.load_or_fetch_intraday(t, "2526", "2025-01-01", END, 10)
    high = {t: ai.resample_bars(bars, 30) for t, bars in low.items()}
    return {
        key: ai.backtest_intraday_ai(low, high, fam.ast.load_benchmarks(), start, end)
        for key, (start, end, _) in WINDOWS.items()
        if key in ("year", "26", "25-26")
    }


def rolling(m):
    rows = []
    for start in ["2025-02-25"] + [f"2025-{month:02}-01" for month in range(3, 13)] + ["2025-12-22"]:
        actual = next(d for d in m.days if d >= start)
        end = plus(actual, 365)
        for name, r in rules("TMON").items():
            s, _, _ = simulate(m, actual, end, r)
            rows.append(dict(strategy=name, **s))
    export_csv("annual_starts.csv", rows)


def audit_original(m):
    """Independently replay all 2026 closed H4-DISC pairs in the supplied study."""
    raw = read(ROOT / "verified_events.json")
    bars = fam.ast.load_candles_map({e["ticker"] for e in raw + fam.CANCELLED_EVENTS_SPEC})
    b = fam.ast.load_benchmarks()
    mm, meta = fam.load_fut_series("MM", list("234567"))
    ev = fam.deduplicate_issuer_classes(fam.ast.enrich_events(raw, bars, b))
    safe = fam.build_safe_index(sorted(b["IMOEX"]), sorted(b["RUSFAR"]), b["RUSFAR"])
    result = fam.backtest_div_engine(
        ev,
        fam.pb.build_cancelled_events(bars, b),
        bars,
        b,
        mm,
        meta,
        m.perp,
        safe,
        "2026-01-01",
        END,
        hedge_mode="quarterly_discrete",
        record_trades=True,
    )
    rows = result["trade_log"]
    expiry = {code: end for code, _, end in meta}
    for p in rows:
        day = p["entry"]
        code = fam.pick_front(day, mm, meta)
        n = p["n_fut"]
        initial = price = mm[code][day]["close"]
        pnl = -price * 0.0005
        rolls = []
        for d in m.days:
            if day < d <= p["exit"] and d in mm[code] and expiry[code] <= plus(d, 5):
                new = fam.pick_front(d, mm, meta, 20)
                pnl += price - mm[code][d]["close"] - 0.001 * price
                code = new
                price = mm[code][d]["close"]
                rolls.append((d, code))
        pnl += price - mm[code][p["exit"]]["close"] - 0.0005 * price
        assert abs(pnl * n * 10 - p["fpnl"]) < 0.01
        q = p["stock_alloc"] * 0.9992 / p["ep"]
        assert abs(q * p["xp"] * 0.9992 - p["stock_alloc"] - p["spnl"]) < 0.01
        lot = read(ROOT / "moex_tqbr_catalog.json")[p["ticker"]]["lotsize"]
        p.update(rolls=rolls, fractional_lots=q / lot, initial_margin=initial * n * 2)
    assert len(rows) == 13
    export_csv("original_2026.csv", rows)


def parameter_grid(m, window, result):
    start, end, core = WINDOWS[window]
    park = result["Park"]["cagr"]
    rows = []
    for threshold, ceiling, slots, ratio, margin, sma in itertools.product(
        (0.4, 0.5, 0.6), (0.12, 0.15, 0.18), (3, 5, 8), (0.8, 1.0, 1.2), (0.15, 0.2, 0.3), (False, True)
    ):
        rule = Rule(
            fund=core if window == "OOS" else "SBFR",
            threshold=threshold,
            ceiling=ceiling,
            slots=slots,
            ratio=ratio,
            margin=margin,
            sma=sma,
        )
        stats, _, _ = simulate(m, start, end, rule)
        rows.append(dict(group="post", **asdict(rule), edge=stats["cagr"] - park, **stats))
    for floor, ceiling, slots, ratio, margin in itertools.product(
        (0.04, 0.05, 0.06), (0.12, 0.15, 0.18), (3, 5, 8), (0.8, 1.0, 1.2), (0.15, 0.2, 0.3)
    ):
        rule = Rule(
            fund=core if window == "OOS" else "SBFR",
            kind="pre",
            threshold=0,
            floor=floor,
            ceiling=ceiling,
            slots=slots,
            ratio=ratio,
            margin=margin,
            sma=False,
        )
        stats, _, _ = simulate(m, start, end, rule)
        rows.append(dict(group="pre", **asdict(rule), edge=stats["cagr"] - park, **stats))
        post = replace(rule, kind="post")
        stats, _, _ = simulate(m, start, end, post)
        rows.append(dict(group="wide_post", **asdict(post), edge=stats["cagr"] - park, **stats))
        if ratio == 1 and margin == 0.2:
            spot = replace(post, hedge="")
            stats, _, _ = simulate(m, start, end, spot)
            rows.append(dict(group="wide_spot", **asdict(spot), edge=stats["cagr"] - park, **stats))
    export_csv(f"grid_{window}.csv", rows)
    out = {}
    for kind in ("post", "pre", "wide_post", "wide_spot"):
        sample = [x for x in rows if x["group"] == kind]
        valid = [x for x in sample if not x.get("margin_deficit") and not x.get("under12")]
        edges = sorted(100 * x["edge"] for x in valid)
        out[kind] = dict(
            n=len(sample),
            valid=len(valid),
            wins=sum(v > 0 for v in edges),
            minimum=edges[0],
            median=statistics.median(edges),
            maximum=edges[-1],
            breaches=sum(x.get("margin_deficit", 0) > 0 for x in sample),
            under12=sum(x.get("under12", 0) > 0 for x in sample),
        )
    return out


def main():
    OUT.mkdir(exist_ok=True)
    m = Market()
    audit_original(m)
    rolling(m)
    (OUT / "intraday.json").write_text(json.dumps(intraday()))
    base, stress, tests, grid = {}, {}, {}, {}
    ledger, exclusions = [], []
    for window, (start, end, core) in WINDOWS.items():
        strategies = rules(core, core != "SYN", core != "SYN")
        base[window], stress[window], tests[window] = {}, {}, {}
        curves = {}
        for name, r in strategies.items():
            s, curve, trades = simulate(m, start, end, r)
            verify_ledger(m, trades, r)
            if name in ("C4", "C4post"):
                s.update(paired_hedges(m, trades))
            base[window][name] = s
            curves[name] = curve
            ledger.extend(dict(window=window, strategy=name, **p) for p in trades)
            if window in ("OOS", "25-26", "common", "26", "year") and name in (
                "Park",
                "L8",
                "L8pre",
                "H3",
                "H4",
                "H5",
                "SBFR",
                "LQDT",
                "C1",
                "C4",
                "C4F",
                "C1F",
                "P5",
                "P5post",
                "PLpost",
                "C4post",
                "C4postF",
                "H3post",
            ):
                stress[window][name] = {
                    k: simulate(m, start, end, replace(r, **change))[0] for k, change in STRESS.items()
                }
                if window in ("OOS", "25-26", "26", "year") and name in (
                    "H3",
                    "H4",
                    "C1",
                    "C4",
                    "P5",
                    "H3post",
                    "C4post",
                    "P5post",
                ):
                    for issuer in sorted({p["issuer"] for p in trades}):
                        excl = simulate(m, start, end, replace(r, exclude=issuer))[0]
                        exclusions.append(dict(window=window, strategy=name, issuer=issuer, **excl))
        (OUT / f"curves_{window}.json").write_text(json.dumps(curves))
        if window in ("OOS", "25-26", "26", "common", "funds", "year"):
            for name in (
                "H3",
                "H4",
                "H5",
                "C1",
                "C4",
                "C4F",
                "SBFR",
                "LQDT",
                "P5",
                "C4post",
                "C4postF",
                "P5post",
                "H3post",
            ):
                if name not in curves:
                    continue
                peers = {
                    "H3post": ["H3"],
                    "C4": ["C4F"],
                    "C4post": ["C4", "C4postF", "P5post"],
                    "P5post": ["P5"],
                }
                for other in ["Park", "L8", "L8pre", "SBFR"] + peers.get(name, []):
                    if other not in curves or other == name:
                        continue
                    ds = excess(curves[name], curves[other])
                    stats = base[window][name]
                    years = (
                        date.fromisoformat(stats["end"]) - date.fromisoformat(stats["start"])
                    ).days / 365.25
                    for block in (21, 63, 126):
                        est, lo, hi, p = bootstrap(ds, block)
                        tests[window][f"{name}/{other}/{block}"] = [
                            *(100 * math.expm1(x / years) for x in (est, lo, hi)),
                            p,
                        ]
        if window in ("OOS", "25-26"):
            grid[window] = parameter_grid(m, window, base[window])
        print(window, "checked", len(strategies), flush=True)
    export_csv("ledger.csv", ledger)
    export_csv("exclusions.csv", exclusions)
    files = [ROOT / f"{name}.json" for name in ("benchmarks", "verified_events", "moex_tqbr_catalog")]
    files.extend((ROOT / "candles").glob("*.json"))
    files.extend((ROOT / "intraday_ai").glob("*_2526_10m.json"))
    files.extend((ROOT / "multiasset").glob("*.json"))
    files.extend(EXTRA.glob("MM??.json"))
    files.extend(EXTRA.glob("broker_*.json"))
    files.append(EXTRA / "IMOEXDIV.json")
    hashes = {
        str(p.relative_to(ROOT)): hashlib.sha256(p.read_bytes()).hexdigest() for p in sorted(files)
    }
    for name, obj in [
        ("base", base),
        ("stress", stress),
        ("bootstrap", tests),
        ("grid", grid),
        ("inputs", hashes),
    ]:
        (OUT / f"{name}.json").write_text(json.dumps(obj, indent=2, sort_keys=True) + "\n")
    print("Results:", OUT)


if __name__ == "__main__":
    main()
