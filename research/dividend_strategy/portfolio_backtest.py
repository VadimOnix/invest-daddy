#!/usr/bin/env python3
"""
Полноценный дневной mark-to-market портфельный симулятор дивидендных стратегий на MOEX:
- Горизонты: 2018-2026 (9 лет, полные официальные RUSFAR + MCFTRR), 2015-2026 (12 лет), 2022-2026 (5 лет OOS).
- Ограничение слотов капитала (max_slots), без плеча, реальные комиссии и проскальзывание.
- Опциональная парковка свободного кэша в TMON@/LQDT (RUSFAR - 0.5% годовых TER).
- Задержка зачисления дивидендов на счёт 15 календарных дней после record_date.
- Три налоговых режима: IIS3, ORD_AUTO (автономный брокерский счёт), ORD_SHIELD (с внешним налоговым щитом).
- Встроенный стресс-тест Survivorship Bias: включение 8 реальных отмен рекомендаций СД на ГОСА (2022-2026).
"""

from __future__ import annotations

import json
import math
import statistics
import sys
from collections import defaultdict
from dataclasses import dataclass, field
from datetime import date, timedelta
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from analyze_strategies import (
    DATA_DIR,
    DIV_TAX,
    enrich_events,
    load_benchmarks,
    load_candles_map,
    nearest_le,
)

# Официальная ключевая ставка ЦБ РФ для 2015-2017 (до запуска индекса RUSFAR в янв 2018)
CBR_RATE_FALLBACK = [
    ("2015-01-01", 17.0),
    ("2015-02-02", 15.0),
    ("2015-03-16", 14.0),
    ("2015-05-05", 12.5),
    ("2015-06-16", 11.5),
    ("2015-08-03", 11.0),
    ("2016-06-14", 10.5),
    ("2016-09-19", 10.0),
    ("2017-03-27", 9.75),
    ("2017-05-02", 9.25),
    ("2017-06-19", 9.0),
    ("2017-09-18", 8.5),
    ("2017-10-30", 8.25),
    ("2017-12-18", 7.75),
]

# Реестр 8 подтверждённых исторических отмен рекомендаций СД на ГОСА/ВОСА (2022-2026)
CANCELLED_EVENTS_SPEC = [
    {"ticker": "GAZP", "decl_date": "2022-05-26", "cancel_date": "2022-06-30", "planned_rec": "2022-07-20", "dividend": 52.53, "note": "ГОСА 30.06.2022 отменило рекордные дивы"},
    {"ticker": "NLMK", "decl_date": "2022-12-12", "cancel_date": "2023-01-03", "planned_rec": "2023-01-09", "dividend": 2.60, "note": "ВОСА 31.12.2022 не утвердило дивы за 9м22"},
    {"ticker": "PHOR", "decl_date": "2023-08-24", "cancel_date": "2023-10-02", "planned_rec": "2023-10-12", "dividend": 126.0, "note": "ВОСА 30.09.2023 не приняло решение"},
    {"ticker": "PHOR", "decl_date": "2025-05-16", "cancel_date": "2025-06-30", "planned_rec": "2025-07-11", "dividend": 201.0, "note": "ГОСА 30.06.2025 не утвердило дивы за 1кв25"},
    {"ticker": "OGKB", "decl_date": "2025-05-23", "cancel_date": "2025-06-25", "planned_rec": "2025-07-08", "dividend": 0.0598167, "note": "ГОСА 25.06.2025 не набрало голосов"},
    {"ticker": "TGKA", "decl_date": "2025-05-23", "cancel_date": "2025-06-25", "planned_rec": "2025-07-08", "dividend": 0.0008288, "note": "ГОСА июнь 2025 не утвердило"},
    {"ticker": "MSNG", "decl_date": "2025-05-27", "cancel_date": "2025-06-25", "planned_rec": "2025-07-09", "dividend": 0.226, "note": "ГОСА 25.06.2025 не утвердило (1я попытка)"},
    {"ticker": "MSNG", "decl_date": "2026-01-15", "cancel_date": "2026-02-20", "planned_rec": "2026-03-03", "dividend": 0.226, "note": "ВОСА 19-20.02.2026 не утвердило (2я попытка)"},
]


def get_rate_pct(d: str, rusfar_dates: list[str], rusfar_map: dict[str, float]) -> float:
    if d >= rusfar_dates[0]:
        v = nearest_le(rusfar_dates, rusfar_map, d)
        if v is not None:
            return v
    rate = 10.0
    for cd, r in CBR_RATE_FALLBACK:
        if d >= cd:
            rate = r
        else:
            break
    return rate


