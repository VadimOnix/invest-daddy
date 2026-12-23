#!/usr/bin/env python3
"""
Сбор исторических данных для анализа дивидендных стратегий на MOEX:
1. История объявлений и отсечек дивидендов с dohod.ru (все доступные тикеры).
2. Перекрёстная сверка дат T-1 (последний день покупки с дивидендами) со smart-lab.ru.
3. Исторические дневные свечи MOEX ISS (TQBR) с 2015-01-01 по текущую дату.
4. Бенчмарки MOEX ISS: IMOEX, MCFTR, MCFTRR, RUSFAR, LQDT, TMON.
"""

from __future__ import annotations

import concurrent.futures
import json
import os
import re
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime
from pathlib import Path

USER_AGENT = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36"
OUT_DIR = Path(
    os.environ.get(
        "DIV_DATA_DIR",
        "/Users/vadimkorolev/Library/Application Support/orca/agy-sessions/b653cd8f301e43cf51370b49f2db10ee/brain/374a86e2-c8c3-4e44-8f21-e3f8ba953ccc/scratch/div_data",
    )
)


def fetch_text(url: str, timeout: int = 20, retries: int = 3) -> str:
    last_err = None
    for attempt in range(retries):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return resp.read().decode("utf-8", errors="replace")
        except Exception as exc:
            last_err = exc
            if isinstance(exc, urllib.error.HTTPError) and exc.code in (404, 403):
                raise
            time.sleep(0.7 * (attempt + 1))
    raise RuntimeError(f"Failed to fetch {url}: {last_err}")


def strip_html(s: str) -> str:
    s = re.sub(r"<[^>]+>", " ", s)
    s = s.replace("&nbsp;", " ").replace("&amp;", "&").replace("&quot;", '"')
    return re.sub(r"\s+", " ", s).strip()


def parse_ru_date(s: str) -> str | None:
    s = s.strip()
    m = re.search(r"(\d{2})\.(\d{2})\.(\d{4})", s)
    if not m:
        return None
    d, mo, y = m.groups()
    try:
        datetime(int(y), int(mo), int(d))
    except ValueError:
        return None
    return f"{y}-{mo}-{d}"


def parse_float(s: str) -> float | None:
    s = s.replace("₽", "").replace("%", "").replace("\xa0", "").replace(" ", "").replace(",", ".").strip()
    m = re.search(r"-?\d+(?:\.\d+)?", s)
    if not m:
        return None
    try:
        return float(m.group(0))
    except ValueError:
        return None


def collect_dohod_universe() -> list[str]:
    html = fetch_text("https://www.dohod.ru/ik/analytics/dividend")
    slugs = sorted(set(re.findall(r"/ik/analytics/dividend/([a-zA-Z0-9_-]+)", html)))
    return slugs


