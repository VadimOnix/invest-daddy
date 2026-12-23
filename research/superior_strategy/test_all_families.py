#!/usr/bin/env python3
"""
Шаг 5: Полный бэктест и аудит всех оставшихся семейств стратегий MOEX (2018–2026, обычный счёт 13% НДФЛ,
тариф «Премиум», стартовый капитал 300 000 ₽):

  Часть A. Полный 8.5-летний аудит Семейства 1 (Хеджированная дивидендная стратегия):
           - 2018-07..2021-12 (IS, бычий рынок низких ставок, реальные MIX MXH9..MXZ1)
           - 2022-04..2026-12 (OOS, высокие ставки + кризис, реальные MIX и МИНИ MXI MMH2..MMZ7)
           - Дискретные целые контракты MXI (~22–32 тыс. ₽) и целые лоты акций на 300 000 ₽
           - Сравнение квартального MXI vs вечного IMOEXF (с реальным биржевым SWAPRATE!)
           - Посделочный аудит ВСЕХ сделок 2026 года!
  Часть B. Семейство 4: Кросс-секционный моментум акций (143 акции TQBR) + краткосрочный возврат к среднему RSI(2)
           + рыночно-нейтральный Long Top-5 Моментум / Short MXI.
  Часть C. Семейство 5: Кэш-энд-кэрри и фандинг-арбитраж FORTS на реальных котировках и реальном SWAPRATE
           (GLDRUB/TGLD+GLDRUBF, CNYRUB+CNYRUBF, SBER+SBERF, SBMX+IMOEXF, SBMX+MXI).
  Часть D. Семейство 6: Авторские синтезированные стратегии (Pure-Spot на ядре SBFR/LQDT + Див/RSI2
           И Portable-Alpha на ядре SBFR/TMON + Хеджированный дивидендный альфа-слой MXI).
"""

from __future__ import annotations

import json
import math
import statistics
import sys
from collections import defaultdict
from datetime import date, timedelta
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "dividend_strategy"))
import analyze_strategies as ast
import portfolio_backtest as pb
from robustness_audit import CANCELLED_EVENTS_SPEC, deduplicate_issuer_classes

MA_DIR = ast.DATA_DIR / "multiasset"


def short_carry(contracts: int, swap: float, index_div: float) -> float:
    return 10.0 * contracts * (swap - index_div)


def load_perpetual() -> dict:
    history = load_ma_map("FUTH_IMOEXF")
    path = ast.DATA_DIR / "audit" / "IMOEXDIV.json"
    if not path.exists():
        raise FileNotFoundError("Run collect_audit_data.py first for IMOEXDIV")
    dividends = json.loads(path.read_text())
    for day, bar in history.items():
        if day <= "2026-12-22":
            bar["index_div"] = dividends[day]
    return history


def load_ma_map(name: str) -> dict[str, dict]:
    p = MA_DIR / f"{name}.json"
    if not p.exists():
        return {}
    return {r["date"]: r for r in json.loads(p.read_text())}


def load_fut_series(prefix: str, years: list[str]) -> tuple[dict[str, dict[str, dict]], list[tuple[str, str, str]]]:
    contracts: dict[str, dict[str, dict]] = {}
    meta: list[tuple[str, str, str]] = []
    for yr in years:
        for mo in ["H", "M", "U", "Z"]:
            code = f"{prefix}{mo}{yr}"
            m = load_ma_map(f"FUT_{code}")
            if m:
                ds = sorted(m.keys())
                contracts[code] = m
                # The four 2027 contracts are still trading at the Dec 2026 cutoff.
                # Their last cached bar is not an expiry date.
                expiry = ds[-1]
                if yr == "7" and ds[-1] < "2027-01-01":
                    expiry = {"H": "2027-03-18", "M": "2027-06-17",
                              "U": "2027-09-16", "Z": "2027-12-16"}[mo]
                meta.append((code, ds[0], expiry))
    meta.sort(key=lambda x: x[2])
    return contracts, meta


def pick_front(d: str, contracts: dict[str, dict[str, dict]], meta: list[tuple[str, str, str]], min_days: int = 12) -> str | None:
    cur = date.fromisoformat(d)
    for code, _, last_d in meta:
        if d in contracts[code]:
            if (date.fromisoformat(last_d) - cur).days >= min_days:
                return code
    return None


def build_safe_index(dates: list[str], rusfar_dates: list[str], rusfar_map: dict[str, float], mode: str = "tmon_synth") -> dict[str, float]:
    """
    Строит дневной индекс защитного кэш-актива (брутто, до НДФЛ):
    - 'tmon_synth': RUSFAR - 0.5% TER (единый ряд 2018-2026)
    - 'tmon_real':  реальный БПИФ TMON@ (с 2023-07), до этого LQDT / RUSFAR-0.5%
    - 'lqdt_real':  реальный БПИФ LQDT (с 2022-07), до этого RUSFAR-0.3%
    - 'sbfr_real':  реальный БПИФ флоатеров SBFR (с 2024-02), до этого LQDT / RUSFAR-0.5%
    - 'rufl_idx':   индекс корп. флоатеров RUFLCBTR - 0.2% (с 2024-01), до этого RUSFAR-0.5%
    """
    tmon_r = {d: r["close"] for d, r in load_ma_map("ETF_TMON").items()}
    lqdt_r = {d: r["close"] for d, r in load_ma_map("ETF_LQDT").items()}
    sbfr_r = {d: r["close"] for d, r in load_ma_map("ETF_SBFR").items()}
    rufl_r = {d: r["close"] for d, r in load_ma_map("IDX_RUFLCBTR").items()}

    out: dict[str, float] = {}
    val = 100.0
    prev_dt = None
    prev_d = None
    for d in dates:
        cur_dt = date.fromisoformat(d)
        if prev_dt is not None:
            cal = (cur_dt - prev_dt).days
            r_def = max(0.0, pb.get_rate_pct(d, rusfar_dates, rusfar_map) - (0.3 if mode == "lqdt_real" else 0.5)) / 100.0
            step = 1.0 + r_def * (cal / 365.0)
            if mode == "tmon_real" and d in tmon_r and prev_d in tmon_r:
                step = tmon_r[d] / tmon_r[prev_d]
            elif mode == "lqdt_real" and d in lqdt_r and prev_d in lqdt_r:
                step = lqdt_r[d] / lqdt_r[prev_d]
            elif mode == "sbfr_real":
                if d in sbfr_r and prev_d in sbfr_r:
                    step = sbfr_r[d] / sbfr_r[prev_d]
                elif d in lqdt_r and prev_d in lqdt_r:
                    step = lqdt_r[d] / lqdt_r[prev_d]
            elif mode == "rufl_idx":
                if d in rufl_r and prev_d in rufl_r:
                    step = (rufl_r[d] / rufl_r[prev_d]) * (1.0 - 0.002 * cal / 365.0)
            val *= step
        out[d] = val
        prev_dt = cur_dt
        prev_d = d
    return out


