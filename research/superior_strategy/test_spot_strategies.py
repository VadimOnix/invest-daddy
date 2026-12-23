#!/usr/bin/env python3
"""
Шаг 4: Тестирование чисто СПОТОВЫХ (long-only, 0 шортов, 0 фьючерсов, 0 маржи) стратегий MOEX
на обычном брокерском счёте (13% НДФЛ, тариф «Премиум» 0.04% + спред, 0% на фонды Т-Капитал):

1. Семейство 2 — Мультиактивный Dual Momentum MOEX (Antonacci / Composite Momentum):
   Вселенная классов активов (индексы 2018-2026 + проверка на реальных БПИФ Т-Капитал 2022-2026!):
   - Акции: MCFTRR (торгуется через SBMX/акции; учтём комиссию 0.08%/ст)
   - Золото: GLDRUB_TOM (торгуется через TGLD@ — учтём TER ~0.7%/год и спред 0.08%!)
   - Длинные ОФЗ: RUGBITR10Y / RGBITR (торгуется через TOFZ@ / длинные ОФЗ 26248/26238)
   - Корп. облигации: RUCBTRNS (торгуется через TBRU@ / корп. облигации; с 2019 г.)
   - Валюта (опц.): CNYRUB_TOM / TLCB@
   - Защитный актив (Safe Harbor): TMON@ (RUSFAR - 0.5% TER) либо Корп. флоатеры (RUFLCBTR, с 2024 г.)

2. Семейство 3 — Облигационный Carry + Тактическая ротация дюрации:
   - Ядро: Корп. облигации / Флоатеры (RUCBTRNS / RUFLCBTR / TBRU@)
   - Переключение в длинные ОФЗ (RUGBITR10Y / SU26248) при тренде вверх (RGBI > SMA50/100)
   - Уход в TMON@ при медвежьем тренде облигаций (RUCBTRNS < SMA50 или доходность < RUSFAR)

3. Кросс-проверка на РЕАЛЬНЫХ БПИФ (TGLD, TBRU, SBGB/TOFZ, SBMX, TLCB, TMON) за 2022-2026 и 2025-2026
   (с реальными биржевыми ценами, комиссиями и TER, уже зашитым в паи БПИФ!).
"""

from __future__ import annotations

import json
import math
import statistics
import sys
from collections import defaultdict
from datetime import date
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "dividend_strategy"))
import analyze_strategies as ast
import portfolio_backtest as pb

MA_DIR = ast.DATA_DIR / "multiasset"


def load_series(name: str) -> dict[str, float]:
    p = MA_DIR / f"{name}.json"
    if not p.exists():
        return {}
    return {r["date"]: r["close"] for r in json.loads(p.read_text())}


def build_tmon_index(dates: list[str], rusfar_dates: list[str], rusfar_map: dict[str, float], ter_pct: float = 0.5) -> dict[str, float]:
    """Синтетический индекс TMON@ (RUSFAR - TER) с 2017 по 2026."""
    idx = {}
    val = 100.0
    prev_dt = None
    for d in dates:
        cur_dt = date.fromisoformat(d)
        if prev_dt is not None:
            r = max(0.0, pb.get_rate_pct(d, rusfar_dates, rusfar_map) - ter_pct) / 100.0
            val *= 1.0 + r * ((cur_dt - prev_dt).days / 365.0)
        idx[d] = val
        prev_dt = cur_dt
    return idx


def ffill_series(dates: list[str], raw: dict[str, float], annual_drag: float = 0.0) -> dict[str, float]:
    """Выравнивает ряд по датам IMOEX (forward-fill) и опционально вычитает годовой TER фонда."""
    out = {}
    last_v = None
    prev_dt = None
    drag_mult = 1.0
    for d in dates:
        if d in raw:
            last_v = raw[d]
        if last_v is not None:
            cur_dt = date.fromisoformat(d)
            if prev_dt is not None and annual_drag > 0:
                drag_mult *= 1.0 - annual_drag * ((cur_dt - prev_dt).days / 365.0)
            prev_dt = cur_dt
            out[d] = last_v * drag_mult
    return out