def build_cancelled_events(candles_map: dict[str, list[dict]], benchmarks: dict[str, dict[str, float]]) -> list[dict]:
    imoex_dates = sorted(benchmarks["IMOEX"].keys())
    imoex_vals = [benchmarks["IMOEX"][d] for d in imoex_dates]
    imoex_sma50 = {imoex_dates[i]: sum(imoex_vals[i - 50 : i]) / 50.0 for i in range(50, len(imoex_dates))}
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())

    out = []
    for sp in CANCELLED_EVENTS_SPEC:
        t = sp["ticker"]
        c = candles_map.get(t)
        if not c:
            continue
        dates = [x["date"] for x in c]
        # Находим decl_idx >= decl_date и cancel_idx >= cancel_date
        di = next((i for i, x in enumerate(dates) if x >= sp["decl_date"]), None)
        xi = next((i for i, x in enumerate(dates) if x >= sp["cancel_date"]), None)
        if di is None or xi is None or di < 50 or xi <= di:
            continue
        prev_c = c[di - 1]["close"]
        sma50 = sum(c[k]["close"] for k in range(di - 50, di)) / 50.0
        adv20 = statistics.median(c[k]["value"] for k in range(di - 20, di))
        im0 = nearest_le(imoex_dates, benchmarks["IMOEX"], dates[di])
        im_s50 = nearest_le(imoex_dates, imoex_sma50, dates[di])
        rate = get_rate_pct(dates[di], rusfar_dates, benchmarks["RUSFAR"])
        out.append(
            {
                "ticker": t,
                "year": int(dates[di][:4]),
                "declared_date": sp["decl_date"],
                "decl_trade_date": dates[di],
                "decl_idx": di,
                "record_date": sp["planned_rec"],
                "cum_date": dates[xi],  # Фактический принудительный выход в день отмены ГОСА!
                "cum_idx": xi,
                "ex_date": dates[xi],
                "ex_idx": xi,
                "dividend": sp["dividend"],
                "div_yield_at_decl": sp["dividend"] / c[di]["close"],
                "div_yield_at_cum": sp["dividend"] / c[xi]["close"],
                "adv20_med_rub": adv20,
                "day0_ret": c[di]["close"] / prev_c - 1.0,
                "stock_above_sma50": prev_c > sma50,
                "imoex_above_sma50": (im0 > im_s50) if (im0 and im_s50) else None,
                "rusfar_at_decl": rate,
                "dsi": 0.5,
                "trading_days_decl_to_cum": xi - di,
                "is_cancelled": True,
                "cancel_note": sp["note"],
            }
        )
    return out


@dataclass
class StrategyConfig:
    name: str
    kind: str  # "pre" or "post"
    entry_mode: str = "E1_close"   # "E0_close", "E1_open", "E1_close", "E2_open", "E3_open", "E_pre_20", "E_cum_close"
    exit_param: object = -2        # for pre: int offset (-2, 0); for post: "ex_close", "ex+5", "ex+20", "be_entry", "be_cum"
    max_hold_td: int = 252         # for post be_*
    min_adv: float = 10e6
    min_yield: float = 0.0
    max_yield: float = 1.0
    min_yield_to_rate: float = 0.0
    require_stock_sma50: bool = False
    require_imoex_sma50: bool = False
    require_day0_pos: bool = False
    stop_loss: float | None = None
    max_slots: int = 5
    park_cash: bool = True
    side_cost: float = 0.0010      # 0.10% на сторону (0.20% RT)
    tax_mode: str = "IIS3"         # "IIS3", "ORD_AUTO", "ORD_SHIELD"
    include_cancelled: bool = True
    rank_by: str = "yield_to_rate" # "yield_to_rate" or "yield"
    strict_cancel_no_stop: bool = False  # Если True: в день отмены ГОСА стоп-лосс проскальзывает до close (стресс-тест!)


@dataclass
class Position:
    ticker: str
    shares: float
    entry_price: float
    entry_date: str
    cost_basis: float
    ev: dict
    planned_exit_date: str
    kind: str
    post_mode: str | None = None
    target_price: float | None = None
    stop_price: float | None = None
    div_received: bool = False
    cum_price_at_ex: float | None = None