def compute_curve_metrics(
    eq_curve: list[tuple[str, float]],
    rusfar_dates: list[str],
    rusfar_map: dict[str, float],
    initial_capital: float = 300_000.0,
) -> dict:
    eqs = [v for _, v in eq_curve]
    yrs = max(0.08, (date.fromisoformat(eq_curve[-1][0]) - date.fromisoformat(eq_curve[0][0])).days / 365.25)
    cagr = (eqs[-1] / eqs[0]) ** (1.0 / yrs) - 1.0
    peak = eqs[0]
    mdd = 0.0
    for v in eqs:
        if v > peak:
            peak = v
        mdd = min(mdd, v / peak - 1.0)
    drets = [eqs[i] / eqs[i - 1] - 1.0 for i in range(1, len(eqs))]
    ex_rets = []
    for i in range(1, len(eq_curve)):
        dd = (date.fromisoformat(eq_curve[i][0]) - date.fromisoformat(eq_curve[i - 1][0])).days
        rf = pb.get_rate_pct(eq_curve[i][0], rusfar_dates, rusfar_map) / 100.0 * (dd / 365.0)
        ex_rets.append(drets[i - 1] - rf)
    sd = statistics.stdev(ex_rets) if len(ex_rets) > 1 else 0.0
    sh_ex = (statistics.mean(ex_rets) * 252 / (sd * math.sqrt(252))) if sd > 0 else 0.0
    by_y = defaultdict(list)
    for ds, v in eq_curve:
        by_y[int(ds[:4])].append(v)
    yr_map = {}
    prev_v = eqs[0]
    for y in sorted(by_y):
        yr_map[y] = by_y[y][-1] / prev_v - 1.0
        prev_v = by_y[y][-1]
    return {
        "final": eqs[-1],
        "profit": eqs[-1] - initial_capital,
        "cagr": cagr * 100.0,
        "mult": eqs[-1] / eqs[0],
        "max_dd": mdd * 100.0,
        "sharpe_ex": sh_ex,
        "calmar": (cagr / abs(mdd)) if mdd < 0 else 99.9,
        "yearly": yr_map,
    }