def fetch_dohod_ticker(slug: str) -> dict:
    url = f"https://www.dohod.ru/ik/analytics/dividend/{slug}"
    html = fetch_text(url)
    title_m = re.search(r"<h1[^>]*>(.*?)</h1>", html, re.S | re.I)
    title = strip_html(title_m.group(1)) if title_m else slug.upper()

    # Попытка вытащить сектор и индекс DSI
    dsi = None
    tables = re.findall(r"<table[^>]*>.*?</table>", html, re.S | re.I)
    if tables:
        t0_text = strip_html(tables[0])
        m_dsi = re.search(r"(\d+(?:\.\d+)?)\s+индекс\s+DSI", t0_text, re.I)
        if not m_dsi:
            rows0 = re.findall(r"<tr[^>]*>(.*?)</tr>", tables[0], re.S | re.I)
            if len(rows0) >= 2:
                vals = [strip_html(c) for c in re.findall(r"<t[hd][^>]*>(.*?)</t[hd]>", rows0[0], re.S | re.I)]
                lbls = [strip_html(c) for c in re.findall(r"<t[hd][^>]*>(.*?)</t[hd]>", rows0[1], re.S | re.I)]
                for v, l in zip(vals, lbls):
                    if "DSI" in l.upper():
                        dsi = parse_float(v)

    events = []
    # Ищем таблицу с колонкой "Дата объявления дивиденда"
    for tbl in tables:
        if "Дата объявления" in tbl or "Дата закрытия реестра" in tbl:
            rows = re.findall(r"<tr[^>]*>(.*?)</tr>", tbl, re.S | re.I)
            headers = []
            for r in rows:
                cells = [strip_html(c) for c in re.findall(r"<t[hd][^>]*>(.*?)</t[hd]>", r, re.S | re.I)]
                if not cells:
                    continue
                if not headers and any("Дата" in c for c in cells):
                    headers = cells
                    continue
                if len(cells) >= 4:
                    decl_raw, rec_raw, yr_raw, div_raw = cells[0], cells[1], cells[2], cells[3]
                    is_forecast = ("прогноз" in rec_raw.lower()) or ("прогноз" in decl_raw.lower())
                    events.append(
                        {
                            "declared_raw": decl_raw,
                            "declared_date": parse_ru_date(decl_raw),
                            "record_raw": rec_raw,
                            "record_date": parse_ru_date(rec_raw),
                            "year_raw": yr_raw,
                            "dividend": parse_float(div_raw),
                            "is_forecast": is_forecast,
                        }
                    )
            break

    return {
        "slug": slug,
        "ticker": slug.upper(),
        "title": title,
        "dsi": dsi,
        "events": events,
    }


def fetch_smartlab_dividends(base_ticker: str) -> list[dict]:
    """Скачивает историю дивидендов с smart-lab.ru/q/<BASE>/dividend/ (включает ао и ап)."""
    url = f"https://smart-lab.ru/q/{base_ticker}/dividend/"
    html = fetch_text(url)
    tables = re.findall(r"<table[^>]*>.*?</table>", html, re.S | re.I)
    out = []
    for tbl in tables:
        if "дата T-1" in tbl or "дата отсечки" in tbl:
            rows = re.findall(r"<tr[^>]*>(.*?)</tr>", tbl, re.S | re.I)
            for r in rows:
                cells = [strip_html(c) for c in re.findall(r"<t[hd][^>]*>(.*?)</t[hd]>", r, re.S | re.I)]
                if len(cells) >= 7 and cells[0].isupper() and re.match(r"^[A-Z0-9]{2,10}$", cells[0]):
                    out.append(
                        {
                            "ticker": cells[0],
                            "last_buy_date": parse_ru_date(cells[1]),
                            "record_date": parse_ru_date(cells[2]),
                            "period": cells[3],
                            "dividend": parse_float(cells[4]),
                            "sl_price": parse_float(cells[5]),
                            "sl_yield": parse_float(cells[6]),
                        }
                    )
            break
    return out


def fetch_moex_candles(
    secid: str,
    engine: str = "stock",
    market: str = "shares",
    board: str = "TQBR",
    date_from: str = "2015-01-01",
    date_till: str = "2026-12-31",
) -> list[list]:
    all_rows = []
    start = 0
    while True:
        url = (
            f"https://iss.moex.com/iss/engines/{engine}/markets/{market}/boards/{board}/"
            f"securities/{secid}/candles.json?from={date_from}&till={date_till}"
            f"&interval=24&start={start}&iss.meta=off"
        )
        raw = json.loads(fetch_text(url))
        rows = raw.get("candles", {}).get("data", [])
        if not rows:
            break
        all_rows.extend(rows)
        if len(rows) < 500:
            break
        start += len(rows)
    return all_rows


