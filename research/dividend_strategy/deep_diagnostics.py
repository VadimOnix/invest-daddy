#!/usr/bin/env python3
"""
Глубокая диагностика дивидендных стратегий MOEX (2015-2026):
1. Разбор загадки ex_open vs ex_close vs cum-2 (проверка ценовых планок -10% на открытии ex-day!).
2. Честное сравнение с учётом 3 налоговых режимов (ИИС-3, обычный счёт, обычный счёт с налоговым щитом)
   и задержки выплаты дивидендов (15 календарных дней).
3. Проверка гипотезы «относительная дивдоходность к ставке денежного рынка (div_yield vs RUSFAR)».
4. Пошаговая динамика цены по дням относительно declared_date и cum_date (где реально формируется прибыль).
5. Детальная матрица (entry_mode x exit_offset x yield_band x trend_filter) на IS (2015-2021) и OOS (2022-2026).
"""

from __future__ import annotations

import json
import math
import statistics
import sys
from collections import defaultdict
from datetime import date
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from analyze_strategies import (
    DATA_DIR,
    DIV_TAX,
    RT_COST_TRADER,
    enrich_events,
    load_benchmarks,
    load_candles_map,
    nearest_le,
    simulate_post_gap_trade,
    simulate_pre_gap_trade,
    summarize_trades,
)


def check_ex_open_limit_down(events: list[dict], candles_map: dict[str, list[dict]]) -> None:
    print("=== 1. РАЗБОР ex_open vs ex_close (ПРОВЕРКА НИЖНИХ ПЛАНОК -10% НА ОТКРЫТИИ EX-DAY) ===")
    hi = [e for e in events if e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08]
    limit_down_suspects = []
    diffs_open_vs_cum = []
    diffs_close_vs_cum = []
    diffs_open_no_limit = []
    diffs_close_no_limit = []

    for e in hi:
        c = candles_map[e["ticker"]]
        ci = e["cum_idx"]
        exi = e["ex_idx"]
        cum_c = c[ci]["close"]
        ex_o = c[exi]["open"]
        ex_c = c[exi]["close"]
        div_net = e["dividend"] * (1.0 - DIV_TAX)
        # Изменение капитала за 1 ночь (перенос через дивгэп) от cum_close:
        pnl_open = (ex_o + div_net) / cum_c - 1.0
        pnl_close = (ex_c + div_net) / cum_c - 1.0
        open_gap = ex_o / cum_c - 1.0
        # Подозрение на нижнюю планку: дивдоходность > 11%, а open_gap почти ровно -10% (в [-10.2%, -9.5%])
        # ИЛИ open_gap существенно меньше ожидаемого -0.87*y и к закрытию акция падает ещё сильнее
        is_plank = (e["div_yield_at_cum"] >= 0.115 and -0.105 <= open_gap <= -0.095)
        diffs_open_vs_cum.append(pnl_open)
        diffs_close_vs_cum.append(pnl_close)
        if is_plank:
            limit_down_suspects.append((e["ticker"], e["ex_date"], e["div_yield_at_cum"]*100, open_gap*100, (ex_c/cum_c-1)*100, pnl_open*100, pnl_close*100))
        else:
            diffs_open_no_limit.append(pnl_open)
            diffs_close_no_limit.append(pnl_close)

    print(f"Высокодивидендных сделок (ADV>=10M, Див>=8%): n={len(hi)}")
    print(f"Случаев попадания на нижнюю планку -10% на ex_open: {len(limit_down_suspects)} ({len(limit_down_suspects)/len(hi)*100:.1f}%)")
    for s in limit_down_suspects:
        print(f"  ПЛАНКА: {s[0]:6s} {s[1]} div_y={s[2]:5.1f}% open_gap={s[3]:+6.2f}% close_gap={s[4]:+6.2f}% | pnl_open={s[5]:+5.2f}% vs pnl_close={s[6]:+5.2f}%")

    print(f"\nЭффект переноса через 1 ночь дивгэпа (поверх cum_close, нетто после 13% НДФЛ на дивиденд):")
    print(f"  ВСЕ (n={len(hi)}):               к ex_open = {statistics.mean(diffs_open_vs_cum)*100:+.3f}% (мед {statistics.median(diffs_open_vs_cum)*100:+.3f}%), к ex_close = {statistics.mean(diffs_close_vs_cum)*100:+.3f}% (мед {statistics.median(diffs_close_vs_cum)*100:+.3f}%)")
    print(f"  БЕЗ ПЛАНОК (n={len(diffs_open_no_limit)}):      к ex_open = {statistics.mean(diffs_open_no_limit)*100:+.3f}% (мед {statistics.median(diffs_open_no_limit)*100:+.3f}%), к ex_close = {statistics.mean(diffs_close_no_limit)*100:+.3f}% (мед {statistics.median(diffs_close_no_limit)*100:+.3f}%)")


