# Карта invest-daddy

Начните с [правил работы](../AGENTS.md). Сборка и тесты — `make verify`.
Если на macOS запуск `make` блокирует лицензия Xcode, при установленных Command Line Tools используйте
`DEVELOPER_DIR=/Library/Developer/CommandLineTools make verify`. Эта настройка действует только для одного запуска.
Подключение описано в [инструкции по MCP и NAS](remote-mcp-and-nas.md).
Для изменения торгового пути используйте тестовые клиенты, без вызовов боевого API.

## Точки входа

| Команда | Что запускает и что может изменить |
| --- | --- |
| [tinvest-mcp](../cmd/tinvest-mcp/main.go) | Загружает `config`, создаёт клиенты, кэши, аудит и движки, подключает HTTP. T-Invest и Bybit доступны по отдельности или вместе. |
| [bybit-runner](../cmd/bybit-runner/main.go) | `bybitapp → bybitstrategy.Executor.Execute`. Цикл каждые 15 минут по умолчанию. `--once` ограничивает число циклов, `--dry-run` отключает исполнение плана. |
| [bybit-bootstrap](../cmd/bybit-bootstrap/main.go) | Проверка UTA и предварительный скан. В Demo с торговыми правами по умолчанию запрашивает виртуальные средства, `--demo-usdt 0` отключает пополнение. |
| [sandbox-bootstrap](../cmd/sandbox-bootstrap/main.go) | Открывает и пополняет счёт в песочнице T-Invest. |
| [rebalance-29dec](../cmd/rebalance-29dec/main.go) | Разовый CLI через `tinvest` напрямую, вне MCP и его движка риска. По умолчанию `check`, без исполнения. Продажа, перевод и покупки разделены на фазы. Реальные действия требуют отдельного поручения. |

## Зависимости и состояние

Стрелка указывает на используемый пакет из [internal](../internal/). Общий источник настроек — [config](../internal/config/).

```text
tinvest-mcp → server → mcptools
  mcptools → signals → risk → dfa → instruments → tinvest (gRPC)
           → dividend → instruments
           → risk, dfa, instruments, tinvest

tinvest-mcp / bybit-runner / bybit-bootstrap → bybitapp
  bybitapp → mcptools, bybitstrategy, bybitrisk, bybit, risk
  mcptools → bybitstrategy → bybitrisk → risk (аудит и счётчики)
           → bybitrisk, bybit
  bybitstrategy / bybitrisk → bybit (REST V5)
```

- [instruments](../internal/instruments/cache.go) хранит UID, тикеры, лотность и параметры инструментов. [signals](../internal/signals/) считает свечные и биржевые индикаторы, [dfa](../internal/dfa/) ведёт каталог и сканирует ЦФА. [dividend](../internal/dividend/) разделяет журнал событий, расчёт сигналов, планировщик живого портфеля `C4 Post` ([live.go](../internal/dividend/live.go)) и бумажный портфель.
- [risk](../internal/risk/) ведёт отдельные дневные счётчики обычного счёта и ЦФА (`counters.json`, `dfa_counters.json`). Журнал и симулятор дивидендов хранятся в `dividend_journal.json` и `dividend_paper.json`. Бумажные лимитные заявки T-Invest живут в памяти процесса.
- [bybitapp](../internal/bybitapp/runtime.go) связывает [клиент](../internal/bybit/), [планировщик и исполнитель](../internal/bybitstrategy/) с [риском и симулятором](../internal/bybitrisk/). У Bybit свои `bybit_counters.json`, `bybit_risk_state.json`, `bybit_paper_state.json`. Mutex обработчика и исполнителя общий **внутри процесса**. Отдельный runner с сервером им не синхронизирован.
- Тестовые клиенты — [tinvesttest](../internal/tinvest/tinvesttest/) и [bybittest](../internal/bybit/bybittest/). [orca-bot](../scripts/orca-bot/) содержит MCP CLI и предварительные проверки MOEX (`dividend_precheck.py`, `intraday_precheck.py`) и ЦФА (`dfa_precheck.py`), [bybit-bot](../scripts/bybit-bot/) — HTTP-проверку и прямой запуск runner. Скрипты `*_smoke.sh` обращаются к внешним системам. [Проверка инвариантов](../scripts/check_repo_invariants.py) работает локально.
- [dividend_strategy](../research/dividend_strategy/) и [superior_strategy](../research/superior_strategy/) собирают данные и проверяют гипотезы вне торгового сервера. Для бэктеста отделяйте время доступности сигнала от исполнения и учитывайте комиссии.

