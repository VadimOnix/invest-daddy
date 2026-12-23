#!/usr/bin/env python3
"""
Верификация и построение чистого аналитического датасета дивидендных событий MOEX (2015-2026):
1. Слияние dohod.ru (declared_date, record_date, dividend) + smart-lab.ru (last_buy_date T-1).
2. Сопоставление с дневными свечами MOEX TQBR (с фильтрацией выходных торгов 2025-2026).
3. Автоматическая проверка фактической даты дивгэпа по свечам (подтверждение ex-div дня).
4. Обнаружение сплитов/несоответствий масштаба цены и дивиденда (TRNFP, GMKN, VTBR, PLZL и др.).
5. Event study вокруг declared_date (аномальный объём и волатильность в окне [-5..+5]) для проверки
   отсутствия смещения дат объявлений.
6. Сохранение чистого verified_events.json для бэктеста.
"""

from __future__ import annotations

import json
import math
import os
import statistics
from collections import Counter, defaultdict
from datetime import date, timedelta
from pathlib import Path

DATA_DIR = Path(
    os.environ.get(
        "DIV_DATA_DIR",
        "/Users/vadimkorolev/Library/Application Support/orca/agy-sessions/b653cd8f301e43cf51370b49f2db10ee/brain/374a86e2-c8c3-4e44-8f21-e3f8ba953ccc/scratch/div_data",
    )
)

# Режим расчётов MOEX: до 2023-07-31 был T+2, с 2023-07-31 стал T+1
T1_SWITCH_DATE = date(2023, 7, 31)

# Известные сплиты/консолидации на MOEX (проверим автоматически по свечам, здесь для явного логирования)
# MOEX ISS обычно НЕ корректирует исторические свечи до сплита, а dohod.ru / smart-lab МОГУТ
# пересчитывать исторические дивиденды в пост-сплитовый масштаб (или наоборот)!
# Поэтому проверка соотношения div / close и обнаружение резких скачков цены критически важны.


def load_candles(ticker: str, drop_weekends: bool = True) -> list[dict]:
    p = DATA_DIR / "candles" / f"{ticker}.json"
    if not p.exists():
        return []
    raw = json.loads(p.read_text())
    out = []
    seen_dates = set()
    for row in raw:
        # [open, close, high, low, value, volume, begin, end]
        o, c, h, l, val, vol, begin, end = row
        d_str = begin[:10]
        if d_str in seen_dates:
            continue
        dt = date.fromisoformat(d_str)
        if drop_weekends and dt.weekday() >= 5:
            continue
        if o is None or c is None or o <= 0 or c <= 0:
            continue
        seen_dates.add(d_str)
        out.append(
            {
                "date": d_str,
                "open": float(o),
                "close": float(c),
                "high": float(h),
                "low": float(l),
                "value": float(val or 0.0),
                "volume": float(vol or 0.0),
            }
        )
    out.sort(key=lambda x: x["date"])
    return out


def detect_splits(candles: list[dict]) -> list[dict]:
    """Ищет дни с однодневным скачком open/prev_close > 3x или < 0.33x (сплиты/обратные сплиты)."""
    splits = []
    for i in range(1, len(candles)):
        prev_c = candles[i - 1]["close"]
        cur_o = candles[i]["open"]
        ratio = cur_o / prev_c
        if ratio >= 3.0 or ratio <= 0.33:
            splits.append(
                {
                    "date": candles[i]["date"],
                    "prev_date": candles[i - 1]["date"],
                    "prev_close": prev_c,
                    "open": cur_o,
                    "ratio": round(ratio, 6),
                }
            )
    return splits


def find_index_ge(dates: list[str], target: str) -> int | None:
    lo, hi = 0, len(dates)
    while lo < hi:
        mid = (lo + hi) // 2
        if dates[mid] < target:
            lo = mid + 1
        else:
            hi = mid
    return lo if lo < len(dates) else None


def find_index_le(dates: list[str], target: str) -> int | None:
    lo, hi = 0, len(dates)
    while lo < hi:
        mid = (lo + hi) // 2
        if dates[mid] <= target:
            lo = mid + 1
        else:
            hi = mid
    idx = lo - 1
    return idx if idx >= 0 else None