def run_portfolio(
    cfg: StrategyConfig,
    events: list[dict],
    cancelled_events: list[dict],
    candles_map: dict[str, list[dict]],
    benchmarks: dict[str, dict[str, float]],
    start_date: str = "2018-01-09",
    end_date: str = "2026-12-22",
) -> dict:
    imoex_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if start_date <= d <= end_date]
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    # Быстрый доступ к свечам по (ticker, date)
    bar_by_date: dict[str, dict[str, dict]] = {}
    idx_by_date: dict[str, dict[str, int]] = {}
    for t, bars in candles_map.items():
        bar_by_date[t] = {b["date"]: b for b in bars}
        idx_by_date[t] = {b["date"]: i for i, b in enumerate(bars)}

    # Подготовка потока событий-кандидатов с датой входа
    all_evs = list(events) + (list(cancelled_events) if cfg.include_cancelled else [])
    entries_by_date: dict[str, list[tuple[dict, float, str, str]]] = defaultdict(list)

    for ev in all_evs:
        t = ev["ticker"]
        bars = candles_map.get(t)
        if not bars:
            continue
        # Применяем фильтры строго по данным на момент объявления (без look-ahead!)
        if ev["adv20_med_rub"] < cfg.min_adv:
            continue
        dy = ev["div_yield_at_decl"]
        if dy < cfg.min_yield or dy > cfg.max_yield:
            continue
        rate = get_rate_pct(ev["decl_trade_date"], rusfar_dates, rusfar_map)
        y_to_r = (dy * 100.0) / rate if rate > 0 else 0.0
        if y_to_r < cfg.min_yield_to_rate:
            continue
        if cfg.require_stock_sma50 and ev.get("stock_above_sma50") is not True:
            continue
        if cfg.require_imoex_sma50 and ev.get("imoex_above_sma50") is not True:
            continue
        if cfg.require_day0_pos and ev.get("day0_ret", 0.0) <= 0.0:
            continue

        di = ev["decl_idx"]
        ci = ev["cum_idx"]
        is_canc = ev.get("is_cancelled", False)

        # Определяем индекс входа
        if cfg.entry_mode == "E0_close":
            e_idx, e_field = di, "close"
        elif cfg.entry_mode == "E1_open":
            e_idx, e_field = di + 1, "open"
        elif cfg.entry_mode == "E1_close":
            e_idx, e_field = di + 1, "close"
        elif cfg.entry_mode == "E2_open":
            e_idx, e_field = di + 2, "open"
        elif cfg.entry_mode == "E3_open":
            e_idx, e_field = di + 3, "open"
        elif cfg.entry_mode == "E_pre_20":
            # Если событие отменённое, прикинем плановую дату cum (~за 1д до planned_rec)
            if is_canc:
                p_idx = next((i for i, b in enumerate(bars) if b["date"] >= ev["record_date"]), len(bars) - 1) - 1
                e_idx = p_idx - 20
                if e_idx >= ci:  # ГОСА уже отменило раньше, чем за 20 дней до отсечки -> не входим!
                    continue
            else:
                e_idx = ci - 20
            if e_idx < di + 1:
                continue
            e_field = "open"
        elif cfg.entry_mode == "E_cum_close":
            if is_canc:
                continue  # До отсечки дело не дошло, акционеры отменили на ГОСА раньше!
            e_idx, e_field = ci, "close"
        else:
            raise ValueError(cfg.entry_mode)

        if e_idx >= len(bars) or e_idx >= ci:
            if not (cfg.entry_mode == "E_cum_close" and e_idx == ci):
                continue

        e_date = bars[e_idx]["date"]
        if e_date < start_date or e_date > end_date:
            continue

        # Плановая дата выхода
        if is_canc:
            # Вынужденный выход в день объявления отказа ГОСА!
            planned_x_date = bars[ci]["date"]
        elif cfg.kind == "pre":
            xi = ci + int(cfg.exit_param)
            if xi <= e_idx or xi >= len(bars):
                continue
            planned_x_date = bars[xi]["date"]
        else:
            exi = ev["ex_idx"]
            pm = str(cfg.exit_param)
            if pm == "ex_close":
                xi = exi
            elif pm.startswith("ex+"):
                xi = min(len(bars) - 1, exi + int(pm.split("+")[1]))
            elif pm in ("be_entry", "be_cum"):
                xi = min(len(bars) - 1, exi + cfg.max_hold_td)
            else:
                raise ValueError(pm)
            if xi >= len(bars):
                continue
            planned_x_date = bars[xi]["date"]

        score = y_to_r if cfg.rank_by == "yield_to_rate" else dy
        entries_by_date[e_date].append((ev, score, e_field, planned_x_date))

    # Симуляция портфеля день за днём
    cash = 1_000_000.0
    tmon_basis = 1_000_000.0  # Для отслеживания курсового дохода TMON@ на обычном счёте
    positions: dict[str, Position] = {}
    pending_divs: list[tuple[str, float]] = []  # (pay_date, amount_net)

    realized_cap_pnl_year = 0.0
    loss_carryforward = 0.0
    total_taxes_paid = 0.0
    total_div_taxes_paid = 0.0
    total_trades = 0
    winning_trades = 0
    cancelled_hit = 0
    cancelled_pnl_sum = 0.0

    equity_curve: list[tuple[str, float]] = []
    invested_ratios: list[float] = []
    prev_dt: date | None = None
    prev_year: int | None = None

    for idx_d, d in enumerate(imoex_dates):
        cur_dt = date.fromisoformat(d)
        cur_year = cur_dt.year

        # 0. Если сменился год — годовой расчёт НДФЛ за прошлый год!
        if prev_year is not None and cur_year != prev_year:
            # На обычном счёте учитываем и начисленный доход TMON@ за год (при погашении/ротации;
            # для честности оцениваем НДФЛ 13% ежегодно на курсовую прибыль + доход TMON@).
            if cfg.tax_mode == "ORD_AUTO":
                taxable = realized_cap_pnl_year
                if taxable > 0:
                    used_loss = min(taxable, loss_carryforward)
                    loss_carryforward -= used_loss
                    tax = (taxable - used_loss) * DIV_TAX
                    cash -= tax
                    total_taxes_paid += tax
                else:
                    loss_carryforward += -taxable
            elif cfg.tax_mode == "ORD_SHIELD":
                # Симметричный налоговый щит 13%: прибыль облагается 13%, убыток даёт возврат 13%
                tax = realized_cap_pnl_year * DIV_TAX
                cash -= tax
                total_taxes_paid += tax
            realized_cap_pnl_year = 0.0
        prev_year = cur_year

        # 1. Парковка свободного кэша в TMON@ (RUSFAR - 0.5% TER)
        if prev_dt is not None and cfg.park_cash and cash > 0:
            cal_days = (cur_dt - prev_dt).days
            rate_pct = get_rate_pct(d, rusfar_dates, rusfar_map)
            eff_rate = max(0.0, rate_pct - 0.5) / 100.0
            gain = cash * eff_rate * (cal_days / 365.0)
            cash += gain
            # Доход фонда денежного рынка облагается НДФЛ на обычном счёте (и 0% на ИИС-3)
            realized_cap_pnl_year += gain
        prev_dt = cur_dt

        # 2. Зачисление пришедших дивидендов (через 15 календарных дней после record_date)
        still_pending = []
        for pay_d, amt in pending_divs:
            if d >= pay_d:
                cash += amt
            else:
                still_pending.append((pay_d, amt))
        pending_divs = still_pending

        # 3. Обработка открытых позиций: дивгэп, стопы, цели break-even, плановые выходы
        to_close: list[tuple[str, float, str]] = []  # (ticker, exit_price, reason)
        for t, pos in positions.items():
            bar = bar_by_date[t].get(d)
            if bar is None:
                continue

            # Если это post-gap стратегия и наступил ex_date -> фиксируем право на дивиденд!
            if pos.kind == "post" and not pos.ev.get("is_cancelled") and not pos.div_received and d >= pos.ev["ex_date"]:
                div_gross = pos.shares * pos.ev["dividend"]
                div_tax_amt = div_gross * DIV_TAX
                div_net = div_gross - div_tax_amt
                total_div_taxes_paid += div_tax_amt
                pay_d = (date.fromisoformat(pos.ev["record_date"]) + timedelta(days=15)).isoformat()
                pending_divs.append((pay_d, div_net))
                pos.div_received = True

            # Проверка отмены ГОСА в день отмены (если strict_cancel_no_stop — принудительный выход по close)
            if pos.ev.get("is_cancelled") and d >= pos.planned_exit_date:
                if cfg.strict_cancel_no_stop or pos.stop_price is None:
                    to_close.append((t, bar["close"], "gosa_cancel"))
                    continue
                else:
                    # Стоп-лосс проверяется ниже; если не сработал, закрываем по close
                    if bar["open"] <= pos.stop_price:
                        to_close.append((t, bar["open"], "stop_cancel"))
                        continue
                    elif bar["low"] <= pos.stop_price:
                        to_close.append((t, pos.stop_price, "stop_cancel"))
                        continue
                    to_close.append((t, bar["close"], "gosa_cancel"))
                    continue

            # Проверка стоп-лосса (для pre-gap, и для post-gap только до ex_date!)
            if pos.stop_price is not None and (pos.kind == "pre" or not pos.div_received):
                if d > pos.entry_date or cfg.entry_mode.endswith("_open"):
                    if bar["open"] <= pos.stop_price:
                        to_close.append((t, bar["open"], "stop"))
                        continue
                    if bar["low"] <= pos.stop_price:
                        to_close.append((t, pos.stop_price, "stop"))
                        continue

            # Для post-gap break-even стратегий проверяем достижение целевой цены (начиная с ex_date!)
            if pos.kind == "post" and pos.div_received and pos.target_price is not None:
                if bar["open"] >= pos.target_price:
                    to_close.append((t, bar["open"], "target_be"))
                    continue
                if bar["high"] >= pos.target_price:
                    to_close.append((t, pos.target_price, "target_be"))
                    continue

            # Плановая дата выхода (или таймаут)
            if d >= pos.planned_exit_date:
                to_close.append((t, bar["close"], "scheduled"))

        for t, x_price, reason in to_close:
            pos = positions.pop(t)
            proceeds = pos.shares * x_price * (1.0 - cfg.side_cost)
            cash += proceeds
            cap_pnl = proceeds - pos.cost_basis
            realized_cap_pnl_year += cap_pnl
            total_trades += 1
            div_net_earned = (pos.shares * pos.ev["dividend"] * (1.0 - DIV_TAX)) if pos.div_received else 0.0
            if cap_pnl + div_net_earned > 0:
                winning_trades += 1
            if pos.ev.get("is_cancelled"):
                cancelled_hit += 1
                cancelled_pnl_sum += cap_pnl / pos.cost_basis

        # 4. Новые входы на день d
        cands = entries_by_date.get(d)
        if cands and len(positions) < cfg.max_slots:
            # Сортируем кандидатов по рангу (высший приоритет — большая относительная дивдоходность)
            cands_sorted = sorted(cands, key=lambda x: -x[1])
            for ev, score, e_field, planned_x_date in cands_sorted:
                if len(positions) >= cfg.max_slots:
                    break
                t = ev["ticker"]
                if t in positions:
                    continue
                bar = bar_by_date[t].get(d)
                if bar is None:
                    continue

                # Текущий капитал для расчёта размера слота
                pos_val = sum(
                    p.shares * (bar_by_date[pt].get(d, {"close": p.entry_price})["close"])
                    for pt, p in positions.items()
                )
                pend_val = sum(a for _, a in pending_divs)
                cur_eq = cash + pos_val + pend_val
                slot_alloc = min(cash, cur_eq / cfg.max_slots)
                if slot_alloc < cur_eq * 0.05:
                    continue

                ep = bar[e_field]
                shares = (slot_alloc * (1.0 - cfg.side_cost)) / ep
                cash -= slot_alloc

                # Цель break-even для post-gap
                target_p = None
                if cfg.kind == "post" and not ev.get("is_cancelled"):
                    if cfg.exit_param == "be_entry":
                        target_p = ep
                    elif cfg.exit_param == "be_cum":
                        target_p = candles_map[t][ev["cum_idx"]]["close"]

                stop_p = ep * (1.0 - cfg.stop_loss) if cfg.stop_loss else None
                positions[t] = Position(
                    ticker=t,
                    shares=shares,
                    entry_price=ep,
                    entry_date=d,
                    cost_basis=slot_alloc,
                    ev=ev,
                    planned_exit_date=planned_x_date,
                    kind=cfg.kind,
                    post_mode=str(cfg.exit_param) if cfg.kind == "post" else None,
                    target_price=target_p,
                    stop_price=stop_p,
                )

        # 5. Mark-to-market оценка портфеля в конце дня d
        pos_val = 0.0
        for pt, p in positions.items():
            b = bar_by_date[pt].get(d)
            if b is not None:
                p.cum_price_at_ex = b["close"]
            price_now = b["close"] if b is not None else (p.cum_price_at_ex or p.entry_price)
            pos_val += p.shares * price_now
        pend_val = sum(a for _, a in pending_divs)
        eq = cash + pos_val + pend_val
        equity_curve.append((d, eq))
        invested_ratios.append(pos_val / eq if eq > 0 else 0.0)

    # Финальный налоговый расчёт за последний год
    if cfg.tax_mode == "ORD_AUTO" and realized_cap_pnl_year > 0:
        used_loss = min(realized_cap_pnl_year, loss_carryforward)
        tax = (realized_cap_pnl_year - used_loss) * DIV_TAX
        equity_curve[-1] = (equity_curve[-1][0], equity_curve[-1][1] - tax)
        total_taxes_paid += tax
    elif cfg.tax_mode == "ORD_SHIELD":
        tax = realized_cap_pnl_year * DIV_TAX
        equity_curve[-1] = (equity_curve[-1][0], equity_curve[-1][1] - tax)
        total_taxes_paid += tax

    # Метрики
    eqs = [v for _, v in equity_curve]
    d0 = date.fromisoformat(equity_curve[0][0])
    d1 = date.fromisoformat(equity_curve[-1][0])
    years = max(0.1, (d1 - d0).days / 365.25)
    cagr = (eqs[-1] / eqs[0]) ** (1.0 / years) - 1.0

    # MaxDD
    peak = eqs[0]
    max_dd = 0.0
    for v in eqs:
        if v > peak:
            peak = v
        dd = (v / peak) - 1.0
        if dd < max_dd:
            max_dd = dd

    # Дневные доходности и Sharpe (избыточно к RUSFAR и абсолютный)
    daily_rets = []
    excess_rets = []
    for i in range(1, len(equity_curve)):
        r = equity_curve[i][1] / equity_curve[i - 1][1] - 1.0
        daily_rets.append(r)
        dt_diff = (date.fromisoformat(equity_curve[i][0]) - date.fromisoformat(equity_curve[i - 1][0])).days
        rf_d = (get_rate_pct(equity_curve[i][0], rusfar_dates, rusfar_map) / 100.0) * (dt_diff / 365.0)
        excess_rets.append(r - rf_d)

    vol_ann = statistics.stdev(daily_rets) * math.sqrt(252) if len(daily_rets) > 1 else 0.0
    sharpe_abs = (statistics.mean(daily_rets) * 252 / vol_ann) if vol_ann > 0 else 0.0
    sharpe_ex = (statistics.mean(excess_rets) * 252 / (statistics.stdev(excess_rets) * math.sqrt(252))) if len(excess_rets) > 1 and statistics.stdev(excess_rets) > 0 else 0.0
    calmar = (cagr / abs(max_dd)) if max_dd < 0 else float("inf")

    # По годам
    yearly: dict[int, float] = {}
    by_yr: dict[int, list[float]] = defaultdict(list)
    for ds, v in equity_curve:
        by_yr[int(ds[:4])].append(v)
    prev_end = eqs[0]
    for y in sorted(by_yr):
        end_v = by_yr[y][-1]
        yearly[y] = end_v / prev_end - 1.0
        prev_end = end_v

    return {
        "name": cfg.name,
        "cagr": cagr,
        "mult": eqs[-1] / eqs[0],
        "max_dd": max_dd,
        "vol_ann": vol_ann,
        "sharpe_abs": sharpe_abs,
        "sharpe_ex": sharpe_ex,
        "calmar": calmar,
        "avg_invested": statistics.mean(invested_ratios),
        "trades": total_trades,
        "win_rate": (winning_trades / total_trades) if total_trades > 0 else 0.0,
        "cancelled_hit": cancelled_hit,
        "yearly": yearly,
        "final_eq": eqs[-1],
    }