## Путь лимитной заявки T-Invest

[PostLimitOrder](../internal/mcptools/trade.go) и [Engine.CheckOrder](../internal/risk/engine.go) задают порядок операций.

```text
guardAccount → проверка параметров, UID и ключа → lockTrade → buildSnapshot
→ risk.Engine.CheckOrder (лимиты, резерв, audit.Log order_check)
→ audit.Log order_post → PostOrder → Release / AuditPosted / UNKNOWN
```

1. Допустим только разрешённый основной счёт или отдельный счёт ЦФА. Под блокировкой заново читаются портфель, позиции и открытые заявки. Движок проверяет доступность торговли, инструмент, средства и лимиты соответствующего счёта.
2. Аудит до отправки работает по принципу fail-closed. При недоступном [аудите](../internal/risk/audit.go) заявка отклоняется, созданный резерв снимается. Бумажный режим проходит проверки и пишет `order_paper` вместо вызова брокера.
3. При окончательном отказе освободите резерв через `Release`. При успехе сохраните расход лимита и вызовите `AuditPosted`. Ошибка записи ответа уже не отменяет исполнение.
4. При тайм-ауте с неизвестным результатом сохраните резерв и верните `IsError=true`, `status=UNKNOWN`, исходный `idempotency_key` в структурированном результате. Сначала сверьте заявки у брокера. Для повтора используйте только тот же ключ. У Bybit аналогичный идентификатор — `order_link_id`.

**Единицы и идентификаторы**

- Тикер `T` неоднозначен. Для Т-Технологий TQBR используйте UID `87db07bc-0e02-4e29-90bb-05e8ef791d7b`. Проверяйте UID и в списке разрешённых инструментов.
- Количество заявки задаётся в лотах. Все преобразования `units/nano` выполняйте через [money.go](../internal/tinvest/money.go). В MCP проверенная рублёвая цена акций, облигаций, БПИФ и ЦФА отправляется с явным `PRICE_TYPE_CURRENCY`, а лимитная цена фьючерсов FORTS (`MXI` / `IMOEXF`) задаётся в пунктах и отправляется с `PRICE_TYPE_POINT` после обновления живого ГО (`GetFuturesMargin`). В `rebalance-29dec` сырая котировка облигации из стакана выражена в процентах номинала и передаётся с `PRICE_TYPE_POINT`. Подмена единиц меняет лимитную цену.
- На цифровом счёте `GetPositions` может вернуть `50004 NotFound`. Чтение восстанавливает остатки из `GetPortfolio`. В торговом снимке такой переход разрешён только для счёта ЦФА, с учётом средств под активные покупки. Остальные ошибки прерывают расчёт.

## Контракты MCP и HTTP

[server.Handler](../internal/server/server.go) регистрирует инструменты при наличии соответствующего клиента. При включении обеих интеграций доступны 34 инструмента.