def fetch_moex_sec_info() -> dict[str, dict]:
    """Справочник всех бумаг на TQBR (сектор/уровень листинга/ISIN/lotsize/secname)."""
    url = "https://iss.moex.com/iss/engines/stock/markets/shares/boards/TQBR/securities.json?iss.meta=off&iss.only=securities"
    raw = json.loads(fetch_text(url))
    cols = raw["securities"]["columns"]
    out = {}
    for row in raw["securities"]["data"]:
        rec = dict(zip(cols, row))
        out[rec["SECID"]] = {
            "shortname": rec.get("SHORTNAME"),
            "secname": rec.get("SECNAME"),
            "isin": rec.get("ISIN"),
            "listlevel": rec.get("LISTLEVEL"),
            "lotsize": rec.get("LOTSIZE"),
            "sectype": rec.get("SECTYPE"),
            "currency": rec.get("CURRENCYID"),
            "issuesize": rec.get("ISSUESIZE"),
            "prevprice": rec.get("PREVPRICE"),
        }
    return out


def main() -> None:
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    candles_dir = OUT_DIR / "candles"
    candles_dir.mkdir(exist_ok=True)

    print("[1/5] Fetching MOEX TQBR securities catalog...", flush=True)
    moex_catalog = fetch_moex_sec_info()
    (OUT_DIR / "moex_tqbr_catalog.json").write_text(json.dumps(moex_catalog, ensure_ascii=False, indent=2))
    print(f"      MOEX TQBR securities: {len(moex_catalog)}", flush=True)

    print("[2/5] Fetching dohod.ru dividend pages...", flush=True)
    dohod_file = OUT_DIR / "dohod_dividends.json"
    if dohod_file.exists():
        dohod_data = json.loads(dohod_file.read_text())
        print(f"      Loaded cached dohod_dividends.json ({len(dohod_data)} tickers)", flush=True)
    else:
        slugs = collect_dohod_universe()
        print(f"      Found {len(slugs)} slugs on dohod.ru", flush=True)
        dohod_data = {}
        errors = []
        with concurrent.futures.ThreadPoolExecutor(max_workers=6) as ex:
            futs = {ex.submit(fetch_dohod_ticker, s): s for s in slugs}
            for i, fut in enumerate(concurrent.futures.as_completed(futs), 1):
                s = futs[fut]
                try:
                    res = fut.result()
                    dohod_data[res["ticker"]] = res
                except Exception as exc:
                    errors.append((s, str(exc)))
                if i % 25 == 0 or i == len(slugs):
                    print(f"      dohod progress: {i}/{len(slugs)} (errors={len(errors)})", flush=True)
        dohod_file.write_text(json.dumps(dohod_data, ensure_ascii=False, indent=2))
        if errors:
            print(f"      dohod errors: {errors[:5]}", flush=True)

    # Определим уникальные базовые тикеры для Smart-Lab (для префов типа SBERP -> SBER)
    all_tickers = sorted(dohod_data.keys())
    base_tickers = set()
    for t in all_tickers:
        base_tickers.add(t)
        if t.endswith("P") and len(t) >= 4:
            base_tickers.add(t[:-1])
    # Добавим также популярные исторические/переехавшие тикеры, если их нет на dohod
    extra_sl = {"FIVE", "TCSG", "YNDX", "HHRU", "AGRO", "POLY", "FIXP", "GLTR", "CIAN", "OZON", "MSNG", "OGKB", "TGKA"}
    base_tickers |= extra_sl

    print(f"[3/5] Fetching smart-lab.ru dividend histories ({len(base_tickers)} pages)...", flush=True)
    sl_file = OUT_DIR / "smartlab_dividends.json"
    if sl_file.exists():
        sl_data = json.loads(sl_file.read_text())
        print(f"      Loaded cached smartlab_dividends.json ({len(sl_data)} tickers)", flush=True)
    else:
        sl_by_ticker: dict[str, list[dict]] = {}
        sl_errors = 0
        with concurrent.futures.ThreadPoolExecutor(max_workers=6) as ex:
            futs = {ex.submit(fetch_smartlab_dividends, bt): bt for bt in sorted(base_tickers)}
            for i, fut in enumerate(concurrent.futures.as_completed(futs), 1):
                bt = futs[fut]
                try:
                    rows = fut.result()
                    for row in rows:
                        sl_by_ticker.setdefault(row["ticker"], []).append(row)
                except Exception:
                    sl_errors += 1
                if i % 30 == 0 or i == len(base_tickers):
                    print(f"      smart-lab progress: {i}/{len(base_tickers)} (404/err={sl_errors})", flush=True)
        # Дедупликация по (ticker, record_date, dividend)
        sl_data = {}
        for t, rows in sl_by_ticker.items():
            seen = set()
            uniq = []
            for r in rows:
                k = (r["record_date"], r["last_buy_date"], r["dividend"])
                if k not in seen:
                    seen.add(k)
                    uniq.append(r)
            sl_data[t] = uniq
        sl_file.write_text(json.dumps(sl_data, ensure_ascii=False, indent=2))
        print(f"      smart-lab unique tickers collected: {len(sl_data)}", flush=True)

    # 4. Свечи MOEX TQBR для всех тикеров из dohod + extra_sl (включая старые тикеры до переезда)
    candle_tickers = sorted(set(all_tickers) | set(sl_data.keys()) | extra_sl | {"TMON", "LQDT"})
    print(f"[4/5] Fetching MOEX TQBR daily candles for {len(candle_tickers)} tickers...", flush=True)
    fetched = 0
    empty_tickers = []

    def fetch_and_save_candle(t: str) -> tuple[str, int]:
        out_p = candles_dir / f"{t}.json"
        if out_p.exists():
            return t, -1
        rows = fetch_moex_candles(t, engine="stock", market="shares", board="TQBR")
        out_p.write_text(json.dumps(rows))
        return t, len(rows)

    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
        futs = {ex.submit(fetch_and_save_candle, t): t for t in candle_tickers}
        for i, fut in enumerate(concurrent.futures.as_completed(futs), 1):
            t = futs[fut]
            try:
                _, cnt = fut.result()
                if cnt == 0:
                    empty_tickers.append(t)
                elif cnt > 0:
                    fetched += 1
            except Exception as exc:
                empty_tickers.append(f"{t}:ERR({exc})")
            if i % 30 == 0 or i == len(candle_tickers):
                print(f"      candles progress: {i}/{len(candle_tickers)} (newly fetched={fetched}, empty={len(empty_tickers)})", flush=True)

    # 5. Индексы MOEX (IMOEX, MCFTR, MCFTRR, RUSFAR)
    print("[5/5] Fetching MOEX benchmark indices...", flush=True)
    bench_file = OUT_DIR / "benchmarks.json"
    benchmarks = {}
    for idx_sec in ["IMOEX", "MCFTR", "MCFTRR", "RUSFAR", "IMOEX2"]:
        try:
            rows = fetch_moex_candles(idx_sec, engine="stock", market="index", board="SNDX")
            benchmarks[idx_sec] = rows
            print(f"      {idx_sec}: {len(rows)} candles", flush=True)
        except Exception as exc:
            print(f"      {idx_sec}: ERR {exc}", flush=True)
    bench_file.write_text(json.dumps(benchmarks))

    # Краткая сводка
    total_events = sum(len(v["events"]) for v in dohod_data.values())
    with_decl = sum(
        1
        for v in dohod_data.values()
        for e in v["events"]
        if not e["is_forecast"] and e["declared_date"] and e["record_date"] and (e["dividend"] or 0) > 0
    )
    print("\n=== COLLECTION SUMMARY ===")
    print(f"Dohod tickers: {len(dohod_data)}, total rows: {total_events}, valid historical with declared_date: {with_decl}")
    print(f"Smart-Lab tickers: {len(sl_data)}")
    print(f"Empty/error MOEX candle tickers ({len(empty_tickers)}): {empty_tickers[:20]}")


if __name__ == "__main__":
    main()