def benchmark_metrics(
    name: str,
    dates: list[str],
    series: dict[str, float],
    rusfar_dates: list[str],
    rusfar_map: dict[str, float],
) -> dict:
    curve = []
    for d in dates:
        v = nearest_le(sorted(series.keys()), series, d)
        if v is not None:
            curve.append((d, v))
    eqs = [v for _, v in curve]
    years = (date.fromisoformat(curve[-1][0]) - date.fromisoformat(curve[0][0])).days / 365.25
    cagr = (eqs[-1] / eqs[0]) ** (1.0 / years) - 1.0
    peak = eqs[0]
    max_dd = 0.0
    for v in eqs:
        if v > peak:
            peak = v
        max_dd = min(max_dd, v / peak - 1.0)
    drets = [eqs[i] / eqs[i - 1] - 1.0 for i in range(1, len(eqs))]
    vol = statistics.stdev(drets) * math.sqrt(252)
    sharpe_abs = statistics.mean(drets) * 252 / vol if vol > 0 else 0.0
    ex_rets = []
    for i in range(1, len(curve)):
        dt_diff = (date.fromisoformat(curve[i][0]) - date.fromisoformat(curve[i - 1][0])).days
        rf_d = (get_rate_pct(curve[i][0], rusfar_dates, rusfar_map) / 100.0) * (dt_diff / 365.0)
        ex_rets.append(drets[i - 1] - rf_d)
    sharpe_ex = statistics.mean(ex_rets) * 252 / (statistics.stdev(ex_rets) * math.sqrt(252))
    by_yr = defaultdict(list)
    for ds, v in curve:
        by_yr[int(ds[:4])].append(v)
    yearly = {}
    prev_end = eqs[0]
    for y in sorted(by_yr):
        yearly[y] = by_yr[y][-1] / prev_end - 1.0
        prev_end = by_yr[y][-1]
    return {
        "name": name,
        "cagr": cagr,
        "mult": eqs[-1] / eqs[0],
        "max_dd": max_dd,
        "vol_ann": vol,
        "sharpe_abs": sharpe_abs,
        "sharpe_ex": sharpe_ex,
        "calmar": cagr / abs(max_dd) if max_dd < 0 else 0.0,
        "avg_invested": 1.0,
        "trades": 0,
        "win_rate": 0.0,
        "cancelled_hit": 0,
        "yearly": yearly,
    }


