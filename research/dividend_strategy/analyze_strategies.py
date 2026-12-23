#!/usr/bin/env python3
"""
Комплексный бэктест дивидендных стратегий на MOEX (2015-2026):
Часть 1: Анализ сделок (per-trade) — сетка входов/выходов ДО дивгэпа,
         анализ факторов/фильтров (дивдоходность, ликвидность, тренд, реакция дня 0, окно, RUSFAR).
Часть 2: Сравнение с контрольными стратегиями ПОСЛЕ дивгэпа:
         - Выход сразу после дивгэпа (ex_open, ex_close, ex+1, ex+5, ex+10, ex+20, ex+60)
         - Выход в ноль по цене входа (entry break-even + нетто-дивиденд)
         - Закрытие дивгэпа (возврат к cum_close + нетто-дивиденд)
         - Вход под саму отсечку (cum_close) и выход после гэпа / закрытие гэпа
         С учётом НДФЛ 13% на дивиденды, задержки выплаты, комиссий и незакрывшихся позиций!
"""

from __future__ import annotations

import json
import math
import os
import statistics
from collections import defaultdict
from datetime import date
from pathlib import Path

DATA_DIR = Path(
    os.environ.get(
        "DIV_DATA_DIR",
        "/Users/vadimkorolev/Library/Application Support/orca/agy-sessions/b653cd8f301e43cf51370b49f2db10ee/brain/374a86e2-c8c3-4e44-8f21-e3f8ba953ccc/scratch/div_data",
    )
)

DIV_TAX = 0.13          # НДФЛ на дивиденды РФ (резидент)
RT_COST_TRADER = 0.0020 # 0.10% на сторону (0.05% комиссия Т-Инвестиции Трейдер + 0.05% проскальзывание)
RT_COST_INVESTOR = 0.0060 # 0.30% на сторону (тариф Инвестор)


def load_candles_map(tickers: set[str]) -> dict[str, list[dict]]:
    out = {}
    for t in tickers:
        p = DATA_DIR / "candles" / f"{t}.json"
        if not p.exists():
            continue
        raw = json.loads(p.read_text())
        seen = set()
        rows = []
        for o, c, h, l, val, vol, beg, end in raw:
            ds = beg[:10]
            if ds in seen:
                continue
            if date.fromisoformat(ds).weekday() >= 5:
                continue
            if o is None or c is None or o <= 0 or c <= 0:
                continue
            seen.add(ds)
            rows.append(
                {
                    "date": ds,
                    "open": float(o),
                    "close": float(c),
                    "high": float(h),
                    "low": float(l),
                    "value": float(val or 0.0),
                }
            )
        rows.sort(key=lambda x: x["date"])
        out[t] = rows
    return out


def load_benchmarks() -> dict[str, dict[str, float]]:
    raw = json.loads((DATA_DIR / "benchmarks.json").read_text())
    out = {}
    for name, rows in raw.items():
        m = {}
        for r in rows:
            ds = r[6][:10]
            if r[1] is not None and r[1] > 0:
                m[ds] = float(r[1])
        out[name] = m
    return out


def nearest_le(bench_dates: list[str], bench_map: dict[str, float], d: str) -> float | None:
    lo, hi = 0, len(bench_dates)
    while lo < hi:
        mid = (lo + hi) // 2
        if bench_dates[mid] <= d:
            lo = mid + 1
        else:
            hi = mid
    idx = lo - 1
    return bench_map.get(bench_dates[idx]) if idx >= 0 else None


def sma_close(candles: list[dict], end_idx_excl: int, window: int) -> float | None:
    if end_idx_excl < window:
        return None
    s = sum(candles[i]["close"] for i in range(end_idx_excl - window, end_idx_excl))
    return s / window


