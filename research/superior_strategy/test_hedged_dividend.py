#!/usr/bin/env python3
"""
Шаг 3:
1. Сводная матрица годовых доходностей всех основных классов активов MOEX (2018-2026).
2. Реальный дневной mark-to-market бэктест Семейства 1:
   «Рыночно-нейтральная дивидендная стратегия (Long див. акция + Short реальный фьючерс MXI + TMON@)»
   на реальных котировках квартальных фьючерсов MXH2..MXZ7 (2022-2026) с учётом:
   - реального базиса/контанго фьючерса (никаких теоретических приближений!);
   - перекладки (roll) за 3 торг. дня до экспирации с комиссией;
   - блокировки 20% номинала под ГО фьючерса в кэше под 0%;
   - 8 реальных отмен рекомендаций СД на ГОСА (2022-2026);
   - комиссий тарифа «Премиум» (0.04%+0.04% акция, 0.05% фьючерс) и НДФЛ 13% на обычном счёте!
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


def load_ma(name: str) -> dict[str, dict]:
    p = MA_DIR / f"{name}.json"
    if not p.exists():
        return {}
    return {r["date"]: r for r in json.loads(p.read_text())}


def print_asset_matrix() -> None:
    print("=== 1. ГОДОВЫЕ ДОХОДНОСТИ КЛАССОВ АКТИВОВ MOEX (2018–2026, БРУТТО ДО НДФЛ) ===")
    assets = [
        ("Акции (MCFTRR, нетто див)", "IDX_MCFTRR"),
        ("Золото RUB (GLDRUB_TOM)", "FX_GLDRUB_TOM"),
        ("БПИФ Золото (TGLD@)", "ETF_TGLD"),
        ("Длинные ОФЗ 10Y (RUGBITR10Y)", "IDX_RUGBITR10Y"),
        ("ОФЗ индекс (RGBITR)", "IDX_RGBITR"),
        ("Корп. облиг. (RUCBTRNS)", "IDX_RUCBTRNS"),
        ("Корп. флоатеры (RUFLCBTR)", "IDX_RUFLCBTR"),
        ("ВДО (RUCBHYTR)", "IDX_RUCBHYTR"),
        ("БПИФ Пассив.доход (TPAY*цена)", "ETF_TPAY"),
        ("БПИФ Облигации (TBRU@)", "ETF_TBRU"),
        ("БПИФ Валютн.обл. (TLCB@)", "ETF_TLCB"),
        ("Юань спот (CNYRUB_TOM)", "FX_CNYRUB_TOM"),
        ("БПИФ ТМОН (TMON@)", "ETF_TMON"),
    ]
    years = list(range(2018, 2027))
    hdr = f"{'Актив':<31s} | " + " | ".join(f"{y:>6d}" for y in years) + " | 22-26 | 25-26"
    print(hdr)
    print("-" * len(hdr))
    for lbl, key in assets:
        m = load_ma(key)
        if not m:
            continue
        ds = sorted(m.keys())
        by_y = defaultdict(list)
        for d in ds:
            by_y[int(d[:4])].append(m[d]["close"])
        cells = []
        prev_end = by_y[2017][-1] if 2017 in by_y else None
        yr_rets = {}
        for y in years:
            if y in by_y and len(by_y[y]) >= 20:
                start_v = prev_end if prev_end is not None else by_y[y][0]
                r = (by_y[y][-1] / start_v - 1.0) * 100.0
                yr_rets[y] = r
                cells.append(f"{r:+5.1f}%")
                prev_end = by_y[y][-1]
            else:
                cells.append("   n/a")
                if y in by_y:
                    prev_end = by_y[y][-1]

        def cagr_range(ys):
            if not all(y in yr_rets for y in ys):
                return "  n/a"
            p = 1.0
            for y in ys:
                p *= 1.0 + yr_rets[y] / 100.0
            return f"{(p**(1/len(ys))-1)*100:+5.1f}%"

        print(f"{lbl:<31s} | " + " | ".join(cells) + f" | {cagr_range(range(2022, 2027))} | {cagr_range([2025, 2026])}")


def load_mx_futures() -> tuple[dict[str, dict[str, dict]], list[tuple[str, str, str]]]:
    """Загружает все квартальные фьючерсы MXH2..MXZ7 и их даты старта/экспирации."""
    contracts = {}
    meta = []  # (code, first_date, last_date)
    for yr in ["2", "3", "4", "5", "6", "7"]:
        for mo in ["H", "M", "U", "Z"]:
            code = f"MX{mo}{yr}"
            m = load_ma(f"FUT_{code}")
            if m:
                ds = sorted(m.keys())
                contracts[code] = m
                meta.append((code, ds[0], ds[-1]))
    meta.sort(key=lambda x: x[2])  # по дате экспирации
    return contracts, meta


def pick_front_contract(d: str, contracts: dict[str, dict[str, dict]], meta: list[tuple[str, str, str]], min_days_to_exp: int = 12) -> str | None:
    """Выбирает ближайший ликвидный фьючерс MX*, до экспирации которого >= min_days_to_exp календарных дней."""
    cur = date.fromisoformat(d)
    for code, first_d, last_d in meta:
        if d in contracts[code]:
            exp = date.fromisoformat(last_d)
            if (exp - cur).days >= min_days_to_exp:
                return code
    return None


def backtest_hedged_dividend(
    events: list[dict],
    cancelled: list[dict],
    candles_map: dict[str, list[dict]],
    benchmarks: dict[str, dict[str, float]],
    contracts: dict[str, dict[str, dict]],
    meta: list[tuple[str, str, str]],
    start_date: str = "2022-04-01",
    end_date: str = "2026-12-22",
    min_adv: float = 50e6,
    min_y_to_r: float = 0.5,
    max_yield: float = 0.15,
    require_sma50: bool = False,
    hedge_ratio: float = 1.0,       # 1.0 = 100% рыночно-нейтральный шорт MXI; 0.5 = 50% хедж; 0.0 = без хеджа
    kind: str = "pre",              # "pre" (cum-2) или "post" (ex_close)
    max_slots: int = 5,
    go_ratio: float = 0.20,         # 20% номинала шорта заморожено под ГО в наличных под 0%
    stock_side_cost: float = 0.0008,# Премиум 0.04% + 0.04% спред
    fut_side_cost: float = 0.0005,  # Фьючерс MXI: 0.02% комиссия + 0.03% спред
    tax_mode: str = "ORD_AUTO",     # "ORD_AUTO" (13% НДФЛ) или "IIS3"
    include_cancelled: bool = True,
    initial_capital: float = 300_000.0,
    label: str = "",
) -> dict:
    imoex_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if start_date <= d <= end_date]
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]
    bar_by_date = {t: {b["date"]: b for b in bars} for t, bars in candles_map.items()}

    # Подготовка входов
    all_evs = list(events) + (list(cancelled) if include_cancelled else [])
    entries_by_date: dict[str, list[tuple[dict, float, str]]] = defaultdict(list)
    for ev in all_evs:
        t = ev["ticker"]
        bars = candles_map.get(t)
        if not bars or ev["adv20_med_rub"] < min_adv:
            continue
        dy = ev["div_yield_at_decl"]
        if dy > max_yield:
            continue
        rate = pb.get_rate_pct(ev["decl_trade_date"], rusfar_dates, rusfar_map)
        y_r = (dy * 100.0) / rate if rate > 0 else 0.0
        if y_r < min_y_to_r:
            continue
        if require_sma50 and ev.get("stock_above_sma50") is not True:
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

    cash = initial_capital  # свободный кэш (работает в TMON@)
    positions: dict[str, dict] = {}
    pending_divs: list[tuple[str, float]] = []

    realized_taxable_year = 0.0
    loss_carry = 0.0
    tmon_gain_tot = 0.0
    stock_pnl_tot = 0.0
    fut_pnl_tot = 0.0
    div_net_tot = 0.0
    trades_cnt = 0
    wins_cnt = 0
    rolls_cnt = 0
    cancel_cnt = 0

    eq_curve: list[tuple[str, float]] = []
    prev_dt: date | None = None
    prev_yr: int | None = None

    for d in imoex_dates:
        cur_dt = date.fromisoformat(d)
        cur_yr = cur_dt.year

        # Годовой НДФЛ 13% (акции + фьючерсы на фондовый индекс + TMON@ сальдируются в одну базу!)
        if prev_yr is not None and cur_yr != prev_yr:
            if tax_mode == "ORD_AUTO":
                if realized_taxable_year > 0:
                    used = min(realized_taxable_year, loss_carry)
                    loss_carry -= used
                    tax = (realized_taxable_year - used) * 0.13
                    cash -= tax
                else:
                    loss_carry += -realized_taxable_year
            realized_taxable_year = 0.0
        prev_yr = cur_yr

        # 1. Парковка свободного кэша (вне акций и вне заблокированного ГО!) в TMON@
        if prev_dt is not None and cash > 0:
            cal_d = (cur_dt - prev_dt).days
            r_pct = pb.get_rate_pct(d, rusfar_dates, rusfar_map)
            g = cash * max(0.0, r_pct - 0.5) / 100.0 * (cal_d / 365.0)
            cash += g
            tmon_gain_tot += g
            realized_taxable_year += g
        prev_dt = cur_dt

        # 2. Зачисление пришедших дивидендов
        still = []
        for pd, amt in pending_divs:
            if d >= pd:
                cash += amt
            else:
                still.append((pd, amt))
        pending_divs = still

        # 3. Перекладка (roll) фьючерсов перед экспирацией и обработка выходов
        to_close = []
        for t, p in positions.items():
            # Проверка необходимости перекладки фьючерса (если осталось <= 5 календарных дней до экспирации)
            if p["fut_code"] is not None:
                fcode = p["fut_code"]
                exp_d = next(ld for c, _, ld in meta if c == fcode)
                if (date.fromisoformat(exp_d) - cur_dt).days <= 5 and d in contracts[fcode]:
                    new_code = pick_front_contract(d, contracts, meta, min_days_to_exp=20)
                    if new_code and new_code != fcode:
                        old_p = contracts[fcode][d]["close"]
                        new_p = contracts[new_code][d]["close"]
                        # Фиксируем PnL старого шорта и открываем новый шорт на тот же номинал
                        fpnl = (p["fut_entry"] - old_p) / p["fut_entry"] * p["fut_notional"]
                        roll_cost = 2.0 * fut_side_cost * p["fut_notional"]
                        net_fpnl = fpnl - roll_cost
                        cash += net_fpnl
                        fut_pnl_tot += net_fpnl
                        realized_taxable_year += net_fpnl
                        p["fut_realized"] += net_fpnl
                        p["fut_code"] = new_code
                        p["fut_entry"] = new_p
                        rolls_cnt += 1

            bar = bar_by_date[t].get(d)
            if not bar:
                continue
            if kind == "post" and not p["ev"].get("is_cancelled") and not p["div_got"] and d >= p["ev"]["ex_date"]:
                dnet = p["shares"] * p["ev"]["dividend"] * 0.87
                div_net_tot += dnet
                pay_d = (date.fromisoformat(p["ev"]["record_date"]) + timedelta(days=15)).isoformat()
                pending_divs.append((pay_d, dnet))
                p["div_got"] = True
                p["div_net"] = dnet

            if d >= p["px_date"]:
                to_close.append((t, bar["close"]))

        for t, xp in to_close:
            p = positions.pop(t)
            # Закрытие акции
            proceeds = p["shares"] * xp * (1.0 - stock_side_cost)
            spnl = proceeds - p["stock_cost"]
            stock_pnl_tot += spnl
            cash += proceeds
            realized_taxable_year += spnl

            # Закрытие короткого фьючерса + возврат заблокированного ГО
            fpnl_close = 0.0
            if p["fut_code"] is not None:
                fcode = p["fut_code"]
                fbar = contracts[fcode].get(d)
                f_close = fbar["close"] if fbar else p["fut_last"]
                fpnl_close = (p["fut_entry"] - f_close) / p["fut_entry"] * p["fut_notional"] - fut_side_cost * p["fut_notional"]
                fut_pnl_tot += fpnl_close
                realized_taxable_year += fpnl_close
                cash += p["go_locked"] + fpnl_close

            tot_trade_pnl = spnl + p["fut_realized"] + fpnl_close + p.get("div_net", 0.0)
            trades_cnt += 1
            if tot_trade_pnl > 0:
                wins_cnt += 1
            if p["ev"].get("is_cancelled"):
                cancel_cnt += 1

        # 4. Новые входы
        cands = entries_by_date.get(d)
        if cands and len(positions) < max_slots:
            for ev, sc, px_date in sorted(cands, key=lambda x: -x[1]):
                if len(positions) >= max_slots:
                    break
                t = ev["ticker"]
                if t in positions or d not in bar_by_date[t]:
                    continue
                fcode = pick_front_contract(d, contracts, meta, min_days_to_exp=12) if hedge_ratio > 0 else None
                if hedge_ratio > 0 and fcode is None:
                    continue

                # Текущий equity
                mtm_pos = 0.0
                for pt, pos in positions.items():
                    pb_bar = bar_by_date[pt].get(d)
                    sp = pb_bar["close"] if pb_bar else pos["last_sp"]
                    f_unr = 0.0
                    if pos["fut_code"]:
                        fb = contracts[pos["fut_code"]].get(d)
                        fp = fb["close"] if fb else pos["fut_last"]
                        f_unr = (pos["fut_entry"] - fp) / pos["fut_entry"] * pos["fut_notional"]
                    mtm_pos += pos["shares"] * sp + pos["go_locked"] + f_unr
                cur_eq = cash + mtm_pos + sum(a for _, a in pending_divs)

                # Полный бюджет на слот = stock_notional + go_locked = stock_notional * (1 + hedge_ratio * go_ratio)
                slot_total_budget = min(cash, cur_eq / max_slots)
                if slot_total_budget < cur_eq * 0.05:
                    continue
                stock_alloc = slot_total_budget / (1.0 + hedge_ratio * go_ratio)
                fut_notional = stock_alloc * hedge_ratio
                go_locked = fut_notional * go_ratio
                fut_entry_fee = fut_notional * fut_side_cost if hedge_ratio > 0 else 0.0

                ep = bar_by_date[t][d]["close"]
                shares = (stock_alloc * (1.0 - stock_side_cost)) / ep
                cash -= (stock_alloc + go_locked + fut_entry_fee)
                if fut_entry_fee > 0:
                    fut_pnl_tot -= fut_entry_fee
                    realized_taxable_year -= fut_entry_fee

                f_entry = contracts[fcode][d]["close"] if fcode else 0.0
                positions[t] = {
                    "shares": shares,
                    "ep": ep,
                    "last_sp": ep,
                    "stock_cost": stock_alloc,
                    "fut_code": fcode,
                    "fut_entry": f_entry,
                    "fut_last": f_entry,
                    "fut_notional": fut_notional,
                    "go_locked": go_locked,
                    "fut_realized": -fut_entry_fee,
                    "ev": ev,
                    "px_date": px_date,
                    "div_got": False,
                }

        # 5. Дневная оценка mark-to-market
        mtm_pos = 0.0
        for pt, pos in positions.items():
            pb_bar = bar_by_date[pt].get(d)
            if pb_bar:
                pos["last_sp"] = pb_bar["close"]
            f_unr = 0.0
            if pos["fut_code"]:
                fb = contracts[pos["fut_code"]].get(d)
                if fb:
                    pos["fut_last"] = fb["close"]
                f_unr = (pos["fut_entry"] - pos["fut_last"]) / pos["fut_entry"] * pos["fut_notional"]
            mtm_pos += pos["shares"] * pos["last_sp"] + pos["go_locked"] + f_unr
        eq = cash + mtm_pos + sum(a for _, a in pending_divs)
        eq_curve.append((d, eq))

    # Финальный НДФЛ за последний год
    if tax_mode == "ORD_AUTO" and realized_taxable_year > 0:
        used = min(realized_taxable_year, loss_carry)
        tax = (realized_taxable_year - used) * 0.13
        eq_curve[-1] = (eq_curve[-1][0], eq_curve[-1][1] - tax)

    eqs = [v for _, v in eq_curve]
    yrs = max(0.1, (date.fromisoformat(eq_curve[-1][0]) - date.fromisoformat(eq_curve[0][0])).days / 365.25)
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
    sh_ex = (statistics.mean(ex_rets) * 252 / (statistics.stdev(ex_rets) * math.sqrt(252))) if len(ex_rets) > 1 and statistics.stdev(ex_rets) > 0 else 0.0

    # По годам
    by_y = defaultdict(list)
    for ds, v in eq_curve:
        by_y[int(ds[:4])].append(v)
    yr_map = {}
    prev_v = eqs[0]
    for y in sorted(by_y):
        yr_map[y] = by_y[y][-1] / prev_v - 1.0
        prev_v = by_y[y][-1]

    return {
        "label": label,
        "final": eqs[-1],
        "profit": eqs[-1] - initial_capital,
        "cagr": cagr * 100.0,
        "mult": eqs[-1] / eqs[0],
        "max_dd": mdd * 100.0,
        "sharpe_ex": sh_ex,
        "calmar": (cagr / abs(mdd)) if mdd < 0 else 99.9,
        "trades": trades_cnt,
        "wr": (wins_cnt / trades_cnt * 100.0) if trades_cnt else 0.0,
        "rolls": rolls_cnt,
        "cancels": cancel_cnt,
        "yearly": yr_map,
        "stock_pnl": stock_pnl_tot,
        "fut_pnl": fut_pnl_tot,
        "div_net": div_net_tot,
        "tmon_gain": tmon_gain_tot,
    }


def main() -> None:
    print_asset_matrix()

    events_raw = json.loads((ast.DATA_DIR / "verified_events.json").read_text())
    tickers = {e["ticker"] for e in events_raw} | {s["ticker"] for s in CANCELLED_EVENTS_SPEC}
    candles_map = ast.load_candles_map(tickers)
    benchmarks = ast.load_benchmarks()
    events = deduplicate_issuer_classes(ast.enrich_events(events_raw, candles_map, benchmarks))
    cancelled = pb.build_cancelled_events(candles_map, benchmarks)
    contracts, meta = load_mx_futures()

    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    for period_lbl, s_d, e_d in [
        ("2022–2026 (4.75 года, реальные MXI)", "2022-04-01", "2026-12-22"),
        ("2025–2026 (2 года высоких ставок)", "2025-01-01", "2026-12-22"),
        ("2026 (1 год: 01.01–22.12.2026)", "2026-01-01", "2026-12-22"),
    ]:
        print(f"\n=== 2. ХЕДЖИРОВАННАЯ ДИВИДЕНДНАЯ СТРАТЕГИЯ (MXI + TMON@, 300 000 ₽, ОБЫЧНЫЙ СЧЁТ 13%, ПРЕМИУМ) — {period_lbl} ===")
        sim_d = [d for d in sorted(benchmarks["IMOEX"].keys()) if s_d <= d <= e_d]
        tm = pb.rusfar_fund_metrics("TMON@ (-13%)", sim_d, rusfar_dates, rusfar_map, 0.13)
        specs = [
            dict(label="H1. Hedge 100% Pre: div/R>=0.5, <=15%, >SMA50", min_adv=50e6, min_y_to_r=0.5, max_yield=0.15, require_sma50=True, hedge_ratio=1.0, kind="pre"),
            dict(label="H2. Hedge 100% Pre: div/R>=0.5, <=15% (БЕЗ SMA50!)", min_adv=50e6, min_y_to_r=0.5, max_yield=0.15, require_sma50=False, hedge_ratio=1.0, kind="pre"),
            dict(label="H3. Hedge 100% Pre: div>=5%, <=15% (все див!)", min_adv=50e6, min_y_to_r=0.0, max_yield=0.15, require_sma50=False, hedge_ratio=1.0, kind="pre"),
            dict(label="H4. Hedge 100% Post ex_close (div/R>=0.5, >SMA50)", min_adv=50e6, min_y_to_r=0.5, max_yield=0.15, require_sma50=True, hedge_ratio=1.0, kind="post"),
            dict(label="H5. Hedge 100% Post ex_close (div/R>=0.5, БЕЗ SMA)", min_adv=50e6, min_y_to_r=0.5, max_yield=0.15, require_sma50=False, hedge_ratio=1.0, kind="post"),
            dict(label="H6. Hedge 100% Pre (ADV>=10M, div/R>=0.5, <=15%)", min_adv=10e6, min_y_to_r=0.5, max_yield=0.15, require_sma50=False, hedge_ratio=1.0, kind="pre"),
            dict(label="H7. Hedge 50% Pre (div/R>=0.5, <=15%, >SMA50)", min_adv=50e6, min_y_to_r=0.5, max_yield=0.15, require_sma50=True, hedge_ratio=0.5, kind="pre"),
            dict(label="Ref: Без хеджа Pre L8 (обыч. 13%)", min_adv=50e6, min_y_to_r=0.5, max_yield=0.15, require_sma50=True, hedge_ratio=0.0, kind="pre"),
            dict(label="Ref: Без хеджа Post L8 ex_close (обыч. 13%)", min_adv=50e6, min_y_to_r=0.5, max_yield=0.15, require_sma50=True, hedge_ratio=0.0, kind="post"),
        ]
        # Фильтр для H3 min_yield >= 5% добавим отдельно? Просто отфильтруем events для H3
        hdr = f"{'Стратегия':<50s} | {'Итог ₽':>9s} | {'Приб ₽':>9s} | {'CAGR':>6s} | {'MaxDD':>6s} | {'Sh(ex)':>6s} | {'Сд':>3s} | {'WR%':>5s} | {'Акц/Фют/TMON (к₽)':>20s}"
        print(hdr)
        print("-" * len(hdr))
        for sp in specs:
            evs_use = [e for e in events if e["div_yield_at_decl"] >= 0.05] if sp["label"].startswith("H3.") else events
            r = backtest_hedged_dividend(evs_use, cancelled, candles_map, benchmarks, contracts, meta, start_date=s_d, end_date=e_d, **sp)
            brk = f"{r['stock_pnl']/1000:+.0f}/{r['fut_pnl']/1000:+.0f}/{r['tmon_gain']/1000:+.0f}"
            print(
                f"{r['label']:<50s} | {r['final']:9,.0f} | {r['profit']:+9,.0f} | {r['cagr']:+5.1f}% | "
                f"{r['max_dd']:+5.1f}% | {r['sharpe_ex']:+6.2f} | {r['trades']:3d} | {r['wr']:4.1f}% | {brk:>20s}"
            )
            if period_lbl.startswith("2022") and sp["label"].startswith(("H1.", "H2.", "H4.", "H5.", "H6.")):
                y_str = " ".join(f"{y}:{v*100:+.1f}%" for y, v in sorted(r["yearly"].items()))
                print(f"    по годам -> {y_str}")
        t_fin = 300_000 * tm["mult"]
        print(f"{'BENCH: 100% TMON@ (обыч. −13% НДФЛ)':<50s} | {t_fin:9,.0f} | {t_fin-300_000:+9,.0f} | {tm['cagr']*100:+5.1f}% |  +0.0% |  +0.00 |   0 |  0.0% |")


if __name__ == "__main__":
    main()