def check_tax_regimes(events: list[dict], candles_map: dict[str, list[dict]], benchmarks: dict[str, dict[str, float]]) -> None:
    print("\n=== 2. СРАВНЕНИЕ В 3 НАЛОГОВЫХ РЕЖИМАХ (ADV>=10M, Див>=8%, вход E1_open) ===")
    print("Режимы: (1) ИИС-3: 0% на курсовую прибыль, 13% на див;")
    print("        (2) Обычный счёт (автономно): 13% на полож. курсовую прибыль, 13% на див (убыток не возвращает налог на див!);")
    print("        (3) Обычный счёт + налоговый щит (курсовой убыток на 100% сальдируется с курсовой прибылью по другим бумагам).")
    hi = [e for e in events if e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08]
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())

    strategies = [
        ("Pre: E1_open -> cum-2", "pre", -2),
        ("Pre: E1_open -> cum_close", "pre", 0),
        ("Post: E1_open -> ex_close", "post", "ex_close"),
        ("Post: E1_open -> ex+1d", "post", "ex+1"),
        ("Post: E1_open -> ex+5d", "post", "ex+5"),
        ("Post: E1_open -> ex+20d", "post", "ex+20"),
        ("Post: +Див -> в 0 (вход, max 1г)", "post", "be_entry"),
        ("Post: +Див -> закр.гэпа (max 1г)", "post", "be_cum"),
    ]
    print(f"\n{'Стратегия':<34s} | {'N':>3s} | {'ИИС-3 ср%':>9s} | {'Обыч.ср%':>8s} | {'Щит ср%':>8s} | {'Дн':>4s} | {'ИИС год%':>8s} | {'Обыч год%':>9s} | {'Щит год%':>8s}")
    print("-" * 116)
    for label, kind, param in strategies:
        r_iis, r_ord, r_shield, holds = [], [], [], []
        for e in hi:
            c = candles_map[e["ticker"]]
            di, ci, exi = e["decl_idx"], e["cum_idx"], e["ex_idx"]
            e_idx = di + 1
            if e_idx >= ci or exi >= len(c):
                continue
            ep = c[e_idx]["open"]
            rusfar = nearest_le(rusfar_dates, benchmarks["RUSFAR"], e["decl_trade_date"]) or 10.0
            if kind == "pre":
                xi = ci + param
                if xi <= e_idx:
                    continue
                xp = c[xi]["close"]
                cap_pnl = (xp / ep - 1.0) - RT_COST_TRADER
                # ИИС-3: 0% налог на курсовую прибыль
                net_iis = cap_pnl
                # Обычный счёт автономно: 13% с прибыли (если убыток — 0 налога)
                net_ord = cap_pnl * (1.0 - DIV_TAX) if cap_pnl > 0 else cap_pnl
                # Обычный счёт с полным сальдированием (щит)
                net_sh = cap_pnl * (1.0 - DIV_TAX)
                h = max(1, (date.fromisoformat(c[xi]["date"]) - date.fromisoformat(c[e_idx]["date"])).days)
            else:
                if param == "ex_close":
                    xi, xp = exi, c[exi]["close"]
                elif param.startswith("ex+"):
                    off = int(param.split("+")[1])
                    xi = min(len(c) - 1, exi + off)
                    xp = c[xi]["close"]
                else:
                    target = ep if param == "be_entry" else c[ci]["close"]
                    lim = min(len(c) - 1, exi + 252)
                    xi, xp = lim, c[lim]["close"]
                    for k in range(exi, lim + 1):
                        if c[k]["open"] >= target:
                            xi, xp = k, c[k]["open"]
                            break
                        if c[k]["high"] >= target:
                            xi, xp = k, target
                            break
                cap_pnl = (xp / ep - 1.0) - RT_COST_TRADER
                div_y = e["dividend"] / ep
                div_net = div_y * (1.0 - DIV_TAX)
                # Упущенная выгода на задержке поступления дивиденда ~15 календарных дней (под ставку RUSFAR нетто)
                div_delay_drag = div_net * ((rusfar / 100.0) * (1.0 - DIV_TAX) * (15.0 / 365.0))
                div_eff = div_net - div_delay_drag

                # ИИС-3: 0% на курсовую прибыль (и 0 щита!), 13% на дивиденды (НЕ возвращается!)
                net_iis = cap_pnl + div_eff
                # Обычный счёт (автономно): 13% на курсовую прибыль если > 0; убыток НЕ снижает налог на дивиденды!
                net_ord = (cap_pnl * (1.0 - DIV_TAX) if cap_pnl > 0 else cap_pnl) + div_eff
                # Обычный счёт с полным сальдированием курсового убытка против другой прибыли того же года:
                net_sh = cap_pnl * (1.0 - DIV_TAX) + div_eff
                h = max(1, (date.fromisoformat(c[xi]["date"]) - date.fromisoformat(c[e_idx]["date"])).days)

            r_iis.append(net_iis)
            r_ord.append(net_ord)
            r_shield.append(net_sh)
            holds.append(h)

        n = len(holds)
        mh = statistics.mean(holds)
        print(
            f"{label:<34s} | {n:3d} | {statistics.mean(r_iis)*100:+8.2f}% | "
            f"{statistics.mean(r_ord)*100:+7.2f}% | {statistics.mean(r_shield)*100:+7.2f}% | "
            f"{mh:4.0f} | {(sum(r_iis)/sum(holds))*36500:+7.1f}% | "
            f"{(sum(r_ord)/sum(holds))*36500:+8.1f}% | {(sum(r_shield)/sum(holds))*36500:+7.1f}%"
        )


