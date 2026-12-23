#!/usr/bin/env python3
"""
Сбор полного мультиактивного датасета MOEX за 2018-2026 гг.:
1. Официальные индексы полной доходности MOEX (SNDX): MCFTRR, IMOEX, RGBI, RGBITR,
   RUGBITR10Y, RUGBITR5Y, RUCBTRNS, RUCBTR3Y, RUCBHYTR, RUGOLD, RUSFAR, RUFLCBTR.
2. Спот-активы (CETS): GLDRUB_TOM, CNYRUB_TOM.
3. Реальные БПИФы Т-Капитал и рынка (склейка TQTF + TQBR до 2026-12-23):
   TMON, TGLD, TMOS, TBRU, TPAY, TOFZ, TLCB, LQDT, SBGB, SBCB, GOLD, OBLG.
4. Вечные фьючерсы FORTS (RFUD): IMOEXF, GLDRUBF, CNYRUBF, SBERF, GAZPF
   + история фандинга/переоценки и квартальные мини-фьючерсы MXI (2022-2026).
"""

from __future__ import annotations

import concurrent.futures
import json
import os
import time
import urllib.request
from datetime import date
from pathlib import Path

BASE_DIR = Path(
    os.environ.get(
        "DIV_DATA_DIR",
        "/Users/vadimkorolev/Library/Application Support/orca/agy-sessions/b653cd8f301e43cf51370b49f2db10ee/brain/374a86e2-c8c3-4e44-8f21-e3f8ba953ccc/scratch/div_data",
    )
)
OUT_DIR = BASE_DIR / "multiasset"
USER_AGENT = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)"


def fetch_paginated(engine: str, market: str, board: str, secid: str, d_from: str = "2018-01-01", d_till: str = "2026-12-31") -> list[list]:
    all_rows = []
    start = 0
    while True:
        url = (
            f"https://iss.moex.com/iss/engines/{engine}/markets/{market}/boards/{board}/"
            f"securities/{secid}/candles.json?from={d_from}&till={d_till}&interval=24&start={start}&iss.meta=off"
        )
        for att in range(3):
            try:
                req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
                with urllib.request.urlopen(req, timeout=20) as r:
                    data = json.loads(r.read().decode("utf-8"))
                break
            except Exception:
                if att == 2:
                    return all_rows
                time.sleep(0.5 * (att + 1))
        rows = data.get("candles", {}).get("data", [])
        if not rows:
            break
        all_rows.extend(rows)
        if len(rows) < 500:
            break
        start += len(rows)
    return all_rows


def normalize_daily(rows: list[list]) -> list[dict]:
    by_d = {}
    for o, c, h, l, val, vol, beg, end in rows:
        if o is None or c is None or o <= 0 or c <= 0:
            continue
        ds = beg[:10]
        if date.fromisoformat(ds).weekday() >= 5:
            continue
        by_d[ds] = {
            "date": ds,
            "open": float(o),
            "close": float(c),
            "high": float(h),
            "low": float(l),
            "value": float(val or 0.0),
            "volume": float(vol or 0.0),
        }
    return [by_d[d] for d in sorted(by_d)]


def fetch_fut_history(secid: str, d_from: str = "2022-01-01", d_till: str = "2026-12-31") -> list[dict]:
    """Загружает дневную историю FORTS с SETTLEPRICE и SWAPRATE (фандингом вечных фьючерсов)."""
    out = []
    start = 0
    while True:
        url = (
            f"https://iss.moex.com/iss/history/engines/futures/markets/forts/boards/RFUD/"
            f"securities/{secid}.json?from={d_from}&till={d_till}&start={start}&iss.meta=off"
        )
        for att in range(3):
            try:
                req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
                with urllib.request.urlopen(req, timeout=20) as r:
                    data = json.loads(r.read().decode("utf-8"))
                break
            except Exception:
                if att == 2:
                    return out
                time.sleep(0.5 * (att + 1))
        h = data.get("history", {})
        cols = h.get("columns", [])
        rows = h.get("data", [])
        if not rows:
            break
        idx_d = cols.index("TRADEDATE")
        idx_c = cols.index("CLOSE")
        idx_s = cols.index("SETTLEPRICE")
        idx_sw = cols.index("SWAPRATE")
        idx_v = cols.index("VALUE")
        for r in rows:
            if r[idx_s] is None and r[idx_c] is None:
                continue
            out.append({
                "date": r[idx_d],
                "close": float(r[idx_c] if r[idx_c] is not None else r[idx_s]),
                "settle": float(r[idx_s] if r[idx_s] is not None else r[idx_c]),
                "swaprate": float(r[idx_sw] or 0.0),
                "value": float(r[idx_v] or 0.0),
            })
        if len(rows) < 100:
            break
        start += len(rows)
    return out


