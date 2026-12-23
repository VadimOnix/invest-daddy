"""Fetch only missing MOEX series for the Dec 2026 audit, without modifying multiasset."""

import json
import time
from concurrent.futures import ThreadPoolExecutor
from datetime import date, timedelta
from urllib.request import urlopen

from collect_multiasset import BASE_DIR

OUT = BASE_DIR / "audit"
END = "2026-12-22"


def collect(job):
    name, route, start, end = job
    path = OUT / (name + ".json")
    if path.exists():
        return name, len(json.loads(path.read_text()))
    results = {}
    offset = 0
    while True:
        url = (
            f"https://iss.moex.com/iss/history/engines/{route}.json"
            f"?from={start}&till={end}&start={offset}&iss.meta=off"
        )
        for attempt in range(3):
            try:
                with urlopen(url, timeout=25) as response:
                    data = json.load(response)
                break
            except (OSError, ValueError):
                if attempt == 2:
                    raise
                time.sleep(attempt + 1)
        h = data["history"]
        for row in h["data"]:
            item = dict(zip(h["columns"], row))
            day = item["TRADEDATE"]
            if day in results:
                raise ValueError((name, day, "duplicate"))
            if name == "IMOEXDIV":
                results[day] = float(item["CLOSE"])
            elif item["SETTLEPRICE"] and item["CLOSE"] and item["VOLUME"]:
                results[day] = [item["CLOSE"], item["SETTLEPRICE"], item["VOLUME"]]
        cursor = data["history.cursor"]
        total = cursor["data"][0][cursor["columns"].index("TOTAL")]
        offset += len(h["data"])
        if offset >= total:
            break
        if not h["data"]:
            raise ValueError((name, "truncated"))
    if not results:
        raise ValueError((name, "empty"))
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(results, sort_keys=True))
    tmp.replace(path)
    return name, len(results)


def main():
    OUT.mkdir(exist_ok=True)
    jobs = [("IMOEXDIV", "stock/markets/index/securities/IMOEXDIV", "2023-11-14", END)]
    for path in sorted((BASE_DIR / "multiasset").glob("FUT_MM??.json")):
        name = path.stem[4:]
        if name == "MMH2" or (name.endswith("7") and name != "MMH7"):
            continue
        last = json.loads(path.read_text())[-1]["date"]
        expiry = "2027-03-18" if name == "MMH7" else last
        start = (date.fromisoformat(expiry) - timedelta(days=125)).isoformat()
        jobs.append(
            (name, f"futures/markets/forts/boards/RFUD/securities/{name}", start, min(last, END))
        )
    with ThreadPoolExecutor(max_workers=4) as executor:
        for name, count in executor.map(collect, jobs):
            print(name, count, flush=True)


if __name__ == "__main__":
    main()
