#!/usr/bin/env python3
"""
Antigravity Alpha Lab — независимое расширение исследования в изолированном файле
(не модифицирует файлы Codex Astra; использует общий кэш DIV_DATA_DIR и audit/).

Пять ортогональных экспериментов:
  Exp 1. Адаптивная всережимная хеджированная дивидендная стратегия (2018-07..2026-12):
         - Сравнение Pre (cum-2) vs Post (ex_close) на ОДНОЙ И ТОЙ ЖЕ выборке div 5–15% (H3_Pre vs H3_Post)
         - Адаптивный порог min(5%, 0.5*RUSFAR) для работы и при низких ставках (2018–2021), и при высоких (2022–2026)
         - Точный профиль альфы по дням выхода вокруг отсечки: cum-5, cum-2, cum-1, cum_close, ex_close, ex+3, ex+5
  Exp 2. Бета-нейтральный хедж (rolling beta_60d против IMOEX) vs фиксированный 1.0x vs режимный хедж.
  Exp 3. Новая альфа: Пост-дивидендный отскок после перепроданного дивгэпа (ex_close -> ex+10/15/20),
         как Pure-Spot на ядре SBFR/TMON@, так и хеджированный через MXI + Dual-Engine (Pre + Post-Gap).
  Exp 4. Поиск лучшей Pure-Spot стратегии (0 шортов, 0 фьючерсов, работает в invest-daddy сегодня и на 50к ₽):
         - Аудит ВДО (RUCBHYTR), флоатеров (SBFR/RUFLCBTR), корп. облигаций (TBRU/RUCBTRNS), длинных ОФЗ (RUGBITR10Y/TOFZ)
         - Облигационная ротация по циклу ставки ЦБ (наклон RUSFAR + тренд RGBI) — строго с 1-дневным лагом сигнала!
         - Чисто спотовые гибриды (SBFR + Rate-Cycle Duration + Див-оверлей / Post-Gap).
  Exp 5. Проверка дискретной совместимости с 50 000 ₽ и 300 000 ₽ на брокерских ценах (broker_SBFR/TMON/LQDT).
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
AUDIT_DIR = ast.DATA_DIR / "audit"


def load_ma(name: str) -> dict[str, dict]:
    p = MA_DIR / f"{name}.json"
    if not p.exists():
        return {}
    return {r["date"]: r for r in json.loads(p.read_text())}


def load_fut_clean(prefix: str, years: list[str]) -> tuple[dict[str, dict[str, dict]], list[tuple[str, str, str]]]:
    """Загружает квартальные фьючерсы с корректными датами экспирации для живых контрактов 2027 г."""
    contracts: dict[str, dict[str, dict]] = {}
    meta: list[tuple[str, str, str]] = []
    exp_2027 = {"H": "2027-03-18", "M": "2027-06-17", "U": "2027-09-16", "Z": "2027-12-16"}
    for yr in years:
        for mo in ["H", "M", "U", "Z"]:
            code = f"{prefix}{mo}{yr}"
            m = load_ma(f"FUT_{code}")
            if not m:
                continue
            ds = sorted(m.keys())
            exp = exp_2027[mo] if (yr == "7" and ds[-1] < "2027-01-01") else ds[-1]
            contracts[code] = m
            meta.append((code, ds[0], exp))
    meta.sort(key=lambda x: x[2])
    return contracts, meta


def pick_front(d: str, contracts: dict, meta: list[tuple[str, str, str]], min_days: int = 12) -> str | None:
    cur = date.fromisoformat(d)
    for code, _, exp in meta:
        if d in contracts[code] and (date.fromisoformat(exp) - cur).days >= min_days:
            return code
    return None


def build_safe_series(dates: list[str], rusfar_dates: list[str], rusfar_map: dict[str, float], mode: str) -> dict[str, float]:
    """Использует брокерские цены Т-Инвестиций (audit/broker_*.json) где доступны, иначе MOEX ETF / RUSFAR."""
    broker_map = {}
    for k in ("TMON", "LQDT", "SBFR"):
        p = AUDIT_DIR / f"broker_{k}.json"
        if p.exists():
            broker_map[k] = json.loads(p.read_text())
    moex_tmon = {d: r["close"] for d, r in load_ma("ETF_TMON").items()}
    moex_lqdt = {d: r["close"] for d, r in load_ma("ETF_LQDT").items()}
    moex_sbfr = {d: r["close"] for d, r in load_ma("ETF_SBFR").items()}

    out = {}
    val = 100.0
    prev_dt = None
    prev_d = None
    for d in dates:
        cur_dt = date.fromisoformat(d)
        if prev_dt is not None:
            cal = (cur_dt - prev_dt).days
            r_def = max(0.0, pb.get_rate_pct(d, rusfar_dates, rusfar_map) - 0.5) / 100.0
            step = 1.0 + r_def * (cal / 365.0)
            if mode == "TMON_REAL":
                src = broker_map.get("TMON", {})
                if d in src and prev_d in src:
                    step = src[d] / src[prev_d]
                elif d in moex_tmon and prev_d in moex_tmon:
                    step = moex_tmon[d] / moex_tmon[prev_d]
            elif mode == "LQDT_REAL":
                src = broker_map.get("LQDT", {})
                if d in src and prev_d in src:
                    step = src[d] / src[prev_d]
                elif d in moex_lqdt and prev_d in moex_lqdt:
                    step = moex_lqdt[d] / moex_lqdt[prev_d]
            elif mode == "SBFR_REAL":
                src = broker_map.get("SBFR", {})
                if d in src and prev_d in src:
                    step = src[d] / src[prev_d]
                elif d in moex_sbfr and prev_d in moex_sbfr:
                    step = moex_sbfr[d] / moex_sbfr[prev_d]
                elif d in moex_lqdt and prev_d in moex_lqdt:
                    step = moex_lqdt[d] / moex_lqdt[prev_d]
            val *= step
        out[d] = val
        prev_dt = cur_dt
        prev_d = d
    return out


def compute_metrics(eq_curve: list[tuple[str, float]], rusfar_dates: list[str], rusfar_map: dict[str, float], init_cap: float = 300_000.0) -> dict:
    eqs = [v for _, v in eq_curve]
    yrs = max(0.08, (date.fromisoformat(eq_curve[-1][0]) - date.fromisoformat(eq_curve[0][0])).days / 365.25)
    cagr = (eqs[-1] / eqs[0]) ** (1.0 / yrs) - 1.0
    pk = eqs[0]
    mdd = 0.0
    for v in eqs:
        if v > pk:
            pk = v
        mdd = min(mdd, v / pk - 1.0)
    ex = []
    for i in range(1, len(eq_curve)):
        dd = (date.fromisoformat(eq_curve[i][0]) - date.fromisoformat(eq_curve[i - 1][0])).days
        rf = pb.get_rate_pct(eq_curve[i][0], rusfar_dates, rusfar_map) / 100.0 * (dd / 365.0)
        ex.append((eqs[i] / eqs[i - 1] - 1.0) - rf)
    sd = statistics.stdev(ex) if len(ex) > 1 else 0.0
    sh = (statistics.mean(ex) * 252 / (sd * math.sqrt(252))) if sd > 0 else 0.0
    by_y = defaultdict(list)
    for ds, v in eq_curve:
        by_y[int(ds[:4])].append(v)
    yr_map = {}
    pv = eqs[0]
    for y in sorted(by_y):
        yr_map[y] = by_y[y][-1] / pv - 1.0
        pv = by_y[y][-1]
    return {
        "final": eqs[-1],
        "profit": eqs[-1] - init_cap,
        "cagr": cagr * 100.0,
        "max_dd": mdd * 100.0,
        "sharpe_ex": sh,
        "yearly": yr_map,
    }


def rolling_beta(bars: list[dict], idx: int, imoex: dict[str, float], w: int = 60) -> float:
    """Честная rolling beta акции против IMOEX строго на закрытии дня idx (без заглядывания вперёд)."""
    if idx < w + 1:
        return 1.0
    sr, mr = [], []
    for k in range(idx - w + 1, idx + 1):
        d1, d0 = bars[k]["date"], bars[k - 1]["date"]
        m1, m0 = imoex.get(d1), imoex.get(d0)
        if m1 and m0 and m0 > 0 and bars[k - 1]["close"] > 0:
            sr.append(bars[k]["close"] / bars[k - 1]["close"] - 1.0)
            mr.append(m1 / m0 - 1.0)
    if len(mr) < 25:
        return 1.0
    mx, my = statistics.mean(mr), statistics.mean(sr)
    var_x = sum((x - mx) ** 2 for x in mr)
    if var_x <= 1e-12:
        return 1.0
    cov = sum((x - mx) * (y - my) for x, y in zip(mr, sr))
    return max(0.5, min(1.3, cov / var_x))


# ==============================================================================
# ЭКСПЕРИМЕНТ 1 & 2: Гибкий движок хеджированной дивидендной стратегии
# ==============================================================================
def sim_hedged_variant(
    events: list[dict],
    cancelled: list[dict],
    candles_map: dict[str, list[dict]],
    benchmarks: dict[str, dict[str, float]],
    contracts: dict,
    meta: list[tuple[str, str, str]],
    safe_idx: dict[str, float],
    start_date: str,
    end_date: str,
    filter_mode: str = "fixed_5",   # "fixed_5", "y_to_r_05", "adapt_min"
    require_sma50: bool = False,
    exit_offset: str = "cum-2",     # "cum-5", "cum-2", "cum-1", "cum_0", "ex_0", "ex+3", "ex+5"
    hedge_policy: str = "fixed_1.0",# "none", "fixed_0.8", "fixed_1.0", "fixed_1.2", "beta_60d", "regime_05_10"
    discrete_mm: bool = False,
    max_slots: int = 5,
    safe_cost: float = 0.0002,
    initial_capital: float = 300_000.0,
    label: str = "",
) -> dict:
    imoex_dates = [d for d in sorted(benchmarks["IMOEX"].keys()) if start_date <= d <= end_date]
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]
    imoex_map = benchmarks["IMOEX"]
    bar_by_date = {t: {b["date"]: b for b in bars} for t, bars in candles_map.items()}
    # Предрасчёт SMA100 по IMOEX для regime_05_10
    all_im_dates = sorted(imoex_map.keys())
    im_sma100 = {}
    for i, d in enumerate(all_im_dates):
        if i >= 100:
            im_sma100[d] = sum(imoex_map[all_im_dates[k]] for k in range(i - 99, i + 1)) / 100.0

    all_evs = list(events) + list(cancelled)
    entries_by_date: dict[str, list[tuple[dict, float, str, float]]] = defaultdict(list)
    for ev in all_evs:
        t = ev["ticker"]
        bars = candles_map.get(t)
        if not bars or ev["adv20_med_rub"] < 50e6:
            continue
        dy = ev["div_yield_at_decl"]
        if dy > 0.15:
            continue
        rate = pb.get_rate_pct(ev["decl_trade_date"], rusfar_dates, rusfar_map)
        y_r = (dy * 100.0) / rate if rate > 0 else 0.0
        if filter_mode == "fixed_5":
            if dy < 0.05:
                continue
        elif filter_mode == "y_to_r_05":
            if y_r < 0.5:
                continue
        elif filter_mode == "adapt_min":
            # Естественный всережимный порог: div >= min(5%, 0.5 * RUSFAR) (с полом 2.5% при сверхнизких ставках)
            min_dy = max(0.025, min(0.05, 0.5 * rate / 100.0))
            if dy < min_dy:
                continue
        if require_sma50 and ev.get("stock_above_sma50") is not True:
            continue
        di, ci, ei = ev["decl_idx"], ev["cum_idx"], ev["ex_idx"]
        is_canc = ev.get("is_cancelled", False)
        e_idx = di + 1
        if e_idx >= len(bars) or e_idx >= ci:
            continue
        e_date = bars[e_idx]["date"]
        if e_date < start_date or e_date > end_date:
            continue
        if is_canc:
            xi = ci
        else:
            off_map = {"cum-5": ci - 5, "cum-2": ci - 2, "cum-1": ci - 1, "cum_0": ci, "ex_0": ei, "ex+3": ei + 3, "ex+5": ei + 5}
            xi = off_map[exit_offset]
        if xi <= e_idx or xi >= len(bars):
            continue
        px_date = bars[xi]["date"]
        beta = rolling_beta(bars, di, imoex_map, 60) if hedge_policy == "beta_60d" else 1.0
        entries_by_date[e_date].append((ev, y_r, px_date, beta))

    safe_val = initial_capital
    safe_basis = initial_capital
    positions: dict[str, dict] = {}
    pending_divs: list[tuple[str, float]] = []
    realized_year = 0.0
    loss_carry = 0.0
    trades = wins = 0

    def w_safe(amt: float) -> None:
        nonlocal safe_val, safe_basis, realized_year
        if amt <= 0 or safe_val <= 0: return
        gs = min(safe_val, amt / (1.0 - safe_cost))
        fr = gs / safe_val; sb = safe_basis * fr
        realized_year += gs * (1.0 - safe_cost) - sb
        safe_val = max(0.0, safe_val - gs); safe_basis = max(0.0, safe_basis - sb)

    def d_safe(amt: float) -> None:
        nonlocal safe_val, safe_basis
        if amt <= 0: return
        safe_val += amt * (1.0 - safe_cost); safe_basis += amt

    eq_curve = []
    prev_d = None
    prev_yr = None
    holds_through_ex = exit_offset in ("ex_0", "ex+3", "ex+5")

    for d in imoex_dates:
        cur_dt = date.fromisoformat(d)
        cur_yr = cur_dt.year
        if prev_d and safe_val > 0:
            p1, p0 = safe_idx.get(d), safe_idx.get(prev_d)
            if p1 and p0: safe_val *= p1 / p0
        if prev_yr and cur_yr != prev_yr:
            if realized_year > 0:
                u = min(realized_year, loss_carry); loss_carry -= u
                tx = (realized_year - u) * 0.13
                if tx > 0 and safe_val > 0:
                    take = min(safe_val, tx); fr = take / safe_val
                    safe_val -= take; safe_basis *= (1.0 - fr)
            else:
                loss_carry += -realized_year
            realized_year = 0.0
        prev_yr = cur_yr

        still = []
        for pd, amt in pending_divs:
            if d >= pd: d_safe(amt)
            else: still.append((pd, amt))
        pending_divs = still

        to_close = []
        for t, p in positions.items():
            if p["fcode"] is not None:
                fc = p["fcode"]
                exp_d = next(ld for c, _, ld in meta if c == fc)
                if (date.fromisoformat(exp_d) - cur_dt).days <= 5 and d in contracts[fc]:
                    nc = pick_front(d, contracts, meta, 20)
                    if nc and nc != fc:
                        op = contracts[fc][d]["close"]; np_ = contracts[nc][d]["close"]
                        fp = (p["fent"] - op) / p["fent"] * p["fnom"] - 0.0010 * p["fnom"]
                        realized_year += fp; p["freal"] += fp
                        if fp >= 0: d_safe(fp)
                        else: w_safe(-fp)
                        p["fcode"] = nc; p["fent"] = np_; p["flast"] = np_
                        if discrete_mm:
                            p["fnom"] = p["nfut"] * np_ * 10.0

            bar = bar_by_date[t].get(d)
            if not bar: continue
            if holds_through_ex and not p["ev"].get("is_cancelled") and not p["div_got"] and d >= p["ev"]["ex_date"]:
                dnet = p["shares"] * p["ev"]["dividend"] * 0.87
                pay_d = (date.fromisoformat(p["ev"]["record_date"]) + timedelta(days=15)).isoformat()
                pending_divs.append((pay_d, dnet))
                p["div_got"] = True; p["div_net"] = dnet
            if d >= p["px_date"]:
                to_close.append((t, bar["close"]))

        for t, xp in to_close:
            p = positions.pop(t)
            pr = p["shares"] * xp * (1.0 - 0.0008)
            spnl = pr - p["scost"]
            realized_year += spnl; d_safe(pr)
            fp_cl = 0.0
            if p["fnom"] > 0:
                fb = contracts[p["fcode"]].get(d)
                fcl = fb["close"] if fb else p["flast"]
                fp_cl = (p["fent"] - fcl) / p["fent"] * p["fnom"] - 0.0005 * p["fnom"]
                realized_year += fp_cl
                rc = p["go"] + fp_cl
                if rc >= 0: d_safe(rc)
                else: w_safe(-rc)
            tot = spnl + p["freal"] + fp_cl + p.get("div_net", 0.0)
            trades += 1
            if tot > 0: wins += 1

        cands = entries_by_date.get(d)
        if cands and len(positions) < max_slots:
            for ev, sc, px_date, beta in sorted(cands, key=lambda x: -x[1]):
                if len(positions) >= max_slots: break
                t = ev["ticker"]
                if t in positions or d not in bar_by_date[t]: continue

                if hedge_policy == "none": hr = 0.0
                elif hedge_policy == "fixed_0.8": hr = 0.8
                elif hedge_policy == "fixed_1.0": hr = 1.0
                elif hedge_policy == "fixed_1.2": hr = 1.2
                elif hedge_policy == "beta_60d": hr = beta
                elif hedge_policy == "regime_05_10":
                    r_now = pb.get_rate_pct(d, rusfar_dates, rusfar_map)
                    bull = (d in im_sma100 and imoex_map[d] > im_sma100[d] and r_now < 12.0)
                    hr = 0.5 if bull else 1.0
                else:
                    hr = 1.0

                fcode = pick_front(d, contracts, meta, 12) if hr > 0 else None
                if hr > 0 and not fcode: continue

                mtm = 0.0
                for pt, pos in positions.items():
                    sp = bar_by_date[pt].get(d, {"close": pos["last_sp"]})["close"]
                    fu = 0.0
                    if pos["fnom"] > 0:
                        fb = contracts[pos["fcode"]].get(d)
                        fp = fb["close"] if fb else pos["flast"]
                        fu = (pos["fent"] - fp) / pos["fent"] * pos["fnom"]
                    mtm += pos["shares"] * sp + pos["go"] + fu
                cur_eq = safe_val + mtm + sum(a for _, a in pending_divs)
                avail = safe_val * (1.0 - safe_cost)
                budget = min(avail, cur_eq / max_slots)
                if budget < cur_eq * 0.05: continue

                fent = contracts[fcode][d]["close"] if fcode else 0.0
                if hr <= 0:
                    s_alloc, fnom, nfut, go = budget, 0.0, 0, 0.0
                elif not discrete_mm:
                    s_alloc = budget / (1.0 + hr * 0.20)
                    fnom = s_alloc * hr; nfut = 0; go = fnom * 0.20
                else:
                    cv = fent * 10.0
                    raw_s = budget / (1.0 + hr * 0.20)
                    nfut = max(1, int(round(raw_s * hr / cv)))
                    t_s = (nfut * cv) / hr
                    if t_s + nfut * cv * 0.20 > avail and nfut > 1:
                        nfut -= 1; t_s = (nfut * cv) / hr
                    s_alloc = min(t_s, cur_eq / max_slots * 1.15) if (t_s + nfut * cv * 0.20 <= avail) else raw_s
                    fnom = nfut * cv; go = fnom * 0.20

                ffee = fnom * 0.0005
                if s_alloc + go + ffee > avail: continue
                w_safe(s_alloc + go + ffee)
                realized_year -= ffee
                ep = bar_by_date[t][d]["close"]
                positions[t] = {
                    "shares": (s_alloc * (1.0 - 0.0008)) / ep, "last_sp": ep, "scost": s_alloc,
                    "fcode": fcode, "fent": fent, "flast": fent, "fnom": fnom, "nfut": nfut, "go": go,
                    "freal": -ffee, "ev": ev, "px_date": px_date, "div_got": False,
                }

        mtm = unr = 0.0
        for pt, pos in positions.items():
            pb_bar = bar_by_date[pt].get(d)
            if pb_bar: pos["last_sp"] = pb_bar["close"]
            sv = pos["shares"] * pos["last_sp"]
            fu = 0.0
            if pos["fnom"] > 0:
                fb = contracts[pos["fcode"]].get(d)
                if fb: pos["flast"] = fb["close"]
                fu = (pos["fent"] - pos["flast"]) / pos["fent"] * pos["fnom"]
            mtm += sv + pos["go"] + fu; unr += (sv - pos["scost"]) + fu
        gross = safe_val + mtm + sum(a for _, a in pending_divs)
        dtax = max(0.0, realized_year + unr + (safe_val - safe_basis) - loss_carry) * 0.13
        eq_curve.append((d, gross - dtax))
        prev_d = d

    m = compute_metrics(eq_curve, rusfar_dates, rusfar_map, initial_capital)
    m.update(label=label, trades=trades, wr=(wins / trades * 100.0) if trades else 0.0)
    return m


# ==============================================================================
# ЭКСПЕРИМЕНТ 3: Пост-дивидендный отскок после перепроданного дивгэпа (Pure-Spot & Hedged)
# ==============================================================================
def run_post_gap_study(events: list[dict], candles_map: dict[str, list[dict]], benchmarks: dict, contracts_mx: dict, meta_mx: list, safe_tmon: dict, safe_sbfr: dict) -> None:
    print("\n=== ЭКСПЕРИМЕНТ 3: ПОСТ-ДИВИДЕНДНЫЙ ОТСКОК (ПОКУПКА ПОСЛЕ ДИВГЭПА ex_close -> ex+H) ===")
    imoex = benchmarks["IMOEX"]
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    # 1. Событийная диагностика по бакетам глубины дивгэпа (2018-2026, ADV >= 50M)
    buckets = defaultdict(list)
    for ev in events:
        if ev["adv20_med_rub"] < 50e6 or ev["ex_date"] < "2018-01-01":
            continue
        bars = candles_map.get(ev["ticker"])
        if not bars: continue
        ci, ei = ev["cum_idx"], ev["ex_idx"]
        if ei + 20 >= len(bars): continue
        p_cum = bars[ci]["close"]
        p_ex = bars[ei]["close"]
        div = ev["dividend"]
        if div <= 0 or p_cum <= 0: continue
        gap_ratio = (p_cum - p_ex) / div  # >1.0 означает падение глубже полного дивиденда!
        r5 = bars[ei + 5]["close"] / p_ex - 1.0
        r15 = bars[ei + 15]["close"] / p_ex - 1.0
        r20 = bars[ei + 20]["close"] / p_ex - 1.0
        im0 = imoex.get(bars[ei]["date"])
        im15 = imoex.get(bars[ei + 15]["date"])
        ex15 = r15 - (im15 / im0 - 1.0) if (im0 and im15) else 0.0
        b = "A: gap < 0.85x" if gap_ratio < 0.85 else ("B: 0.85..1.15x" if gap_ratio <= 1.15 else ("C: 1.15..1.40x" if gap_ratio <= 1.40 else "D: panic > 1.40x"))
        buckets[b].append((r5, r15, r20, ex15, ev["ex_date"][:4]))

    print(f"  {'Глубина дивгэпа':<18s} | {'N':>4s} | {'ex+5д':>7s} | {'ex+15д':>7s} | {'ex+20д':>7s} | {'Альфа15д':>8s} | {'25-26 N / ex+15д / Альфа15д'}")
    for b in sorted(buckets):
        arr = buckets[b]
        r5 = statistics.mean(x[0] for x in arr) * 100
        r15 = statistics.mean(x[1] for x in arr) * 100
        r20 = statistics.mean(x[2] for x in arr) * 100
        a15 = statistics.mean(x[3] for x in arr) * 100
        arr25 = [x for x in arr if x[4] in ("2025", "2026")]
        s25 = f"n={len(arr25):3d} r15={statistics.mean(x[1] for x in arr25)*100:+5.2f}% a15={statistics.mean(x[3] for x in arr25)*100:+5.2f}%" if arr25 else "n=0"
        print(f"  {b:<18s} | {len(arr):4d} | {r5:+6.2f}% | {r15:+6.2f}% | {r20:+6.2f}% | {a15:+7.2f}% | {s25}")

    # 2. Портфельный бэктест пост-гэп стратегии (Pure-Spot и Hedged) за 2018-2026 и 2025-2026
    def sim_post_gap(sd: str, ed: str, min_gap: float, hold_days: int, hedged: bool, safe_s: dict, lbl: str) -> dict:
        sim_d = [d for d in sorted(imoex.keys()) if sd <= d <= ed]
        bar_map = {t: {b["date"]: b for b in bars} for t, bars in candles_map.items()}
        entries = defaultdict(list)
        for ev in events:
            if ev["adv20_med_rub"] < 50e6 or ev["div_yield_at_decl"] < 0.04:
                continue
            bars = candles_map.get(ev["ticker"])
            if not bars: continue
            ci, ei = ev["cum_idx"], ev["ex_idx"]
            if ei + hold_days >= len(bars): continue
            gap_r = (bars[ci]["close"] - bars[ei]["close"]) / ev["dividend"] if ev["dividend"] > 0 else 0.0
            if gap_r < min_gap: continue
            edate = bars[ei]["date"]
            if sd <= edate <= ed:
                entries[edate].append((ev["ticker"], gap_r, bars[ei + hold_days]["date"]))

        safe_val = safe_basis = 300_000.0
        pos = {}
        real_y = loss_c = 0.0
        tr = wn = 0
        eq = []
        prev_d = prev_yr = None
        for d in sim_d:
            cur_dt = date.fromisoformat(d); cur_yr = cur_dt.year
            if prev_d and safe_val > 0:
                p1, p0 = safe_s.get(d), safe_s.get(prev_d)
                if p1 and p0: safe_val *= p1 / p0
            if prev_yr and cur_yr != prev_yr:
                if real_y > 0:
                    u = min(real_y, loss_c); loss_c -= u
                    tx = (real_y - u) * 0.13
                    if tx > 0 and safe_val > 0:
                        tk = min(safe_val, tx); fr = tk / safe_val
                        safe_val -= tk; safe_basis *= (1 - fr)
                else:
                    loss_c += -real_y
                real_y = 0.0
            prev_yr = cur_yr

            for t in list(pos):
                p = pos[t]
                if p["fc"]:
                    exp_d = next(ld for c, _, ld in meta_mx if c == p["fc"])
                    if (date.fromisoformat(exp_d) - cur_dt).days <= 5 and d in contracts_mx[p["fc"]]:
                        nc = pick_front(d, contracts_mx, meta_mx, 20)
                        if nc and nc != p["fc"]:
                            op = contracts_mx[p["fc"]][d]["close"]; np_ = contracts_mx[nc][d]["close"]
                            fp = (p["fe"] - op) / p["fe"] * p["fn"] - 0.001 * p["fn"]
                            real_y += fp; p["fr"] += fp; safe_val += fp; safe_basis += max(0.0, fp)
                            p["fc"] = nc; p["fe"] = np_; p["fl"] = np_
                if d >= p["xd"] and d in bar_map[t]:
                    pos.pop(t)
                    pr = p["sh"] * bar_map[t][d]["close"] * 0.9992
                    sp = pr - p["sc"]
                    real_y += sp; safe_val += pr * 0.9994; safe_basis += pr
                    fcl = 0.0
                    if p["fn"] > 0:
                        fb = contracts_mx[p["fc"]].get(d)
                        fx = fb["close"] if fb else p["fl"]
                        fcl = (p["fe"] - fx) / p["fe"] * p["fn"] - 0.0005 * p["fn"]
                        real_y += fcl; safe_val += (p["go"] + fcl) * 0.9994; safe_basis += max(0.0, p["go"] + fcl)
                    tr += 1
                    if sp + p["fr"] + fcl > 0: wn += 1

            for t, gr, xd in sorted(entries.get(d, []), key=lambda x: -x[1]):
                if len(pos) >= 5 or t in pos or d not in bar_map[t]: continue
                fc = pick_front(d, contracts_mx, meta_mx, 12) if hedged else None
                if hedged and not fc: continue
                avail = safe_val * 0.9994
                bgt = min(avail, (safe_val + sum(p["sc"] + p["go"] for p in pos.values())) / 5.0)
                if bgt < 15_000: continue
                sa = bgt / (1.20 if hedged else 1.0)
                fn = sa if hedged else 0.0
                go = fn * 0.20
                ff = fn * 0.0005
                need = sa + go + ff
                if need > avail: continue
                gs = min(safe_val, need / 0.9994); fr = gs / safe_val; sb = safe_basis * fr
                real_y += gs * 0.9994 - sb - ff; safe_val -= gs; safe_basis -= sb
                ep = bar_map[t][d]["close"]
                fe = contracts_mx[fc][d]["close"] if fc else 0.0
                pos[t] = {"sh": (sa * 0.9992) / ep, "sc": sa, "lp": ep, "fc": fc, "fe": fe, "fl": fe, "fn": fn, "go": go, "fr": -ff, "xd": xd}

            mtm = unr = 0.0
            for t, p in pos.items():
                if d in bar_map[t]: p["lp"] = bar_map[t][d]["close"]
                sv = p["sh"] * p["lp"]
                fu = 0.0
                if p["fn"] > 0:
                    fb = contracts_mx[p["fc"]].get(d)
                    if fb: p["fl"] = fb["close"]
                    fu = (p["fe"] - p["fl"]) / p["fe"] * p["fn"]
                mtm += sv + p["go"] + fu; unr += (sv - p["sc"]) + fu
            dtax = max(0.0, real_y + unr + (safe_val - safe_basis) - loss_c) * 0.13
            eq.append((d, safe_val + mtm - dtax))
            prev_d = d
        m = compute_metrics(eq, rusfar_dates, rusfar_map)
        m.update(label=lbl, trades=tr, wr=(wn / tr * 100.0) if tr else 0.0)
        return m

    print("\n  Портфельный тест пост-гэп отскока (300k ₽, −13% НДФЛ):")
    for p_lbl, sd, ed, sf in [("2018-07..2026-12", "2018-07-02", "2026-12-22", safe_tmon), ("2025-2026 (ядро SBFR)", "2025-01-01", "2026-12-22", safe_sbfr)]:
        print(f"  [{p_lbl}]")
        for lbl, mg, hd, hdg in [
            ("PG1. Spot Post-Gap >1.0x, 15д", 1.0, 15, False),
            ("PG2. Spot Post-Gap >1.2x, 15д", 1.2, 15, False),
            ("PG3. HEDGED Post-Gap >1.0x, 15д (MXI)", 1.0, 15, True),
            ("PG4. HEDGED Post-Gap >1.2x, 20д (MXI)", 1.2, 20, True),
        ]:
            r = sim_post_gap(sd, ed, mg, hd, hdg, sf, lbl)
            print(f"    {r['label']:<42s} | CAGR={r['cagr']:+5.1f}% | MaxDD={r['max_dd']:+5.1f}% | Sh={r['sharpe_ex']:+5.2f} | tr={r['trades']:3d} | wr={r['wr']:4.1f}%")


# ==============================================================================
# ЭКСПЕРИМЕНТ 4: Pure-Spot Fixed-Income Rate-Cycle Rotation + ВДО (RUCBHYTR) Audit
# ==============================================================================
def run_pure_spot_fixed_income(benchmarks: dict, safe_tmon: dict, safe_sbfr: dict, safe_lqdt: dict) -> None:
    print("\n=== ЭКСПЕРИМЕНТ 4: PURE-SPOT ОБЛИГАЦИИ, ВДО (RUCBHYTR) И РОТАЦИЯ ПО ЦИКЛУ СТАВКИ ЦБ ===")
    dates = sorted(benchmarks["IMOEX"].keys())
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    def ffill(raw: dict[str, float], drag: float = 0.0) -> dict[str, float]:
        out = {}; lv = None; pdt = None; dm = 1.0
        for d in dates:
            if d in raw: lv = raw[d]
            if lv is not None:
                cdt = date.fromisoformat(d)
                if pdt and drag > 0: dm *= 1.0 - drag * ((cdt - pdt).days / 365.0)
                pdt = cdt; out[d] = lv * dm
        return out

    hy = ffill({d: r["close"] for d, r in load_ma("IDX_RUCBHYTR").items()}, 0.005)
    cb = ffill({d: r["close"] for d, r in load_ma("IDX_RUCBTRNS").items()}, 0.005)
    ofz10 = ffill({d: r["close"] for d, r in load_ma("IDX_RUGBITR10Y").items()}, 0.001)
    rgbi = ffill({d: r["close"] for d, r in load_ma("IDX_RGBI").items()}, 0.0)
    rufl = ffill({d: r["close"] for d, r in load_ma("IDX_RUFLCBTR").items()}, 0.002)
    tbru = ffill({d: r["close"] for d, r in load_ma("ETF_TBRU").items()}, 0.0)
    tofz = ffill({d: r["close"] for d, r in load_ma("ETF_TOFZ").items()}, 0.0)
    sbgb = ffill({d: r["close"] for d, r in load_ma("ETF_SBGB").items()}, 0.0)

    # Посмотрим годовые доходности ВДО (RUCBHYTR) и флоатеров!
    print("  Годовые доходности (брутто до НДФЛ):")
    for nm, ser in [("ВДО (RUCBHYTR)", hy), ("Флоатеры (RUFLCBTR)", rufl), ("БПИФ SBFR", safe_sbfr), ("БПИФ TBRU@", tbru), ("ОФЗ 10Y (RUGBITR10Y)", ofz10), ("БПИФ LQDT", safe_lqdt), ("БПИФ TMON@", safe_tmon)]:
        by_y = defaultdict(list)
        for d in dates:
            if d in ser: by_y[int(d[:4])].append(ser[d])
        cells = []
        pv = None
        for y in range(2021, 2027):
            if y in by_y and len(by_y[y]) >= 20:
                sv = pv if pv else by_y[y][0]
                cells.append(f"{y}:{(by_y[y][-1]/sv-1)*100:+5.1f}%")
                pv = by_y[y][-1]
            else:
                cells.append(f"{y}:  n/a")
                if y in by_y: pv = by_y[y][-1]
        print(f"    {nm:<22s} | " + " | ".join(cells))

    # Симулятор ротации строго с 1-дневным лагом сигнала (решение по close[idx-1], исполнение по close[idx]!)
    def sim_fi(sd: str, ed: str, policy: str, safe_s: dict, lbl: str) -> dict:
        sidx = [i for i, d in enumerate(dates) if sd <= d <= ed]
        # Собираем единую карту активов
        all_a = {"SAFE": safe_s, "HY": hy, "CB": cb, "OFZ10": ofz10, "TBRU": tbru, "SBGB": sbgb, "TOFZ": tofz}
        hold = {"SAFE": 300_000.0}
        basis = {"SAFE": 300_000.0}
        real_y = loss_c = 0.0
        eq = []
        prev_yr = None
        rebs = 0

        for pos_i, idx in enumerate(sidx):
            d = dates[idx]; cur_yr = int(d[:4])
            if pos_i > 0:
                pd = dates[sidx[pos_i - 1]]
                for k in list(hold):
                    p1, p0 = all_a[k].get(d), all_a[k].get(pd)
                    if p1 and p0 and p0 > 0: hold[k] *= p1 / p0
            if prev_yr and cur_yr != prev_yr:
                if real_y > 0:
                    u = min(real_y, loss_c); loss_c -= u
                    tx = (real_y - u) * 0.13
                    tot = sum(hold.values())
                    if tot > 0 and tx > 0:
                        sc = max(0.0, (tot - tx) / tot)
                        for k in hold: hold[k] *= sc; basis[k] *= sc
                else:
                    loss_c += -real_y
                real_y = 0.0
            prev_yr = cur_yr

            # Ребалансировка раз в 10 торговых дней (раз в 2 недели), СИГНАЛ СТРОГО НА idx-1 (без lookahead!)
            if pos_i % 10 == 0 and idx >= 70:
                sig_i = idx - 1
                sd_sig = dates[sig_i]
                r_now = pb.get_rate_pct(sd_sig, rusfar_dates, rusfar_map)
                r_63 = pb.get_rate_pct(dates[sig_i - 63], rusfar_dates, rusfar_map)
                rate_cutting = (r_now < r_63 - 0.5)
                rgbi_sma50 = statistics.mean(rgbi[dates[k]] for k in range(sig_i - 49, sig_i + 1) if dates[k] in rgbi)
                rgbi_up = (sd_sig in rgbi and rgbi[sd_sig] > rgbi_sma50)
                hy_up = False
                if sd_sig in hy and dates[sig_i - 49] in hy:
                    hy_sma = statistics.mean(hy[dates[k]] for k in range(sig_i - 49, sig_i + 1) if dates[k] in hy)
                    hy_up = hy[sd_sig] > hy_sma

                tgt = {}
                if policy == "100_SAFE":
                    tgt = {"SAFE": 1.0}
                elif policy == "100_HY_BH":
                    tgt = {"HY": 1.0} if d in hy else {"SAFE": 1.0}
                elif policy == "HY_GUARD":
                    tgt = {"HY": 1.0} if (d in hy and hy_up) else {"SAFE": 1.0}
                elif policy == "BARBEL_SAFE_HY":
                    tgt = {"SAFE": 0.5, "HY": 0.5} if (d in hy and hy_up) else {"SAFE": 1.0}
                elif policy == "RATE_CYCLE_OFZ":
                    # Если ЦБ снижает ставку и RGBI > SMA50 -> 50% OFZ10 + 50% SAFE; иначе 100% SAFE
                    tgt = {"OFZ10": 0.5, "SAFE": 0.5} if (rate_cutting and rgbi_up) else {"SAFE": 1.0}
                elif policy == "RATE_CYCLE_TBRU":
                    # Реальные БПИФы: при цикле снижения и росте RGBI -> 60% TBRU@ + 40% SAFE
                    tgt = {"TBRU": 0.6, "SAFE": 0.4} if (rate_cutting and rgbi_up and d in tbru) else {"SAFE": 1.0}
                elif policy == "RATE_CYCLE_COMBO":
                    # Реальные БПИФы + ВДО: 40% SAFE + 30% HY(если >SMA50) + 30% TBRU(если цикл снижения и RGBI>SMA50)
                    w_hy = 0.4 if (d in hy and hy_up) else 0.0
                    w_dur = 0.4 if (rate_cutting and rgbi_up and d in tbru) else 0.0
                    tgt = {"SAFE": 1.0 - w_hy - w_dur}
                    if w_hy > 0: tgt["HY"] = w_hy
                    if w_dur > 0: tgt["TBRU"] = w_dur

                tot = sum(hold.values())
                chg = False
                for k in set(hold) | set(tgt):
                    cv = hold.get(k, 0.0); tv = tot * tgt.get(k, 0.0); diff = tv - cv
                    if abs(diff) < tot * 0.03: continue
                    chg = True
                    fc = 0.0006 if k != "SAFE" else 0.0005
                    cost = abs(diff) * fc
                    if diff < 0:
                        sa = -diff; fr = min(1.0, sa / cv) if cv > 0 else 1.0
                        sb = basis.get(k, 0.0) * fr
                        real_y += (sa - cost) - sb
                        hold[k] = max(0.0, cv - sa); basis[k] = max(0.0, basis.get(k, 0.0) - sb)
                        if hold[k] < 1.0: hold.pop(k, None); basis.pop(k, None)
                    else:
                        hold[k] = cv + (diff - cost); basis[k] = basis.get(k, 0.0) + diff
                if chg: rebs += 1

            gross = sum(hold.values())
            unr = sum(hold[k] - basis.get(k, 0.0) for k in hold)
            dtax = max(0.0, real_y + unr - loss_c) * 0.13
            eq.append((d, gross - dtax))

        m = compute_metrics(eq, rusfar_dates, rusfar_map)
        m.update(label=lbl, rebs=rebs)
        return m

    for p_lbl, sd, ed, sf in [
        ("2022–2026 (5 ЛЕТ, ядро LQDT/TMON)", "2022-01-03", "2026-12-22", safe_lqdt),
        ("2025–2026 (2 ГОДА, ядро SBFR)", "2025-01-01", "2026-12-22", safe_sbfr),
        ("2026 (1 ГОД, ядро SBFR)", "2026-01-01", "2026-12-22", safe_sbfr),
    ]:
        print(f"\n  [{p_lbl}] (300k ₽, −13% НДФЛ, 1-дн. лаг сигнала):")
        for pol, lbl in [
            ("100_SAFE", "FI0. 100% Ядро (SBFR / LQDT)"),
            ("100_HY_BH", "FI1. 100% ВДО (RUCBHYTR B&H)"),
            ("HY_GUARD", "FI2. 100% ВДО с фильтром >SMA50 -> Ядро"),
            ("BARBEL_SAFE_HY", "FI3. 50% Ядро + 50% ВДО (>SMA50)"),
            ("RATE_CYCLE_OFZ", "FI4. Цикл ЦБ (RUSFAR↓ & RGBI↑ -> 50% ОФЗ10Y)"),
            ("RATE_CYCLE_TBRU", "FI5. Цикл ЦБ (RUSFAR↓ & RGBI↑ -> 60% TBRU@)"),
            ("RATE_CYCLE_COMBO", "FI6. Комбо: Ядро + 40% ВДО + 40% TBRU@ (цикл)"),
        ]:
            r = sim_fi(sd, ed, pol, sf, lbl)
            print(f"    {r['label']:<46s} | Итог={r['final']:9,.0f} | CAGR={r['cagr']:+5.1f}% | MaxDD={r['max_dd']:+5.1f}% | Sh={r['sharpe_ex']:+5.2f} | реб={r['rebs']:2d}")
        t_ref = sim_fi(sd, ed, "100_SAFE", safe_tmon, "BENCH: 100% TMON@ (брокер. цена −13%)")
        print(f"    {t_ref['label']:<46s} | Итог={t_ref['final']:9,.0f} | CAGR={t_ref['cagr']:+5.1f}% | MaxDD={t_ref['max_dd']:+5.1f}% | Sh={t_ref['sharpe_ex']:+5.2f}")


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

    c_mx, m_mx = load_fut_clean("MX", ["9", "0", "1", "2", "3", "4", "5", "6", "7"])
    c_mm, m_mm = load_fut_clean("MM", ["2", "3", "4", "5", "6", "7"])
    safe_tmon = build_safe_series(dates, rusfar_dates, rusfar_map, "TMON_REAL")
    safe_lqdt = build_safe_series(dates, rusfar_dates, rusfar_map, "LQDT_REAL")
    safe_sbfr = build_safe_series(dates, rusfar_dates, rusfar_map, "SBFR_REAL")

    # ==========================================================================
    # ЭКСПЕРИМЕНТ 1: H3_Pre vs H3_Post, адаптивный порог min(5%, 0.5*R), и кривая выхода вокруг отсечки!
    # ==========================================================================
    print("=== ЭКСПЕРИМЕНТ 1: ВСЕРЕЖИМНЫЙ АДАПТИВНЫЙ ХЕДЖ + PRE vs POST НА ОДНОЙ ВЫБОРКЕ ===")
    for p_lbl, sd, ed, use_mm, sf, sc in [
        ("2018-07..2021-12 (НИЗКИЕ СТАВКИ 4-7.5%, MIX)", "2018-07-02", "2021-12-30", False, safe_tmon, 0.0002),
        ("2022-04..2026-12 (OOS, ВЫСОКИЕ СТАВКИ, MXI)", "2022-04-01", "2026-12-22", True, safe_tmon, 0.0002),
        ("2018-07..2026-12 (ВСЕ 8.5 ЛЕТ ЦИКЛА, MIX)", "2018-07-02", "2026-12-22", False, safe_tmon, 0.0002),
        ("2025-2026 (2 ГОДА, РЕАЛЬНЫЙ SBFR + ЦЕЛЫЕ MXI)", "2025-01-01", "2026-12-22", True, safe_sbfr, 0.0006),
        ("2026 (1 ГОД, РЕАЛЬНЫЙ SBFR + ЦЕЛЫЕ MXI)", "2026-01-01", "2026-12-22", True, safe_sbfr, 0.0006),
    ]:
        cu, mu = (c_mm, m_mm) if use_mm else (c_mx, m_mx)
        disc = use_mm and sd >= "2025-01-01"
        print(f"\n  [{p_lbl}]")
        specs = [
            ("1. H3_Pre  (div 5-15%, б/SMA, cum-2)", "fixed_5", False, "cum-2", "fixed_1.0"),
            ("2. H3_Post (div 5-15%, б/SMA, ex_close!)", "fixed_5", False, "ex_0", "fixed_1.0"),
            ("3. H3_Post_SMA (div 5-15%, >SMA50, ex_close)", "fixed_5", True, "ex_0", "fixed_1.0"),
            ("4. H4_Post (div/R>=0.5, >SMA50, ex_close)", "y_to_r_05", True, "ex_0", "fixed_1.0"),
            ("5. ADAPT_Pre  (min(5%,0.5R), б/SMA, cum-2)", "adapt_min", False, "cum-2", "fixed_1.0"),
            ("6. ADAPT_Post (min(5%,0.5R), б/SMA, ex_close)", "adapt_min", False, "ex_0", "fixed_1.0"),
            ("7. ADAPT_Post_SMA (min(5%,0.5R), >SMA50, ex)", "adapt_min", True, "ex_0", "fixed_1.0"),
        ]
        for lbl, fm, sma, xo, hp in specs:
            r = sim_hedged_variant(events, cancelled, candles_map, benchmarks, cu, mu, sf, sd, ed, fm, sma, xo, hp, disc, 5, sc, label=lbl)
            print(f"    {r['label']:<46s} | Итог={r['final']:9,.0f} | CAGR={r['cagr']:+5.1f}% | MaxDD={r['max_dd']:+5.1f}% | Sh={r['sharpe_ex']:+5.2f} | tr={r['trades']:3d} | wr={r['wr']:4.1f}%")

    # Кривая альфы по точке выхода вокруг отсечки на единой выборке div 5-15% (2022-2026 OOS & 2018-2026)
    print("\n  Профиль выхода вокруг отсечки (div 5-15%, б/SMA, 1.0x MXI, OOS 2022-2026 vs 2018-2026):")
    for xo in ["cum-5", "cum-2", "cum-1", "cum_0", "ex_0", "ex+3", "ex+5"]:
        r_oos = sim_hedged_variant(events, cancelled, candles_map, benchmarks, c_mm, m_mm, safe_tmon, "2022-04-01", "2026-12-22", "fixed_5", False, xo, "fixed_1.0", False, 5, 0.0002)
        r_all = sim_hedged_variant(events, cancelled, candles_map, benchmarks, c_mx, m_mx, safe_tmon, "2018-07-02", "2026-12-22", "fixed_5", False, xo, "fixed_1.0", False, 5, 0.0002)
        r_25 = sim_hedged_variant(events, cancelled, candles_map, benchmarks, c_mm, m_mm, safe_sbfr, "2025-01-01", "2026-12-22", "fixed_5", False, xo, "fixed_1.0", True, 5, 0.0006)
        print(f"    exit={xo:<6s} | 2018-26: CAGR={r_all['cagr']:+5.1f}% DD={r_all['max_dd']:+5.1f}% Sh={r_all['sharpe_ex']:+5.2f} | OOS 22-26: CAGR={r_oos['cagr']:+5.1f}% DD={r_oos['max_dd']:+5.1f}% Sh={r_oos['sharpe_ex']:+5.2f} | 25-26 SBFR: CAGR={r_25['cagr']:+5.1f}% DD={r_25['max_dd']:+5.1f}%")

    # ==========================================================================
    # ЭКСПЕРИМЕНТ 2: Бета-нейтральный хедж (beta_60d) vs Фиксированный 0.8/1.0/1.2 vs Режимный
    # ==========================================================================
    print("\n=== ЭКСПЕРИМЕНТ 2: БЕТА-НЕЙТРАЛЬНЫЙ И РЕЖИМНЫЙ ХЕДЖ (на базе ADAPT_Post и H3_Pre) ===")
    for base_lbl, fm, xo in [("ADAPT_Post (min(5%,0.5R), ex_close)", "adapt_min", "ex_0"), ("H3_Pre (div 5-15%, cum-2)", "fixed_5", "cum-2")]:
        print(f"  База: {base_lbl}")
        for hp in ["none", "fixed_0.8", "fixed_1.0", "fixed_1.2", "beta_60d", "regime_05_10"]:
            r1 = sim_hedged_variant(events, cancelled, candles_map, benchmarks, c_mx, m_mx, safe_tmon, "2018-07-02", "2021-12-30", fm, False, xo, hp, False, 5, 0.0002)
            r2 = sim_hedged_variant(events, cancelled, candles_map, benchmarks, c_mm, m_mm, safe_tmon, "2022-04-01", "2026-12-22", fm, False, xo, hp, False, 5, 0.0002)
            r3 = sim_hedged_variant(events, cancelled, candles_map, benchmarks, c_mm, m_mm, safe_sbfr, "2025-01-01", "2026-12-22", fm, False, xo, hp, False, 5, 0.0006)
            print(f"    hedge={hp:<13s} | IS 18-21: {r1['cagr']:+5.1f}% (DD {r1['max_dd']:+5.1f}%) | OOS 22-26: {r2['cagr']:+5.1f}% (DD {r2['max_dd']:+5.1f}%, Sh {r2['sharpe_ex']:+4.2f}) | 25-26 SBFR: {r3['cagr']:+5.1f}% (DD {r3['max_dd']:+5.1f}%)")

    # Эксперимент 3 и 4
    run_post_gap_study(events, candles_map, benchmarks, c_mx, m_mx, safe_tmon, safe_sbfr)
    run_pure_spot_fixed_income(benchmarks, safe_tmon, safe_sbfr, safe_lqdt)


if __name__ == "__main__":
    main()