def check_yield_bins_and_rusfar(events: list[dict], candles_map: dict[str, list[dict]], benchmarks: dict[str, dict[str, float]]) -> None:
    imoex_dates = sorted(benchmarks["IMOEX"].keys())
    imoex_map = benchmarks["IMOEX"]
    liq = [e for e in events if e["adv20_med_rub"] >= 10e6]

    print("\n=== 3. ДЕТАЛЬНЫЙ СРЕЗ ПО ДИВДОХОДНОСТИ И ОТНОШЕНИЮ К СТАВКЕ RUSFAR (E1_open -> cum-2) ===")
    bins = [
        ("Дивдох 0-3%", lambda e: e["div_yield_at_decl"] < 0.03),
        ("Дивдох 3-5%", lambda e: 0.03 <= e["div_yield_at_decl"] < 0.05),
        ("Дивдох 5-7%", lambda e: 0.05 <= e["div_yield_at_decl"] < 0.07),
        ("Дивдох 7-9%", lambda e: 0.07 <= e["div_yield_at_decl"] < 0.09),
        ("Дивдох 9-12%", lambda e: 0.09 <= e["div_yield_at_decl"] < 0.12),
        ("Дивдох 12-15%", lambda e: 0.12 <= e["div_yield_at_decl"] < 0.15),
        ("Дивдох >= 15%", lambda e: e["div_yield_at_decl"] >= 0.15),
        ("--- По отношению div_yield / RUSFAR ---", None),
        ("div_y / RUSFAR < 0.4", lambda e: e["rusfar_at_decl"] and (e["div_yield_at_decl"]*100 / e["rusfar_at_decl"]) < 0.4),
        ("div_y / RUSFAR 0.4..0.7", lambda e: e["rusfar_at_decl"] and 0.4 <= (e["div_yield_at_decl"]*100 / e["rusfar_at_decl"]) < 0.7),
        ("div_y / RUSFAR 0.7..1.0", lambda e: e["rusfar_at_decl"] and 0.7 <= (e["div_yield_at_decl"]*100 / e["rusfar_at_decl"]) < 1.0),
        ("div_y / RUSFAR >= 1.0", lambda e: e["rusfar_at_decl"] and (e["div_yield_at_decl"]*100 / e["rusfar_at_decl"]) >= 1.0),
        ("--- 2022-2026 отдельно ---", None),
        ("2022-26: Дивдох < 5%", lambda e: e["year"] >= 2022 and e["div_yield_at_decl"] < 0.05),
        ("2022-26: Дивдох 5-8%", lambda e: e["year"] >= 2022 and 0.05 <= e["div_yield_at_decl"] < 0.08),
        ("2022-26: Дивдох 8-12%", lambda e: e["year"] >= 2022 and 0.08 <= e["div_yield_at_decl"] < 0.12),
        ("2022-26: Дивдох >= 12%", lambda e: e["year"] >= 2022 and e["div_yield_at_decl"] >= 0.12),
        ("2022-26: div_y/RUSFAR >= 0.5", lambda e: e["year"] >= 2022 and e["rusfar_at_decl"] and (e["div_yield_at_decl"]*100 / e["rusfar_at_decl"]) >= 0.5),
        ("2022-26: div_y/RUSFAR >= 0.7", lambda e: e["year"] >= 2022 and e["rusfar_at_decl"] and (e["div_yield_at_decl"]*100 / e["rusfar_at_decl"]) >= 0.7),
        ("2022-26: div_y/RUSFAR < 0.5", lambda e: e["year"] >= 2022 and e["rusfar_at_decl"] and (e["div_yield_at_decl"]*100 / e["rusfar_at_decl"]) < 0.5),
    ]
    print(f"{'Группа':<32s} | {'N':>4s} | {'Ср.%':>6s} | {'Мед.%':>6s} | {'WR%':>5s} | {'Альфа%':>6s} | {'t(r)':>5s} | {'t(a)':>5s} | {'Год.%':>7s} | {'PF':>5s}")
    print("-" * 105)
    for name, fn in bins:
        if fn is None:
            print(name)
            continue
        sub = [e for e in liq if fn(e)]
        tr = [
            r for e in sub
            if (r := simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, "E1_open", -2)) is not None
        ]
        s = summarize_trades(tr, name)
        if s["n"] == 0:
            continue
        print(
            f"{name:<32s} | {s['n']:4d} | {s['mean_ret']*100:+5.2f}% | {s['med_ret']*100:+5.2f}% | "
            f"{s['win_rate']*100:4.1f}% | {s['mean_alpha']*100:+5.2f}% | {s['t_stat']:+5.2f} | "
            f"{s['t_stat_alpha']:+5.2f} | {s['cap_ann']*100:+6.1f}% | {min(s['pf'], 99.9):5.2f}"
        )