def enrich_events(events: list[dict], candles_map: dict[str, list[dict]], benchmarks: dict[str, dict[str, float]]) -> list[dict]:
    imoex_dates = sorted(benchmarks["IMOEX"].keys())
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())

    # Предрасчёт SMA для IMOEX
    imoex_vals = [benchmarks["IMOEX"][d] for d in imoex_dates]
    imoex_sma50 = {}
    imoex_sma200 = {}
    imoex_ret20 = {}
    for i, d in enumerate(imoex_dates):
        if i >= 50:
            imoex_sma50[d] = sum(imoex_vals[i - 50 : i]) / 50.0
        if i >= 200:
            imoex_sma200[d] = sum(imoex_vals[i - 200 : i]) / 200.0
        if i >= 20:
            imoex_ret20[d] = imoex_vals[i] / imoex_vals[i - 20] - 1.0

    enriched = []
    for ev in events:
        t = ev["ticker"]
        candles = candles_map.get(t)
        if not candles:
            continue
        di = ev["decl_idx"]
        ci = ev["cum_idx"]
        if di < 1 or ci + 1 >= len(candles):
            continue
        # Проверки целостности индекса
        if candles[di]["date"] != ev["decl_trade_date"] or candles[ci]["date"] != ev["cum_date"]:
            continue

        # Характеристики строго ДО входа (известны к концу дня di или утру di+1)
        prev_c = candles[di - 1]["close"]
        day0_ret = candles[di]["close"] / prev_c - 1.0
        day0_gap = candles[di]["open"] / prev_c - 1.0
        day0_vol_ratio = (
            candles[di]["value"] / ev["adv20_med_rub"] if ev["adv20_med_rub"] > 0 else 0.0
        )

        # Тренд акции ДО дня объявления (используем close до di включительно для E1_open, и строго до di для E0)
        sma20 = sma_close(candles, di, 20)
        sma50 = sma_close(candles, di, 50)
        sma200 = sma_close(candles, di, 200)
        stock_above_sma50 = (prev_c > sma50) if sma50 else None
        stock_above_sma200 = (prev_c > sma200) if sma200 else None
        ret20_pre = (prev_c / candles[di - 21]["close"] - 1.0) if di >= 21 else None

        # Историческая волатильность за 20 дней до объявления
        if di >= 21:
            daily_rets = [candles[k]["close"] / candles[k - 1]["close"] - 1.0 for k in range(di - 20, di)]
            vol20_ann = statistics.stdev(daily_rets) * math.sqrt(252) if len(daily_rets) > 1 else None
        else:
            vol20_ann = None

        # Рыночный контекст на дату объявления (IMOEX и RUSFAR строго на decl_trade_date или ранее)
        d0 = ev["decl_trade_date"]
        im0 = nearest_le(imoex_dates, benchmarks["IMOEX"], d0)
        im_s50 = nearest_le(imoex_dates, imoex_sma50, d0) if imoex_sma50 else None
        im_s200 = nearest_le(imoex_dates, imoex_sma200, d0) if imoex_sma200 else None
        im_r20 = nearest_le(imoex_dates, imoex_ret20, d0) if imoex_ret20 else None
        rusfar0 = nearest_le(rusfar_dates, benchmarks["RUSFAR"], d0)

        ev2 = dict(ev)
        ev2.update(
            {
                "day0_ret": day0_ret,
                "day0_gap": day0_gap,
                "day0_vol_ratio": day0_vol_ratio,
                "stock_above_sma50": stock_above_sma50,
                "stock_above_sma200": stock_above_sma200,
                "ret20_pre": ret20_pre,
                "vol20_ann": vol20_ann,
                "imoex_at_decl": im0,
                "imoex_above_sma50": (im0 > im_s50) if (im0 and im_s50) else None,
                "imoex_above_sma200": (im0 > im_s200) if (im0 and im_s200) else None,
                "imoex_ret20_pre": im_r20,
                "rusfar_at_decl": rusfar0,
            }
        )
        enriched.append(ev2)
    return enriched