def fetch_etf_merged(secid: str) -> list[dict]:
    """Склеивает историю БПИФ на TQTF (до июня 2026) и TQBR (с июня 2026)."""
    r1 = fetch_paginated("stock", "shares", "TQTF", secid)
    r2 = fetch_paginated("stock", "shares", "TQBR", secid)
    return normalize_daily(r1 + r2)


def main() -> None:
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    jobs: dict[str, tuple] = {}

    # 1. Индексы MOEX SNDX
    for sec in [
        "MCFTRR", "MCFTR", "IMOEX", "MOEXBC", "MOEXBMI",
        "RGBI", "RGBITR", "RUGBITR10Y", "RUGBITR5Y", "RUGBITR3Y",
        "RUCBTRNS", "RUCBTR3Y", "RUCBHYTR", "RUCBTRAA", "RUCBTRA", "RUCBTRBBB",
        "RUGOLD", "RUSFAR", "RUFLCBTR", "RUZCTR", "RUEU10",
    ]:
        jobs[f"IDX_{sec}"] = ("pag", ("stock", "index", "SNDX", sec, "2017-01-01"))

    # 2. Валюта и золото спот (CETS)
    for sec in ["GLDRUB_TOM", "CNYRUB_TOM", "USDRUB_TOM"]:
        jobs[f"FX_{sec}"] = ("pag", ("currency", "selt", "CETS", sec, "2017-01-01"))

    # 3. БПИФы Т-Капитал и рынка (TQTF + TQBR)
    for sec in ["TMON", "TGLD", "TMOS", "TBRU", "TPAY", "TOFZ", "TLCB", "LQDT", "SBGB", "SBCB", "GOLD", "OBLG", "SBMX", "SBFR", "AMFL", "AKMM"]:
        jobs[f"ETF_{sec}"] = ("etf", (sec,))

    # 4. Вечные и квартальные фьючерсы FORTS
    for sec in ["IMOEXF", "GLDRUBF", "CNYRUBF", "SBERF", "GAZPF"]:
        jobs[f"FUT_{sec}"] = ("pag", ("futures", "forts", "RFUD", sec, "2022-01-01"))
        jobs[f"FUTH_{sec}"] = ("futhist", (sec, "2022-01-01"))

    # Квартальные фьючерсы MIX (2018-2026) и мини-фьючерсы MXI (MM*, 2022-2026)
    for yr, d_from, d_till in [
        ("8", "2017-09-01", "2019-01-01"),
        ("9", "2018-06-01", "2020-01-01"),
        ("0", "2019-06-01", "2021-01-01"),
        ("1", "2020-06-01", "2022-01-01"),
        ("2", "2021-06-01", "2023-01-01"),
        ("3", "2022-06-01", "2024-01-01"),
        ("4", "2023-06-01", "2025-01-01"),
        ("5", "2024-06-01", "2026-01-01"),
        ("6", "2025-06-01", "2027-01-01"),
        ("7", "2026-06-01", "2027-12-31"),
    ]:
        for mo in ["H", "M", "U", "Z"]:
            if yr == "8" and mo == "H":
                continue  # MXH8 перезаписан контрактом 2028 года
            code = f"MX{mo}{yr}"
            jobs[f"FUT_{code}"] = ("pag", ("futures", "forts", "RFUD", code, d_from, d_till))
            if yr in ("2", "3", "4", "5", "6", "7"):
                mcode = f"MM{mo}{yr}"
                jobs[f"FUT_{mcode}"] = ("pag", ("futures", "forts", "RFUD", mcode, d_from, d_till))

    # 5. Длинные ОФЗ (TQOB)
    for sec in ["SU26238RMFS4", "SU26243RMFS4", "SU26247RMFS5", "SU26248RMFS3"]:
        jobs[f"BOND_{sec}"] = ("pag", ("stock", "bonds", "TQOB", sec, "2021-01-01"))

    results = {}

    def run_job(k: str, spec: tuple):
        kind, args = spec
        if kind == "etf":
            return k, fetch_etf_merged(*args)
        if kind == "futhist":
            return k, fetch_fut_history(*args)
        return k, normalize_daily(fetch_paginated(*args))

    with concurrent.futures.ThreadPoolExecutor(max_workers=10) as ex:
        futs = [ex.submit(run_job, k, v) for k, v in jobs.items()]
        for fut in concurrent.futures.as_completed(futs):
            k, rows = fut.result()
            if rows:
                results[k] = rows
                (OUT_DIR / f"{k}.json").write_text(json.dumps(rows))

    print(f"Collected {len(results)} non-empty series out of {len(jobs)}:")
    for k in sorted(results):
        rows = results[k]
        print(f"  {k:<22s}: n={len(rows):4d} | {rows[0]['date']} .. {rows[-1]['date']} | last={rows[-1]['close']:.4f}")


if __name__ == "__main__":
    main()