def infer_last_buy_idx(
    dates: list[str],
    candles: list[dict],
    record_date_str: str,
    dividend: float,
    sl_last_buy: str | None,
) -> tuple[int | None, str]:
    """
    Определяет индекс последнего дня покупки с дивидендами (cum-div date, т.е. день перед дивгэпом).
    Приоритет:
    1. Если есть точная дата со smart-lab И она есть в торговых днях (или ближайший <=) — проверяем гэп на следующий день.
    2. Иначе вычисляем по регламенту MOEX (T+2 до 2023-07-31, T+1 с 2023-07-31).
    3. Дополнительно проверяем окрестность [-2..+2] на максимальный отрицательный гэп open/prev_close,
       если дивидендная доходность >= 2.5%, чтобы поймать смещения из-за праздников РФ.
    """
    rec_dt = date.fromisoformat(record_date_str)
    # Базовая расчётная дата по регламенту MOEX:
    # В T+1: расчёт сделки в день d происходит на следующий рабочий день. Чтобы попасть в реестр на record_date
    # (даже если record_date в выходной), покупка должна пройти в последний торговый день,
    # расчёт по которому <= record_date.
    idx_le_rec = find_index_le(dates, record_date_str)
    if idx_le_rec is None:
        return None, "no_candles"

    shift = 1 if rec_dt >= T1_SWITCH_DATE else 2
    # Если record_date совпадает с торговым днём -> отступаем на shift торговых дней назад.
    # Если record_date приходится на выходной/праздник -> ближайший предыдущий торговый день
    # рассчитается в следующий рабочий день (после record_date!), поэтому для T+1 нужен idx_le_rec - 1
    # только если следующий рабочий день > record_date? Нет! Если record_date = суббота, то сделка в пятницу
    # рассчитывается в понедельник (после субботы!) -> нужно купить в четверг (idx_le_rec - 1)!
    # Но если record_date = воскресенье, сделка в четверг -> расчёт в пятницу <= воскресенье -> всё равно idx_le_rec - 1!
    # А если record_date = суббота в режиме T+2: сделка в среду -> расчёт в пятницу <= суббота -> idx_le_rec - 2!
    est_idx = idx_le_rec - shift
    if est_idx < 0:
        return None, "early_history"

    # Если есть smart-lab last_buy_date, проверим его
    chosen_idx = est_idx
    method = f"rule_T+{shift}"
    if sl_last_buy:
        sl_idx = find_index_le(dates, sl_last_buy)
        if sl_idx is not None and abs(sl_idx - est_idx) <= 3:
            chosen_idx = sl_idx
            method = "smartlab"

    # Проверка фактическим гэпом для дивдоходности >= 2%
    # В день ex_idx = cum_idx + 1 акция обычно открывается с гэпом вниз примерно на -div/close
    if chosen_idx + 1 < len(candles):
        est_y = dividend / candles[chosen_idx]["close"]
        if 0.02 <= est_y <= 0.40:
            # Проверим кандидатов в окне [est_idx - 2 .. min(idx_le_rec, est_idx + 2)]
            best_c = chosen_idx
            best_score = -1e9
            for cand in range(max(0, est_idx - 2), min(len(candles) - 1, est_idx + 3)):
                if dates[cand] > record_date_str:
                    continue
                gap = (candles[cand + 1]["open"] / candles[cand]["close"]) - 1.0
                # Насколько гэп близок к ожидаемому -0.87 * est_y (с учётом налога 13%)
                expected = -0.87 * est_y
                # Штраф за отличие от expected + небольшой бонус к smartlab/est_idx
                err = abs(gap - expected)
                bonus = 0.005 if cand == chosen_idx else 0.0
                # Главное: на истинном ex-day гэп отрицательный и существенный
                score = -err + bonus
                if gap < -0.35 * est_y and score > best_score:
                    best_score = score
                    best_c = cand
            if best_c != chosen_idx:
                # Перепроверим, действительно ли на chosen_idx гэпа НЕ было, а на best_c был явный дивгэп
                g_old = (candles[chosen_idx + 1]["open"] / candles[chosen_idx]["close"]) - 1.0
                g_new = (candles[best_c + 1]["open"] / candles[best_c]["close"]) - 1.0
                if g_old > -0.30 * est_y and g_new < -0.50 * est_y:
                    chosen_idx = best_c
                    method = f"gap_corrected({method})"

    return chosen_idx, method