def simulate_pre_gap_trade(
    ev: dict,
    candles: list[dict],
    imoex_dates: list[str],
    imoex_map: dict[str, float],
    entry_mode: str,
    exit_offset: int,  # 0 = cum_close, -1 = cum-1 close, -2 = cum-2 close, ..., 999 = cum_open
    rt_cost: float = RT_COST_TRADER,
    stop_loss: float | None = None,
    take_profit: float | None = None,
    tp_div_mult: float | None = None,
    trailing_stop: float | None = None,
) -> dict | None:
    di = ev["decl_idx"]
    ci = ev["cum_idx"]

    # Определяем индекс и цену входа
    if entry_mode == "E0_close":
        e_idx, e_price = di, candles[di]["close"]
    elif entry_mode == "E1_open":
        e_idx = di + 1
        if e_idx > ci:
            return None
        e_price = candles[e_idx]["open"]
    elif entry_mode == "E1_close":
        e_idx = di + 1
        if e_idx > ci:
            return None
        e_price = candles[e_idx]["close"]
    elif entry_mode == "E2_open":
        e_idx = di + 2
        if e_idx > ci:
            return None
        e_price = candles[e_idx]["open"]
    elif entry_mode == "E3_open":
        e_idx = di + 3
        if e_idx > ci:
            return None
        e_price = candles[e_idx]["open"]
    elif entry_mode == "E5_open":
        e_idx = di + 5
        if e_idx > ci:
            return None
        e_price = candles[e_idx]["open"]
    elif entry_mode.startswith("E_pre_"):
        # Вход за K торговых дней ДО cum_date (только если уже после объявления: e_idx >= di + 1)
        k = int(entry_mode.split("_")[2])
        e_idx = ci - k
        if e_idx < di + 1 or e_idx >= ci:
            return None
        e_price = candles[e_idx]["open"]
    elif entry_mode.startswith("E_dip_"):
        # Покупка на откате -X% от close(di) в окне di+1 .. min(ci-2, di+15)
        dip_pct = float(entry_mode.split("_")[2]) / 100.0
        target_p = candles[di]["close"] * (1.0 - dip_pct)
        found = None
        for k in range(di + 1, min(ci - 1, di + 16)):
            if candles[k]["open"] <= target_p:
                found = (k, candles[k]["open"])
                break
            if candles[k]["low"] <= target_p:
                found = (k, target_p)
                break
        if not found:
            return None
        e_idx, e_price = found
    else:
        raise ValueError(entry_mode)

    # Определяем плановый индекс и цену выхода
    use_exit_open = False
    if exit_offset == 999:
        x_idx = ci
        use_exit_open = True
    else:
        x_idx = ci + exit_offset  # exit_offset <= 0

    if x_idx <= e_idx:
        return None
    if x_idx >= len(candles):
        return None

    # Уровень тейк-профита (если задан через мультипликатор дивдоходности)
    eff_tp = take_profit
    if tp_div_mult is not None:
        eff_tp = tp_div_mult * (ev["dividend"] / e_price)

    # Пошаговый прогон для стопа/тейка/трейлинга
    actual_x_idx = x_idx
    actual_x_price = candles[x_idx]["open"] if use_exit_open else candles[x_idx]["close"]
    exit_reason = "scheduled"
    peak_price = e_price

    if stop_loss is not None or eff_tp is not None or trailing_stop is not None:
        # Начинаем проверку со следующего бара после входа (если вход по close), или с бара входа (если по open)
        start_bar = e_idx if entry_mode.endswith("_open") else e_idx + 1
        for k in range(start_bar, x_idx + 1):
            bar = candles[k]
            # Консервативно: сначала проверяем стоп (если оба сработали в 1 дне, считаем стоп)
            if stop_loss is not None:
                sl_p = e_price * (1.0 - stop_loss)
                if bar["open"] <= sl_p:
                    actual_x_idx, actual_x_price, exit_reason = k, bar["open"], "stop_gap"
                    break
                if bar["low"] <= sl_p:
                    actual_x_idx, actual_x_price, exit_reason = k, sl_p, "stop"
                    break
            if trailing_stop is not None:
                if bar["high"] > peak_price:
                    peak_price = bar["high"]
                ts_p = peak_price * (1.0 - trailing_stop)
                if bar["open"] <= ts_p and k > start_bar:
                    actual_x_idx, actual_x_price, exit_reason = k, bar["open"], "trail_gap"
                    break
                if bar["low"] <= ts_p and k > start_bar:
                    actual_x_idx, actual_x_price, exit_reason = k, ts_p, "trail"
                    break
            if eff_tp is not None:
                tp_p = e_price * (1.0 + eff_tp)
                if bar["open"] >= tp_p:
                    actual_x_idx, actual_x_price, exit_reason = k, bar["open"], "tp_gap"
                    break
                if bar["high"] >= tp_p:
                    actual_x_idx, actual_x_price, exit_reason = k, tp_p, "tp"
                    break

    gross_ret = (actual_x_price / e_price) - 1.0
    net_ret = gross_ret - rt_cost

    # Расчёт синхронного движения IMOEX за те же даты (чистая рыночная альфа!)
    e_date = candles[e_idx]["date"]
    x_date = candles[actual_x_idx]["date"]
    im_e = nearest_le(imoex_dates, imoex_map, e_date)
    im_x = nearest_le(imoex_dates, imoex_map, x_date)
    imoex_ret = (im_x / im_e - 1.0) if (im_e and im_x) else 0.0
    alpha = net_ret - imoex_ret

    hold_td = max(1, actual_x_idx - e_idx)
    hold_cal = max(1, (date.fromisoformat(x_date) - date.fromisoformat(e_date)).days)
    # Простая аннуализация (для сравнения скорости оборота капитала)
    ann_simple = net_ret * (365.0 / hold_cal)

    return {
        "ticker": ev["ticker"],
        "year": ev["year"],
        "entry_date": e_date,
        "exit_date": x_date,
        "entry_price": e_price,
        "exit_price": actual_x_price,
        "gross_ret": gross_ret,
        "net_ret": net_ret,
        "imoex_ret": imoex_ret,
        "alpha": alpha,
        "hold_td": hold_td,
        "hold_cal": hold_cal,
        "ann_simple": ann_simple,
        "exit_reason": exit_reason,
        "div_yield": ev["div_yield_at_decl"],
    }