# ==============================================================================
# ЧАСТЬ A & D: Универсальный бэктестер дивидендной / хеджированной стратегии
# Поддерживает:
#   - 2018-2026 реальные MIX / MXI (MM*) И вечный IMOEXF с реальным SWAPRATE!
#   - Дискретные целые контракты MXI (номинал = price * 10) на 300 000 ₽
#   - Любой защитный кэш-актив (TMON@, LQDT, SBFR флоатеры, RUFLCBTR) с честной
#     комиссией за покупку/продажу кэш-актива и честной дневной Net Liquidation Value!
# ==============================================================================
def backtest_div_engine(
    events: list[dict],
    cancelled: list[dict],
    candles_map: dict[str, list[dict]],
    benchmarks: dict[str, dict[str, float]],
    contracts: dict[str, dict[str, dict]],
    meta: list[tuple[str, str, str]],
    imoexf_hist: dict[str, dict],
    safe_idx: dict[str, float],
    start_date: str,
    end_date: str,
    min_adv: float = 50e6,
    min_y_to_r: float = 0.5,
    min_yield: float = 0.0,
    max_yield: float = 0.15,
    require_sma50: bool = True,
    require_imoex_sma50: bool = False,
    hedge_mode: str = "quarterly",   # "none", "quarterly", "quarterly_discrete", "imoexf_discrete"
    hedge_ratio: float = 1.0,
    kind: str = "post",              # "pre" (cum-2) или "post" (ex_close)
    max_slots: int = 5,
    go_ratio: float = 0.20,
    stock_side_cost: float = 0.0008, # 0.04% Премиум + 0.04% спред
    fut_side_cost: float = 0.0005,   # 0.025% Премиум FORTS + 0.025% спред
    safe_side_cost: float = 0.0002,  # TMON@ 0% ком + 0.02% спред (для SBFR/LQDT передаём 0.0006!)
    tax_rate: float = 0.13,
    initial_capital: float = 300_000.0,
    label: str = "",
    record_trades: bool = False,
) -> dict:
    imoex_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if start_date <= d <= end_date]
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]
    bar_by_date = {t: {b["date"]: b for b in bars} for t, bars in candles_map.items()}

    all_evs = list(events) + list(cancelled)
    entries_by_date: dict[str, list[tuple[dict, float, str]]] = defaultdict(list)
    for ev in all_evs:
        t = ev["ticker"]
        bars = candles_map.get(t)
        if not bars or ev["adv20_med_rub"] < min_adv:
            continue
        dy = ev["div_yield_at_decl"]
        if dy > max_yield or dy < min_yield:
            continue
        rate = pb.get_rate_pct(ev["decl_trade_date"], rusfar_dates, rusfar_map)
        y_r = (dy * 100.0) / rate if rate > 0 else 0.0
        if y_r < min_y_to_r:
            continue
        if require_sma50 and ev.get("stock_above_sma50") is not True:
            continue
        if require_imoex_sma50 and ev.get("imoex_above_sma50") is not True:
            continue
        di, ci = ev["decl_idx"], ev["cum_idx"]
        is_canc = ev.get("is_cancelled", False)
        e_idx = di + 1
        if e_idx >= len(bars) or e_idx >= ci:
            continue
        e_date = bars[e_idx]["date"]
        if e_date < start_date or e_date > end_date:
            continue
        if is_canc:
            px_date = bars[ci]["date"]
        elif kind == "pre":
            xi = ci - 2
            if xi <= e_idx:
                continue
            px_date = bars[xi]["date"]
        else:
            xi = ev["ex_idx"]
            if xi >= len(bars):
                continue
            px_date = bars[xi]["date"]
        entries_by_date[e_date].append((ev, y_r, px_date))

    # Кэш держим в защитном активе SAFE (TMON@ / LQDT / SBFR) с точным учётом cost_basis для НДФЛ!
    safe_val = initial_capital
    safe_basis = initial_capital
    positions: dict[str, dict] = {}
    pending_divs: list[tuple[str, float]] = []

    realized_year = 0.0
    loss_carry = 0.0
    safe_gain_tot = 0.0
    stock_pnl_tot = 0.0
    fut_pnl_tot = 0.0
    funding_tot = 0.0
    div_net_tot = 0.0
    trades_cnt = 0
    wins_cnt = 0
    rolls_cnt = 0
    trade_log: list[dict] = []

    def withdraw_safe(amount: float) -> float:
        """Снимает сумму из защитного фонда SAFE с учётом комиссии и фиксации НДФЛ."""
        nonlocal safe_val, safe_basis, realized_year
        if amount <= 0 or safe_val <= 0:
            return 0.0
        gross_sell = min(safe_val, amount / (1.0 - safe_side_cost))
        frac = min(1.0, gross_sell / safe_val)
        sold_b = safe_basis * frac
        net_cash = gross_sell * (1.0 - safe_side_cost)
        realized_year += net_cash - sold_b
        safe_val = max(0.0, safe_val - gross_sell)
        safe_basis = max(0.0, safe_basis - sold_b)
        return net_cash

    def deposit_safe(amount: float) -> None:
        """Паркует кэш в защитный фонд SAFE с учётом комиссии."""
        nonlocal safe_val, safe_basis
        if amount <= 0:
            return
        net_in = amount * (1.0 - safe_side_cost)
        safe_val += net_in
        safe_basis += amount

    eq_curve: list[tuple[str, float]] = []
    prev_d: str | None = None
    prev_yr: int | None = None

    for d in imoex_dates:
        cur_dt = date.fromisoformat(d)
        cur_yr = cur_dt.year

        # 1. Дневная переоценка защитного фонда SAFE (TMON@ / LQDT / SBFR)
        if prev_d is not None and safe_val > 0:
            p1, p0 = safe_idx.get(d), safe_idx.get(prev_d)
            if p1 and p0 and p0 > 0:
                g = safe_val * (p1 / p0 - 1.0)
                safe_val += g
                safe_gain_tot += g

        # 2. Годовое удержание НДФЛ 13% по итогам года (из SAFE)
        if prev_yr is not None and cur_yr != prev_yr:
            if tax_rate > 0:
                if realized_year > 0:
                    used = min(realized_year, loss_carry)
                    loss_carry -= used
                    tax = (realized_year - used) * tax_rate
                    if tax > 0 and safe_val > 0:
                        # Списываем налог (уменьшаем и стоимость, и пропорционально базу)
                        take = min(safe_val, tax)
                        frac = take / safe_val
                        safe_val -= take
                        safe_basis *= (1.0 - frac)
                else:
                    loss_carry += -realized_year
            realized_year = 0.0
        prev_yr = cur_yr

        # 3. Дивидендную поправку платит вчерашний шорт. Вход/выход до клиринга.
        if hedge_mode == "imoexf_discrete" and d in imoexf_hist:
            for p in positions.values():
                if p["n_fut"] > 0:
                    f_cash = short_carry(p["n_fut"], 0, imoexf_hist[d]["index_div"])
                    fut_pnl_tot += f_cash
                    realized_year += f_cash
                    p["fut_realized"] += f_cash
                    if f_cash >= 0:
                        deposit_safe(f_cash)
                    else:
                        withdraw_safe(-f_cash)

        # 4. Зачисление дивидендов (сразу в SAFE)
        still = []
        for pd, amt in pending_divs:
            if d >= pd:
                deposit_safe(amt)
            else:
                still.append((pd, amt))
        pending_divs = still

        # 5. Перекладка квартальных фьючерсов + выходы по дате
        to_close = []
        for t, p in positions.items():
            if hedge_mode in ("quarterly", "quarterly_discrete") and p["fut_code"] is not None:
                fcode = p["fut_code"]
                exp_d = next(ld for c, _, ld in meta if c == fcode)
                if (date.fromisoformat(exp_d) - cur_dt).days <= 5 and d in contracts[fcode]:
                    new_code = pick_front(d, contracts, meta, min_days=20)
                    if new_code and new_code != fcode:
                        old_p = contracts[fcode][d]["close"]
                        new_p = contracts[new_code][d]["close"]
                        fpnl = (p["fut_entry"] - old_p) / p["fut_entry"] * p["fut_notional"]
                        roll_cost = 2.0 * fut_side_cost * p["fut_notional"]
                        net_fpnl = fpnl - roll_cost
                        fut_pnl_tot += net_fpnl
                        realized_year += net_fpnl
                        p["fut_realized"] += net_fpnl
                        if net_fpnl >= 0:
                            deposit_safe(net_fpnl)
                        else:
                            withdraw_safe(-net_fpnl)
                        p["fut_code"] = new_code
                        p["fut_entry"] = new_p
                        if hedge_mode == "quarterly_discrete":
                            # Для мини-MXI 1 пункт = 10 ₽; новый номинал = n_fut * new_p * 10
                            mult_c = 10.0 if new_code.startswith("MM") else 1.0
                            p["fut_notional"] = p["n_fut"] * new_p * mult_c
                        rolls_cnt += 1

            bar = bar_by_date[t].get(d)
            if not bar:
                continue
            if kind == "post" and not p["ev"].get("is_cancelled") and not p["div_got"] and d >= p["ev"]["ex_date"]:
                dnet = p["shares"] * p["ev"]["dividend"] * (1 - tax_rate)
                div_net_tot += dnet
                pay_d = (date.fromisoformat(p["ev"]["record_date"]) + timedelta(days=15)).isoformat()
                pending_divs.append((pay_d, dnet))
                p["div_got"] = True
                p["div_net"] = dnet
            if d >= p["px_date"]:
                to_close.append((t, bar["close"]))

        for t, xp in to_close:
            p = positions.pop(t)
            proceeds = p["shares"] * xp * (1.0 - stock_side_cost)
            spnl = proceeds - p["stock_cost"]
            stock_pnl_tot += spnl
            realized_year += spnl
            deposit_safe(proceeds)

            fpnl_close = 0.0
            if p["fut_notional"] > 0:
                if hedge_mode == "imoexf_discrete":
                    f_close = imoexf_hist[d]["close"] if d in imoexf_hist else p["fut_last"]
                    fpnl_close = (p["fut_entry"] - f_close) * 10.0 * p["n_fut"] - fut_side_cost * (f_close * 10.0 * p["n_fut"])
                else:
                    fbar = contracts[p["fut_code"]].get(d)
                    f_close = fbar["close"] if fbar else p["fut_last"]
                    fpnl_close = (p["fut_entry"] - f_close) / p["fut_entry"] * p["fut_notional"] - fut_side_cost * p["fut_notional"]
                fut_pnl_tot += fpnl_close
                realized_year += fpnl_close
                ret_cash = p["go_locked"] + fpnl_close
                if ret_cash >= 0:
                    deposit_safe(ret_cash)
                else:
                    withdraw_safe(-ret_cash)

            tot_pnl = spnl + p["fut_realized"] + fpnl_close + p.get("div_net", 0.0)
            trades_cnt += 1
            if tot_pnl > 0:
                wins_cnt += 1
            if record_trades:
                trade_log.append({
                    "ticker": t,
                    "entry": p["entry_date"],
                    "exit": d,
                    "ep": p["ep"],
                    "xp": xp,
                    "stock_alloc": p["stock_cost"],
                    "fut_code": p["fut_code"] or ("IMOEXF" if hedge_mode == "imoexf_discrete" else "-"),
                    "n_fut": p["n_fut"],
                    "fut_notional": p["fut_notional"],
                    "spnl": spnl,
                    "fpnl": p["fut_realized"] + fpnl_close,
                    "div_net": p.get("div_net", 0.0),
                    "tot_pnl": tot_pnl,
                    "canc": bool(p["ev"].get("is_cancelled")),
                })

        # 6. Новые входы
        cands = entries_by_date.get(d)
        if cands and len(positions) < max_slots:
            for ev, sc, px_date in sorted(cands, key=lambda x: -x[1]):
                if len(positions) >= max_slots:
                    break
                t = ev["ticker"]
                if t in positions or d not in bar_by_date[t]:
                    continue

                fcode = None
                f_entry = 0.0
                if hedge_mode in ("quarterly", "quarterly_discrete") and hedge_ratio > 0:
                    fcode = pick_front(d, contracts, meta, min_days=12)
                    if not fcode:
                        continue
                    f_entry = contracts[fcode][d]["close"]
                elif hedge_mode == "imoexf_discrete" and hedge_ratio > 0:
                    if d not in imoexf_hist:
                        continue
                    f_entry = imoexf_hist[d]["close"]

                # Текущий gross equity
                mtm_pos = 0.0
                for pt, pos in positions.items():
                    pb_bar = bar_by_date[pt].get(d)
                    sp = pb_bar["close"] if pb_bar else pos["last_sp"]
                    f_unr = 0.0
                    if pos["fut_notional"] > 0:
                        if hedge_mode == "imoexf_discrete":
                            fp = imoexf_hist[d]["close"] if d in imoexf_hist else pos["fut_last"]
                            f_unr = (pos["fut_entry"] - fp) * 10.0 * pos["n_fut"]
                        else:
                            fb = contracts[pos["fut_code"]].get(d)
                            fp = fb["close"] if fb else pos["fut_last"]
                            f_unr = (pos["fut_entry"] - fp) / pos["fut_entry"] * pos["fut_notional"]
                    mtm_pos += pos["shares"] * sp + pos["go_locked"] + f_unr
                cur_eq = safe_val + mtm_pos + sum(a for _, a in pending_divs)

                avail_cash = safe_val * (1.0 - safe_side_cost)
                slot_budget = min(avail_cash, cur_eq / max_slots)
                if slot_budget < cur_eq * 0.05:
                    continue

                if hedge_mode == "none" or hedge_ratio <= 0:
                    stock_alloc = slot_budget
                    fut_notional = 0.0
                    n_fut = 0
                    go_locked = 0.0
                elif hedge_mode == "quarterly":
                    stock_alloc = slot_budget / (1.0 + hedge_ratio * go_ratio)
                    fut_notional = stock_alloc * hedge_ratio
                    n_fut = 0
                    go_locked = fut_notional * go_ratio
                else:
                    # Дискретное целое число мини-контрактов MXI (MM*) или IMOEXF (номинал = f_entry * 10 ₽)!
                    c_val = f_entry * 10.0
                    raw_stock = slot_budget / (1.0 + hedge_ratio * go_ratio)
                    n_fut = max(1, int(round((raw_stock * hedge_ratio) / c_val)))
                    # Подгоняем stock_alloc под целое число контрактов, чтобы дельта была ровно 0 (если влезает в слот!)
                    target_stock = (n_fut * c_val) / hedge_ratio
                    need = target_stock + (n_fut * c_val) * go_ratio
                    if need > avail_cash and n_fut > 1:
                        n_fut -= 1
                        target_stock = (n_fut * c_val) / hedge_ratio
                    if target_stock + (n_fut * c_val) * go_ratio > avail_cash:
                        stock_alloc = raw_stock
                    else:
                        stock_alloc = min(target_stock, cur_eq / max_slots * 1.15)
                    fut_notional = n_fut * c_val
                    go_locked = fut_notional * go_ratio

                fut_fee = fut_notional * fut_side_cost if fut_notional > 0 else 0.0
                total_need = stock_alloc + go_locked + fut_fee
                if total_need > avail_cash:
                    continue
                withdraw_safe(total_need)
                if fut_fee > 0:
                    fut_pnl_tot -= fut_fee
                    realized_year -= fut_fee

                ep = bar_by_date[t][d]["close"]
                shares = (stock_alloc * (1.0 - stock_side_cost)) / ep
                positions[t] = {
                    "shares": shares,
                    "ep": ep,
                    "last_sp": ep,
                    "entry_date": d,
                    "stock_cost": stock_alloc,
                    "fut_code": fcode,
                    "n_fut": n_fut,
                    "fut_entry": f_entry,
                    "fut_last": f_entry,
                    "fut_notional": fut_notional,
                    "go_locked": go_locked,
                    "fut_realized": -fut_fee,
                    "ev": ev,
                    "px_date": px_date,
                    "div_got": False,
                }

        if hedge_mode == "imoexf_discrete" and d in imoexf_hist:
            for p in positions.values():
                payment = short_carry(p["n_fut"], imoexf_hist[d]["swaprate"], 0)
                funding_tot += payment
                fut_pnl_tot += payment
                realized_year += payment
                p["fut_realized"] += payment
                if payment >= 0:
                    deposit_safe(payment)
                else:
                    withdraw_safe(-payment)

        # 7. Дневная Net Liquidation Value (после учёта отложенного и текущего НДФЛ 13%)
        mtm_pos = 0.0
        unr_pos = 0.0
        for pt, pos in positions.items():
            pb_bar = bar_by_date[pt].get(d)
            if pb_bar:
                pos["last_sp"] = pb_bar["close"]
            s_val = pos["shares"] * pos["last_sp"]
            f_unr = 0.0
            if pos["fut_notional"] > 0:
                if hedge_mode == "imoexf_discrete":
                    if d in imoexf_hist:
                        pos["fut_last"] = imoexf_hist[d]["close"]
                    f_unr = (pos["fut_entry"] - pos["fut_last"]) * 10.0 * pos["n_fut"]
                else:
                    fb = contracts[pos["fut_code"]].get(d)
                    if fb:
                        pos["fut_last"] = fb["close"]
                    f_unr = (pos["fut_entry"] - pos["fut_last"]) / pos["fut_entry"] * pos["fut_notional"]
            mtm_pos += s_val + pos["go_locked"] + f_unr
            unr_pos += (s_val - pos["stock_cost"]) + f_unr

        gross_eq = safe_val + mtm_pos + sum(a for _, a in pending_divs)
        unr_safe = safe_val - safe_basis
        taxable_now = realized_year + unr_pos + unr_safe
        def_tax = max(0.0, taxable_now - loss_carry) * tax_rate if tax_rate > 0 else 0.0
        eq_curve.append((d, gross_eq - def_tax))
        prev_d = d

    m = compute_curve_metrics(eq_curve, rusfar_dates, rusfar_map, initial_capital)
    m.update({
        "label": label,
        "trades": trades_cnt,
        "wr": (wins_cnt / trades_cnt * 100.0) if trades_cnt else 0.0,
        "rolls": rolls_cnt,
        "stock_pnl": stock_pnl_tot,
        "fut_pnl": fut_pnl_tot,
        "funding": funding_tot,
        "div_net": div_net_tot,
        "safe_gain": safe_gain_tot,
        "trade_log": trade_log,
    })
    return m


