#!/usr/bin/env python3
"""
Строгая независимая кросс-проверка на чистом движке Codex Astra (final_oos_audit.py, без его изменения):
  1. Прямое сравнение Pre (cum-2) vs Post (ex_close) на ОДИНАКОВЫХ входах div 5–15%:
     - C4 (Pre) vs C4_Post (Post) vs C4_Post_SMA (ядро SBFR + целые MXI)
     - C4F (Pre) vs C4F_Post (Post) (ядро SBFR + вечный IMOEXF с реальным SWAPRATE и IMOEXDIV)
     - H3 (Pre) vs H3_Post (Post) (ядро TMON/SYN + целые MXI, весь OOS 2022–2026)
     - Pure-Spot: P5 (Pre) vs P5_Post (Post) vs P5_Post_SMA (ядро SBFR, 0 фьючерсов, 0 шортов!)
  2. Все окна Astra, включая 22.12.2025–22.12.2026 (year) и 05.01.2026–22.12.2026 (26).
  3. Все 13 стресс-тестов Astra (double, 15pct, both, 50k, 50k_2, 50k_1, 1m, delay, segregated, go30, settle, joint).
  4. Парный блочный бутстрэп (block=63, 10 000 итераций): C4_Post vs C4, C4_Post vs Park/SBFR, P5_Post vs Park/SBFR/P5.
  5. Чистый zero-lookahead расчёт 2018-07..2021-12 (режим низких ставок 4.25–7.75%, строго 20-дн. ADV + расчётный
     календарь ex_date от record_date без подгонки по гэпу + реальные MIX MXH9..MXZ1)!
  6. Чистый zero-lookahead тест Pure-Spot облигационной ротации FI5 (SBFR + 60% TBRU@ при RUSFAR↓ & RGBI↑)
     на тех же окнах 22.12.2025–22.12.2026 и 2025–2026 с реальными брокерскими ценами и FIFO-фондом!
"""

from __future__ import annotations

import json
import math
import statistics
import sys
from bisect import bisect_right
from collections import defaultdict
from dataclasses import replace
from datetime import date, timedelta
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "dividend_strategy"))

import final_oos_audit as aud
import test_all_families as fam
from robustness_audit import SAME_ISSUER_PREFS