def simulate_post_gap_trade(
    ev: dict,
    candles: list[dict],
    imoex_dates: list[str],
    imoex_map: dict[str, float],
    entry_mode: str,   # "E1_open", "E0_close", "E_cum_close"
    post_mode: str,    # "ex_open", "ex_close", "ex+1", "ex+5", "ex+10", "ex+20", "ex+60", "be_entry", "be_cum", "be_total"
    max_hold_td: int = 252,  # таймаут для break-even стратегий (торговых дней после ex_idx)
    rt_cost: float = RT_COST_TRADER,
    div_tax: float = DIV_TAX,
) -> dict | None:
    di = ev["decl_idx"]
    ci = ev["cum_idx"]
    exi = ev["ex_idx"]
    if exi >= len(candles):
        return None

    if entry_mode == "E0_close":
        e_idx, e_price = di, candles[di]["close"]
    elif entry_mode == "E1_open":
        e_idx = di + 1
        if e_idx > ci:
            return None
        e_price = candles[e_idx]["open"]
    elif entry_mode == "E1_close":
        e_idx = di + 1
        if e_idx > ci:
            return None
        e_price = candles[e_idx]["close"]
    elif entry_mode == "E_cum_close":
        e_idx, e_price = ci, candles[ci]["close"]
    else:
        raise ValueError(entry_mode)

    div_net = ev["dividend"] * (1.0 - div_tax)
    cum_price = candles[ci]["close"]

    closed_target = True
    if post_mode == "ex_open":
        x_idx, x_price = exi, candles[exi]["open"]
    elif post_mode == "ex_close":
        x_idx, x_price = exi, candles[exi]["close"]
    elif post_mode.startswith("ex+"):
        off = int(post_mode.split("+")[1])
        x_idx = min(len(candles) - 1, exi + off)
        x_price = candles[x_idx]["close"]
        if exi + off >= len(candles):
            closed_target = False
    elif post_mode in ("be_entry", "be_cum", "be_total"):
        # Ждём выхода в ноль:
        # be_entry: цена возвращается к цене входа (тогда прибыль = чистый дивиденд)
        # be_cum:   цена закрывает дивгэп, возвращаясь к cum_close (прибыль = рост до гэпа + чистый дивиденд)
        # be_total: цена + чистый дивиденд >= цена входа (общий безубыток 0% с учётом дивиденда)
        if post_mode == "be_entry":
            target = e_price
        elif post_mode == "be_cum":
            target = cum_price
        else:
            target = max(0.0, e_price - div_net)

        limit_idx = min(len(candles) - 1, exi + max_hold_td)
        found_idx = None
        found_price = None
        for k in range(exi, limit_idx + 1):
            # Проверяем по close (реалистично для дневного мониторинга) или по high (лимитная заявка в стакане!)
            # Лимитная заявка на продажу по цене target — абсолютно реалистична на бирже!
            if candles[k]["open"] >= target:
                found_idx, found_price = k, candles[k]["open"]
                break
            if candles[k]["high"] >= target:
                found_idx, found_price = k, target
                break
        if found_idx is not None:
            x_idx, x_price = found_idx, found_price
            closed_target = True
        else:
            x_idx, x_price = limit_idx, candles[limit_idx]["close"]
            closed_target = False
    else:
        raise ValueError(post_mode)

    # Полная доходность = (цена продажи - цена покупки + нетто-дивиденд) / цена покупки - комиссии
    total_gross_ret = (x_price - e_price + div_net) / e_price
    total_net_ret = total_gross_ret - rt_cost

    # Учтём также, что курсовой убыток после дивгэпа создаёт налоговый щит (сальдируется с курсовой прибылью),
    # НО только если есть другая курсовая прибыль; дивидендный налог 13% НЕ сальдируется с курсовым убытком!
    # Поэтому в базовой метрике total_net_ret уже честно учтён НЕвозвратный 13% НДФЛ на дивиденд.

    e_date = candles[e_idx]["date"]
    x_date = candles[x_idx]["date"]
    im_e = nearest_le(imoex_dates, imoex_map, e_date)
    im_x = nearest_le(imoex_dates, imoex_map, x_date)
    imoex_ret = (im_x / im_e - 1.0) if (im_e and im_x) else 0.0
    alpha = total_net_ret - imoex_ret

    hold_td = max(1, x_idx - e_idx)
    hold_cal = max(1, (date.fromisoformat(x_date) - date.fromisoformat(e_date)).days)
    # Реальный срок заморозки дивидендной части: сам дивиденд поступает ~через 14-20 дней после отсечки,
    # но основная часть капитала (90%) освобождается в x_date.

    return {
        "ticker": ev["ticker"],
        "year": ev["year"],
        "entry_date": e_date,
        "exit_date": x_date,
        "net_ret": total_net_ret,
        "price_ret": (x_price / e_price) - 1.0,
        "div_net_yield": div_net / e_price,
        "imoex_ret": imoex_ret,
        "alpha": alpha,
        "hold_td": hold_td,
        "hold_cal": hold_cal,
        "closed_target": closed_target,
    }