# ==============================================================================
# ЧАСТЬ B: Семейство 4 — Кросс-секционный моментум акций + RSI(2) Mean Reversion
# ==============================================================================
def dividend_schedule(tax):
    payments = defaultdict(list)
    for event in json.loads((ast.DATA_DIR / "verified_events.json").read_text()):
        payments[event["ex_date"]].append((event["ticker"], event["dividend"] * (1-tax)))
    return payments


def backtest_stock_momentum(
    candles_map: dict[str, list[dict]],
    benchmarks: dict[str, dict[str, float]],
    safe_idx: dict[str, float],
    contracts: dict[str, dict[str, dict]],
    meta: list[tuple[str, str, str]],
    start_date: str,
    end_date: str,
    top_k: int = 5,
    lookback: int = 126,
    rebal_days: int = 21,
    hedge_mxi: bool = False,
    require_imoex_trend: bool = True,
    side_cost: float = 0.0008,
    fut_side_cost: float = 0.0005,
    tax_rate: float = 0.13,
    initial_capital: float = 300_000.0,
    label: str = "",
) -> dict:
    dates = sorted(benchmarks["IMOEX"].keys())
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]
    dates = [d for d in dates if date.fromisoformat(d).weekday() < 5]
    dividends = dividend_schedule(tax_rate)
    sim_idx = [i for i, d in enumerate(dates) if start_date <= d <= end_date]

    # Прединдексируем цены и ADV20 по датам
    px_by_t: dict[str, dict[str, float]] = {}
    val_by_t: dict[str, dict[str, float]] = {}
    for t, bars in candles_map.items():
        px_by_t[t] = {b["date"]: b["close"] for b in bars}
        val_by_t[t] = {b["date"]: b.get("value", 0.0) for b in bars}

    safe_val = initial_capital
    safe_basis = initial_capital
    pos: dict[str, dict] = {}  # ticker -> {shares, cost, last_p}
    fut_pos: dict | None = None  # {code, entry, last, notional, go}
    realized_year = 0.0
    loss_carry = 0.0
    trades = 0

    def w_safe(amt: float) -> None:
        nonlocal safe_val, safe_basis, realized_year
        if amt <= 0 or safe_val <= 0: return
        gs = min(safe_val, amt / 0.9998)
        fr = gs / safe_val
        sb = safe_basis * fr
        realized_year += gs * 0.9998 - sb
        safe_val = max(0.0, safe_val - gs)
        safe_basis = max(0.0, safe_basis - sb)

    def d_safe(amt: float) -> None:
        nonlocal safe_val, safe_basis
        if amt <= 0: return
        safe_val += amt * 0.9998
        safe_basis += amt

    eq_curve = []
    prev_d = None
    prev_yr = None

    for step_i, idx in enumerate(sim_idx):
        d = dates[idx]
        cur_dt = date.fromisoformat(d)
        cur_yr = cur_dt.year
        if prev_d and safe_val > 0:
            p1, p0 = safe_idx.get(d), safe_idx.get(prev_d)
            if p1 and p0:
                safe_val *= p1 / p0
        if prev_yr and cur_yr != prev_yr:
            if realized_year > 0:
                u = min(realized_year, loss_carry); loss_carry -= u
                tx = (realized_year - u) * tax_rate
                if tx > 0 and safe_val > 0:
                    take = min(safe_val, tx); fr = take / safe_val
                    safe_val -= take; safe_basis *= (1.0 - fr)
            else:
                loss_carry += -realized_year
            realized_year = 0.0
        prev_yr = cur_yr

        for t, net in dividends[d]:
            if t in pos:
                d_safe(pos[t]["shares"] * net)
        # Roll fut if needed
        if fut_pos is not None:
            fc = fut_pos["code"]
            exp_d = next(ld for c, _, ld in meta if c == fc)
            if (date.fromisoformat(exp_d) - cur_dt).days <= 5 and d in contracts[fc]:
                nc = pick_front(d, contracts, meta, 20)
                if nc and nc != fc:
                    op = contracts[fc][d]["close"]; np_ = contracts[nc][d]["close"]
                    fp = (fut_pos["entry"] - op) / fut_pos["entry"] * fut_pos["notional"] - 2 * fut_side_cost * fut_pos["notional"]
                    realized_year += fp
                    if fp >= 0: d_safe(fp)
                    else: w_safe(-fp)
                    fut_pos["code"] = nc; fut_pos["entry"] = np_; fut_pos["last"] = np_

        if step_i % rebal_days == 0 and idx > max(lookback, 100):
            signal = dates[idx - 1]
            # Закрываем старый портфель (для простоты и точного учёта)
            for t, p in list(pos.items()):
                xp = px_by_t[t].get(d, p["last_p"])
                pr = p["shares"] * xp * (1.0 - side_cost)
                realized_year += pr - p["cost"]
                d_safe(pr)
                trades += 1
            pos.clear()
            if fut_pos is not None:
                fb = contracts[fut_pos["code"]].get(d)
                fc_p = fb["close"] if fb else fut_pos["last"]
                fp = (fut_pos["entry"] - fc_p) / fut_pos["entry"] * fut_pos["notional"] - fut_side_cost * fut_pos["notional"]
                realized_year += fp
                rc = fut_pos["go"] + fp
                if rc >= 0: d_safe(rc)
                else: w_safe(-rc)
                fut_pos = None

            # Режим рынка
            imoex_ok = True
            if require_imoex_trend:
                im_vals = [benchmarks["IMOEX"][dates[k]] for k in range(idx - 100, idx)]
                if benchmarks["IMOEX"][signal] <= sum(im_vals) / len(im_vals):
                    imoex_ok = False

            if imoex_ok:
                # Ищем топ-K ликвидных акций по 6м моментуму (с фильтром выше SAFE за тот же период!)
                safe_r = safe_idx[signal] / safe_idx[dates[idx - 1 - lookback]] - 1.0
                cands = []
                for t in px_by_t:
                    p_now = px_by_t[t].get(signal)
                    p_old = px_by_t[t].get(dates[idx - 1 - lookback])
                    p_1m = px_by_t[t].get(dates[idx - 22])
                    if not (p_now and p_old and p_1m and d in px_by_t[t]):
                        continue
                    # ADV20
                    vs = [val_by_t[t].get(dates[k], 0.0) for k in range(idx - 20, idx)]
                    if statistics.median(vs) < 50e6:
                        continue
                    r_lb = p_now / p_old - 1.0
                    # Фильтр: выше защитной ставки и без перекупленного обвала (-10% за месяц)
                    if r_lb > safe_r and (p_now / p_1m - 1.0) > -0.10:
                        cands.append((t, r_lb))
                cands.sort(key=lambda x: (-x[1], x[0]))
                picks = cands[:top_k]
                if picks:
                    fcode = pick_front(d, contracts, meta, 12) if hedge_mxi else None
                    avail = safe_val * 0.9998
                    if hedge_mxi and fcode:
                        tot_stock = avail / (1.20 + fut_side_cost)
                        go_l = tot_stock * 0.20
                        ffee = tot_stock * fut_side_cost
                        w_safe(tot_stock + go_l + ffee)
                        realized_year -= ffee
                        fe = contracts[fcode][d]["close"]
                        fut_pos = {"code": fcode, "entry": fe, "last": fe, "notional": tot_stock, "go": go_l}
                    else:
                        tot_stock = avail
                        w_safe(tot_stock)
                    per_s = tot_stock / len(picks)
                    for t, _ in picks:
                        ep = px_by_t[t][d]
                        pos[t] = {"shares": (per_s * (1.0 - side_cost)) / ep, "cost": per_s, "last_p": ep}

        mtm = 0.0
        unr = 0.0
        for t, p in pos.items():
            if d in px_by_t[t]: p["last_p"] = px_by_t[t][d]
            sv = p["shares"] * p["last_p"]
            mtm += sv; unr += sv - p["cost"]
        if fut_pos:
            fb = contracts[fut_pos["code"]].get(d)
            if fb: fut_pos["last"] = fb["close"]
            fu = (fut_pos["entry"] - fut_pos["last"]) / fut_pos["entry"] * fut_pos["notional"]
            mtm += fut_pos["go"] + fu; unr += fu
        gross = safe_val + mtm
        dtax = max(0.0, realized_year + unr + (safe_val - safe_basis) - loss_carry) * tax_rate
        eq_curve.append((d, gross - dtax))
        prev_d = d

    m = compute_curve_metrics(eq_curve, rusfar_dates, rusfar_map, initial_capital)
    m["label"] = label
    m["trades"] = trades
    return m