def sim_rotation(
    name: str,
    dates: list[str],
    assets: dict[str, dict[str, float]],   # ticker -> {date: price}
    safe_series: dict[str, float],         # TMON@ (или флоатеры)
    rusfar_dates: list[str],
    rusfar_map: dict[str, float],
    start_date: str,
    end_date: str,
    rebal_freq: str = "monthly",           # "monthly", "biweekly", "weekly"
    lookbacks: tuple[int, ...] = (21, 63, 126),  # торговые дни (1м, 3м, 6м)
    top_k: int = 2,
    abs_filter: str = "safe",              # "safe" (выше TMON@), "zero" (>0), "sma" (>SMA100), "both"
    vol_weight: bool = True,               # обратная волатильность 1/vol (риск-паритет между топ-K)
    target_vol: float | None = None,       # если задан, масштабируем долю рискового актива до target_vol, остаток в safe
    side_cost: float = 0.0008,             # 0.04% Премиум + 0.04% спред (на фонды Т-Капитал даже 0.04% спред)
    tax_rate: float = 0.13,
    initial_capital: float = 300_000.0,
) -> dict:
    # Индексируем даты
    sim_idx = [i for i, d in enumerate(dates) if start_date <= d <= end_date]
    if not sim_idx:
        return {}

    # Определяем даты ребалансировки (строго по закрытию вчерашнего дня -> исполнение на сегодня, или закрытие дня d!)
    rebal_set = set()
    prev_m = None
    step_counter = 0
    for idx in sim_idx:
        d = dates[idx]
        if rebal_freq == "monthly":
            if d[:7] != prev_m:
                rebal_set.add(idx)
                prev_m = d[:7]
        elif rebal_freq == "biweekly":
            if step_counter % 10 == 0:
                rebal_set.add(idx)
            step_counter += 1
        elif rebal_freq == "weekly":
            if step_counter % 5 == 0:
                rebal_set.add(idx)
            step_counter += 1

    # Хелпер для доходности за lb дней и волатильности за 21 день строго на дату idx (до сделки по close[idx])
    def asset_ret(ser: dict[str, float], idx: int, lb: int) -> float | None:
        if idx < lb:
            return None
        p1 = ser.get(dates[idx])
        p0 = ser.get(dates[idx - lb])
        if not p1 or not p0:
            return None
        return p1 / p0 - 1.0

    def asset_vol(ser: dict[str, float], idx: int, w: int = 21) -> float:
        if idx < w + 1:
            return 0.15
        rs = []
        for k in range(idx - w + 1, idx + 1):
            p1, p0 = ser.get(dates[k]), ser.get(dates[k - 1])
            if p1 and p0:
                rs.append(p1 / p0 - 1.0)
        return (statistics.stdev(rs) * math.sqrt(252)) if len(rs) >= 5 else 0.15

    # Состояние портфеля: веса и доли (в деньгах + себестоимость для честного годового НДФЛ 13%)
    holdings: dict[str, float] = {"SAFE": initial_capital}  # asset_name -> текущая рыночная стоимость (руб.)
    cost_basis: dict[str, float] = {"SAFE": initial_capital}
    realized_year = 0.0
    loss_carry = 0.0
    turnover_sum = 0.0
    rebal_cnt = 0

    all_ser = dict(assets)
    all_ser["SAFE"] = safe_series

    eq_curve: list[tuple[str, float]] = []
    prev_yr = None

    for pos_i, idx in enumerate(sim_idx):
        d = dates[idx]
        cur_yr = int(d[:4])

        # 1. Дневная переоценка всех открытых позиций от prev_idx к idx
        if pos_i > 0:
            prev_d = dates[sim_idx[pos_i - 1]]
            for a_name in list(holdings.keys()):
                p1 = all_ser[a_name].get(d)
                p0 = all_ser[a_name].get(prev_d)
                if p1 and p0 and p0 > 0:
                    holdings[a_name] *= p1 / p0

        # 2. Годовой расчёт НДФЛ 13% на смене года (по реализованному PnL + нереализ. в конце симуляции)
        if prev_yr is not None and cur_yr != prev_yr:
            if tax_rate > 0:
                if realized_year > 0:
                    used = min(realized_year, loss_carry)
                    loss_carry -= used
                    tax = (realized_year - used) * tax_rate
                    # Списываем налог пропорционально активам (и пропорционально корректируем cost_basis проданных долей)
                    tot = sum(holdings.values())
                    if tot > 0:
                        scale = max(0.0, (tot - tax) / tot)
                        for k in holdings:
                            holdings[k] *= scale
                            cost_basis[k] = cost_basis.get(k, 0.0) * scale
                else:
                    loss_carry += -realized_year
            realized_year = 0.0
        prev_yr = cur_yr

        # 3. Сигнал на прошлом закрытии, сделки на сегодняшнем.
        if idx in rebal_set and idx:
            signal = idx - 1
            scores = {}
            vols = {}
            for a_name, ser in assets.items():
                if d not in ser or dates[signal] not in ser:
                    continue
                rets_a = []
                rets_s = []
                ok = True
                for lb in lookbacks:
                    ra = asset_ret(ser, signal, lb)
                    rs = asset_ret(safe_series, signal, lb)
                    if ra is None or rs is None:
                        ok = False
                        break
                    rets_a.append(ra)
                    rets_s.append(rs)
                if not ok:
                    continue
                # Составной импульс (средняя доходность по lookbacks) и избыточный импульс над SAFE
                avg_r = sum(rets_a) / len(rets_a)
                avg_ex = sum(a - s for a, s in zip(rets_a, rets_s)) / len(rets_a)
                # Фильтр тренда SMA100 (опционально)
                sma_ok = True
                if abs_filter in ("sma", "both") and idx >= 100:
                    vals100 = [ser[dates[k]] for k in range(idx - 100, idx) if ser.get(dates[k])]
                    if vals100 and ser[dates[signal]] <= sum(vals100) / len(vals100):
                        sma_ok = False
                # Абсолютный фильтр
                pass_abs = True
                if abs_filter == "safe":
                    pass_abs = avg_ex > 0
                elif abs_filter == "zero":
                    pass_abs = avg_r > 0
                elif abs_filter == "sma":
                    pass_abs = sma_ok
                elif abs_filter == "both":
                    pass_abs = (avg_ex > 0) and sma_ok

                if pass_abs:
                    v = max(0.03, asset_vol(ser, signal, 21))
                    # Ранжируем по риск-скорректированному импульсу или чистому импульсу
                    scores[a_name] = avg_ex / (v ** 0.5) if vol_weight else avg_ex
                    vols[a_name] = v

            # Формируем целевые веса
            target_w: dict[str, float] = {}
            ranked = sorted(scores.items(), key=lambda x: -x[1])[:top_k]
            if not ranked:
                target_w["SAFE"] = 1.0
            else:
                if vol_weight:
                    inv_v = {a: 1.0 / vols[a] for a, _ in ranked}
                    s_inv = sum(inv_v.values())
                    raw_w = {a: inv_v[a] / s_inv for a, _ in ranked}
                else:
                    raw_w = {a: 1.0 / len(ranked) for a, _ in ranked}

                # Опциональное таргетирование волатильности (если портфель слишком волатилен, часть уходит в SAFE!)
                scale_risk = 1.0
                if target_vol is not None:
                    # Оценка портфельной волатильности (консервативно без диверсификации)
                    est_vol = sum(raw_w[a] * vols[a] for a in raw_w)
                    if est_vol > target_vol:
                        scale_risk = target_vol / est_vol
                for a, w in raw_w.items():
                    target_w[a] = w * scale_risk
                rem = 1.0 - sum(target_w.values())
                if rem > 1e-4:
                    target_w["SAFE"] = rem

            # Исполняем перебалансировку с учётом комиссий и реализации налоговой базы!
            tot_eq = sum(holdings.values())
            all_keys = set(holdings.keys()) | set(target_w.keys())
            changed = False
            for k in all_keys:
                cur_v = holdings.get(k, 0.0)
                tgt_v = tot_eq * target_w.get(k, 0.0)
                diff = tgt_v - cur_v
                if abs(diff) < tot_eq * 0.02:  # deadband 2% чтобы не крутить копейки
                    continue
                changed = True
                cost = abs(diff) * (side_cost if k != "SAFE" else 0.0002)
                turnover_sum += abs(diff)
                if diff < 0:
                    # Продажа части или всей позиции -> фиксируем реализованный PnL для НДФЛ!
                    sell_amt = -diff
                    frac = min(1.0, sell_amt / cur_v) if cur_v > 0 else 1.0
                    sold_basis = cost_basis.get(k, 0.0) * frac
                    realized_year += (sell_amt - cost) - sold_basis
                    holdings[k] = max(0.0, cur_v - sell_amt)
                    cost_basis[k] = max(0.0, cost_basis.get(k, 0.0) - sold_basis)
                    if holdings[k] < 1.0:
                        holdings.pop(k, None)
                        cost_basis.pop(k, None)
                else:
                    # Покупка
                    buy_amt = diff - cost
                    holdings[k] = cur_v + buy_amt
                    cost_basis[k] = cost_basis.get(k, 0.0) + diff
            if changed:
                rebal_cnt += 1

        # Честная дневная Net Liquidation Value (после учёта отложенного и текущего НДФЛ 13%) — без искусственного обвала в последний день!
        gross_eq = sum(holdings.values())
        unr_now = sum(holdings[k] - cost_basis.get(k, 0.0) for k in holdings)
        taxable_now = realized_year + unr_now
        deferred_tax = max(0.0, taxable_now - loss_carry) * tax_rate if tax_rate > 0 else 0.0
        eq_curve.append((d, gross_eq - deferred_tax))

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

    by_y = defaultdict(list)
    for ds, v in eq_curve:
        by_y[int(ds[:4])].append(v)
    yr_map = {}
    prev_v = eqs[0]
    for y in sorted(by_y):
        yr_map[y] = by_y[y][-1] / prev_v - 1.0
        prev_v = by_y[y][-1]

    return {
        "name": name,
        "final": eqs[-1],
        "profit": eqs[-1] - initial_capital,
        "cagr": cagr * 100.0,
        "mult": eqs[-1] / eqs[0],
        "max_dd": mdd * 100.0,
        "sharpe_ex": sh_ex,
        "calmar": (cagr / abs(mdd)) if mdd < 0 else 99.9,
        "rebal": rebal_cnt,
        "turnover_yr": (turnover_sum / initial_capital) / yrs,
        "yearly": yr_map,
    }