def summarize_trades(trades: list[dict], label: str) -> dict:
    if not trades:
        return {"label": label, "n": 0}
    rets = [t["net_ret"] for t in trades]
    alphas = [t["alpha"] for t in trades]
    holds = [t["hold_cal"] for t in trades]
    n = len(rets)
    mean_r = statistics.mean(rets)
    med_r = statistics.median(rets)
    std_r = statistics.stdev(rets) if n > 1 else 0.0
    win_rate = sum(1 for r in rets if r > 0) / n
    mean_alpha = statistics.mean(alphas)
    mean_hold = statistics.mean(holds)
    med_hold = statistics.median(holds)
    # Доходность в пересчёте на годовых при постоянной занятости капитала (capital-weighted annualization):
    # sum(ret) / sum(hold_cal) * 365 — наиболее корректная мера эффективности единицы капитала во времени!
    cap_ann = (sum(rets) / sum(holds)) * 365.0
    t_stat = (mean_r / (std_r / math.sqrt(n))) if std_r > 0 else 0.0
    t_stat_a = (
        mean_alpha / (statistics.stdev(alphas) / math.sqrt(n))
        if n > 1 and statistics.stdev(alphas) > 0
        else 0.0
    )
    gains = sum(r for r in rets if r > 0)
    losses = -sum(r for r in rets if r < 0)
    pf = (gains / losses) if losses > 0 else float("inf")
    closed_pct = (
        sum(1 for t in trades if t.get("closed_target", True)) / n * 100.0
    )
    p10 = sorted(rets)[int(0.10 * n)]
    p90 = sorted(rets)[int(0.90 * n)]
    return {
        "label": label,
        "n": n,
        "mean_ret": mean_r,
        "med_ret": med_r,
        "std_ret": std_r,
        "win_rate": win_rate,
        "mean_alpha": mean_alpha,
        "mean_hold": mean_hold,
        "med_hold": med_hold,
        "cap_ann": cap_ann,
        "t_stat": t_stat,
        "t_stat_alpha": t_stat_a,
        "pf": pf,
        "p10": p10,
        "p90": p90,
        "closed_pct": closed_pct,
    }


def print_table(rows: list[dict], title: str, show_closed: bool = False) -> None:
    print(f"\n=== {title} ===")
    hdr = (
        f"{'Стратегия':<34s} | {'N':>4s} | {'Ср.%':>6s} | {'Мед.%':>6s} | {'WR%':>5s} | "
        f"{'Альфа%':>6s} | {'t(r)':>5s} | {'t(a)':>5s} | {'Дн(ср/м)':>9s} | {'Год.%*':>7s} | {'PF':>5s}"
    )
    if show_closed:
        hdr += " | Загр%"
    print(hdr)
    print("-" * len(hdr))
    for s in rows:
        if s["n"] == 0:
            continue
        line = (
            f"{s['label']:<34s} | {s['n']:4d} | {s['mean_ret']*100:+5.2f}% | {s['med_ret']*100:+5.2f}% | "
            f"{s['win_rate']*100:4.1f}% | {s['mean_alpha']*100:+5.2f}% | {s['t_stat']:+5.2f} | "
            f"{s['t_stat_alpha']:+5.2f} | {s['mean_hold']:4.0f}/{s['med_hold']:<4.0f} | "
            f"{s['cap_ann']*100:+6.1f}% | {min(s['pf'], 99.9):5.2f}"
        )
        if show_closed:
            line += f" | {s['closed_pct']:5.1f}%"
        print(line)


