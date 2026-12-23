#!/usr/bin/env python3
"""
Сравнение дивидендной стратегии с текущей интрадей-стратегией счёта «ИИ Торговля» (2306508045):
- Воспроизводит логику internal/signals/scanner.go (MTF VWAP/EMA21 Pullback + TMON@ cash parking,
  тариф Премиум 0.04% за сторону на акции + спред, 0% на TMON@, 8 тикеров whitelist).
- 1) Калибровка на точных 5m+15m (из 1m свечей MOEX ISS) за боевой период 07.12-23.12.2026.
- 2) Полный 2-летний (2025-2026) и 2026-годовой бэктест интрадей-стратегии на 10m/30m свечах MOEX ISS
     (плюс проверка 1m->5m/15m за 4-й кв. 2026) на 300 000 ₽ на обычном счёте (13% НДФЛ).
- 3) Прямое сравнение с дивидендной стратегией (L8 Pre, L8 Post ex_close, L7 Pre) на том же тарифе
     Премиум (0.04% комиссия + 0.04% проскальзывание = 0.08% на сторону) за 2025, 2026 и 2025-2026 гг.
"""

from __future__ import annotations

import concurrent.futures
import json
import math
import os
import statistics
import sys
import time
import urllib.request
from collections import defaultdict
from datetime import date, datetime, timedelta
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import analyze_strategies as ast
import portfolio_backtest as pb
from robustness_audit import CANCELLED_EVENTS_SPEC, deduplicate_issuer_classes

CACHE_DIR = ast.DATA_DIR / "intraday_ai"
WHITELIST = ["SBER", "GAZP", "T", "VTBR", "NVTK", "ROSN", "GMKN", "YDEX"]
USER_AGENT = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)"


def fetch_moex_intraday(secid: str, date_from: str, date_till: str, interval: int) -> list[list]:
    """Качает свечи MOEX ISS (interval=10 или 1) с пагинацией по start."""
    all_rows = []
    start = 0
    while True:
        url = (
            f"https://iss.moex.com/iss/engines/stock/markets/shares/boards/TQBR/"
            f"securities/{secid}/candles.json?from={date_from}&till={date_till}"
            f"&interval={interval}&start={start}&iss.meta=off"
        )
        for att in range(3):
            try:
                req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
                with urllib.request.urlopen(req, timeout=20) as r:
                    data = json.loads(r.read().decode("utf-8"))
                break
            except Exception:
                if att == 2:
                    raise
                time.sleep(0.5 * (att + 1))
        rows = data.get("candles", {}).get("data", [])
        if not rows:
            break
        all_rows.extend(rows)
        if len(rows) < 500:
            break
        start += len(rows)
    return all_rows


def load_or_fetch_intraday(secid: str, tag: str, date_from: str, date_till: str, interval: int) -> list[dict]:
    CACHE_DIR.mkdir(parents=True, exist_ok=True)
    p = CACHE_DIR / f"{secid}_{tag}_{interval}m.json"
    if p.exists():
        raw = json.loads(p.read_text())
    else:
        raw = fetch_moex_intraday(secid, date_from, date_till, interval)
        p.write_text(json.dumps(raw))
    out = []
    for o, c, h, l, val, vol, beg, end in raw:
        if o is None or c is None or o <= 0 or c <= 0:
            continue
        # beg формат: "2026-01-05 10:00:00" (МСК время!)
        dt_str = beg[:10]
        if date.fromisoformat(dt_str).weekday() >= 5:
            continue
        hhmm = int(beg[11:13]) * 60 + int(beg[14:16])
        out.append(
            {
                "ts": beg,
                "date": dt_str,
                "min": hhmm,
                "open": float(o),
                "close": float(c),
                "high": float(h),
                "low": float(l),
                "vol": float(vol or 0.0),
            }
        )
    out.sort(key=lambda x: x["ts"])
    return out