def check_path_profile(events: list[dict], candles_map: dict[str, list[dict]], benchmarks: dict[str, dict[str, float]]) -> None:
    """Где именно по дням до отсечки формируется преддивидендная альфа?"""
    imoex_dates = sorted(benchmarks["IMOEX"].keys())
    imoex_map = benchmarks["IMOEX"]
    hi = [e for e in events if e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.06 and e["trading_days_decl_to_cum"] >= 20]
    print(f"\n=== 4. ПРОФИЛЬ ДОХОДНОСТИ ПО ДНЯМ ДО ОТСЕЧКИ (ADV>=10M, Див>=6%, окно>=20д, n={len(hi)}) ===")
    print("  Окно до cum_date | Ср.доходн.% | Альфа к IMOEX% | WR%   | Год.%")
    windows = [
        ("decl+1 .. cum-20", "decl1", -20),
        ("cum-20 .. cum-15", -20, -15),
        ("cum-15 .. cum-10", -15, -10),
        ("cum-10 .. cum-5", -10, -5),
        ("cum-5  .. cum-2", -5, -2),
        ("cum-2  .. cum-1", -2, -1),
        ("cum-1  .. cum_close", -1, 0),
        ("cum_close .. ex_close (+div)", 0, 1),
    ]
    for lbl, a, b in windows:
        rets, alphas, days = [], [], []
        for e in hi:
            c = candles_map[e["ticker"]]
            di, ci = e["decl_idx"], e["cum_idx"]
            ia = (di + 1) if a == "decl1" else (ci + a)
            ib = ci + b
            if ia < di + 1 or ib <= ia or ib >= len(c):
                continue
            pa = c[ia]["open"] if a == "decl1" else c[ia]["close"]
            pb = c[ib]["close"]
            if b == 1:
                r = (pb + e["dividend"] * (1.0 - DIV_TAX)) / pa - 1.0
            else:
                r = pb / pa - 1.0
            im_a = nearest_le(imoex_dates, imoex_map, c[ia]["date"])
            im_b = nearest_le(imoex_dates, imoex_map, c[ib]["date"])
            im_r = (im_b / im_a - 1.0) if (im_a and im_b) else 0.0
            h = max(1, (date.fromisoformat(c[ib]["date"]) - date.fromisoformat(c[ia]["date"])).days)
            rets.append(r)
            alphas.append(r - im_r)
            days.append(h)
        if rets:
            wr = sum(1 for r in rets if r > 0) / len(rets) * 100
            ann = sum(rets) / sum(days) * 36500
            print(f"  {lbl:<28s} | {statistics.mean(rets)*100:+10.2f}% | {statistics.mean(alphas)*100:+13.2f}% | {wr:4.1f}% | {ann:+6.1f}%")