def main() -> None:
    dohod = json.loads((DATA_DIR / "dohod_dividends.json").read_text())
    sl = json.loads((DATA_DIR / "smartlab_dividends.json").read_text())
    catalog = json.loads((DATA_DIR / "moex_tqbr_catalog.json").read_text())

    # Индексируем Smart-Lab по (ticker, record_date) и ближайшей дате +-5 дней
    sl_index: dict[str, list[dict]] = sl

    all_splits = {}
    verified_events = []
    rejected = Counter()
    split_adjusted_events = []
    method_counts = Counter()

    # Для event study вокруг declared_date
    ev_vol_ratios = defaultdict(list)  # offset -> list of vol_ratio vs [-20..-6] median
    ev_abs_rets = defaultdict(list)    # offset -> list of |ret|
    ev_signed_rets = defaultdict(list)

    for ticker, info in sorted(dohod.items()):
        candles = load_candles(ticker, drop_weekends=True)
        if len(candles) < 60:
            rejected["no_or_few_candles"] += len(info["events"])
            continue

        dates = [c["date"] for c in candles]
        splits = detect_splits(candles)
        if splits:
            all_splits[ticker] = splits

        # Суммируем события одного тикера с одинаковой record_date (редко, но бывает 2 выплаты на 1 отсечку)
        grouped: dict[str, list[dict]] = defaultdict(list)
        for e in info["events"]:
            if e["is_forecast"]:
                rejected["forecast"] += 1
                continue
            if not e["record_date"] or not e["declared_date"] or not e["dividend"] or e["dividend"] <= 0:
                rejected["missing_fields"] += 1
                continue
            if e["record_date"] < "2015-01-01" or e["record_date"] > "2026-12-20":
                rejected["out_of_date_range"] += 1
                continue
            dd = date.fromisoformat(e["declared_date"])
            rd = date.fromisoformat(e["record_date"])
            cal_gap = (rd - dd).days
            if cal_gap <= 1 or cal_gap > 220:
                rejected["invalid_decl_to_rec_gap"] += 1
                continue
            grouped[e["record_date"]].append(e)

        for rec_date, grp in sorted(grouped.items()):
            # Если в одну дату отсечки 2 выплаты, суммируем дивиденд, берём самую раннюю declared_date
            total_div = sum(x["dividend"] for x in grp)
            decl_date = min(x["declared_date"] for x in grp)

            # Ищем совпадение в Smart-Lab (сначала +-5 дней, затем в пределах того же года с тем же дивидендом
            # на случай переноса ГОСА/реестра из-за отсутствия кворума, например MOEX 2024)
            sl_last_buy = None
            sl_div = None
            sl_yield = None
            sl_rec_override = None
            rd_dt = date.fromisoformat(rec_date)
            for sl_row in sl_index.get(ticker, []):
                if not sl_row.get("record_date"):
                    continue
                sl_rd = date.fromisoformat(sl_row["record_date"])
                if abs((sl_rd - rd_dt).days) <= 5:
                    sl_last_buy = sl_row.get("last_buy_date")
                    sl_div = sl_row.get("dividend")
                    sl_yield = sl_row.get("sl_yield")
                    break
            if sl_last_buy is None:
                # Ищем перенесённый реестр: тот же год, +-60 дней, точное совпадение дивиденда (<1% разница)
                for sl_row in sl_index.get(ticker, []):
                    if not sl_row.get("record_date") or not sl_row.get("dividend"):
                        continue
                    sl_rd = date.fromisoformat(sl_row["record_date"])
                    if 5 < abs((sl_rd - rd_dt).days) <= 60 and abs(sl_row["dividend"] - total_div) / max(total_div, 1e-9) < 0.01:
                        sl_last_buy = sl_row.get("last_buy_date")
                        sl_div = sl_row.get("dividend")
                        sl_yield = sl_row.get("sl_yield")
                        sl_rec_override = sl_row["record_date"]
                        break
            if sl_rec_override:
                rec_date = sl_rec_override
                rd_dt = date.fromisoformat(rec_date)

            # Проверка, был ли сплит ПОСЛЕ этой даты отсечки!
            # Если после rec_date был сплит с коэффициентом R (например 0.01 для 100:1),
            # то dohod.ru мог ретроспективно разделить дивиденд на 100, а свечи MOEX до сплита
            # остались в старых ценах (в 100 раз выше)!
            split_factor_after = 1.0
            for sp in splits:
                if sp["date"] > rec_date:
                    split_factor_after *= sp["ratio"]

            # Определяем cum-div день (последний день с дивидендами)
            # Если есть сплит после даты, для оценки гэпа скорректируем дивиденд в масштаб цен того дня
            div_in_candle_scale = total_div
            idx_rec_approx = find_index_le(dates, rec_date)
            if idx_rec_approx is None or idx_rec_approx < 5:
                rejected["before_listing"] += 1
                continue

            approx_price = candles[idx_rec_approx]["close"]
            raw_yield = total_div / approx_price

            # Проверяем масштаб дивиденда против цены свечи (сплиты!)
            split_note = None
            if abs(split_factor_after - 1.0) > 0.2:
                # Например, для TRNFP/GMKN split 100:1 -> ratio ~ 0.01, значит старая цена в 100 раз больше
                # Если dohod пересчитал дивиденд в новые акции, то total_div / approx_price будет ~ 0.001 вместо 0.10
                # А если умножить div на (1 / split_factor_after), то попадём в нормальную доходность 0.5%..30%
                inv_f = round(1.0 / split_factor_after) if split_factor_after < 1 else round(split_factor_after)
                if split_factor_after < 0.5:
                    cand_div = total_div * inv_f
                    if 0.005 <= cand_div / approx_price <= 0.45 and raw_yield < 0.005:
                        div_in_candle_scale = cand_div
                        split_note = f"div_rescaled_x{inv_f}_pre_split"
                        split_adjusted_events.append((ticker, rec_date, total_div, cand_div, approx_price))
                elif split_factor_after > 2.0:
                    # Обратный сплит (например VTBR 5000:1 -> ratio ~ 5000): новая цена в 5000 раз выше,
                    # значит dohod пересчитал старый дивиденд в 5000 раз больше -> в старых свечах нужно разделить
                    cand_div = total_div / inv_f
                    if 0.005 <= cand_div / approx_price <= 0.45 and raw_yield > 0.50:
                        div_in_candle_scale = cand_div
                        split_note = f"div_rescaled_div{inv_f}_pre_revsplit"
                        split_adjusted_events.append((ticker, rec_date, total_div, cand_div, approx_price))

            # Также проверим, не было ли сплита МЕЖДУ declared_date и record_date + 30d!
            split_inside_window = any(
                decl_date <= sp["date"] <= (rd_dt + timedelta(days=30)).isoformat() for sp in splits
            )
            if split_inside_window:
                rejected["split_inside_event_window"] += 1
                continue

            cum_idx, method = infer_last_buy_idx(dates, candles, rec_date, div_in_candle_scale, sl_last_buy)
            if cum_idx is None or cum_idx + 1 >= len(candles):
                rejected["no_ex_day_candle"] += 1
                continue

            # Индекс дня объявления (первый торговый день >= declared_date)
            decl_idx = find_index_ge(dates, decl_date)
            if decl_idx is None or decl_idx >= cum_idx:
                rejected["decl_after_or_on_cum"] += 1
                continue

            # Проверим на аномальную дивдоходность (например > 45% — ошибка данных/сплит/спецвыплата с ошибкой)
            decl_close = candles[decl_idx]["close"]
            cum_close = candles[cum_idx]["close"]
            ex_open = candles[cum_idx + 1]["open"]
            ex_close = candles[cum_idx + 1]["close"]

            div_yield_at_decl = div_in_candle_scale / decl_close
            div_yield_at_cum = div_in_candle_scale / cum_close
            actual_open_gap = (ex_open / cum_close) - 1.0
            actual_close_gap = (ex_close / cum_close) - 1.0

            if div_yield_at_decl > 0.50 or div_yield_at_cum > 0.50:
                rejected["extreme_yield_gt_50pct"] += 1
                continue

            # Среднедневной оборот (руб.) за 20 торговых дней ДО объявления (без look-ahead!)
            pre_start = max(0, decl_idx - 21)
            pre_slice = candles[pre_start:decl_idx]
            if len(pre_slice) < 5:
                rejected["insufficient_pre_history"] += 1
                continue
            adv20_rub = statistics.median(c["value"] for c in pre_slice)
            mean_adv20_rub = sum(c["value"] for c in pre_slice) / len(pre_slice)

            # Event study вокруг declared_date (если хватает истории)
            if decl_idx >= 25 and decl_idx + 6 < len(candles) and adv20_rub > 1_000_000:
                base_vols = [candles[k]["value"] for k in range(decl_idx - 20, decl_idx - 5)]
                base_med = statistics.median(base_vols)
                if base_med > 0:
                    for off in range(-5, 6):
                        i_off = decl_idx + off
                        ev_vol_ratios[off].append(candles[i_off]["value"] / base_med)
                        ret = (candles[i_off]["close"] / candles[i_off - 1]["close"]) - 1.0
                        ev_abs_rets[off].append(abs(ret))
                        ev_signed_rets[off].append(ret)

            method_counts[method] += 1
            trading_days_decl_to_cum = cum_idx - decl_idx
            cal_days_decl_to_rec = (rd_dt - date.fromisoformat(decl_date)).days

            verified_events.append(
                {
                    "ticker": ticker,
                    "title": info.get("title", ticker),
                    "dsi": info.get("dsi"),
                    "listlevel": catalog.get(ticker, {}).get("listlevel"),
                    "declared_date": decl_date,
                    "decl_trade_date": dates[decl_idx],
                    "decl_idx": decl_idx,
                    "record_date": rec_date,
                    "cum_date": dates[cum_idx],
                    "cum_idx": cum_idx,
                    "ex_date": dates[cum_idx + 1],
                    "ex_idx": cum_idx + 1,
                    "cum_method": method,
                    "dividend": round(div_in_candle_scale, 6),
                    "dividend_raw_dohod": total_div,
                    "split_note": split_note,
                    "sl_div": sl_div,
                    "decl_close": decl_close,
                    "cum_close": cum_close,
                    "ex_open": ex_open,
                    "ex_close": ex_close,
                    "div_yield_at_decl": round(div_yield_at_decl, 6),
                    "div_yield_at_cum": round(div_yield_at_cum, 6),
                    "actual_open_gap": round(actual_open_gap, 6),
                    "actual_close_gap": round(actual_close_gap, 6),
                    "gap_to_div_ratio": round(-actual_open_gap / div_yield_at_cum, 4) if div_yield_at_cum > 0 else None,
                    "adv20_med_rub": round(adv20_rub, 2),
                    "adv20_mean_rub": round(mean_adv20_rub, 2),
                    "trading_days_decl_to_cum": trading_days_decl_to_cum,
                    "cal_days_decl_to_rec": cal_days_decl_to_rec,
                    "year": int(rec_date[:4]),
                }
            )

    verified_events.sort(key=lambda x: (x["decl_trade_date"], x["ticker"]))
    (DATA_DIR / "verified_events.json").write_text(json.dumps(verified_events, ensure_ascii=False, indent=2))

    print("=== VERIFICATION REPORT ===")
    print(f"Verified events (2015-2026): {len(verified_events)}")
    print(f"Unique tickers in verified events: {len({e['ticker'] for e in verified_events})}")
    print(f"Rejected counts: {dict(rejected)}")
    print(f"Cum-date methods: {dict(method_counts)}")
    print(f"Detected splits in candles ({len(all_splits)} tickers):")
    for t, sps in sorted(all_splits.items()):
        print(f"  {t}: {sps}")
    print(f"Split-rescaled pre-split dividends: {len(split_adjusted_events)}")
    for item in split_adjusted_events[:15]:
        print(" ", item)

    # Проверка точности ex-div гэпа для дивдоходности >= 3%
    hi_y = [e for e in verified_events if e["div_yield_at_cum"] >= 0.03]
    ratios = sorted(e["gap_to_div_ratio"] for e in hi_y if e["gap_to_div_ratio"] is not None)
    neg_gap_share = sum(1 for e in hi_y if e["actual_open_gap"] < -0.01) / len(hi_y) if hi_y else 0
    print(f"\n=== EX-DIV GAP SANITY CHECK (div_yield >= 3%, n={len(hi_y)}) ===")
    print(f"  Share with open gap < -1%: {neg_gap_share*100:.1f}%")
    print(
        f"  gap / div_yield ratio: p10={ratios[int(0.1*len(ratios))]:.3f}, "
        f"p25={ratios[int(0.25*len(ratios))]:.3f}, median={ratios[len(ratios)//2]:.3f}, "
        f"p75={ratios[int(0.75*len(ratios))]:.3f}, p90={ratios[int(0.9*len(ratios))]:.3f}"
    )

    print("\n=== EVENT STUDY AROUND declared_date (liquid events, ADV > 1M RUB) ===")
    print("  Offset | N    | Med VolRatio | Mean |Ret|% | Mean Ret% | Med Ret%")
    for off in range(-5, 6):
        vr = ev_vol_ratios[off]
        ar = ev_abs_rets[off]
        sr = ev_signed_rets[off]
        if vr:
            print(
                f"  {off:+5d}  | {len(vr):4d} | {statistics.median(vr):12.2f}x | "
                f"{statistics.mean(ar)*100:10.3f}% | {statistics.mean(sr)*100:+8.3f}% | {statistics.median(sr)*100:+7.3f}%"
            )

    # Разбивка по годам
    print("\n=== VERIFIED EVENTS BY YEAR ===")
    by_y = Counter(e["year"] for e in verified_events)
    by_y_liq = Counter(e["year"] for e in verified_events if e["adv20_med_rub"] >= 10_000_000)
    for y in sorted(by_y):
        print(f"  {y}: all={by_y[y]:3d}, liquid(ADV>=10M)={by_y_liq[y]:3d}")


if __name__ == "__main__":
    main()