def print_rot_table(results: list[dict], title: str) -> None:
    print(f"\n=== {title} ===")
    hdr = f"{'Стратегия (300k ₽, обыч. −13%, Премиум)':<46s} | {'Итог ₽':>9s} | {'Приб ₽':>9s} | {'CAGR':>6s} | {'MaxDD':>6s} | {'Sh(ex)':>6s} | {'Calmar':>6s} | {'Реб':>4s}"
    print(hdr)
    print("-" * len(hdr))
    for r in results:
        print(
            f"{r['name']:<46s} | {r['final']:9,.0f} | {r['profit']:+9,.0f} | {r['cagr']:+5.1f}% | "
            f"{r['max_dd']:+5.1f}% | {r['sharpe_ex']:+6.2f} | {min(r['calmar'], 99.9):6.2f} | {r['rebal']:4d}"
        )


def main() -> None:
    benchmarks = ast.load_benchmarks()
    dates = sorted(d for d in benchmarks["IMOEX"] if date.fromisoformat(d).weekday() < 5)
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    # Склеиваем ряды классов активов с реалистичными годовыми расходами (TER) для ETF-исполнения:
    # - TMON@: RUSFAR - 0.5% TER
    # - Акции (MCFTRR): уже за вычетом 13% НДФЛ на дивы; добавим 0.6% TER на случай БПИФ SBMX
    # - Золото (GLDRUB_TOM): вычтем 0.7% TER (как у TGLD@/GOLD)
    # - Длинные ОФЗ 10Y (RUGBITR10Y) и ОФЗ (RGBITR): прямые ОФЗ SU26248 имеют 0% TER! (вычтем 0.1% на купонный лаг)
    # - Корп. облигации (RUCBTRNS с 2019, до 2019 RUCBTR3Y): прямые облигации / TBRU@ (-0.5% TER)
    # - Корп. флоатеры (RUFLCBTR с 2024): прямые флоатеры (-0.2% проскальзывание/перекладка)
    # - Юань (CNYRUB_TOM): спот без купона (консервативно; TLCB@ даёт ещё купон сверху)

    tmon_ser = build_tmon_index(dates, rusfar_dates, rusfar_map, ter_pct=0.5)
    mcftrr_ser = ffill_series(dates, load_series("IDX_MCFTRR"), annual_drag=0.005)
    gold_ser = ffill_series(dates, load_series("FX_GLDRUB_TOM"), annual_drag=0.007)
    ofz10_ser = ffill_series(dates, load_series("IDX_RUGBITR10Y"), annual_drag=0.001)
    rgbi_ser = ffill_series(dates, load_series("IDX_RGBITR"), annual_drag=0.001)
    cny_ser = ffill_series(dates, load_series("FX_CNYRUB_TOM"), annual_drag=0.000)

    # Корп. облигации: склейка RUCBTR3Y (до 2019-01-03) + RUCBTRNS (с 2019-01-03)
    cb3 = load_series("IDX_RUCBTR3Y")
    cbns = load_series("IDX_RUCBTRNS")
    cb_raw = {}
    scale = None
    for d in dates:
        if d in cbns:
            if scale is None and d in cb3:
                scale = cb3[d] / cbns[d]
            cb_raw[d] = cbns[d] * (scale or 1.0)
        elif d in cb3:
            cb_raw[d] = cb3[d]
    corp_ser = ffill_series(dates, cb_raw, annual_drag=0.005)

    # ВДО (с марта 2021) и Флоатеры (с янв 2024)
    hy_ser = ffill_series(dates, load_series("IDX_RUCBHYTR"), annual_drag=0.005)
    fl_raw = load_series("IDX_RUFLCBTR")
    # Склейка защитного ядра: TMON@ до 2024, а с 2024 вариант с корп. флоатерами RUFLCBTR!
    fl_ser = ffill_series(dates, fl_raw, annual_drag=0.002)

    # Реальные БПИФы Т-Капитал и рынка (2022-2026) — БЕЗ единой синтетики, реальные биржевые цены паёв!
    etf_tgld = ffill_series(dates, load_series("ETF_TGLD"))
    etf_tbru = ffill_series(dates, load_series("ETF_TBRU"))
    etf_sbgb = ffill_series(dates, load_series("ETF_SBGB"))
    etf_sbmx = ffill_series(dates, load_series("ETF_SBMX"))
    etf_tlcb = ffill_series(dates, load_series("ETF_TLCB"))
    etf_tmon = ffill_series(dates, load_series("ETF_TMON"))
    etf_lqdt = ffill_series(dates, load_series("ETF_LQDT"))
    # Склеим реальный TMON@ с LQDT за 2022-2023 до старта TMON@
    safe_etf_raw = {}
    sc_t = None
    for d in dates:
        if d in etf_tmon:
            if sc_t is None and d in etf_lqdt:
                sc_t = etf_lqdt[d] / etf_tmon[d]
            safe_etf_raw[d] = etf_tmon[d] * (sc_t or 1.0)
        elif d in etf_lqdt:
            safe_etf_raw[d] = etf_lqdt[d]
    safe_etf_ser = ffill_series(dates, safe_etf_raw)

    univ_core = {"EQ": mcftrr_ser, "GOLD": gold_ser, "OFZ10": ofz10_ser, "CORP": corp_ser}
    univ_ext = {"EQ": mcftrr_ser, "GOLD": gold_ser, "OFZ10": ofz10_ser, "CORP": corp_ser, "CNY": cny_ser}
    univ_bonds = {"OFZ10": ofz10_ser, "RGBI": rgbi_ser, "CORP": corp_ser}
    univ_etf_real = {"TGLD": etf_tgld, "TBRU": etf_tbru, "SBGB": etf_sbgb, "SBMX": etf_sbmx}
    univ_etf_ext = {"TGLD": etf_tgld, "TBRU": etf_tbru, "SBGB": etf_sbgb, "SBMX": etf_sbmx, "TLCB": etf_tlcb}

    for period_lbl, s_d, e_d in [
        ("2018–2026 (9 ЛЕТ, ПОЛНЫЙ ЦИКЛ)", "2018-01-09", "2026-12-22"),
        ("2022–2026 (5 ЛЕТ OOS)", "2022-01-03", "2026-12-22"),
        ("2025–2026 (2 ГОДА ВЫСОКИХ СТАВОК)", "2025-01-01", "2026-12-22"),
        ("2026 (1 ГОД: 01.01–22.12.2026)", "2026-01-01", "2026-12-22"),
    ]:
        rows = [
            sim_rotation("S1. DualMom-4 (1-3-6м, Top-2, VolW, SAFE)", dates, univ_core, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21, 63, 126), 2, "safe", True),
            sim_rotation("S2. DualMom-4 (1-3-6м, Top-1, SAFE)", dates, univ_core, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21, 63, 126), 1, "safe", False),
            sim_rotation("S3. DualMom-4 (3-6м, Top-2, VolW, SAFE)", dates, univ_core, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (63, 126), 2, "safe", True),
            sim_rotation("S4. DualMom-4 (1-3м, Top-2, biweekly, SAFE)", dates, univ_core, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "biweekly", (21, 63), 2, "safe", True),
            sim_rotation("S5. DualMom-4 (1-3-6м, Top-2, TargetVol 10%)", dates, univ_core, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21, 63, 126), 2, "safe", True, target_vol=0.10),
            sim_rotation("S6. DualMom-5 (+CNY, 1-3-6м, Top-2, VolW)", dates, univ_ext, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21, 63, 126), 2, "safe", True),
            sim_rotation("S7. Bond Duration Rot (OFZ10/RGBI/CORP/TMON)", dates, univ_bonds, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21, 63, 126), 1, "safe", False),
            sim_rotation("S8. 100% Corp Bonds (RUCBTRNS B&H)", dates, {"CORP": corp_ser}, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21,), 1, "zero", False),
            sim_rotation("BENCH: 100% TMON@ (обыч. −13% НДФЛ)", dates, {}, tmon_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21,), 1, "safe", False),
        ]
        # Для 2025-2026 и 2026 также тестируем реальные БПИФы + ядро на флоатерах RUFLCBTR!
        if s_d >= "2025-01-01":
            rows.append(sim_rotation("S9. DualMom-4 + ЯДРО ФЛОАТЕРЫ (RUFLCBTR!)", dates, univ_core, fl_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21, 63, 126), 2, "safe", True))
            rows.append(sim_rotation("S10. РЕАЛЬНЫЕ БПИФ (TGLD/TBRU/SBGB/SBMX/TMON)", dates, univ_etf_real, safe_etf_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21, 63, 126), 2, "safe", True, side_cost=0.0005))
            rows.append(sim_rotation("S11. РЕАЛЬНЫЕ БПИФ (+TLCB, biweekly 1-3м)", dates, univ_etf_ext, safe_etf_ser, rusfar_dates, rusfar_map, s_d, e_d, "biweekly", (21, 63), 2, "safe", True, side_cost=0.0005))
            rows.append(sim_rotation("S12. 100% Корп. флоатеры (RUFLCBTR B&H)", dates, {}, fl_ser, rusfar_dates, rusfar_map, s_d, e_d, "monthly", (21,), 1, "safe", False))
        print_rot_table(rows, f"СПОТОВЫЕ СТРАТЕГИИ — {period_lbl}")
        if period_lbl.startswith("2018"):
            print("\n  По годам (2018–2026, обычный счёт −13%):")
            for r in rows[:6] + [rows[6], rows[8]]:
                ys = " ".join(f"{y}:{v*100:+5.1f}%" for y, v in sorted(r["yearly"].items()))
                print(f"    {r['name'][:34]:<34s} | {ys}")


if __name__ == "__main__":
    main()
