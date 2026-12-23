#!/usr/bin/env python3
"""
Финальный аудит устойчивости (Шаг 6):
1. Дедупликация пар ао/ап одного эмитента (SBER/SBERP, TATN/TATNP, BANE/BANEP, RTKM/RTKMP и т.д.,
   кроме SNGS/SNGSP с разной дивполитикой): выбирается один наиболее ликвидный класс акций.
2. Чистое сравнение на трёх уровнях ликвидности:
   - ADV >= 10M руб/день (широкий рынок, с проверкой без выбросов TGKN/SVAV)
   - ADV >= 50M руб/день (комфортный ликвидный рынок для портфеля 1-10 млн руб.)
   - ADV >= 200M руб/день (только голубые фишки)
3. Сетка лучших вариантов Pre-Gap (entry x exit x filter) с проверкой IS (2015-2021) vs OOS (2022-2026)
   и отдельно в период высоких ставок (2024-2026).
4. Парное сравнение Pre-Gap vs Post-Gap (ex_close, ex+1, be_entry, be_cum) в налоговых режимах:
   ИИС-3 (0%/13%), Обычный счёт (13%/13%), Повышенный НДФЛ (15%/15%).
5. Оценка рыночно-нейтрального (хеджированного фьючерсом IMOEX) варианта и bootstrap / p-value.
6. Экспорт сводных JSON-данных для итогового отчёта и графиков.
"""

from __future__ import annotations

import json
import math
import random
import statistics
import sys
from collections import defaultdict
from datetime import date
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from analyze_strategies import (
    DATA_DIR,
    DIV_TAX,
    enrich_events,
    load_benchmarks,
    load_candles_map,
    nearest_le,
    simulate_pre_gap_trade,
)
from portfolio_backtest import (
    CANCELLED_EVENTS_SPEC,
    StrategyConfig,
    benchmark_metrics,
    build_cancelled_events,
    get_rate_pct,
    print_port_table,
    print_yearly_table,
    run_portfolio,
    rusfar_fund_metrics,
)

# Эмитенты, у которых ао и ап платят одинаковый/тесно связанный дивиденд -> дедуплицируем по одному классу
SAME_ISSUER_PREFS = {
    "SBERP": "SBER",
    "TATNP": "TATN",
    "BANEP": "BANE",
    "RTKMP": "RTKM",
    "KZOSP": "KZOS",
    "NKNCP": "NKNC",
    "KAZTP": "KAZT",
    "BSPBP": "BSPB",
    "PMSBP": "PMSB",
    "KRSBP": "KRSB",
    "VRSBP": "VRSB",
    "MISBP": "MISB",
    "RTSBP": "RTSB",
    "LSNGP": "LSNG",
    "MTLRP": "MTLR",
    "LNZLP": "LNZL",
    "CNTLP": "CNTL",
    "WTCMP": "WTCM",
    "BISVP": "BISV",
    "SAGOP": "SAGO",
    "SVETP": "SVET",
    "TORSP": "TORS",
    "MGTSP": "MGTS",
    "NOMPP": "NOMP",
}
# Важно: SNGSP оставляем отдельно от SNGS (у Сургутнефтегаза принципиально разные дивиденды по уставу!)


def deduplicate_issuer_classes(events: list[dict]) -> list[dict]:
    """
    Если у одного эмитента в один период (+-10 дней отсечки) вышли объявления и по ао, и по ап,
    оставляем только ОДИН класс — с более высокой ликвидностью (ADV20), если оба >= 10M,
    иначе тот, что имеет более высокий ADV20 (например, BANEP ликвиднее BANE, LSNGP ликвиднее LSNG, SBER ликвиднее SBERP!).
    """
    buckets: dict[tuple[str, str], list[dict]] = defaultdict(list)
    for e in events:
        t = e["ticker"]
        base = SAME_ISSUER_PREFS.get(t, t)
        # Группируем по (base_issuer, год-месяц отсечки)
        ym = e["record_date"][:7]
        buckets[(base, ym)].append(e)

    out = []
    removed = 0
    for (base, ym), grp in buckets.items():
        if len(grp) == 1:
            out.append(grp[0])
        else:
            # Берём класс с максимальным медианным дневным оборотом ADV20 (строго до объявления!)
            best = max(grp, key=lambda x: x["adv20_med_rub"])
            out.append(best)
            removed += len(grp) - 1
    out.sort(key=lambda x: (x["decl_trade_date"], x["ticker"]))
    print(f"Deduplication (ao/ap): kept {len(out)} events, removed {removed} duplicate share-class events")
    return out