def check_is_vs_oos_candidates(events: list[dict], candles_map: dict[str, list[dict]], benchmarks: dict[str, dict[str, float]]) -> None:
    """Сравнение кандидатных стратегий строго на IS (2015-2021) и OOS (2022-2026)."""
    imoex_dates = sorted(benchmarks["IMOEX"].keys())
    imoex_map = benchmarks["IMOEX"]
    print("\n=== 5. WALK-FORWARD ПРОВЕРКА КАНДИДАТОВ: IS (2015-2021) vs OOS (2022-2026) ===")
    candidates = [
        ("C0: Все ликв (ADV>=10M), E1_op->cum", "E1_open", 0, lambda e: e["adv20_med_rub"] >= 10e6),
        ("C1: Див>=6%, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.06),
        ("C2: Див 6-15%, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and 0.06 <= e["div_yield_at_decl"] <= 0.15),
        ("C3: Див>=8%, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08),
        ("C4: Див 8-15%, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and 0.08 <= e["div_yield_at_decl"] <= 0.15),
        ("C5: Див>=6% + Акция>SMA50, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.06 and e["stock_above_sma50"] is True),
        ("C6: Див>=8% + Акция>SMA50, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08 and e["stock_above_sma50"] is True),
        ("C7: Див>=6% + IMOEX>SMA50, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.06 and e["imoex_above_sma50"] is True),
        ("C8: Див>=8% + IMOEX>SMA50, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08 and e["imoex_above_sma50"] is True),
        ("C9: Див 6-15% + Акция>SMA50 + E3_op->cum-2", "E3_open", -2, lambda e: e["adv20_med_rub"] >= 10e6 and 0.06 <= e["div_yield_at_decl"] <= 0.15 and e["stock_above_sma50"] is True),
        ("C10: Див>=6% + ret0>0 + Акц>SMA50, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.06 and e["day0_ret"] > 0 and e["stock_above_sma50"] is True),
        ("C11: div/RUSFAR>=0.6 + Акц>SMA50, E1_cl->cum-2", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["rusfar_at_decl"] and (e["div_yield_at_decl"]*100 / e["rusfar_at_decl"]) >= 0.6 and e["stock_above_sma50"] is True),
        ("C12: Див>=6% + Акц>SMA50, E_pre_20->cum-2", "E_pre_20", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.06 and e["stock_above_sma50"] is True),
        ("C13: Див>=6% + Акц>SMA50 + IMOEX>SMA50", "E1_close", -2, lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.06 and e["stock_above_sma50"] is True and e["imoex_above_sma50"] is True),
    ]
    print(f"{'Кандидат':<46s} | {'IS N':>4s} {'IS ср%':>7s} {'IS a%':>6s} {'IS г%':>6s} | {'OOS N':>5s} {'OOS ср%':>7s} {'OOS a%':>6s} {'OOS г%':>7s} {'OOS WR':>6s}")
    print("-" * 124)
    for name, em, xo, fn in candidates:
        sub_is = [e for e in events if e["year"] <= 2021 and fn(e)]
        sub_oos = [e for e in events if e["year"] >= 2022 and fn(e)]
        tr_is = [r for e in sub_is if (r := simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, em, xo)) is not None]
        tr_oos = [r for e in sub_oos if (r := simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, em, xo)) is not None]
        s_is = summarize_trades(tr_is, "IS")
        s_oos = summarize_trades(tr_oos, "OOS")
        is_str = f"{s_is['n']:4d} {s_is['mean_ret']*100:+6.2f}% {s_is['mean_alpha']*100:+5.2f}% {s_is['cap_ann']*100:+5.1f}%" if s_is["n"] else "   0     n/a    n/a    n/a"
        oos_str = f"{s_oos['n']:5d} {s_oos['mean_ret']*100:+6.2f}% {s_oos['mean_alpha']*100:+5.2f}% {s_oos['cap_ann']*100:+6.1f}% {s_oos['win_rate']*100:5.1f}%" if s_oos["n"] else "    0     n/a    n/a     n/a    n/a"
        print(f"{name:<46s} | {is_str} | {oos_str}")


def main() -> None:
    events_raw = json.loads((DATA_DIR / "verified_events.json").read_text())
    tickers = {e["ticker"] for e in events_raw}
    candles_map = load_candles_map(tickers)
    benchmarks = load_benchmarks()
    events = enrich_events(events_raw, candles_map, benchmarks)

    check_ex_open_limit_down(events, candles_map)
    check_tax_regimes(events, candles_map, benchmarks)
    check_yield_bins_and_rusfar(events, candles_map, benchmarks)
    check_path_profile(events, candles_map, benchmarks)
    check_is_vs_oos_candidates(events, candles_map, benchmarks)


if __name__ == "__main__":
    main()