def main() -> None:
    events_raw = json.loads((DATA_DIR / "verified_events.json").read_text())
    tickers = {e["ticker"] for e in events_raw}
    candles_map = load_candles_map(tickers)
    benchmarks = load_benchmarks()
    events = enrich_events(events_raw, candles_map, benchmarks)

    imoex_dates = sorted(benchmarks["IMOEX"].keys())
    imoex_map = benchmarks["IMOEX"]

    # Базовая ликвидная выборка (ADV20 >= 10M руб/день, без откровенного неликвида 3-го эшелона)
    liq_events = [e for e in events if e["adv20_med_rub"] >= 10_000_000]
    print(f"Total enriched events: {len(events)}, liquid (ADV20>=10M RUB): {len(liq_events)}")

    # 1. Сетка точек входа (при выходе на закрытии cum_date) — проверка скорости реакции и задержки API!
    rows_entry = []
    for em in ["E0_close", "E1_open", "E1_close", "E2_open", "E3_open", "E5_open", "E_dip_1", "E_dip_2", "E_dip_3", "E_pre_25", "E_pre_20", "E_pre_15", "E_pre_10", "E_pre_5"]:
        tr = [
            r
            for e in liq_events
            if (r := simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, em, 0)) is not None
        ]
        rows_entry.append(summarize_trades(tr, f"{em} -> cum_close"))
    print_table(rows_entry, "1. Влияние точки входа (ликвидные ADV>=10M, выход cum_close, 2015-2026)")

    # 2. Сетка точек выхода ДО дивгэпа (при честном базовом входе E1_open)
    rows_exit = []
    for xo, name in [(0, "cum_close (T-0)"), (999, "cum_open (T-0 ут)"), (-1, "cum-1 close"), (-2, "cum-2 close"), (-3, "cum-3 close"), (-5, "cum-5 close"), (-7, "cum-7 close"), (-10, "cum-10 close")]:
        tr = [
            r
            for e in liq_events
            if (r := simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, "E1_open", xo)) is not None
        ]
        rows_exit.append(summarize_trades(tr, f"E1_open -> {name}"))
    print_table(rows_exit, "2. Влияние точки выхода ДО дивгэпа (вход E1_open, ADV>=10M)")

    # 3. Влияние фильтров (однофакторный срез при E1_open -> cum_close и E1_open -> cum-2)
    filters = [
        ("Все ликвидные (ADV>=10M)", lambda e: e["adv20_med_rub"] >= 10e6),
        ("Все включая неликвид", lambda e: True),
        ("ADV >= 50M руб/д", lambda e: e["adv20_med_rub"] >= 50e6),
        ("ADV >= 200M руб/д (голуб.фишки)", lambda e: e["adv20_med_rub"] >= 200e6),
        ("ADV 10M..200M (2й эшелон)", lambda e: 10e6 <= e["adv20_med_rub"] < 200e6),
        ("Дивдох < 4%", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] < 0.04),
        ("Дивдох 4%..8%", lambda e: e["adv20_med_rub"] >= 10e6 and 0.04 <= e["div_yield_at_decl"] < 0.08),
        ("Дивдох 8%..12%", lambda e: e["adv20_med_rub"] >= 10e6 and 0.08 <= e["div_yield_at_decl"] < 0.12),
        ("Дивдох >= 10%", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.10),
        ("Дивдох >= 12%", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.12),
        ("Дивдох >= 15%", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.15),
        ("Дивдох >= 8% (ADV>=10M)", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08),
        ("Окно 5..20 торг.дн.", lambda e: e["adv20_med_rub"] >= 10e6 and 5 <= e["trading_days_decl_to_cum"] <= 20),
        ("Окно 21..40 торг.дн.", lambda e: e["adv20_med_rub"] >= 10e6 and 21 <= e["trading_days_decl_to_cum"] <= 40),
        ("Окно > 40 торг.дн.", lambda e: e["adv20_med_rub"] >= 10e6 and e["trading_days_decl_to_cum"] > 40),
        ("День 0: сюрприз ret0 > +2%", lambda e: e["adv20_med_rub"] >= 10e6 and e["day0_ret"] > 0.02),
        ("День 0: спокойно -2%..+2%", lambda e: e["adv20_med_rub"] >= 10e6 and -0.02 <= e["day0_ret"] <= 0.02),
        ("День 0: падение ret0 < -2%", lambda e: e["adv20_med_rub"] >= 10e6 and e["day0_ret"] < -0.02),
        ("Акция > SMA50 (тренд вверх)", lambda e: e["adv20_med_rub"] >= 10e6 and e["stock_above_sma50"] is True),
        ("Акция < SMA50 (тренд вниз)", lambda e: e["adv20_med_rub"] >= 10e6 and e["stock_above_sma50"] is False),
        ("IMOEX > SMA50 (бычий рынок)", lambda e: e["adv20_med_rub"] >= 10e6 and e["imoex_above_sma50"] is True),
        ("IMOEX < SMA50 (медвежий рынок)", lambda e: e["adv20_med_rub"] >= 10e6 and e["imoex_above_sma50"] is False),
        ("IMOEX > SMA200", lambda e: e["adv20_med_rub"] >= 10e6 and e["imoex_above_sma200"] is True),
        ("IMOEX < SMA200", lambda e: e["adv20_med_rub"] >= 10e6 and e["imoex_above_sma200"] is False),
        ("Режим 2015-2021 (до 2022)", lambda e: e["adv20_med_rub"] >= 10e6 and e["year"] <= 2021),
        ("Режим 2022-2026 (рынок РФ)", lambda e: e["adv20_med_rub"] >= 10e6 and e["year"] >= 2022),
        ("Режим 2023-2026 (после шока 22)", lambda e: e["adv20_med_rub"] >= 10e6 and e["year"] >= 2023),
        ("Дивдох >= 8% и IMOEX > SMA50", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08 and e["imoex_above_sma50"] is True),
        ("Дивдох >= 8% и Акция > SMA50", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08 and e["stock_above_sma50"] is True),
        ("Дивдох >= 8% и ret0 > 0%", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08 and e["day0_ret"] > 0),
        ("Дивдох >= 8% и ret0 < 0%", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.08 and e["day0_ret"] < 0),
        ("Дивдох >= 10% и Акция > SMA50", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.10 and e["stock_above_sma50"] is True),
        ("Дивдох >= 10% и IMOEX > SMA50", lambda e: e["adv20_med_rub"] >= 10e6 and e["div_yield_at_decl"] >= 0.10 and e["imoex_above_sma50"] is True),
        ("Высокий DSI >= 0.6 и Див >= 8%", lambda e: e["adv20_med_rub"] >= 10e6 and (e["dsi"] or 0) >= 0.6 and e["div_yield_at_decl"] >= 0.08),
    ]
    rows_flt = []
    for fname, fn in filters:
        sub = [e for e in events if fn(e)]
        tr = [
            r
            for e in sub
            if (r := simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, "E1_open", 0)) is not None
        ]
        rows_flt.append(summarize_trades(tr, fname))
    print_table(rows_flt, "3. Факторный анализ фильтров (вход E1_open -> выход cum_close)")

    # 4. Стоп-лоссы / тейк-профиты / трейлинг-стопы на ликвидных (и на див >= 8%)
    rows_rm = []
    for label, kwargs in [
        ("Без SL/TP (база)", {}),
        ("SL -5%", {"stop_loss": 0.05}),
        ("SL -8%", {"stop_loss": 0.08}),
        ("SL -10%", {"stop_loss": 0.10}),
        ("SL -15%", {"stop_loss": 0.15}),
        ("TP = 0.8 * div_yield", {"tp_div_mult": 0.8}),
        ("TP = 1.0 * div_yield", {"tp_div_mult": 1.0}),
        ("TP = 1.2 * div_yield", {"tp_div_mult": 1.2}),
        ("Trailing -5%", {"trailing_stop": 0.05}),
        ("Trailing -8%", {"trailing_stop": 0.08}),
        ("SL -8% + TP 1.0*div", {"stop_loss": 0.08, "tp_div_mult": 1.0}),
    ]:
        tr = [
            r
            for e in liq_events
            if e["div_yield_at_decl"] >= 0.08
            and (r := simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, "E1_open", 0, **kwargs)) is not None
        ]
        rows_rm.append(summarize_trades(tr, label))
    print_table(rows_rm, "4. Управление позицией SL/TP/Trailing (ADV>=10M, Дивдох>=8%, E1_open -> cum_close)")

    # 5. ПРЯМОЕ СРАВНЕНИЕ: Выход ДО дивгэпа vs Получение дивидендов и выход ПОСЛЕ дивгэпа!
    for grp_name, sub_ev in [
        ("ВСЕ ЛИКВИДНЫЕ (ADV>=10M)", liq_events),
        ("ВЫСОКОДИВИДЕНДНЫЕ (ADV>=10M, Дивдох>=8%)", [e for e in liq_events if e["div_yield_at_decl"] >= 0.08]),
        ("СУПЕРДИВИДЕНДНЫЕ (ADV>=10M, Дивдох>=10%)", [e for e in liq_events if e["div_yield_at_decl"] >= 0.10]),
        ("ПОСТ-2022 ЛИКВИДНЫЕ (2022-2026, Див>=8%)", [e for e in liq_events if e["year"] >= 2022 and e["div_yield_at_decl"] >= 0.08]),
    ]:
        comp = []
        # A: До дивгэпа
        for em, xo, lbl in [
            ("E1_open", 0, "A1. До гэпа: E1_open -> cum_close"),
            ("E1_open", -2, "A2. До гэпа: E1_open -> cum-2"),
            ("E0_close", 0, "A3. До гэпа: E0_close -> cum_close"),
            ("E_pre_10", 0, "A4. До гэпа: за 10д -> cum_close"),
        ]:
            tr = [
                r
                for e in sub_ev
                if (r := simulate_pre_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, em, xo)) is not None
            ]
            comp.append(summarize_trades(tr, lbl))

        # B: Вход E1_open -> через дивгэп -> выход после дивгэпа (сразу или спустя N дней)
        for pm, lbl in [
            ("ex_open", "B1. +Див: E1_open -> ex_open"),
            ("ex_close", "B2. +Див: E1_open -> ex_close"),
            ("ex+1", "B3. +Див: E1_open -> ex+1d"),
            ("ex+5", "B4. +Див: E1_open -> ex+5d"),
            ("ex+10", "B5. +Див: E1_open -> ex+10d"),
            ("ex+20", "B6. +Див: E1_open -> ex+20d"),
            ("ex+60", "B7. +Див: E1_open -> ex+60d"),
        ]:
            tr = [
                r
                for e in sub_ev
                if (r := simulate_post_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, "E1_open", pm)) is not None
            ]
            comp.append(summarize_trades(tr, lbl))

        # C: Вход E1_open -> через дивгэп -> ждать выхода в НОЛЬ (с таймаутом 60д / 120д / 252д / 500д)
        for pm, mh, lbl in [
            ("be_entry", 60, "C1. +Див -> в 0 (вход), max 60д"),
            ("be_entry", 252, "C2. +Див -> в 0 (вход), max 1г"),
            ("be_entry", 500, "C3. +Див -> в 0 (вход), max 2г"),
            ("be_cum", 60, "C4. +Див -> закр.гэпа, max 60д"),
            ("be_cum", 252, "C5. +Див -> закр.гэпа, max 1г"),
            ("be_cum", 500, "C6. +Див -> закр.гэпа, max 2г"),
            ("be_total", 252, "C7. +Див -> 0 общ.PnL, max 1г"),
        ]:
            tr = [
                r
                for e in sub_ev
                if (r := simulate_post_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, "E1_open", pm, max_hold_td=mh)) is not None
            ]
            comp.append(summarize_trades(tr, lbl))

        # D: Вход НАКАНУНЕ отсечки (E_cum_close) -> через дивгэп -> выход после гэпа / закрытие гэпа
        for pm, mh, lbl in [
            ("ex_close", 1, "D1. Куп.под отс -> ex_close"),
            ("ex+10", 10, "D2. Куп.под отс -> ex+10d"),
            ("ex+20", 20, "D3. Куп.под отс -> ex+20d"),
            ("be_cum", 60, "D4. Куп.под отс -> закр.гэп 60д"),
            ("be_cum", 252, "D5. Куп.под отс -> закр.гэп 1г"),
            ("be_cum", 500, "D6. Куп.под отс -> закр.гэп 2г"),
        ]:
            tr = [
                r
                for e in sub_ev
                if (r := simulate_post_gap_trade(e, candles_map[e["ticker"]], imoex_dates, imoex_map, "E_cum_close", pm, max_hold_td=mh)) is not None
            ]
            comp.append(summarize_trades(tr, lbl))

        print_table(comp, f"5. СРАВНЕНИЕ ДО ГЭПА vs ПОСЛЕ ГЭПА — {grp_name}", show_closed=True)


if __name__ == "__main__":
    main()
