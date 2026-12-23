# Скрипты исследования дивидендных стратегий на MOEX (2015–2026)

Полный отчёт с результатами: [`docs/dividend-strategy-analysis.md`](../../docs/dividend-strategy-analysis.md).

## Воспроизведение

По умолчанию сырые кэши (`dohod.ru`, `smart-lab.ru`, дневные свечи MOEX ISS) сохраняются в каталог из переменной окружения `DIV_DATA_DIR` (вне git-репозитория).

```bash
export DIV_DATA_DIR=/tmp/moex_div_data

# 1. Сбор данных (dohod.ru, smart-lab.ru, MOEX ISS TQBR + бенчмарки)
python3 research/dividend_strategy/collect_data.py

# 2. Верификация дат отсечек, сплитов и event study вокруг declared_date
python3 research/dividend_strategy/verify_dataset.py

# 3. Базовый анализ входов/выходов, фильтров и сравнение Pre-Gap vs Post-Gap
python3 research/dividend_strategy/analyze_strategies.py

# 4. Глубокая диагностика (планки -10%, 3 налоговых режима, div/RUSFAR, IS vs OOS)
python3 research/dividend_strategy/deep_diagnostics.py

# 5. Дневной mark-to-market портфельный симулятор (2018-2026, 2022-2026, 2015-2026)
python3 research/dividend_strategy/portfolio_backtest.py

# 6. Очищенный аудит устойчивости (дедупликация ао/ап, ADV>=50M, НДФЛ 13%/15%, хедж IMOEX)
python3 research/dividend_strategy/robustness_audit.py
```

Зависимости: только стандартная библиотека Python 3.10+ (внешние пакеты не требуются).