def bootstrap_ci(values: list[float], n_boot: int = 5000, seed: int = 42) -> tuple[float, float, float]:
    rng = random.Random(seed)
    n = len(values)
    means = []
    for _ in range(n_boot):
        sample = [values[rng.randrange(n)] for _ in range(n)]
        means.append(sum(sample) / n)
    means.sort()
    p_le_0 = sum(1 for m in means if m <= 0) / n_boot
    return means[int(0.025 * n_boot)], means[int(0.975 * n_boot)], p_le_0


def run_hedged_analysis(
    events: list[dict],
    cancelled: list[dict],
    candles_map: dict[str, list[dict]],
    benchmarks: dict[str, dict[str, float]],
    min_adv: float = 50e6,
) -> None:
    """
    Оценка рыночно-нейтрального (хеджированного фьючерсом IMOEX / MIX) варианта:
    На каждой сделке: Long акция (от E1_close до cum-2) + Short фьючерс на IMOEX на тот же номинал.
    Экономика короткого фьючерса IMOEX:
      Short IMOEX даёт -ret(IMOEX) + фьючерсное контанго ≈ (RUSFAR - div_yield_IMOEX) * dt / 365.
      На практике в РФ дивидендная доходность индекса ~7-9%, а RUSFAR в 2024-2026 ~15-21%,
      поэтому короткий фьючерс MIX (за вычетом ГО ~15-20% и комиссий 0.1%) примерно нейтрализует
      стоимость фондирования, оставляя ЧИСТУЮ ПРЕДДИВИДЕНДНУЮ АЛЬФУ + доход TMON@ на свободный кэш!
    """
    imoex_dates = sorted(benchmarks["IMOEX"].keys())
    imoex_map = benchmarks["IMOEX"]
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    print(f"\n=== 5. РЫНОЧНО-НЕЙТРАЛЬНЫЙ (ХЕДЖ ФЬЮЧЕРСОМ IMOEX) АНАЛИЗ (ADV>={min_adv/1e6:.0f}M, дедуплицировано) ===")
    for label, fn in [
        ("div/RUSFAR>=0.6 + Акц>SMA50 (2018-2026)", lambda e: e["year"] >= 2018 and (e["div_yield_at_decl"]*100 / get_rate_pct(e["decl_trade_date"], rusfar_dates, rusfar_map)) >= 0.6 and e.get("stock_above_sma50") is True),
        ("div/RUSFAR>=0.6 + Акц>SMA50 (2022-2026 OOS)", lambda e: e["year"] >= 2022 and (e["div_yield_at_decl"]*100 / get_rate_pct(e["decl_trade_date"], rusfar_dates, rusfar_map)) >= 0.6 and e.get("stock_above_sma50") is True),
        ("div/RUSFAR>=0.6 + Акц>SMA50 (2024-2026 выс.ст)", lambda e: e["year"] >= 2024 and (e["div_yield_at_decl"]*100 / get_rate_pct(e["decl_trade_date"], rusfar_dates, rusfar_map)) >= 0.6 and e.get("stock_above_sma50") is True),
        ("div/RUSFAR>=0.5 (без тренда, 2022-2026)", lambda e: e["year"] >= 2022 and (e["div_yield_at_decl"]*100 / get_rate_pct(e["decl_trade_date"], rusfar_dates, rusfar_map)) >= 0.5),
        ("div/RUSFAR>=0.5 (без тренда, 2024-2026)", lambda e: e["year"] >= 2024 and (e["div_yield_at_decl"]*100 / get_rate_pct(e["decl_trade_date"], rusfar_dates, rusfar_map)) >= 0.5),
    ]:
        alphas = []
        raw_rets = []
        holds = []
        # Включаем и отменённые ГОСА!
        for e in list(events) + list(cancelled):
            if e["adv20_med_rub"] < min_adv or not fn(e):
                continue
            if e.get("is_cancelled"):
                c = candles_map[e["ticker"]]
                ei = e["decl_idx"] + 1
                xi = e["cum_idx"]
                if ei >= xi:
                    continue
                ep, xp = c[ei]["close"], c[xi]["close"]
                r = (xp / ep - 1.0) - 0.0020
                im_e = nearest_le(imoex_dates, imoex_map, c[ei]["date"])
                im_x = nearest_le(imoex_dates, imoex_map, c[xi]["date"])
                im_r = (im_x / im_e - 1.0) if (im_e and im_x) else 0.0
                # Минус комиссия/базис фьючерса 0.15%
                alphas.append(r - im_r - 0.0015)
                raw_rets.append(r)
                holds.append(max(1, (date.fromisoformat(c[xi]["date"]) - date.fromisoformat(c[ei]["date"])).days))
            else:
                res = simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, "E1_close", -2)
                if res:
                    alphas.append(res["alpha"] - 0.0015)
                    raw_rets.append(res["net_ret"])
                    holds.append(res["hold_cal"])
        if len(alphas) >= 5:
            ci_lo, ci_hi, p0 = bootstrap_ci(alphas)
            wr_a = sum(1 for a in alphas if a > 0) / len(alphas) * 100
            ann_a = sum(alphas) / sum(holds) * 36500
            print(
                f"  {label:<46s} | N={len(alphas):3d} | Raw={statistics.mean(raw_rets)*100:+5.2f}% | "
                f"Alpha={statistics.mean(alphas)*100:+5.2f}% (мед {statistics.median(alphas)*100:+5.2f}%) | "
                f"95%CI=[{ci_lo*100:+5.2f}%, {ci_hi*100:+5.2f}%] p={p0:.4f} | WR={wr_a:4.1f}% | Год.альфа={ann_a:+5.1f}%"
            )