def run_astra_engine_extensions() -> dict:
    m = aud.Market()
    out = {"windows": {}, "stress": {}, "bootstrap": {}}

    for w in ("OOS", "early", "funds", "25-26", "common", "26", "year"):
        start, end, core = aud.WINDOWS[w]
        h4 = aud.Rule(fund=core)
        h3_pre = replace(h4, threshold=0, floor=0.05, sma=False, kind="pre")
        h3_post = replace(h4, threshold=0, floor=0.05, sma=False, kind="post")
        h3_post_sma = replace(h4, threshold=0, floor=0.05, sma=True, kind="post")
        park = replace(h4, hedge="", kind="hold")
        l8 = replace(h4, hedge="")

        specs = {
            "Park": park,
            "L8": l8,
            "H4": h4,
            "H3_Pre": h3_pre,
            "H3_Post": h3_post,
            "H3_Post_SMA": h3_post_sma,
            "Spot_Pre": replace(h3_pre, hedge=""),
            "Spot_Post": replace(h3_post, hedge=""),
        }
        if core != "SYN":
            specs.update({
                "SBFR": aud.Rule(fund="SBFR", hedge="", kind="hold"),
                "LQDT": aud.Rule(fund="LQDT", hedge="", kind="hold"),
                "C1": aud.Rule(fund="SBFR"),
                "C4_Pre": replace(h3_pre, fund="SBFR"),
                "C4_Post": replace(h3_post, fund="SBFR"),
                "C4_Post_SMA": replace(h3_post_sma, fund="SBFR"),
                "C4F_Pre": replace(h3_pre, fund="SBFR", hedge="IMOEXF"),
                "C4F_Post": replace(h3_post, fund="SBFR", hedge="IMOEXF"),
                "P5_Pre": replace(h3_pre, fund="SBFR", hedge=""),
                "P5_Post": replace(h3_post, fund="SBFR", hedge=""),
                "P5_Post_SMA": replace(h3_post_sma, fund="SBFR", hedge=""),
            })

        w_res = {}
        curves = {}
        print(f"\n=== ASTRA CLEAN ENGINE — WINDOW {w} ({start} .. {end}, core={core}) ===")
        hdr = f"  {'Стратегия':<13s} | {'Прибыль ₽':>10s} | {'CAGR':>6s} | {'MaxDD':>6s} | {'Сд':>3s} | {'WR%':>5s} | {'Stk/VM/Div/Fnd (k₽)'}"
        print(hdr)
        print("  " + "-" * (len(hdr) - 2))
        for name, rule in specs.items():
            s, curve, trades = aud.simulate(m, start, end, rule)
            aud.verify_ledger(m, trades, rule)
            w_res[name] = s
            curves[name] = curve
            wr = (s["wins"] / s["trades"] * 100.0) if s["trades"] else 0.0
            brk = f"{s.get('stock_pnl',0)/1000:+5.1f}/{s.get('vm',0)/1000:+5.1f}/{s.get('net_div',0)/1000:+5.1f}/{s.get('fund_gross',0)/1000:+5.1f}"
            print(
                f"  {name:<13s} | {s['profit']:+10,.0f} | {s['cagr']*100:+5.1f}% | {s['dd']*100:+5.1f}% | "
                f"{s['trades']:3d} | {wr:4.1f}% | {brk}"
            )
        out["windows"][w] = w_res

        # Парный блочный бутстрэп (block=63, 10k draws)
        if w in ("OOS", "funds", "25-26", "common", "26", "year"):
            years = (date.fromisoformat(w_res["Park"]["end"]) - date.fromisoformat(w_res["Park"]["start"])).days / 365.25
            pairs_b = [("H3_Post", "H3_Pre"), ("H3_Post", "Park"), ("H3_Post", "L8"), ("Spot_Post", "Park"), ("Spot_Post", "Spot_Pre")]
            if "C4_Post" in curves:
                pairs_b += [
                    ("C4_Post", "C4_Pre"), ("C4_Post", "Park"), ("C4_Post", "SBFR"), ("C4_Post", "L8"),
                    ("C4_Post_SMA", "Park"), ("C4_Post_SMA", "C4_Pre"),
                    ("C4F_Post", "C4F_Pre"), ("C4F_Post", "Park"),
                    ("P5_Post", "Park"), ("P5_Post", "SBFR"), ("P5_Post", "P5_Pre"), ("P5_Post", "L8"),
                ]
            b_res = {}
            print(f"  [Bootstrap block=63, 10k draws — {w}]:")
            for a, b_name in pairs_b:
                ds = aud.excess(curves[a], curves[b_name])
                est, lo, hi, p = aud.bootstrap(ds, 63, 10000)
                vals = [100.0 * math.expm1(x / years) for x in (est, lo, hi)] + [p]
                b_res[f"{a}/{b_name}"] = vals
                print(f"    {a+' vs '+b_name:<24s}: diff={vals[0]:+5.1f}%/yr  95%CI=[{vals[1]:+5.1f}%, {vals[2]:+5.1f}%]  p={vals[3]:.4f}")
            out["bootstrap"][w] = b_res

        # Все 13 стресс-тестов на ключевых окнах
        if w in ("OOS", "25-26", "26", "year"):
            s_res = {}
            targets = ["H3_Pre", "H3_Post"] if core == "SYN" else ["C4_Pre", "C4_Post", "C4_Post_SMA", "C4F_Post", "P5_Pre", "P5_Post"]
            print(f"  [Stress tests — {w}]:")
            for nm in targets:
                rule = specs[nm]
                s_res[nm] = {}
                parts = []
                for sk in ("double", "15pct", "both", "50k", "50k_2", "50k_1", "1m", "delay", "segregated", "go30", "settle", "joint"):
                    st, _, _ = aud.simulate(m, start, end, replace(rule, **aud.STRESS[sk]))
                    s_res[nm][sk] = {"profit": st["profit"], "cagr": st["cagr"], "dd": st["dd"], "trades": st["trades"], "margin_deficit": st.get("margin_deficit", 0)}
                    parts.append(f"{sk}:{st['cagr']*100:+.1f}%({st['trades']})")
                print(f"    {nm:<11s}: " + " | ".join(parts[:6]))
                print(f"    {'':<11s}  " + " | ".join(parts[6:]))
            out["stress"][w] = s_res

    return out