def rusfar_fund_metrics(
    name: str,
    dates: list[str],
    rusfar_dates: list[str],
    rusfar_map: dict[str, float],
    tax_rate: float = 0.0,
) -> dict:
    eq = 1_000_000.0
    curve = [(dates[0], eq)]
    prev_dt = date.fromisoformat(dates[0])
    for d in dates[1:]:
        cur_dt = date.fromisoformat(d)
        r = max(0.0, get_rate_pct(d, rusfar_dates, rusfar_map) - 0.5) / 100.0
        eq *= 1.0 + r * (1.0 - tax_rate) * ((cur_dt - prev_dt).days / 365.0)
        curve.append((d, eq))
        prev_dt = cur_dt
    years = (date.fromisoformat(curve[-1][0]) - date.fromisoformat(curve[0][0])).days / 365.25
    cagr = (curve[-1][1] / curve[0][1]) ** (1.0 / years) - 1.0
    by_yr = defaultdict(list)
    for ds, v in curve:
        by_yr[int(ds[:4])].append(v)
    yearly = {}
    prev_end = curve[0][1]
    for y in sorted(by_yr):
        yearly[y] = by_yr[y][-1] / prev_end - 1.0
        prev_end = by_yr[y][-1]
    return {
        "name": name,
        "cagr": cagr,
        "mult": curve[-1][1] / curve[0][1],
        "max_dd": 0.0,
        "vol_ann": 0.01,
        "sharpe_abs": 0.0,
        "sharpe_ex": 0.0,
        "calmar": 99.9,
        "avg_invested": 0.0,
        "trades": 0,
        "win_rate": 0.0,
        "cancelled_hit": 0,
        "yearly": yearly,
    }