def backtest_rsi2_mean_reversion(
    candles_map: dict[str, list[dict]],
    benchmarks: dict[str, dict[str, float]],
    safe_idx: dict[str, float],
    start_date: str,
    end_date: str,
    rsi_thresh: float = 10.0,
    max_hold: int = 5,
    max_slots: int = 4,
    side_cost: float = 0.0008,
    tax_rate: float = 0.13,
    initial_capital: float = 300_000.0,
    label: str = "",
) -> dict:
    """Классический краткосрочный Connors RSI(2) на ликвидных акциях MOEX (ADV>=100M, Close>SMA200, RSI2<10 -> выход Close>SMA5 или max_hold) + TMON@."""
    dates = sorted(benchmarks["IMOEX"].keys())
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]
    sim_dates = [d for d in dates if start_date <= d <= end_date and date.fromisoformat(d).weekday() < 5]
    dividends = dividend_schedule(tax_rate)

    # Предрасчёт RSI(2), SMA5, SMA200, ADV20 по каждой акции
    sig_by_date: dict[str, list[tuple[str, float, float]]] = defaultdict(list)
    bar_map: dict[str, dict[str, dict]] = {}
    sma5_map: dict[str, dict[str, float]] = {}

    for t, bars in candles_map.items():
        if len(bars) < 210:
            continue
        bar_map[t] = {b["date"]: b for b in bars}
        s5m = {}
        closes = [b["close"] for b in bars]
        vals = [b.get("value", 0.0) for b in bars]
        for i in range(200, len(bars)-1):
            d = bars[i+1]["date"]
            s5 = sum(closes[i - 4 : i + 1]) / 5.0
            s5m[d] = closes[i] > s5
            if d < start_date or d > end_date:
                continue
            s200 = sum(closes[i - 199 : i + 1]) / 200.0
            if closes[i] <= s200:
                continue
            # RSI(2) по 2 последним дням (простой 2-дневный RS)
            d1 = closes[i] - closes[i - 1]
            d2 = closes[i - 1] - closes[i - 2]
            gains = max(0.0, d1) + max(0.0, d2)
            losses = max(0.0, -d1) + max(0.0, -d2)
            rsi2 = 100.0 if losses == 0 else (0.0 if gains == 0 else 100.0 - 100.0 / (1.0 + gains / losses))
            if rsi2 <= rsi_thresh:
                adv = statistics.median(vals[i - 19 : i + 1])
                if adv >= 100e6:
                    sig_by_date[d].append((t, rsi2, closes[i+1]))
        sma5_map[t] = s5m

    safe_val = initial_capital
    safe_basis = initial_capital
    pos: dict[str, dict] = {}
    realized_year = 0.0
    loss_carry = 0.0
    trades = 0
    wins = 0

    def w_safe(amt: float) -> None:
        nonlocal safe_val, safe_basis, realized_year
        if amt <= 0 or safe_val <= 0: return
        gs = min(safe_val, amt / 0.9998)
        fr = gs / safe_val; sb = safe_basis * fr
        realized_year += gs * 0.9998 - sb
        safe_val = max(0.0, safe_val - gs); safe_basis = max(0.0, safe_basis - sb)

    def d_safe(amt: float) -> None:
        nonlocal safe_val, safe_basis
        if amt <= 0: return
        safe_val += amt * 0.9998; safe_basis += amt

    eq_curve = []
    prev_d = None
    prev_yr = None
    for d in sim_dates:
        cur_yr = int(d[:4])
        if prev_d and safe_val > 0:
            p1, p0 = safe_idx.get(d), safe_idx.get(prev_d)
            if p1 and p0: safe_val *= p1 / p0
        if prev_yr and cur_yr != prev_yr:
            if realized_year > 0:
                u = min(realized_year, loss_carry); loss_carry -= u
                tx = (realized_year - u) * tax_rate
                if tx > 0 and safe_val > 0:
                    take = min(safe_val, tx); fr = take / safe_val
                    safe_val -= take; safe_basis *= (1.0 - fr)
            else:
                loss_carry += -realized_year
            realized_year = 0.0
        prev_yr = cur_yr

        for t, net in dividends[d]:
            if t in pos:
                d_safe(pos[t]["shares"] * net)
        # Выходы
        for t in list(pos.keys()):
            p = pos[t]
            p["days"] += 1
            b = bar_map[t].get(d)
            if not b: continue
            if sma5_map[t].get(d, False) or p["days"] >= max_hold:
                pr = p["shares"] * b["close"] * (1.0 - side_cost)
                pnl = pr - p["cost"]
                realized_year += pnl
                d_safe(pr)
                trades += 1
                if pnl > 0: wins += 1
                pos.pop(t)

        # Входы
        cands = sig_by_date.get(d)
        if cands and len(pos) < max_slots:
            for t, rsi2, ep in sorted(cands, key=lambda x: (x[1], x[0])):
                if len(pos) >= max_slots: break
                if t in pos: continue
                cur_eq = safe_val + sum(p["shares"] * bar_map[pt].get(d, {"close": p["last_p"]})["close"] for pt, p in pos.items())
                alloc = min(safe_val * 0.9998, cur_eq / max_slots)
                if alloc < cur_eq * 0.05: continue
                w_safe(alloc)
                pos[t] = {"shares": (alloc * (1.0 - side_cost)) / ep, "cost": alloc, "last_p": ep, "days": 0}

        mtm = 0.0; unr = 0.0
        for t, p in pos.items():
            b = bar_map[t].get(d)
            if b: p["last_p"] = b["close"]
            sv = p["shares"] * p["last_p"]
            mtm += sv; unr += sv - p["cost"]
        gross = safe_val + mtm
        dtax = max(0.0, realized_year + unr + (safe_val - safe_basis) - loss_carry) * tax_rate
        eq_curve.append((d, gross - dtax))
        prev_d = d

    m = compute_curve_metrics(eq_curve, rusfar_dates, rusfar_map, initial_capital)
    m["label"] = label
    m["trades"] = trades
    m["wr"] = (wins / trades * 100.0) if trades else 0.0
    return m