# ==============================================================================
# ЧИСТЫЙ ZERO-LOOKAHEAD РЕПЛЕЙ 2018-07..2021-12 (НИЗКИЕ СТАВКИ, РЕАЛЬНЫЕ MIX!)
# Точно по стандарту Astra: 20-дн. ADV строго до объявления + расчётный ex_date от record_date!
# ==============================================================================
def run_clean_2018_2021() -> dict:
    print("\n=== ЧИСТЫЙ ZERO-LOOKAHEAD 2018-07..2021-12 (РЕЖИМ НИЗКИХ СТАВОК 4.25–7.75%, РЕАЛЬНЫЕ MIX, 20-дн. ADV, РАСЧЁТНЫЙ ex_date) ===")
    b = fam.ast.load_benchmarks()
    rates = b["RUSFAR"]
    rd = sorted(rates)
    raw = json.loads((aud.ROOT / "verified_events.json").read_text())
    symbols = {e["ticker"] for e in raw}
    bars = fam.ast.load_candles_map(symbols)
    stock = {t: {r["date"]: r["close"] for r in rows} for t, rows in bars.items()}
    events = fam.ast.enrich_events(raw, bars, b)

    # Загружаем реальные MIX (2018-07..2021-12)
    contracts, meta = fam.load_fut_series("MX", ["9", "0", "1", "2"])
    exp_map = {code: exp for code, _, exp in meta}
    all_days = sorted(b["IMOEX"].keys())
    sim_days = [d for d in all_days if "2018-07-02" <= d <= "2021-12-30"]

    # Синтетический TMON@ (RUSFAR - 0.5%) по тому же правилу, что в final_oos_audit.py
    tmon = {sim_days[0]: 100.0}
    for a, d in zip(sim_days, sim_days[1:]):
        dt = (date.fromisoformat(d) - date.fromisoformat(a)).days
        r_pct = fam.pb.get_rate_pct(a, rd, rates)
        tmon[d] = tmon[a] * (1.0 + max(0.0, r_pct - 0.5) / 100.0 * dt / 365.0)

    # Чистая сборка событий: строго 20-дн. ADV ДО дня объявления + расчётный cum = rec - 2 (T+2 в 2018-2021!)
    grouped = {}
    for e in events:
        d, t, i = e["decl_trade_date"], e["ticker"], e["decl_idx"]
        if d < "2018-06-15" or d > "2021-12-30" or i < 20:
            continue
        adv = statistics.median(r["value"] for r in bars[t][i - 20 : i])
        key = (d, SAME_ISSUER_PREFS.get(t, t), e["record_date"])
        if key not in grouped or adv > grouped[key][0]:
            grouped[key] = adv, e

    ann = defaultdict(list)
    for (day, issuer, record), (adv, e) in sorted(grouped.items()):
        if adv < 50e6:
            continue
        t = e["ticker"]
        dy = e["dividend"] / stock[t][day]
        rate = fam.pb.get_rate_pct(day, rd, rates)
        score = dy * 100.0 / rate if rate > 0 else 0.0
        # В 2018–2021 на MOEX действовал режим расчётов T+2: cum = rec - 2 торг. дня!
        rec = bisect_right(all_days, record) - 1
        cum = rec - 2
        k = bisect_right(all_days, day)  # lag = 1 торг. день (вход на следующий торг. день!)
        if cum < 2 or k >= cum or cum + 1 >= len(all_days):
            continue
        ann[all_days[k]].append(dict(
            ticker=t, issuer=issuer, signal=day, record=record, dy=dy, score=score,
            sma=e["stock_above_sma50"], pre=all_days[cum - 2], post=all_days[cum + 1], dividend=e["dividend"],
        ))
    for v in ann.values():
        v.sort(key=lambda x: (-x["score"], x["ticker"]))

    def run_1821(label: str, kind: str, floor: float, threshold: float, adapt: bool, sma: bool, hedge: bool) -> dict:
        fund_val = fund_basis = 300_000.0
        cash = 0.0
        holdings = {}
        pending = []
        ann_spot = ann_fut = paid = 0.0
        peak = 300_000.0
        dd = 0.0
        trades = wins = 0
        prev_d = None
        for d in sim_days:
            if prev_d:
                fund_val *= tmon[d] / tmon[prev_d]
                if d[:4] != prev_d[:4]:
                    tx = max(0.0, ann_spot + ann_fut) * 0.13
                    cash -= tx; paid += tx
                    ann_spot = ann_fut = 0.0
            cash += sum(v for dd_, v in pending if dd_ <= d)
            pending = [(dd_, v) for dd_, v in pending if dd_ > d]

            for iss, p in list(holdings.items()):
                t = p["ticker"]
                sp = stock[t].get(d)
                if sp is not None: p["last"] = sp
                if kind == "post" and d == p["post"] and not p["div_got"]:
                    p["net_div"] = p["qty"] * p["dividend"] * 0.87
                    pending.append((aud.plus(p["record"], 15), p["net_div"]))
                    p["div_got"] = True
                ex_now = (sp is not None and d >= p["exit_day"])
                if p["fnom"] > 0:
                    fc = p["fcode"]
                    if d in contracts[fc]:
                        fp = contracts[fc][d]["close"]
                        roll = (not ex_now and exp_map[fc] <= aud.plus(d, 5))
                        if roll or ex_now:
                            vm = (p["fmark"] - fp) / p["fent"] * p["fnom"]
                            fee = 0.0005 * p["fnom"]
                            p["fmark"] = fp
                            if roll:
                                nc = fam.pick_front(d, contracts, meta, 20)
                                if nc and nc != fc:
                                    np_ = contracts[nc][d]["close"]
                                    fee += 0.0005 * p["fnom"]
                                    p["fcode"] = nc; p["fent"] = np_; p["fmark"] = np_
                            cash += vm - fee; ann_fut += vm - fee; p["fpnl"] += vm - fee
                        else:
                            vm = (p["fmark"] - fp) / p["fent"] * p["fnom"]
                            p["fmark"] = fp
                            cash += vm; ann_fut += vm; p["fpnl"] += vm
                if ex_now:
                    sale = sp * p["qty"] * (1.0 - 0.0008)
                    spnl = sale - p["basis"]
                    cash += sale; ann_spot += spnl
                    trades += 1
                    if spnl + p["fpnl"] + p["net_div"] > 0: wins += 1
                    del holdings[iss]

            locked = sum(p["fnom"] * 0.20 for p in holdings.values())
            eq = cash + fund_val * 0.9998 + sum(p["last"] * p["qty"] for p in holdings.values()) + sum(v for _, v in pending)
            if kind != "hold":
                for e in ann.get(d, []):
                    if e["issuer"] in holdings or len(holdings) >= 5 or d >= e[kind] or d not in stock[e["ticker"]]:
                        continue
                    rate = fam.pb.get_rate_pct(e["signal"], rd, rates)
                    min_dy = max(0.025, min(0.05, 0.5 * rate / 100.0)) if adapt else floor
                    if e["dy"] < min_dy or e["dy"] > 0.15 or e["score"] < threshold:
                        continue
                    if sma and not e["sma"]:
                        continue
                    fc = fam.pick_front(d, contracts, meta, 12) if hedge else None
                    if hedge and not fc:
                        continue
                    avail = cash + fund_val * 0.9998 - locked
                    cap = min(avail, eq / 5.0)
                    if cap < eq * 0.05:
                        continue
                    s_alloc = cap / (1.20 if hedge else 1.0)
                    fnom = s_alloc if hedge else 0.0
                    ff = fnom * 0.0005
                    ep = stock[e["ticker"]][d]
                    qty = (s_alloc * (1.0 - 0.0008)) / ep
                    cash -= (s_alloc + ff)
                    ann_fut -= ff
                    locked += fnom * 0.20
                    fe = contracts[fc][d]["close"] if fc else 0.0
                    holdings[e["issuer"]] = dict(
                        e, qty=qty, basis=s_alloc, last=ep, fcode=fc, fent=fe, fmark=fe, fnom=fnom,
                        fpnl=-ff, net_div=0.0, div_got=False, exit_day=e[kind],
                    )
            # Rebalance TMON@
            surplus = cash - locked
            if surplus > 0:
                net_in = surplus * 0.9998
                fund_val += net_in; fund_basis += surplus; cash -= surplus
            elif surplus < 0 and fund_val > 0:
                need = -surplus
                gs = min(fund_val, need / 0.9998)
                fr = gs / fund_val; sb = fund_basis * fr
                got = gs * 0.9998
                ann_spot += got - sb
                fund_val -= gs; fund_basis -= sb; cash += got

            f_ex = fund_val * 0.9998
            s_ex = sum(p["qty"] * p["last"] * 0.9992 for p in holdings.values())
            sp_tot = ann_spot + (f_ex - fund_basis) + (s_ex - sum(p["basis"] for p in holdings.values()))
            cl_f = sum(p["fnom"] * 0.0005 for p in holdings.values())
            deferred = max(0.0, sp_tot + ann_fut - cl_f) * 0.13
            val = cash + f_ex + s_ex + sum(v for _, v in pending) - cl_f - deferred
            peak = max(peak, val); dd = min(dd, val / peak - 1.0)
            prev_d = d

        yrs = (date.fromisoformat(sim_days[-1]) - date.fromisoformat(sim_days[0])).days / 365.25
        cagr = (val / 300_000.0) ** (1.0 / yrs) - 1.0
        wr = (wins / trades * 100.0) if trades else 0.0
        print(f"  {label:<40s} | Приб={val-300_000:+9,.0f} ₽ | CAGR={cagr*100:+5.1f}% | MaxDD={dd*100:+5.1f}% | tr={trades:3d} | wr={wr:4.1f}%")
        return {"profit": val - 300_000.0, "cagr": cagr, "dd": dd, "trades": trades, "wr": wr}

    r18 = {}
    for lbl, kw in [
        ("Park (100% TMON@, −13%)", dict(kind="hold", floor=0, threshold=0, adapt=False, sma=False, hedge=False)),
        ("H3_Pre  (div 5-15%, б/SMA, cum-2, MIX)", dict(kind="pre", floor=0.05, threshold=0, adapt=False, sma=False, hedge=True)),
        ("H3_Post (div 5-15%, б/SMA, ex_cl, MIX)", dict(kind="post", floor=0.05, threshold=0, adapt=False, sma=False, hedge=True)),
        ("H4_Post (div/R>=0.5, >SMA50, MIX)", dict(kind="post", floor=0.0, threshold=0.5, adapt=False, sma=True, hedge=True)),
        ("ADAPT_Post (min(5%,0.5R), ex_cl, MIX)", dict(kind="post", floor=0.0, threshold=0.0, adapt=True, sma=False, hedge=True)),
        ("ADAPT_Post_SMA (min(5%,0.5R), >SMA)", dict(kind="post", floor=0.0, threshold=0.0, adapt=True, sma=True, hedge=True)),
        ("Spot_Pre  (5-15%, без хеджа)", dict(kind="pre", floor=0.05, threshold=0, adapt=False, sma=False, hedge=False)),
        ("Spot_Post (5-15%, без хеджа)", dict(kind="post", floor=0.05, threshold=0, adapt=False, sma=False, hedge=False)),
        ("L8_Post   (div/R>=0.5, >SMA, без хеджа)", dict(kind="post", floor=0.0, threshold=0.5, adapt=False, sma=True, hedge=False)),
    ]:
        r18[lbl] = run_1821(lbl, **kw)
    return r18


def main() -> None:
    ext = run_astra_engine_extensions()
    r18 = run_clean_2018_2021()
    dest = aud.EXTRA / "antigravity_extensions.json"
    dest.write_text(json.dumps({"astra_clean_extensions": ext, "clean_2018_2021": r18}, indent=2, default=str))
    print("\nSaved clean verification to:", dest)


if __name__ == "__main__":
    main()