| Регистрация и назначение | Имена MCP |
| --- | --- |
| [T-Invest, счета и операции](../internal/mcptools/read.go) | `list_accounts`, `get_portfolio`, `get_positions`, `get_operations`, `get_trading_status` |
| T-Invest, рынок | `search_instruments`, `get_last_prices`, `get_order_book`, `get_candles`, `get_market_status`, `get_bond_details`, `get_futures_margin` |
| [Сигналы MOEX и ЦФА](../internal/mcptools/signals.go) | `scan_intraday_signals`, `scan_dfa_signals` |
| [Дивиденды](../internal/mcptools/dividend.go) | `scan_dividend_signals` читает; `record_dividend_event`, `sync_broker_dividends` и `dividend_paper_step` меняют локальное состояние |
| [Заявки T-Invest и ЦФА](../internal/mcptools/trade.go) | `get_orders`, `get_order_state`, `post_limit_order`, `cancel_order` |
| [Bybit, чтение и стратегия](../internal/mcptools/bybit_read.go) | `bybit_get_account`, `bybit_get_positions`, `bybit_get_market_data`, `bybit_get_funding_history`, `bybit_get_executions`, `bybit_get_trading_status`, `bybit_scan_strategy` |
| [Bybit, заявки и позиции](../internal/mcptools/bybit_trade.go) | `bybit_get_orders`, `bybit_place_order`, `bybit_cancel_order`, `bybit_set_leverage`, `bybit_set_trading_stop` |

| Маршрут | Доступ | Поведение |
| --- | --- | --- |
| `/mcp`, `/mcp/` | Bearer | Streamable HTTP MCP. Сохраните `Mcp-Session-Id` из ответа `initialize` до закрытия сессии. |
| `/healthz` | GET/HEAD без авторизации | Жив ли процесс. Состояние брокера проверяйте отдельно. |
| `/signals/check` | GET/HEAD, Bearer | `CheckIntradaySignals`, предварительная проверка интрадей MOEX |
| `/dividend/check` | GET/HEAD, Bearer | `CheckDividendSignals`, предварительная проверка `C4 Post` (дивиденды + `MXI` хедж + `SBFR`) |
| `/dfa/check` | GET/HEAD, Bearer | `CheckDFASignals`, предварительная проверка ЦФА |
| `/bybit/signals/check` | GET/HEAD, Bearer | `CheckBybitSignals`, скан стратегии без исполнения |
| `/autopilot/status` | GET/HEAD, Bearer | Статус встроенного 24/7 автопилота ([internal/autopilot](../internal/autopilot/runner.go)): `C4 Post`, `ЦФА`, `Bybit`, алерты и последние действия |

У маршрутов проверки сигналов отключённый клиент даёт HTTP 404, ошибка сканера — 502. [mcp_cli.py](../scripts/orca-bot/mcp_cli.py) возвращает код 0 при успехе, 1 при `MCPCLIError`, 2 при ошибке инструмента. При коде 2 проверяйте поле `result`, чтобы сохранить ключ заявки.

## Как расширять

- **Инструмент MCP.** Опишите типы входа и выхода с JSON-тегами, обработчик и аннотации побочных эффектов. Добавьте регистрацию в `RegisterRead`, `RegisterTrade` или `RegisterBybit`. Проверьте `tools/list`, `tools/call`, ошибочный ввод, отключённого клиента и совместимость CLI. Обновите таблицу.
- **Стратегия.** Отделите расчёт плана от исполнения. Проверьте пустые и устаревшие данные, закрытую сессию, отсутствие будущих данных и повтор одного события. Сначала используйте симулятор, проводите реальные заявки только через существующие проверки риска.
- **Настройка.** Добавьте поле в `internal/config`, чтение литерального имени, безопасное значение по умолчанию, границы и тесты. Обновите [пример окружения](../.env.example). Для старого имени проверьте приоритет нового и явно перечислите необязательный алиас в проверяющем скрипте.
- **Лимит.** Меняйте серверный `risk` или `bybitrisk`. Покройте равенство порогу, превышение, конкурентные вызовы, отказ аудита, отмену до отправки, окончательный отказ и неизвестный ответ брокера. Проверьте остаток лимита и число фактических вызовов на тестовом клиенте.