# ==============================================================================
# ЧАСТЬ C: Семейство 5 — Кэш-энд-кэрри и фандинг-арбитраж FORTS (РЕАЛЬНЫЙ SWAPRATE!)
# ==============================================================================
def run_funding_arbitrage_analysis(benchmarks: dict[str, dict[str, float]], contracts_mm: dict, meta_mm: list) -> None:
    print("\n=== ЧАСТЬ C: СЕМЕЙСТВО 5 — ФАНДИНГ-АРБИТРАЖ И КЭШ-ЭНД-КЭРРИ FORTS (РЕАЛЬНЫЙ SWAPRATE, 2024–2026) ===")
    print("  Модель: 83.3% капитала в споте (Long) + 16.7% заморожено под ГО (20% от номинала шорта) — без плеча!")
    print("  Доходность после 13% НДФЛ (ставка Премиум: спот 0.04%, фьючерс 0.025%):")
    pairs = [
        ("A1. Long GLDRUB_TOM + Short GLDRUBF", "FX_GLDRUB_TOM", "FUTH_GLDRUBF", 1.0, 0.0),
        ("A2. Long TGLD@ (БПИФ!) + Short GLDRUBF", "ETF_TGLD", "FUTH_GLDRUBF", 1.0, 0.0),
        ("A3. Long CNYRUB_TOM + Short CNYRUBF", "FX_CNYRUB_TOM", "FUTH_CNYRUBF", 1.0, 0.0),
        ("A4. Long SBER + Short SBERF (+див Сбера)", None, "FUTH_SBERF", 1.0, 0.0),
        ("A5. Long SBMX (индекс БПИФ) + Short IMOEXF", "ETF_SBMX", "FUTH_IMOEXF", 1.0, 0.0),
    ]
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    for lbl, spot_k, fut_k, _, _ in pairs:
        f_map = load_perpetual() if fut_k == "FUTH_IMOEXF" else load_ma_map(fut_k)
        if spot_k is None:
            # SBER from candles
            sber_bars = ast.load_candles_map({"SBER"})["SBER"]
            s_map = {b["date"]: b["close"] for b in sber_bars}
        else:
            s_map = {d: r["close"] for d, r in load_ma_map(spot_k).items()}

        common = sorted(d for d in f_map if d in s_map and "2024-01-01" <= d <= "2026-12-22")
        if len(common) < 100:
            continue
        for p_lbl, sd in [("2025–2026", "2025-01-01"), ("2026", "2026-01-01")]:
            ds = [d for d in common if d >= sd]
            if len(ds) < 60:
                continue
            # Фиксированное число контрактов: все потоки делим на исходный номинал.
            spot_ret = s_map[ds[-1]] / s_map[ds[0]] - 1.0
            f0 = f_map[ds[0]]["close"]
            fut_ret = f_map[ds[-1]]["close"] / f0 - 1.0
            fund_pct = sum(r["swaprate"] for d, r in f_map.items() if ds[0] <= d < ds[-1]) / f0
            correction = sum(r.get("index_div", 0) for d, r in f_map.items() if ds[0] < d <= ds[-1]) / f0
            div_add = 0.0
            if spot_k is None:
                evs = json.loads((ast.DATA_DIR / "verified_events.json").read_text())
                for e in evs:
                    if e["ticker"] == "SBER" and ds[0] <= e["ex_date"] <= ds[-1]:
                        div_add += e["dividend"] * 0.87 / s_map[ds[0]]
                        correction += e["dividend"] / f0
            spot_cost = {"ETF_TGLD": .0002, "ETF_SBMX": .0006}.get(spot_k, .0008)
            gross_on_nom = (spot_ret - fut_ret + fund_pct - correction
                            - spot_cost * (2 + spot_ret) - .0005 * (2 + fut_ret))
            # С учётом 20% ГО (коэффициент использования капитала 1/1.20 = 0.8333)
            gross_on_cap = gross_on_nom / 1.20
            net_on_cap = gross_on_cap * 0.87 if gross_on_cap > 0 else gross_on_cap
            net_on_cap += div_add / 1.20
            yrs = (date.fromisoformat(ds[-1]) - date.fromisoformat(ds[0])).days / 365.25
            cagr_net = ((1.0 + net_on_cap) ** (1.0 / yrs) - 1.0) * 100.0
            # Сравним с TMON@ за те же даты
            tm_r = pb.rusfar_fund_metrics("TMON@", ds, rusfar_dates, rusfar_map, 0.13)["cagr"] * 100.0
            print(
                f"  {lbl:<44s} [{p_lbl}] | Нетто CAGR: {cagr_net:+5.1f}% (vs TMON {tm_r:+5.1f}%) | "
                f"фунд={fund_pct*100:+5.1f}% базис={(spot_ret-fut_ret)*100:+5.1f}% див={div_add*100:+4.1f}% корр={-correction*100:+4.1f}%"
            )

    # A6. Кэш-энд-кэрри на квартальном MXI: Long SBMX + Short квартальный MXI (MM*) с перекладкой за 2025-2026 и 2026!
    sbmx = {d: r["close"] for d, r in load_ma_map("ETF_SBMX").items()}
    for p_lbl, sd in [("2025–2026", "2025-01-01"), ("2026", "2026-01-01")]:
        ds = [d for d in sorted(sbmx.keys()) if sd <= d <= "2026-12-22"]
        cur_f = pick_front(ds[0], contracts_mm, meta_mm, 15)
        f_ent = contracts_mm[cur_f][ds[0]]["close"]
        initial_price = f_ent
        cum_fut = 0.0
        rolls = 0
        for d in ds[1:]:
            exp_d = next(ld for c, _, ld in meta_mm if c == cur_f)
            if (date.fromisoformat(exp_d) - date.fromisoformat(d)).days <= 5 and d in contracts_mm[cur_f]:
                nc = pick_front(d, contracts_mm, meta_mm, 20)
                if nc and nc != cur_f:
                    op = contracts_mm[cur_f][d]["close"]
                    cum_fut += (f_ent - op - .0005 * (f_ent + op)) / initial_price
                    cur_f = nc
                    f_ent = contracts_mm[nc][d]["close"]
                    rolls += 1
        last_fp = contracts_mm[cur_f][ds[-1]]["close"]
        cum_fut += (f_ent - last_fp - .0005 * (f_ent + last_fp)) / initial_price
        sbmx_ret = sbmx[ds[-1]] / sbmx[ds[0]] - 1.0 - 0.0012
        gross_cap = (sbmx_ret + cum_fut) / 1.20
        net_cap = gross_cap * 0.87 if gross_cap > 0 else gross_cap
        yrs = (date.fromisoformat(ds[-1]) - date.fromisoformat(ds[0])).days / 365.25
        cagr_net = ((1.0 + net_cap) ** (1.0 / yrs) - 1.0) * 100.0
        tm_r = pb.rusfar_fund_metrics("TMON@", ds, rusfar_dates, rusfar_map, 0.13)["cagr"] * 100.0
        print(
            f"  {'A6. Long SBMX + Short квартальный MXI (MM*)':<44s} [{p_lbl}] | Нетто CAGR: {cagr_net:+5.1f}% (vs TMON {tm_r:+5.1f}%) | "
            f"SBMX={sbmx_ret*100:+5.1f}% MXI={cum_fut*100:+5.1f}% rolls={rolls}"
        )