def resample_bars(bars: list[dict], target_min: int) -> list[dict]:
    """Агрегирует 1m -> 5m/15m или 10m -> 30m строго в рамках торгового дня."""
    buckets: dict[tuple[str, int], list[dict]] = defaultdict(list)
    for b in bars:
        bm = (b["min"] // target_min) * target_min
        buckets[(b["date"], bm)].append(b)
    out = []
    for (d, bm), grp in sorted(buckets.items()):
        hh, mm = divmod(bm, 60)
        out.append(
            {
                "ts": f"{d} {hh:02d}:{mm:02d}:00",
                "date": d,
                "min": bm,
                "open": grp[0]["open"],
                "close": grp[-1]["close"],
                "high": max(x["high"] for x in grp),
                "low": min(x["low"] for x in grp),
                "vol": sum(x["vol"] for x in grp),
            }
        )
    return out


def precompute_indicators(bars: list[dict]) -> list[dict]:
    """Точная копия индикаторов internal/signals/indicators.go: SessionVWAP, EMA9/21/50, RSI14, ATR14, VolRatio20."""
    n = len(bars)
    res = [None] * n
    # EMA state
    k9, k21, k50 = 2.0 / 10.0, 2.0 / 22.0, 2.0 / 51.0
    ema9 = ema21 = ema50 = 0.0
    # RSI14 Wilder RMA state
    avg_gain = avg_loss = 0.0
    prev_rsi = 0.0
    # ATR14 Wilder RMA state
    atr14 = 0.0
    tr_init = []
    gain_init = []
    loss_init = []
    # Session VWAP state (сброс на новый день МСК)
    cur_day = None
    sum_pv = 0.0
    sum_v = 0.0

    for i, b in enumerate(bars):
        c = b["close"]
        if b["date"] != cur_day:
            cur_day = b["date"]
            sum_pv = 0.0
            sum_v = 0.0
        if b["vol"] > 0:
            tp = (b["high"] + b["low"] + c) / 3.0
            sum_pv += tp * b["vol"]
            sum_v += b["vol"]
        vwap = (sum_pv / sum_v) if sum_v > 0 else 0.0

        # EMA init via SMA
        if i == 8:
            ema9 = sum(bars[k]["close"] for k in range(9)) / 9.0
        elif i > 8:
            ema9 = c * k9 + ema9 * (1.0 - k9)
        if i == 20:
            ema21 = sum(bars[k]["close"] for k in range(21)) / 21.0
        elif i > 20:
            ema21 = c * k21 + ema21 * (1.0 - k21)
        if i == 49:
            ema50 = sum(bars[k]["close"] for k in range(50)) / 50.0
        elif i > 49:
            ema50 = c * k50 + ema50 * (1.0 - k50)

        # RSI14 & ATR14
        rsi = 0.0
        if i >= 1:
            pc = bars[i - 1]["close"]
            diff = c - pc
            g = diff if diff > 0 else 0.0
            l = -diff if diff < 0 else 0.0
            tr = max(b["high"] - b["low"], abs(b["high"] - pc), abs(b["low"] - pc))
            if i <= 14:
                gain_init.append(g)
                loss_init.append(l)
                tr_init.append(tr)
                if i == 14:
                    avg_gain = sum(gain_init) / 14.0
                    avg_loss = sum(loss_init) / 14.0
                    atr14 = sum(tr_init) / 14.0
                    rsi = 100.0 if avg_loss == 0 else 100.0 - 100.0 / (1.0 + avg_gain / avg_loss)
            else:
                avg_gain = (avg_gain * 13.0 + g) / 14.0
                avg_loss = (avg_loss * 13.0 + l) / 14.0
                atr14 = (atr14 * 13.0 + tr) / 14.0
                rsi = 100.0 if avg_loss == 0 else 100.0 - 100.0 / (1.0 + avg_gain / avg_loss)

        atr_pct = (atr14 / c * 100.0) if (atr14 > 0 and c > 0) else 0.0

        # VolumeRatio (last bar vol / mean of prev 20 bars)
        vr = 0.0
        if i >= 20:
            prev_v = sum(bars[k]["vol"] for k in range(i - 20, i)) / 20.0
            vr = (b["vol"] / prev_v) if prev_v > 0 else 0.0

        res[i] = {
            "vwap": vwap,
            "ema9": ema9,
            "ema21": ema21,
            "ema50": ema50,
            "rsi": rsi,
            "prev_rsi": prev_rsi,
            "atr_pct": atr_pct,
            "vol_ratio": vr,
        }
        prev_rsi = rsi
    return res


def backtest_intraday_ai(
    low_bars_by_t: dict[str, list[dict]],
    hi_bars_by_t: dict[str, list[dict]],
    benchmarks: dict[str, dict[str, float]],
    start_date: str,
    end_date: str,
    initial_capital: float = 300_000.0,
    fee_bps: float = 4.0,       # Премиум 0.04% за сторону
    spread_bps: float = 3.0,    # Реалистичный спред 3 bps (0.03% на полный круг при покупке по ask и продаже по bid)
    step_min: int = 10,
    hi_step_min: int = 30,
    tax_rate: float = 0.13,
) -> dict:
    """
    Точный симулятор стратегии счёта «ИИ Торговля» (internal/signals/scanner.go):
    - До 3 открытых позиций, целевая доля 24% депозита, риск на сделку <= 0.60%.
    - Дневной лимит убытка -1.5% депозита или 3 стоп-лосса подряд.
    - Окно входов 10:00..18:00 МСК, принудительное закрытие EOD 18:35..18:55 МСК,
      time-stop >= 180 мин при PnL < +0.15%, кулдаун 15 мин после выхода.
    - Вне позиций (включая ночи и выходные) свободный кэш припаркован в TMON@ (RUSFAR - 0.5%, комиссия 0%).
    """
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    # Предрасчёт индикаторов на обоих таймфреймах
    low_ind = {t: precompute_indicators(bars) for t, bars in low_bars_by_t.items()}
    hi_ind = {t: precompute_indicators(bars) for t, bars in hi_bars_by_t.items()}

    # Индексация по времени
    hi_ts_idx: dict[str, dict[str, int]] = {}
    for t, bars in hi_bars_by_t.items():
        hi_ts_idx[t] = {b["ts"]: i for i, b in enumerate(bars)}

    # Собираем все уникальные метки времени (date, min) в [start_date..end_date] в осн. сессии 09:50..18:55
    timeline_map: dict[tuple[str, int], list[tuple[str, int]]] = defaultdict(list)
    for t, bars in low_bars_by_t.items():
        for i, b in enumerate(bars):
            if start_date <= b["date"] <= end_date and 590 <= b["min"] <= 1135:
                timeline_map[(b["date"], b["min"])].append((t, i))
    timeline = sorted(timeline_map.keys())

    # Масштаб ATR для 30m vs 15m (если тестируем 10m/30m, 30m ATR в sqrt(2) раз больше 15m ATR!)
    atr_scale = math.sqrt(15.0 / hi_step_min)

    cash = initial_capital
    positions: dict[str, dict] = {}
    last_sell_min: dict[str, tuple[str, int]] = {}
    cur_day = None
    prev_day_dt: date | None = None
    daily_pnl = 0.0
    consec_losses = 0
    day_start_eq = initial_capital

    tmon_gain_total = 0.0
    share_gross_pnl = 0.0
    share_fees_total = 0.0
    trades = []
    eq_daily: list[tuple[str, float]] = []
    peak_eq = initial_capital
    max_dd = 0.0

    # Указатели на последнюю закрытую свечу старшего ТФ для каждого тикера
    hi_ptr = {t: -1 for t in WHITELIST}
    hi_bars_len = {t: len(hi_bars_by_t[t]) for t in WHITELIST}

    side_cost = (fee_bps + 0.5 * spread_bps) / 10_000.0  # вход по ask (+0.5 spread + fee), выход по bid (-0.5 spread - fee)
    cost_rt_bps = 2.0 * fee_bps + 1.5 * spread_bps

    for (d, m) in timeline:
        # Новый торговый день: начисляем TMON@ за ночь/выходные на свободный кэш (в конце прошлого дня все акции закрыты!)
        if d != cur_day:
            if cur_day is not None:
                eq_daily.append((cur_day, cash))
                if cash > peak_eq:
                    peak_eq = cash
                max_dd = min(max_dd, cash / peak_eq - 1.0)
            cur_dt = date.fromisoformat(d)
            if prev_day_dt is not None and cash > 0:
                cal_d = (cur_dt - prev_day_dt).days
                r_pct = pb.get_rate_pct(d, rusfar_dates, rusfar_map)
                g = cash * max(0.0, r_pct - 0.5) / 100.0 * (cal_d / 365.0)
                cash += g
                tmon_gain_total += g
            prev_day_dt = cur_dt
            cur_day = d
            daily_pnl = 0.0
            consec_losses = 0
            day_start_eq = cash

        # Текущие бары по тикерам
        active_bars = dict(timeline_map[(d, m)])

        # 1. Выходы по открытым позициям (SL, EOD, TP, TIME_STOP)
        to_close = []
        for t, pos in positions.items():
            idx = active_bars.get(t)
            if idx is None:
                continue
            b = low_bars_by_t[t][idx]
            # Консервативный приоритет: сначала SL, затем EOD, затем TP, затем TIME_STOP
            if b["low"] <= pos["stop"]:
                xp = min(b["open"], pos["stop"])
                # Дополнительное проскальзывание на SL (~5 bps как в scanner.go -10 bps лимит)
                xp *= (1.0 - 0.0005)
                to_close.append((t, xp, "SL"))
            elif m >= 1110:  # >= 18:30 МСК -> EOD flatten (18:35..18:54)
                to_close.append((t, b["close"], "EOD"))
            elif b["high"] >= pos["tp"]:
                xp = max(b["open"], pos["tp"])
                to_close.append((t, xp, "TP"))
            elif (m - pos["entry_min"]) >= 180:
                cur_pnl_pct = (b["close"] / pos["ep"] - 1.0) * 100.0
                if cur_pnl_pct < 0.15:
                    to_close.append((t, b["close"], "TIME_STOP"))

        for t, xp, rsn in to_close:
            pos = positions.pop(t)
            gross_out = pos["shares"] * xp
            fee_out = gross_out * side_cost
            proceeds = gross_out - fee_out
            cash += proceeds
            pnl = proceeds - pos["cost_in"]
            gross_pnl = gross_out - pos["gross_in"]
            share_gross_pnl += gross_pnl
            share_fees_total += pos["fee_in"] + fee_out
            daily_pnl += pnl
            if pnl < -0.01:
                consec_losses += 1
            elif pnl > 0.01:
                consec_losses = 0
            last_sell_min[t] = (d, m)
            trades.append({"date": d, "ticker": t, "pnl": pnl, "ret": pnl / pos["cost_in"], "reason": rsn})

        # 2. Новые входы (окно 10:00..18:00 МСК = 600..1080)
        daily_loss_halted = (daily_pnl <= -0.015 * day_start_eq) or (consec_losses >= 3)
        if 600 <= m <= 1080 and not daily_loss_halted and len(positions) < 3:
            cands = []
            for t, idx in active_bars.items():
                if t in positions or idx < 50:
                    continue
                if t in last_sell_min and last_sell_min[t][0] == d and (m - last_sell_min[t][1]) < 15:
                    continue
                b = low_bars_by_t[t][idx]
                ind5 = low_ind[t][idx]
                # Находим последнюю ЗАВЕРШЁННУЮ свечу старшего ТФ (строго < текущего бара, без look-ahead!)
                hb = hi_bars_by_t[t]
                p = hi_ptr[t]
                while p + 1 < hi_bars_len[t] and hb[p + 1]["ts"] < b["ts"]:
                    p += 1
                hi_ptr[t] = p
                if p < 25:
                    continue
                ind15 = hi_ind[t][p]

                if ind5["vwap"] <= 0 or ind5["ema21"] <= 0 or ind5["ema50"] <= 0 or ind15["ema21"] <= 0:
                    continue
                # Точные условия scanner.go (строки 1144-1169):
                if not (ind15["ema9"] > ind15["ema21"] and b["close"] > ind15["ema21"]):
                    continue
                if not (b["close"] > ind5["vwap"] and ind5["ema21"] > ind5["ema50"]):
                    continue
                if not (b["low"] <= ind5["ema21"] * 1.0015 or b["low"] <= ind5["vwap"] * 1.0020):
                    continue
                if not (35.0 <= ind5["rsi"] <= 52.0):
                    continue
                if not (ind5["prev_rsi"] > 0 and ind5["rsi"] > ind5["prev_rsi"]):
                    continue
                if not (b["close"] > b["open"]):
                    continue
                if ind5["vol_ratio"] < 0.80:
                    continue
                atr15_pct = ind15["atr_pct"] * atr_scale
                if not (0.15 <= atr15_pct <= 1.20):
                    continue

                atr15_bps = atr15_pct * 100.0
                sl_bps = max(25.0, min(120.0, 1.5 * atr15_bps))
                tp_bps = max(40.0, min(300.0, max(max(2.6 * atr15_bps, 40.0), max(3.5 * cost_rt_bps, 1.6 * sl_bps))))
                cands.append((t, idx, b["close"], sl_bps, tp_bps, ind5["vol_ratio"]))

            # Сортируем по volume_ratio убыванию (как sortSignals в scanner.go!)
            cands.sort(key=lambda x: -x[5])
            for t, idx, ref_p, sl_bps, tp_bps, vr in cands:
                if len(positions) >= 3:
                    break
                cur_eq = cash + sum(p["shares"] * p["ep"] for p in positions.values())
                # Целевой сайзинг: min(24% депозита, risk_cap 0.6% / sl, доступный кэш)
                target_rub = min(0.24 * cur_eq, (0.006 * cur_eq) / (sl_bps / 10_000.0), cash / (1.0 + side_cost))
                if target_rub < 3000.0:
                    continue
                ep = ref_p  # вход на закрытии сигнального бара (с учётом side_cost)
                shares = int(target_rub // ep)
                if shares < 1:
                    continue
                gross_in = shares * ep
                fee_in = gross_in * side_cost
                cost_in = gross_in + fee_in
                if cost_in > cash:
                    continue
                cash -= cost_in
                positions[t] = {
                    "shares": shares,
                    "ep": ep,
                    "entry_min": m,
                    "gross_in": gross_in,
                    "fee_in": fee_in,
                    "cost_in": cost_in,
                    "stop": ep * (1.0 - sl_bps / 10_000.0),
                    "tp": ep * (1.0 + tp_bps / 10_000.0),
                }

    # Закрываем остаток в последний день, если вдруг что-то открыто
    for t, pos in list(positions.items()):
        last_p = next(b["close"] for b in reversed(low_bars_by_t[t])
                      if (b["date"], b["min"]) <= timeline[-1])
        proceeds = pos["shares"] * last_p * (1.0 - side_cost)
        cash += proceeds
    eq_daily.append((cur_day or end_date, cash))

    # Налог 13% на обычном счёте (на совокупную прибыль акции + TMON@)
    pre_tax_profit = cash - initial_capital
    tax = max(0.0, pre_tax_profit * tax_rate)
    final_after_tax = cash - tax
    net_profit = final_after_tax - initial_capital

    n_tr = len(trades)
    wins = sum(1 for x in trades if x["pnl"] > 0)
    by_rsn = defaultdict(int)
    for x in trades:
        by_rsn[x["reason"]] += 1

    return {
        "final_pre_tax": cash,
        "pre_tax_profit": pre_tax_profit,
        "final_after_tax": final_after_tax,
        "daily_after_tax": {d: x - max(0., x - initial_capital) * tax_rate for d, x in eq_daily},
        "net_profit": net_profit,
        "net_pct": net_profit / initial_capital * 100.0,
        "share_net_pnl": share_gross_pnl - share_fees_total,
        "share_gross_pnl": share_gross_pnl,
        "share_fees": share_fees_total,
        "tmon_gain": tmon_gain_total,
        "tax": tax,
        "max_dd": max_dd * 100.0,
        "trades": n_tr,
        "win_rate": (wins / n_tr * 100.0) if n_tr else 0.0,
        "by_reason": dict(by_rsn),
    }


def main() -> None:
    benchmarks = ast.load_benchmarks()

    # 1. Скачиваем 1m свечи за боевой период 2026-12-01..2026-12-23 (для калибровки точных 5m+15m!)
    print("[1/3] Fetching 1m candles (Dec 2026 live-calibration) for 8 whitelist tickers...", flush=True)
    bars_1m_dec = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(load_or_fetch_intraday, t, "dec26", "2026-12-01", "2026-12-23", 1): t for t in WHITELIST}
        for f in concurrent.futures.as_completed(futs):
            t = futs[f]
            bars_1m_dec[t] = f.result()

    bars_5m_dec = {t: resample_bars(b, 5) for t, b in bars_1m_dec.items()}
    bars_15m_dec = {t: resample_bars(b, 15) for t, b in bars_1m_dec.items()}
    res_cal = backtest_intraday_ai(bars_5m_dec, bars_15m_dec, benchmarks, "2026-12-07", "2026-12-23", initial_capital=50_126.0, fee_bps=4.0, spread_bps=3.0, step_min=5, hi_step_min=15, tax_rate=0.0)
    print("\n=== КАЛИБРОВКА НА БОЕВОМ ПЕРИОДЕ 07.12-23.12.2026 (50,126 ₽, точные 5m/15m) ===")
    print(f"  Бэктест 5m/15m: прибыль={res_cal['pre_tax_profit']:+.2f} ₽ (акции={res_cal['share_net_pnl']:+.2f} ₽, TMON={res_cal['tmon_gain']:+.2f} ₽, ком={res_cal['share_fees']:.2f} ₽, сделок={res_cal['trades']}, WR={res_cal['win_rate']:.1f}%, {res_cal['by_reason']})")
    print(f"  РЕАЛЬНЫЙ ФАКТ:  прибыль=+732.49 ₽ (акции=+463.25 ₽, TMON=+269.24 ₽, ком=106.79 ₽, сделок=14, WR=64.3%)")

    # 2. Скачиваем 10m свечи за ВЕСЬ 2025-2026 год по 8 тикерам
    print("\n[2/3] Fetching 10m candles (2025-2026 full) for 8 whitelist tickers...", flush=True)
    bars_10m_2y = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(load_or_fetch_intraday, t, "2526", "2025-01-01", "2026-12-23", 10): t for t in WHITELIST}
        for f in concurrent.futures.as_completed(futs):
            t = futs[f]
            bars_10m_2y[t] = f.result()
            print(f"      {t}: {len(bars_10m_2y[t])} 10m bars", flush=True)

    bars_30m_2y = {t: resample_bars(b, 30) for t, b in bars_10m_2y.items()}

    print("\n[3/3] Running full 2026 and 2025 backtests for AI Intraday vs Dividend Strategy (300,000 ₽, Premium 0.04%, 13% tax)...")
    for yr_lbl, s_d, e_d in [("2026 (01.01–22.12.2026)", "2026-01-01", "2026-12-22"), ("2025 (01.01–31.12.2025)", "2025-01-01", "2025-12-31")]:
        print(f"\n================ {yr_lbl} | 300 000 ₽ | Обычный счёт 13% | Тариф Премиум 0.04% ================")
        for sp_bps, sp_lbl in [(2.0, "оптим. спред 2bps"), (3.0, "база спред 3bps"), (5.0, "консерв. спред 5bps")]:
            r_ai = backtest_intraday_ai(bars_10m_2y, bars_30m_2y, benchmarks, s_d, e_d, initial_capital=300_000.0, fee_bps=4.0, spread_bps=sp_bps, step_min=10, hi_step_min=30, tax_rate=0.13)
            print(
                f"  ИИ Интрадей ({sp_lbl:<20s}): Итог={r_ai['final_after_tax']:9,.0f} ₽ ({r_ai['net_profit']:+8,.0f} ₽ / {r_ai['net_pct']:+5.2f}%) | "
                f"Акции={r_ai['share_net_pnl']:+8,.0f} ₽ (вал={r_ai['share_gross_pnl']:+8,.0f}, ком={r_ai['share_fees']:6,.0f}) | "
                f"TMON={r_ai['tmon_gain']:+7,.0f} ₽ | MaxDD={r_ai['max_dd']:+5.1f}% | Сд={r_ai['trades']:3d} WR={r_ai['win_rate']:4.1f}% {r_ai['by_reason']}"
            )

    # 3. Также проверим точные 5m/15m на 1m-свечах за Q4 2026 (октябрь-декабрь) для проверки чувствительности таймфрейма 5m/15m vs 10m/30m
    print("\nChecking 5m/15m vs 10m/30m parity on Q4 2026 (2026-10-01..2026-12-22)...")
    bars_1m_q4 = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(load_or_fetch_intraday, t, "q4_26", "2026-09-25", "2026-12-23", 1): t for t in WHITELIST}
        for f in concurrent.futures.as_completed(futs):
            t = futs[f]
            bars_1m_q4[t] = f.result()
    bars_5m_q4 = {t: resample_bars(b, 5) for t, b in bars_1m_q4.items()}
    bars_15m_q4 = {t: resample_bars(b, 15) for t, b in bars_1m_q4.items()}
    r_5m_q4 = backtest_intraday_ai(bars_5m_q4, bars_15m_q4, benchmarks, "2026-10-01", "2026-12-22", 300_000.0, fee_bps=4.0, spread_bps=3.0, step_min=5, hi_step_min=15, tax_rate=0.13)
    r_10m_q4 = backtest_intraday_ai(bars_10m_2y, bars_30m_2y, benchmarks, "2026-10-01", "2026-12-22", 300_000.0, fee_bps=4.0, spread_bps=3.0, step_min=10, hi_step_min=30, tax_rate=0.13)
    print(f"  Q4 2026 [точные 5m/15m]:  Итог={r_5m_q4['final_after_tax']:9,.0f} ₽ ({r_5m_q4['net_profit']:+7,.0f} ₽ / {r_5m_q4['net_pct']:+5.2f}%) | Акции={r_5m_q4['share_net_pnl']:+7,.0f} ₽ | TMON={r_5m_q4['tmon_gain']:+6,.0f} ₽ | Сд={r_5m_q4['trades']} WR={r_5m_q4['win_rate']:.1f}% {r_5m_q4['by_reason']}")
    print(f"  Q4 2026 [10m/30m прокси]: Итог={r_10m_q4['final_after_tax']:9,.0f} ₽ ({r_10m_q4['net_profit']:+7,.0f} ₽ / {r_10m_q4['net_pct']:+5.2f}%) | Акции={r_10m_q4['share_net_pnl']:+7,.0f} ₽ | TMON={r_10m_q4['tmon_gain']:+6,.0f} ₽ | Сд={r_10m_q4['trades']} WR={r_10m_q4['win_rate']:.1f}% {r_10m_q4['by_reason']}")

    # 4. Дивидендная стратегия на том же тарифе Премиум (0.04% + 0.04% спред = 0.08%/ст) за 2025 и 2026
    events_raw = json.loads((ast.DATA_DIR / "verified_events.json").read_text())
    tickers_div = {e["ticker"] for e in events_raw} | {s["ticker"] for s in CANCELLED_EVENTS_SPEC}
    candles_daily = ast.load_candles_map(tickers_div)
    events_div = deduplicate_issuer_classes(ast.enrich_events(events_raw, candles_daily, benchmarks))
    cancelled = pb.build_cancelled_events(candles_daily, benchmarks)
    rusfar_dates = sorted(benchmarks["RUSFAR"].keys())
    rusfar_map = benchmarks["RUSFAR"]

    print("\n=== ДИВИДЕНДНАЯ СТРАТЕГИЯ НА ТАРИФЕ ПРЕМИУМ (0.08%/ст, обычный счёт 13%, 300 000 ₽) ===")
    for yr_lbl, s_d, e_d in [("2026", "2026-01-01", "2026-12-22"), ("2025", "2025-01-01", "2025-12-31"), ("2025-2026 (2г)", "2025-01-01", "2026-12-22")]:
        print(f"  -- {yr_lbl} --")
        for lbl, cfg in [
            ("Div L8 Pre (cum-2)", pb.StrategyConfig("L8 Pre", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.5, max_yield=0.15, require_stock_sma50=True, side_cost=0.0008, tax_mode="ORD_AUTO")),
            ("Div L8 Post (ex_close)", pb.StrategyConfig("L8 Post", "post", "E1_close", "ex_close", min_adv=50e6, min_yield_to_rate=0.5, max_yield=0.15, require_stock_sma50=True, side_cost=0.0008, tax_mode="ORD_AUTO")),
            ("Div L7 Pre (+IMOEX>SMA50)", pb.StrategyConfig("L7 Pre", "pre", "E1_close", -2, min_adv=50e6, min_yield_to_rate=0.6, require_stock_sma50=True, require_imoex_sma50=True, side_cost=0.0008, tax_mode="ORD_AUTO")),
        ]:
            r = pb.run_portfolio(cfg, events_div, cancelled, candles_daily, benchmarks, s_d, e_d)
            fin = 300_000.0 * r["mult"]
            prof = fin - 300_000.0
            print(f"    {lbl:<28s}: Итог={fin:9,.0f} ₽ ({prof:+8,.0f} ₽ | CAGR={r['cagr']*100:+5.1f}%) | MaxDD={r['max_dd']*100:+5.1f}% | Сд={r['trades']:2d}")
        sim_d = [d for d in sorted(benchmarks["IMOEX"].keys()) if s_d <= d <= e_d]
        tm = pb.rusfar_fund_metrics("TMON@", sim_d, rusfar_dates, rusfar_map, 0.13)
        print(f"    {'BENCH TMON@ (-13%)':<28s}: Итог={300_000*tm['mult']:9,.0f} ₽ ({300_000*(tm['mult']-1):+8,.0f} ₽ | CAGR={tm['cagr']*100:+5.1f}%)")


if __name__ == "__main__":
    main()