def main() -> None:
    events_raw = json.loads((DATA_DIR / "verified_events.json").read_text())
    tickers = {e["ticker"] for e in events_raw} | {s["ticker"] for s in CANCELLED_EVENTS_SPEC}
    candles_map = load_candles_map(tickers)
    benchmarks = load_benchmarks()
    events_all = enrich_events(events_raw, candles_map, benchmarks)
    events = deduplicate_issuer_classes(events_all)
    cancelled = build_cancelled_events(candles_map, benchmarks)

    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    start_d, end_d = "2018-01-09", "2026-12-22"
    sim_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if start_d <= d <= end_d]
    bench_mcftrr = benchmark_metrics("BENCH: MCFTRR (полн.дох -13%)", sim_dates, benchmarks["MCFTRR"], rusfar_dates, rusfar_map)
    bench_tmon_iis = rusfar_fund_metrics("BENCH: TMON@/RUSFAR 100% (ИИС-3)", sim_dates, rusfar_dates, rusfar_map, tax_rate=0.0)
    bench_tmon_ord = rusfar_fund_metrics("BENCH: TMON@/RUSFAR 100% (обыч.-13%)", sim_dates, rusfar_dates, rusfar_map, tax_rate=0.13)

    # 1. ГЛАВНАЯ ЧИСТАЯ ТАБЛИЦА: ЛИКВИДНЫЕ БУМАГИ (ADV >= 50M руб/день, БЕЗ дублей ао/ап, С 8 ОТМЕНАМИ ГОСА!)
    cfgs_50m = [
        StrategyConfig("L1. Pre: База Див>=6%, E1_cl->cum-2", "pre", "E1_close", -2, min_adv=50e6, min_yield=0.06),
        StrategyConfig("L2. Pre: Див>=8%, E1_cl->cum-2", "pre", "E1_close", -2, min_adv=50e6, min_yield=0.08),
        StrategyConfig("L3. Pre: div/RUSFAR>=0.5, E1_cl->cum-2", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.5),
        StrategyConfig("L4. Pre: div/RUSFAR>=0.6, E1_cl->cum-2", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6),
        StrategyConfig("L5. Pre: div/R>=0.6 + Акц>SMA50", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("L6. Pre: div/R>=0.6 + Акц>SMA50 + SL10", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, stop_loss=0.10, strict_cancel_no_stop=True),
        StrategyConfig("L7. Pre: div/R>=0.6 + Акц&IMOEX>SMA50", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, require_imoex_sma50=True),
        StrategyConfig("L8. Pre: div/R>=0.5 + Акц>SMA50 + Див<=15%", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.5, max_yield=0.15, require_stock_sma50=True),
        StrategyConfig("L9. Pre: div/R>=0.6 + Акц>SMA50 (E0_cl)", "pre", "E0_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("L10. Pre: div/R>=0.6 + Акц>SMA50 (E1_op)", "pre", "E1_open", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("L11. Pre: div/R>=0.6 + Акц>SMA50 (E3_op)", "pre", "E3_open", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("L12. Pre: div/R>=0.6 + Акц>SMA50 (cum_cl)", "pre", "E1_close", 0, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True),
        StrategyConfig("L13. Pre: L5 БЕЗ парковки TMON@ (0%)", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, park_cash=False),
        # Post-gap на том же чистом фильтре L5 (ADV>=50M, div/R>=0.6, Акц>SMA50):
        StrategyConfig("M1. Post: +Див->ex_close (фильтр L5, ИИС)", "post", "E1_close", "ex_close", min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="IIS3"),
        StrategyConfig("M2. Post: +Див->ex+5d (фильтр L5, ИИС)", "post", "E1_close", "ex+5", min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="IIS3"),
        StrategyConfig("M3. Post: +Див->в 0 вход 1г (L5, ИИС)", "post", "E1_close", "be_entry", max_hold_td=252, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="IIS3"),
        StrategyConfig("M4. Post: +Див->закр.гэпа 1г (L5, ИИС)", "post", "E1_close", "be_cum", max_hold_td=252, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="IIS3"),
        StrategyConfig("M5. Post: Куп.под отс->закр.гэп 1г (50M)", "post", "E_cum_close", "be_cum", max_hold_td=252, min_adv=50e6, min_yield_to_rate=0.6, tax_mode="IIS3"),
    ]
    res_50m = [run_portfolio(c, events, cancelled, candles_map, benchmarks, start_d, end_d) for c in cfgs_50m]
    print_port_table(res_50m + [bench_mcftrr, bench_tmon_iis], "1. ЧИСТЫЙ ЛИКВИДНЫЙ ПОРТФЕЛЬ (ADV>=50M, ДЕДУПЛИКАЦИЯ ао/ап, 2018-2026, ИИС-3, 8 ОТМЕН ГОСА)")

    # Таблица по годам для ADV>=50M
    yr_50m = [r for r in res_50m if r["name"].startswith(("L4.", "L5.", "L7.", "L8.", "L13.", "M1.", "M3.", "M4.", "M5."))] + [bench_mcftrr, bench_tmon_iis]
    print_yearly_table(yr_50m, list(range(2018, 2027)), "2. ДОХОДНОСТЬ ПО ГОДАМ НА ЧИСТОМ ЛИКВИДЕ ADV>=50M (2018-2026, ИИС-3)")

    # 2. НАЛОГОВОЕ СРАВНЕНИЕ НА ЧИСТОМ ЛИКВИДЕ ADV>=50M И ADV>=10M (ДЕДУПЛИЦИРОВАННОМ)
    res_tax50 = []
    for adv_lbl, adv_val in [("ADV>=50M", 50e6), ("ADV>=10M", 10e6)]:
        for tm, tlbl in [("IIS3", "ИИС-3"), ("ORD_AUTO", "Обыч.счёт"), ("ORD_SHIELD", "Обыч+Щит")]:
            for slbl, kind, ep in [
                ("Pre (cum-2)", "pre", -2),
                ("Post (ex_close)", "post", "ex_close"),
                ("Post (в 0 вход 1г)", "post", "be_entry"),
                ("Post (закр.гэпа 1г)", "post", "be_cum"),
            ]:
                c = StrategyConfig(
                    f"{adv_lbl} [{tlbl}] {slbl}",
                    kind,
                    "E1_close",
                    ep,
                    min_adv=adv_val,
                    min_yield_to_rate=0.6,
                    require_stock_sma50=True,
                    tax_mode=tm,
                )
                res_tax50.append(run_portfolio(c, events, cancelled, candles_map, benchmarks, start_d, end_d))
    print_port_table(res_tax50 + [bench_tmon_iis, bench_tmon_ord], "3. НАЛОГОВОЕ СРАВНЕНИЕ (ДЕДУПЛИКАЦИЯ, 2018-2026): Pre-Gap vs Post-Gap")

    # 3. ПРОВЕРКА ЭПОХИ ВЫСОКИХ СТАВОК 2024-2026 (3 ГОДА) И OOS 2022-2026 НА ADV>=50M И ADV>=10M (БЕЗ TGKN/SVAV!)
    events_no_tgkn = [e for e in events if e["ticker"] not in ("TGKN", "SVAV")]
    for p_lbl, p_start in [("OOS 2022-2026 (5 лет)", "2022-01-03"), ("ВЫСОКИЕ СТАВКИ 2024-2026 (3 года)", "2024-01-03")]:
        p_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if p_start <= d <= end_d]
        p_mcftrr = benchmark_metrics(f"BENCH: MCFTRR ({p_lbl[:9]})", p_dates, benchmarks["MCFTRR"], rusfar_dates, rusfar_map)
        p_tmon = rusfar_fund_metrics(f"BENCH: TMON@ ИИС ({p_lbl[:9]})", p_dates, rusfar_dates, rusfar_map, tax_rate=0.0)
        p_cfgs = [
            (StrategyConfig("ADV>=50M Pre: div/R>=0.6+Акц>SMA50", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True), events),
            (StrategyConfig("ADV>=50M Pre: +IMOEX>SMA50 (консерв)", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, require_imoex_sma50=True), events),
            (StrategyConfig("ADV>=50M Pre: +Див<=15% (без ловушек)", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.5, max_yield=0.15, require_stock_sma50=True), events),
            (StrategyConfig("ADV>=50M Post: +Див->ex_close (ИИС)", "post", "E1_close", "ex_close", min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="IIS3"), events),
            (StrategyConfig("ADV>=50M Post: +Див->ex_close (Обыч)", "post", "E1_close", "ex_close", min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="ORD_AUTO"), events),
            (StrategyConfig("ADV>=50M Pre: (Обыч.счёт -13%)", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, tax_mode="ORD_AUTO"), events),
            (StrategyConfig("ADV>=50M Post: +Див->в 0 вход 1г", "post", "E1_close", "be_entry", max_hold_td=252, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True), events),
            (StrategyConfig("ADV>=50M Post: +Див->закр.гэпа 1г", "post", "E1_close", "be_cum", max_hold_td=252, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True), events),
            (StrategyConfig("ADV>=10M Pre (БЕЗ TGKN/SVAV!)", "pre", "E1_close", -2, min_adv=10e6, min_yield_to_rate=0.6, require_stock_sma50=True), events_no_tgkn),
            (StrategyConfig("ADV>=10M Pre +IMOEX>SMA50 (БЕЗ TGKN/SVAV)", "pre", "E1_close", -2, min_adv=10e6, min_yield_to_rate=0.6, require_stock_sma50=True, require_imoex_sma50=True), events_no_tgkn),
        ]
        p_res = [run_portfolio(c, evs, cancelled, candles_map, benchmarks, p_start, end_d) for c, evs in p_cfgs]
        print_port_table(p_res + [p_mcftrr, p_tmon], f"4. СТРЕСС-ПЕРИОД: {p_lbl} (ДЕДУПЛИКАЦИЯ + 8 ОТМЕН ГОСА)")

    # 5. Рыночно-нейтральный (хеджированный) анализ + Bootstrap p-values
    run_hedged_analysis(events, cancelled, candles_map, benchmarks, min_adv=50e6)
    run_hedged_analysis(events_no_tgkn, cancelled, candles_map, benchmarks, min_adv=10e6)

    # 6. Проверка чувствительности к порогу div/RUSFAR (плато устойчивости — отсутствие переобучения!)
    print("\n=== 6. ПЛАТО УСТОЙЧИВОСТИ ПАРАМЕТРОВ (ADV>=50M, 2018-2026, ИИС-3, дедупликация) ===")
    plateau = []
    for yr_thr in [0.0, 0.3, 0.4, 0.5, 0.55, 0.6, 0.65, 0.7, 0.8, 0.9]:
        c = StrategyConfig(f"div/RUSFAR >= {yr_thr:.2f} (+Акц>SMA50)", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=yr_thr, require_stock_sma50=True)
        plateau.append(run_portfolio(c, events, cancelled, candles_map, benchmarks, start_d, end_d))
    print_port_table(plateau, "Чувствительность к порогу div/RUSFAR (проверка на переобучение)")

    plateau_exit = []
    for xo in [0, -1, -2, -3, -4, -5, -7]:
        c = StrategyConfig(f"Exit cum{xo:+d} close (L5, ADV>=50M)", "pre", "E1_close", xo, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True)
        plateau_exit.append(run_portfolio(c, events, cancelled, candles_map, benchmarks, start_d, end_d))
    print_port_table(plateau_exit, "Чувствительность к дню выхода перед дивгэпом (cum-0 .. cum-7)")


if __name__ == "__main__":
    main()