def print_port_table(results: list[dict], title: str) -> None:
    print(f"\n=== {title} ===")
    hdr = f"{'Стратегия':<44s} | {'CAGR':>6s} | {'Рост':>6s} | {'MaxDD':>7s} | {'Sh(ex)':>6s} | {'Calmar':>6s} | {'Загр':>5s} | {'Сд':>4s} | {'WR%':>5s} | {'Отм':>3s}"
    print(hdr)
    print("-" * len(hdr))
    for r in results:
        print(
            f"{r['name']:<44s} | {r['cagr']*100:+5.1f}% | {r['mult']:5.2f}x | {r['max_dd']*100:+6.1f}% | "
            f"{r['sharpe_ex']:+6.2f} | {min(r['calmar'], 99.9):6.2f} | {r['avg_invested']*100:4.0f}% | "
            f"{r['trades']:4d} | {r['win_rate']*100:4.1f}% | {r['cancelled_hit']:3d}"
        )


def print_yearly_table(results: list[dict], years: list[int], title: str) -> None:
    print(f"\n=== {title} ===")
    hdr = f"{'Стратегия':<36s} | " + " | ".join(f"{y:>6d}" for y in years)
    print(hdr)
    print("-" * len(hdr))
    for r in results:
        vals = " | ".join(f"{r['yearly'].get(y, 0.0)*100:+5.1f}%" for y in years)
        print(f"{r['name'][:36]:<36s} | {vals}")