def print_table(rows: list[dict], title: str) -> None:
    print(f"\n=== {title} ===")
    hdr = f"{'Стратегия (300k ₽, обыч. −13%, Премиум)':<52s} | {'Итог ₽':>9s} | {'Приб ₽':>9s} | {'CAGR':>6s} | {'MaxDD':>6s} | {'Sh(ex)':>6s} | {'Сд':>3s} | {'WR%':>5s}"
    print(hdr)
    print("-" * len(hdr))
    for r in rows:
        print(
            f"{r['label']:<52s} | {r['final']:9,.0f} | {r['profit']:+9,.0f} | {r['cagr']:+5.1f}% | "
            f"{r['max_dd']:+5.1f}% | {r['sharpe_ex']:+6.2f} | {r.get('trades',0):3d} | {r.get('wr',0.0):4.1f}%"
        )


def main() -> None:
    events_raw = json.loads((ast.DATA_DIR / "verified_events.json").read_text())
    tickers = {e["ticker"] for e in events_raw} | {s["ticker"] for s in CANCELLED_EVENTS_SPEC}
    candles_map = ast.load_candles_map(tickers)
    benchmarks = ast.load_benchmarks()
    events = deduplicate_issuer_classes(ast.enrich_events(events_raw, candles_map, benchmarks))
    cancelled = pb.build_cancelled_events(candles_map, benchmarks)

    dates = sorted(benchmarks["IMOEX"].keys())
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    contracts_mx, meta_mx = load_fut_series("MX", ["9", "0", "1", "2", "3", "4", "5", "6", "7"])
    contracts_mm, meta_mm = load_fut_series("MM", ["2", "3", "4", "5", "6", "7"])
    imoexf_hist = load_perpetual()

    safe_tmon = build_safe_index(dates, rusfar_dates, rusfar_map, "tmon_synth")
    safe_tmon_real = build_safe_index(dates, rusfar_dates, rusfar_map, "tmon_real")
    safe_lqdt = build_safe_index(dates, rusfar_dates, rusfar_map, "lqdt_real")
    safe_sbfr = build_safe_index(dates, rusfar_dates, rusfar_map, "sbfr_real")
    safe_rufl = build_safe_index(dates, rusfar_dates, rusfar_map, "rufl_idx")

    # ==========================================================================
    # ЧАСТЬ A: Полный 8.5-летний IS / OOS аудит Хеджированной дивидендной стратегии
    # ==========================================================================
    for p_lbl, sd, ed, use_mm in [
        ("ЧАСТЬ A1: 2018-07..2026-12 (8.5 ЛЕТ — ВЕСЬ ЦИКЛ, реальные MIX)", "2018-07-02", "2026-12-22", False),
        ("ЧАСТЬ A2: 2018-07..2021-12 (IN-SAMPLE: БЫЧИЙ РЫНОК НИЗКИХ СТАВОК)", "2018-07-02", "2021-12-30", False),
        ("ЧАСТЬ A3: 2022-04..2026-12 (OOS: КРИЗИС + ВЫСОКИЕ СТАВКИ, МИНИ MXI!)", "2022-04-01", "2026-12-22", True),
        ("ЧАСТЬ A4: 2025–2026 (2 ГОДА ВЫСОКИХ СТАВОК, МИНИ MXI vs IMOEXF!)", "2025-01-01", "2026-12-22", True),
        ("ЧАСТЬ A5: 2026 ГОД (01.01–22.12.2026, ДИСКРЕТНЫЕ ЛОТЫ НА 300 000 ₽)", "2026-01-01", "2026-12-22", True),
    ]:
        c_use, m_use = (contracts_mm, meta_mm) if use_mm else (contracts_mx, meta_mx)
        h_disc = "quarterly_discrete" if use_mm else "quarterly"
        rows = [
            backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, "quarterly", 1.0, "post", label="H4. Hedge MXI Post (div/R>=0.5, >SMA50, TMON)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.5, 0.0, 0.15, False, False, "quarterly", 1.0, "post", label="H5. Hedge MXI Post (div/R>=0.5, БЕЗ SMA, TMON)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, "quarterly", 1.0, "pre", label="H1. Hedge MXI Pre (div/R>=0.5, >SMA50, TMON)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.0, 0.05, 0.15, False, False, "quarterly", 1.0, "pre", label="H3. Hedge MXI Pre (div 5-15%, БЕЗ SMA, TMON)"),
        ]
        if use_mm:
            rows.append(backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, h_disc, 1.0, "post", label="H4-DISC. ЦЕЛЫЕ MXI Post (div/R>=0.5, >SMA50)", record_trades=(sd == "2026-01-01")))
            rows.append(backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, h_disc, 1.0, "pre", label="H1-DISC. ЦЕЛЫЕ MXI Pre (div/R>=0.5, >SMA50)", record_trades=(sd == "2026-01-01")))
        if sd >= "2024-01-01":
            rows.append(backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, "imoexf_discrete", 1.0, "post", label="H4-PERP. ВЕЧНЫЙ IMOEXF + SWAPRATE (Post)"))
            rows.append(backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, "imoexf_discrete", 1.0, "pre", label="H1-PERP. ВЕЧНЫЙ IMOEXF + SWAPRATE (Pre)"))
        # Референсы без хеджа и TMON@
        rows.append(backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, "none", 0.0, "post", label="Ref: Без хеджа L8 Post (TMON@)"))
        rows.append(backtest_div_engine(events, cancelled, candles_map, benchmarks, c_use, m_use, imoexf_hist, safe_tmon, sd, ed, 50e6, 999.0, 0.0, 0.15, True, False, "none", 0.0, "pre", label="BENCH: 100% TMON@ (обыч. −13% НДФЛ)"))
        print_table(rows, p_lbl)
        if sd == "2018-07-02":
            print("  По годам (2018–2026):")
            for r in rows[:4] + rows[-2:]:
                ys = " ".join(f"{y}:{v*100:+5.1f}%" for y, v in sorted(r["yearly"].items()))
                print(f"    {r['label'][:36]:<36s} | {ys}")
        if sd == "2026-01-01":
            print("\n  === ПОСДЕЛОЧНЫЙ АУДИТ 2026 (H4-DISC: ЦЕЛЫЕ МИНИ-КОНТРАКТЫ MXI, POST EX_CLOSE, 300 000 ₽) ===")
            h4d = next(r for r in rows if r["label"].startswith("H4-DISC"))
            print(f"  {'Тикер':<6s} | {'Вход':<10s} | {'Выход':<10s} | {'Аллок ₽':>8s} | {'Фют':<6s} | {'Шт':>2s} | {'Акц ₽':>8s} | {'Фют ₽':>8s} | {'Див ₽':>7s} | {'Итог ₽':>8s}")
            for tr in h4d["trade_log"]:
                tag = " [ОТМЕНА!]" if tr["canc"] else ""
                print(
                    f"  {tr['ticker']:<6s} | {tr['entry']} | {tr['exit']} | {tr['stock_alloc']:8,.0f} | "
                    f"{tr['fut_code']:<6s} | {tr['n_fut']:2d} | {tr['spnl']:+8,.0f} | {tr['fpnl']:+8,.0f} | "
                    f"{tr['div_net']:+7,.0f} | {tr['tot_pnl']:+8,.0f}{tag}"
                )

    # ==========================================================================
    # ЧАСТЬ B: Семейство 4 — Моментум акций (143 акции) + RSI(2) Mean Reversion
    # ==========================================================================
    for p_lbl, sd, ed in [
        ("ЧАСТЬ B1: СЕМЕЙСТВО 4 — МОМЕНТУМ АКЦИЙ И RSI(2) (2018–2026, 9 ЛЕТ)", "2018-07-02", "2026-12-22"),
        ("ЧАСТЬ B2: СЕМЕЙСТВО 4 — МОМЕНТУМ АКЦИЙ И RSI(2) (2025–2026)", "2025-01-01", "2026-12-22"),
        ("ЧАСТЬ B3: СЕМЕЙСТВО 4 — МОМЕНТУМ АКЦИЙ И RSI(2) (2026)", "2026-01-01", "2026-12-22"),
    ]:
        rows = [
            backtest_stock_momentum(candles_map, benchmarks, safe_tmon, contracts_mx, meta_mx, sd, ed, 5, 126, 21, False, True, label="M1. Top-5 StockMom (6м, IMOEX>SMA100, TMON)"),
            backtest_stock_momentum(candles_map, benchmarks, safe_tmon, contracts_mx, meta_mx, sd, ed, 8, 63, 21, False, True, label="M2. Top-8 StockMom (3м, IMOEX>SMA100, TMON)"),
            backtest_stock_momentum(candles_map, benchmarks, safe_tmon, contracts_mx, meta_mx, sd, ed, 5, 126, 21, True, False, label="M3. HEDGED Top-5 StockMom / Short MXI (6м)"),
            backtest_stock_momentum(candles_map, benchmarks, safe_tmon, contracts_mx, meta_mx, sd, ed, 8, 63, 21, True, False, label="M4. HEDGED Top-8 StockMom / Short MXI (3м)"),
            backtest_rsi2_mean_reversion(candles_map, benchmarks, safe_tmon, sd, ed, 10.0, 5, 4, label="R1. RSI(2)<10 Mean-Rev (>SMA200, 5д, TMON)"),
            backtest_rsi2_mean_reversion(candles_map, benchmarks, safe_tmon, sd, ed, 5.0, 5, 4, label="R2. RSI(2)<5  Mean-Rev (>SMA200, 5д, TMON)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mx, meta_mx, imoexf_hist, safe_tmon, sd, ed, 50e6, 999.0, 0.0, 0.15, True, False, "none", 0.0, "pre", label="BENCH: 100% TMON@ (обыч. −13% НДФЛ)"),
        ]
        print_table(rows, p_lbl)

    # ==========================================================================
    # ЧАСТЬ C: Семейство 5 — FORTS Funding Arbitrage / Cash-and-Carry
    # ==========================================================================
    run_funding_arbitrage_analysis(benchmarks, contracts_mm, meta_mm)

    # ==========================================================================
    # ЧАСТЬ D: Семейство 6 — АВТОРСКИЕ СИНТЕЗИРОВАННЫЕ СТРАТЕГИИ (PURE-SPOT & PORTABLE-ALPHA!)
    # ==========================================================================
    for p_lbl, sd, ed in [
        ("ЧАСТЬ D1: АВТОРСКИЕ СТРАТЕГИИ — 2025–2026 (РЕАЛЬНЫЕ БПИФ SBFR/LQDT/TMON + МИНИ MXI)", "2025-01-01", "2026-12-22"),
        ("ЧАСТЬ D2: АВТОРСКИЕ СТРАТЕГИИ — 2026 ГОД (01.01–22.12.2026, 300 000 ₽)", "2026-01-01", "2026-12-22"),
    ]:
        rows = [
            # PURE-SPOT (0 фьючерсов, 0 шортов, plug-and-play в invest-daddy!)
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_sbfr, sd, ed, 50e6, 999.0, 0.0, 0.15, True, False, "none", 0.0, "pre", safe_side_cost=0.0006, label="P0. PURE-SPOT: 100% БПИФ Флоатеры SBFR (B&H)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_lqdt, sd, ed, 50e6, 999.0, 0.0, 0.15, True, False, "none", 0.0, "pre", safe_side_cost=0.0005, label="P0b. PURE-SPOT: 100% БПИФ LQDT (ВИМ Ликвид.)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_sbfr, sd, ed, 50e6, 0.5, 0.0, 0.15, True, True, "none", 0.0, "post", safe_side_cost=0.0006, label="P1. PURE-SPOT: Ядро SBFR + Див L7 Post (>IMOEX)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_sbfr, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, "none", 0.0, "post", safe_side_cost=0.0006, label="P2. PURE-SPOT: Ядро SBFR + Див L8 Post"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_sbfr, sd, ed, 50e6, 0.5, 0.0, 0.15, True, True, "none", 0.0, "pre", safe_side_cost=0.0006, label="P3. PURE-SPOT: Ядро SBFR + Див L7 Pre (>IMOEX)"),
            backtest_rsi2_mean_reversion(candles_map, benchmarks, safe_sbfr, sd, ed, 5.0, 5, 4, label="P4. PURE-SPOT: Ядро SBFR + RSI(2)<5 (>SMA200)"),
            # PORTABLE-ALPHA (Ядро SBFR / TMON + Хеджированный дивидендный альфа-слой MXI!)
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_sbfr, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, "quarterly_discrete", 1.0, "post", safe_side_cost=0.0006, label="C1. CHAMPION: Ядро SBFR + Hedge MXI Post (L8)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_sbfr, sd, ed, 50e6, 0.5, 0.0, 0.15, False, False, "quarterly_discrete", 1.0, "post", safe_side_cost=0.0006, label="C2. CHAMPION: Ядро SBFR + Hedge MXI Post (б/SMA)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_sbfr, sd, ed, 50e6, 0.5, 0.0, 0.15, True, False, "quarterly_discrete", 1.0, "pre", safe_side_cost=0.0006, label="C3. CHAMPION: Ядро SBFR + Hedge MXI Pre (L8)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_sbfr, sd, ed, 50e6, 0.0, 0.05, 0.15, False, False, "quarterly_discrete", 1.0, "pre", safe_side_cost=0.0006, label="C4. CHAMPION: Ядро SBFR + Hedge MXI Pre (5-15%)"),
            backtest_div_engine(events, cancelled, candles_map, benchmarks, contracts_mm, meta_mm, imoexf_hist, safe_tmon_real, sd, ed, 50e6, 999.0, 0.0, 0.15, True, False, "none", 0.0, "pre", safe_side_cost=0.0002, label="BENCH: 100% РЕАЛЬНЫЙ TMON@ (бирж. цена −13%)"),
        ]
        print_table(rows, p_lbl)


if __name__ == "__main__":
    main()