def main() -> None:
    events_raw = json.loads((DATA_DIR / "verified_events.json").read_text())
    tickers = {e["ticker"] for e in events_raw} | {s["ticker"] for s in CANCELLED_EVENTS_SPEC}
    candles_map = load_candles_map(tickers)
    benchmarks = load_benchmarks()
    events = enrich_events(events_raw, candles_map, benchmarks)
    cancelled = build_cancelled_events(candles_map, benchmarks)

    print(f"Loaded {len(events)} verified events + {len(cancelled)} real cancelled GOSA events:")
    for c in cancelled:
        print(f"  CANCELLED: {c['ticker']:5s} decl={c['decl_trade_date']} cancel={c['cum_date']} div={c['dividend']} y={c['div_yield_at_decl']*100:.1f}% adv={c['adv20_med_rub']/1e6:.0f}M sma50={c['stock_above_sma50']} im_sma50={c['imoex_above_sma50']} ({c['cancel_note']})")

    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    # ОСНОВНОЙ 9-ЛЕТНИЙ ГОРИЗОНТ 2018-2026 (полные официальные RUSFAR и MCFTRR!)
    start_d, end_d = "2018-01-09", "2026-12-22"
    sim_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if start_d <= d <= end_d]

    bench_mcftrr = benchmark_metrics("BENCH: MCFTRR (IMOEX полн.дох -13%)", sim_dates, benchmarks["MCFTRR"], rusfar_dates, rusfar_map)
    bench_tmon_iis = rusfar_fund_metrics("BENCH: TMON@/RUSFAR 100% (ИИС-3)", sim_dates, rusfar_dates, rusfar_map, tax_rate=0.0)
    bench_tmon_ord = rusfar_fund_metrics("BENCH: TMON@/RUSFAR 100% (обыч.-13%)", sim_dates, rusfar_dates, rusfar_map, tax_rate=0.13)

    # Группа 1: Портфельное сравнение всех вариантов на ИИС-3 (с парковкой кэша в TMON@ + включены отмены ГОСА!)
    configs_iis = [
        # Pre-gap варианты
        StrategyConfig("P1. До гэпа: База (Див>=6%, E1_cl->cum-2)", "pre", "E1_close", -2, min_yield=0.06),
        StrategyConfig("P2. До гэпа: Див>=8%, E1_cl->cum-2", "pre", "E1_close", -2, min_yield=0.08),
        StrategyConfig("P3. До гэпа: div/RUSFAR>=0.6, E1_cl->cum-2", "pre", "E1_close", -2, min_yield_to_rate=0.6),
        StrategyConfig("P4. До гэпа: div/R>=0.6 + Акц>SMA50", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("P5. До гэпа: div/R>=0.6 + Акц>SMA50 + SL10", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, stop_loss=0.10),
        StrategyConfig("P6. До гэпа: div/R>=0.6 + Акц&IMOEX>SMA50", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, require_imoex_sma50=True),
        StrategyConfig("P7. До гэпа: Див 6-15% + Акц>SMA50", "pre", "E1_close", -2, min_yield=0.06, max_yield=0.15, require_stock_sma50=True),
        StrategyConfig("P8. До гэпа: Див 6-15% + Акц&IMOEX>SMA50", "pre", "E1_close", -2, min_yield=0.06, max_yield=0.15, require_stock_sma50=True, require_imoex_sma50=True),
        StrategyConfig("P9. До гэпа: E_pre_20 + div/R>=0.6+Акц>SMA", "pre", "E_pre_20", -2, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("P10. До гэпа: P4 БЕЗ парковки кэша (0%)", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, park_cash=False),
        # Post-gap сравнения на ТОМ ЖЕ отборе P4 (div/R>=0.6 + Акц>SMA50) и на базовом P2 (Див>=8%)!
        StrategyConfig("G1. +Див -> ex_close (фильтр P4)", "post", "E1_close", "ex_close", min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("G2. +Див -> ex+20d (фильтр P4)", "post", "E1_close", "ex+20", min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("G3. +Див -> в 0 (вход, 1г) (фильтр P4)", "post", "E1_close", "be_entry", max_hold_td=252, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("G4. +Див -> закр.гэпа (1г) (фильтр P4)", "post", "E1_close", "be_cum", max_hold_td=252, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("G5. +Див -> ex_close (база Див>=8%)", "post", "E1_close", "ex_close", min_yield=0.08),
        StrategyConfig("G6. +Див -> в 0 (вход, 1г) (Див>=8%)", "post", "E1_close", "be_entry", max_hold_td=252, min_yield=0.08),
        StrategyConfig("G7. +Див -> закр.гэпа (1г) (Див>=8%)", "post", "E1_close", "be_cum", max_hold_td=252, min_yield=0.08),
        StrategyConfig("G8. Купить под отсечку -> закр.гэпа (1г)", "post", "E_cum_close", "be_cum", max_hold_td=252, min_yield=0.08),
    ]
    res_iis = [run_portfolio(c, events, cancelled, candles_map, benchmarks, start_d, end_d) for c in configs_iis]
    print_port_table(res_iis + [bench_mcftrr, bench_tmon_iis], "1. ПОРТФЕЛЬ 2018-2026 (9 ЛЕТ) — ИИС-3 + ПАРКОВКА В TMON@ + 8 ОТМЕН ГОСА (max_slots=5)")

    # Таблица по годам для ключевых стратегий (2018-2026)
    key_names = {
        "P4. До гэпа: div/R>=0.6 + Акц>SMA50",
        "P6. До гэпа: div/R>=0.6 + Акц&IMOEX>SMA50",
        "P7. До гэпа: Див 6-15% + Акц>SMA50",
        "P10. До гэпа: P4 БЕЗ парковки кэша (0%)",
        "G1. +Див -> ex_close (фильтр P4)",
        "G3. +Див -> в 0 (вход, 1г) (фильтр P4)",
        "G4. +Див -> закр.гэпа (1г) (фильтр P4)",
        "G8. Купить под отсечку -> закр.гэпа (1г)",
    }
    key_res = [r for r in res_iis if r["name"] in key_names] + [bench_mcftrr, bench_tmon_iis]
    print_yearly_table(key_res, list(range(2018, 2027)), "2. ДОХОДНОСТЬ ПО КАЛЕНДАРНЫМ ГОДАМ (2018-2026, ИИС-3)")

    # Группа 2: ЧЕСТНОЕ НАЛОГОВОЕ СРАВНЕНИЕ (Обычный счёт автономно vs Обычный счёт с внешним щитом vs ИИС-3)
    res_tax = []
    for tm, tlabel in [("IIS3", "ИИС-3"), ("ORD_AUTO", "Обыч.счёт"), ("ORD_SHIELD", "Обыч+Щит")]:
        for name, kind, ep, park in [
            (f"[{tlabel}] Pre P4 (cum-2)", "pre", -2, True),
            (f"[{tlabel}] Post P4 (ex_close)", "post", "ex_close", True),
            (f"[{tlabel}] Post P4 (в 0 вход 1г)", "post", "be_entry", True),
            (f"[{tlabel}] Post P4 (закр.гэпа 1г)", "post", "be_cum", True),
            (f"[{tlabel}] Pre P4 БЕЗ TMON@", "pre", -2, False),
            (f"[{tlabel}] Post P4 (ex_close) БЕЗ TMON@", "post", "ex_close", False),
        ]:
            c = StrategyConfig(name, kind, "E1_close", ep, min_yield_to_rate=0.6, require_stock_sma50=True, park_cash=park, tax_mode=tm)
            res_tax.append(run_portfolio(c, events, cancelled, candles_map, benchmarks, start_d, end_d))
    print_port_table(res_tax + [bench_mcftrr, bench_tmon_ord], "3. ВЛИЯНИЕ НАЛОГОВОГО РЕЖИМА (2018-2026): ИИС-3 vs ОБЫЧНЫЙ СЧЁТ vs НАЛОГОВЫЙ ЩИТ")

    # Группа 3: OUT-OF-SAMPLE 2022-2026 (5 лет новой реальности РФ!) + СТРЕСС-ТЕСТЫ
    oos_start = "2022-01-03"
    oos_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if oos_start <= d <= end_d]
    oos_mcftrr = benchmark_metrics("BENCH: MCFTRR 2022-2026", oos_dates, benchmarks["MCFTRR"], rusfar_dates, rusfar_map)
    oos_tmon = rusfar_fund_metrics("BENCH: TMON@/RUSFAR 2022-2026 (ИИС-3)", oos_dates, rusfar_dates, rusfar_map, tax_rate=0.0)
    oos_cfgs = [
        StrategyConfig("OOS Pre P1: Див>=6%, E1_cl->cum-2", "pre", "E1_close", -2, min_yield=0.06),
        StrategyConfig("OOS Pre P4: div/R>=0.6 + Акц>SMA50", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("OOS Pre P5: P4 + SL -10% (жёстк.отм)", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, stop_loss=0.10, strict_cancel_no_stop=True),
        StrategyConfig("OOS Pre P6: div/R>=0.6 + Акц&IMOEX>SMA50", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, require_imoex_sma50=True),
        StrategyConfig("OOS Pre P4 (без отмен ГОСА — идеал)", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, include_cancelled=False),
        StrategyConfig("OOS Pre P4 (тариф Инвестор 0.6% RT)", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, side_cost=0.0030),
        StrategyConfig("OOS Pre P4 (max_slots=3, концентр.)", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, max_slots=3),
        StrategyConfig("OOS Pre P4 (max_slots=8, диверсиф.)", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, max_slots=8),
        StrategyConfig("OOS Pre P4 (ADV>=50M голуб.фишки)", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("OOS Pre P4 (ADV>=200M топ-ликвид)", "pre", "E1_close", -2, min_adv=200e6, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("OOS Post G1: +Див->ex_close (P4, ИИС)", "post", "E1_close", "ex_close", min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="IIS3"),
        StrategyConfig("OOS Post G1: +Див->ex_close (P4, Обыч)", "post", "E1_close", "ex_close", min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="ORD_AUTO"),
        StrategyConfig("OOS Post G1: +Див->ex_close (P4, Щит)", "post", "E1_close", "ex_close", min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="ORD_SHIELD"),
        StrategyConfig("OOS Post G3: +Див->в 0 вход 1г (P4)", "post", "E1_close", "be_entry", max_hold_td=252, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("OOS Post G4: +Див->закр.гэпа 1г (P4)", "post", "E1_close", "be_cum", max_hold_td=252, min_yield_to_rate=0.6, require_stock_sma50=True),
    ]
    res_oos = [run_portfolio(c, events, cancelled, candles_map, benchmarks, oos_start, end_d) for c in oos_cfgs]
    print_port_table(res_oos + [oos_mcftrr, oos_tmon], "4. OUT-OF-SAMPLE 2022-2026 (5 ЛЕТ) + ЧУВСТВИТЕЛЬНОСТЬ (ОТМЕНЫ, ТАРИФЫ, ЛИКВИДНОСТЬ, СЛОТЫ)")

    # Группа 4: 12-летний полный горизонт 2015-2026 для проверки сверхдолгосрочной устойчивости
    full_start = "2015-01-05"
    full_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if full_start <= d <= end_d]
    full_tmon = rusfar_fund_metrics("BENCH: ЦБ/RUSFAR 100% (2015-2026)", full_dates, rusfar_dates, rusfar_map, tax_rate=0.0)
    full_cfgs = [
        StrategyConfig("12Y Pre P4: div/R>=0.6 + Акц>SMA50", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("12Y Pre P6: P4 + IMOEX>SMA50", "pre", "E1_close", -2, min_yield_to_rate=0.6, require_stock_sma50=True, require_imoex_sma50=True),
        StrategyConfig("12Y Pre P7: Див 6-15% + Акц>SMA50", "pre", "E1_close", -2, min_yield=0.06, max_yield=0.15, require_stock_sma50=True),
        StrategyConfig("12Y Post G1: +Див->ex_close (P4)", "post", "E1_close", "ex_close", min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("12Y Post G3: +Див->в 0 вход 1г (P4)", "post", "E1_close", "be_entry", max_hold_td=252, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("12Y Post G4: +Див->закр.гэпа 1г (P4)", "post", "E1_close", "be_cum", max_hold_td=252, min_yield_to_rate=0.6, require_stock_sma50=True),
    ]
    res_full = [run_portfolio(c, events, cancelled, candles_map, benchmarks, full_start, end_d) for c in full_cfgs]
    print_port_table(res_full + [full_tmon], "5. ПОЛНЫЙ 12-ЛЕТНИЙ ГОРИЗОНТ 2015-2026 (ИИС-3 + TMON@ + ОТМЕНЫ ГОСА)")


if __name__ == "__main__":
    main()
