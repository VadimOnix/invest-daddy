# invest-daddy

MCP-сервер для T-Invest API: чтение портфелей + лимитная торговля строго на одном
экспериментальном счёте (плюс изолированный контур ЦФА и плагин Bybit V5). Все
риск-лимиты — в коде сервера, не в промпте.

## Навигация для разработчиков и ИИ-агентов

- [`AGENTS.md`](AGENTS.md) — правила работы в репозитории, инварианты безопасности и команды проверки (`make doctor`, `make verify`).
- [`docs/architecture.md`](docs/architecture.md) — карта бинарников, пакетов `internal/*`, торгового пайплайна и всех MCP-инструментов.
- [`docs/remote-mcp-and-nas.md`](docs/remote-mcp-and-nas.md) — фактический продакшн на NAS `asustore` (`192.168.30.104:18080`), SSH-туннель `secure_mcp.py`, `mcp_cli.py`, kill-switch и обновление контейнера.
- [`docs/dividend-strategy-analysis.md`](docs/dividend-strategy-analysis.md) и [`docs/superior-strategy-analysis.md`](docs/superior-strategy-analysis.md) — исследования дивидендных и хеджированных стратегий MOEX (`C4 Post`, `P5 Post`).

## Запуск

    cp .env.example .env        # заполнить токены и MCP_SECRET
    set -a; source .env; set +a
    make build && ./bin/tinvest-mcp

`source` — башизм; в POSIX `sh` тот же эффект даёт встроенная команда `.`:
`set -a; . .env; set +a`.

MCP-эндпоинт: `http://127.0.0.1:8080/mcp`, заголовок `Authorization: Bearer $MCP_SECRET`.
Быстрые zero-token гейты для Orca `--precheck` (под тем же `Bearer $MCP_SECRET`): `GET /signals/check` (MOEX интрадей) и `GET /dfa/check` (смарт-контракты ЦФА); liveness-пробник без секретов: `GET /healthz`.

## Инструменты

Чтение и аналитика (RO-токен): `list_accounts`, `get_portfolio`, `get_positions`, `get_operations`,
`get_last_prices` (с `price_rub` для облигаций), `get_order_book` (биржевой стакан),
`get_bond_details`, `search_instruments` (поиск по кэшу: `uid`, лотность, шаг цены,
признак whitelist), `get_trading_status` (текущий режим, лимиты, `cash_parking_uid` и остаток на день),
`get_candles` (`1m`/`5m`/`15m`/`1h`/`1d` + сессионный `VWAP`, `EMA9/21/50`, `RSI14`, `ATR14`, `VolumeRatio`),
`get_market_status` (фаза сессии MOEX по `Europe/Moscow`, окна входа/EOD и `NORMAL_TRADING`),
`scan_intraday_signals` (полный скан `STOP_LOSS`, `TIME_STOP_EOD`, `TAKE_PROFIT`, `STALE_ORDER`, `TIME_STOP`, `BUY_CANDIDATE`, `CASH_PARK`),
`scan_dfa_signals` (сканер доходности смарт-контрактов ЦФА «Цифрового счёта»: расчёт встроенного НКД «грязной цены», чистой `Net YTM` после `0.20%` комиссии, `DFA_SNIPE_BUY`, `DFA_PASSIVE_BUY`, `DFA_STALE_ORDER` перед ночными купонными отсечками и `DFA_DISTRESS_ALERT`),
`get_futures_margin`, `record_dividend_event`, `scan_dividend_signals`, `dividend_paper_step` (FORTS-фьючерсы `MXI`/`IMOEXF`, теневой журнал дивидендных событий и 8 параллельных paper-портфелей `C4 Post` / `P5 Post`).

Локальная пофазная CLI-утилита ребалансировки: `cmd/rebalance-29dec` (`--dry-run` по умолчанию, лимитные заявки по глубине стакана, `UsersService/CurrencyTransfer` и локальный аудит).

Торговля (`ALLOWED_TRADE_ACCOUNT_ID` и опциональный изолированный `ALLOWED_DFA_ACCOUNT_ID`): `post_limit_order`
(только лимитные заявки; `lots` — лоты, не штуки; `idempotency_key` возвращается и
переиспользуется при ретрае), `cancel_order`, `get_orders`, `get_order_state`.

Автономные контуры для единого Т-Инвест Orca Bot `moex-intraday-trader` (`scripts/orca-bot/`):
- `bot_prompt.md` — единый регламент (`SOUL.md`) на два изолированных контура: счёт акций MOEX + `TMON@` (`ALLOWED_TRADE_ACCOUNT_ID`) и «Цифровой счёт» смарт-контрактов ЦФА (`ALLOWED_DFA_ACCOUNT_ID`);
- `intraday_precheck.py` и `dfa_precheck.py` — zero-token гейты `--precheck` (`GET /signals/check` и `GET /dfa/check`);
- `mcp_cli.py` и `orca_setup_commands.sh` — автономный Streamable HTTP MCP CLI без внешних зависимостей и команды развёртывания расписаний бота.

## Риск-лимиты (серверные, обойти нельзя)

`MAX_ORDER_RUB` (включая НКД облигаций), `MAX_POSITION_SHARE` (с учётом уже открытых
BUY-лимиток в стакане), `MAX_ORDERS_PER_DAY`, `MAX_TURNOVER_PER_DAY`, `COMMISSION_BPS`
(буфер комиссии на покупку, по умолчанию `30` = 0.30%), проверка кратности цены шагу
`min_price_increment` (для бондов пересчитывается из `%` номинала в рубли),
`INSTRUMENT_WHITELIST` (пусто = торговля запрещена), запрет шортов и маржи, только
RUB-инструменты типов `share`/`bond`/`etf` (валютные пары `currency` доступны только на
чтение; у бондов проверяется валюта расчётов, номинала и НКД), идемпотентные заявки,
дневные счётчики переживают рестарт. При заданном `CASH_PARKING_UID` (например БПИФ
денежного рынка `TMON@`) свободный кэш может парковаться до `100%` портфеля без плеча
(`CASH_PARKING_FEE_BPS`, `CASH_PARKING_BUFFER_RUB`), не смешиваясь с лимитом доли `MAX_POSITION_SHARE` для акций.
При включённом контуре «Цифрового счёта» (`ALLOWED_DFA_ACCOUNT_ID`, `DFA_TRADING_ENABLED=true`)
действует полностью изолированный набор правил `checkDFA` и отдельный файл счётчиков
`dfa_counters.json`: только тип `debt_dfa` из `DFA_WHITELIST`, запрет продаж по умолчанию
(`DFA_ALLOW_SELL=false`, `Buy-to-Maturity`), буфер комиссии `DFA_COMMISSION_BPS` (`20` = 0.20%),
лимит на группу эмитента `DFA_MAX_ISSUER_SHARE` (`0.25`) и совокупный потолок корзины
`BBB/BBB+` `DFA_MAX_BBB_SHARE` (`0.20`).
Аудит: `AUDIT_LOG_FILE` (JSONL с `fsync` и символическими `protojson`-именами enum'ов).

Kill switch: `touch $KILL_SWITCH_FILE` — торговля (включая `post_limit_order` и
`cancel_order`) мгновенно отключается, чтение продолжает работать. Отказ записи аудита
тоже блокирует торговлю (fail-closed).

## Этапы запуска

0. **Песочница**: `TINVEST_SANDBOX=true`, `TINVEST_TOKEN_SANDBOX`;
   `go run ./cmd/sandbox-bootstrap` создаёт счёт и зачисляет 100 000 ₽;
   `scripts/sandbox_smoke.sh` гоняет полный цикл.
1. **Боевой счёт, только чтение**: `TRADING_ENABLED=false`, `PAPER_TRADING=false`.
2. **Paper-режим**: `PAPER_TRADING=true`, `TRADING_ENABLED=false` (достаточно
   `TINVEST_TOKEN_RO` и `ALLOWED_TRADE_ACCOUNT_ID`) — реальный снапшот, все лимиты,
   персистентные дневные счётчики, in-memory учёт открытых виртуальных заявок (кэш и
   доля позиции до отмены или рестарта) и запись `order_paper` в `audit.jsonl` без вызова брокера.
3. **Живая торговля**: `TRADING_ENABLED=true`, `PAPER_TRADING=false`,
   `MAX_ORDER_RUB` 5000–10000. Размер заявки не увеличивать по итогам серии удачных сделок.

## Деплой

Фактический боевой сервер развёрнут на домашнем NAS `asustore` (`192.168.30.104:18080`, `/volume1/Docker/invest-daddy/`) — см. [`docs/remote-mcp-and-nas.md`](docs/remote-mcp-and-nas.md).

Альтернативный облачный путь — через Coolify из образа `ghcr.io/vadimonix/invest-daddy` (GitHub Actions собирает его
на пуш тега) — см. [`docs/deploy-coolify.md`](docs/deploy-coolify.md). Ниже — альтернативный путь: голый бинарник
под systemd.

Сборка: `CGO_ENABLED=0` (статический бинарник), см. `Makefile`.

Провижининг (systemd, `deploy/systemd/tinvest-mcp.service`):

    useradd --system --no-create-home --shell /usr/sbin/nologin tinvest
    install -m 755 bin/tinvest-mcp /usr/local/bin/tinvest-mcp
    install -m 600 .env /etc/tinvest-mcp.env
    cp deploy/systemd/tinvest-mcp.service /etc/systemd/system/
    systemctl daemon-reload && systemctl enable --now tinvest-mcp

Каталог `/var/lib/tinvest-mcp` создаёт `StateDirectory=` из юнита (chown
`tinvest:tinvest`, до старта `ExecStart`) — руками `mkdir` не нужен. В
`/etc/tinvest-mcp.env` для продакшена указать абсолютные пути внутри этого
каталога, а не относительные дефолты `./data/...` из `.env.example`:

    CACHE_DIR=/var/lib/tinvest-mcp
    AUDIT_LOG_FILE=/var/lib/tinvest-mcp/audit.jsonl
    KILL_SWITCH_FILE=/var/lib/tinvest-mcp/killswitch

`AUDIT_LOG_FILE` — только дозапись (append-only); при ротации внешним `logrotate`
послать процессу `SIGHUP` (`systemctl reload tinvest-mcp`), чтобы сервер атомарно
переоткрыл `AUDIT_LOG_FILE` на новом inode. Резервное копирование каталога настроить отдельно.

Опционально: `TINVEST_APP_NAME` переопределяет имя приложения, которое сервер
передаёт T-Invest API (по умолчанию `VadimOnix.invest-daddy`); трогать обычно не нужно.

Внешний доступ — `deploy/cloudflared/config.yml` (Cloudflare Tunnel, входящие
порты на VPS не открываются вообще). Чтобы туннель тоже переживал ребут:
`cloudflared service install` (ставит свой systemd-юнит) либо написать
аналогичный `tinvest-mcp.service` юнит вручную.

Чек-лист перед боевым трафиком:

- [ ] `systemctl status tinvest-mcp` — `active (running)`; `/var/lib/tinvest-mcp`
      создан и принадлежит `tinvest:tinvest`.
- [ ] `/etc/tinvest-mcp.env` — `chmod 600`.
- [ ] `cloudflared tunnel info tinvest-mcp` — коннекторы подняты, DNS-запись создана.
- [ ] **Cloudflare Access настроен отдельно от `config.yml`.** Файл туннеля
      его не создаёт и не включает — политика (Application + Service Token)
      на hostname настраивается вручную в Zero Trust dashboard. Пока её нет,
      hostname защищён снаружи только Bearer-слоем (`MCP_SECRET`), без
      второго слоя.
- [ ] Ротация и бэкап `AUDIT_LOG_FILE` настроены вне приложения.

## Токены

`TINVEST_TOKEN_RO` — только чтение (все read-методы). `TINVEST_TOKEN_TRADE` —
исключительно торговые методы. Торговый токен действует на ВСЕ счета владельца —
единственная граница между экспериментом и основным портфелем — этот сервер.

---

## Плагин Bybit V5 (UTA) и всепогодная стратегия среднего риска

Сервер поддерживает подключение счёта **Bybit Unified Trading Account (Spot + Linear Perpetuals)**
— как совместно с T-Invest, так и автономно (без токенов T-Invest, при `BYBIT_ENABLED=true`).

- **Подробная спецификация стратегии, 3-летний бэктест на реальных данных Bybit и пошаговый запуск:** см. [`docs/bybit-strategy.md`](docs/bybit-strategy.md).
- **Стратегия (приоритет: стабильность и средний риск):** Breadth-Adaptive Volatility-Targeted Dual-Momentum (`TargetVol=15%`, `MaxLeverage=2x`, защитное золото `XAUTUSDT`, биржевой StopLoss `4×ATR14`, плавный drawdown-троттл `3%→12%`) + оверлей дельта-нейтрального Funding Carry (`Spot Long + 1x Linear Short`) на свободную маржу.
- **MCP-инструменты Bybit:** `bybit_get_account`, `bybit_get_positions`, `bybit_get_market_data`, `bybit_get_funding_history`, `bybit_get_executions`, `bybit_get_trading_status`, `bybit_scan_strategy`, `bybit_place_order`, `bybit_cancel_order`, `bybit_get_orders`, `bybit_set_leverage`, `bybit_set_trading_stop`.
- **Zero-token HTTP precheck:** `GET /bybit/signals/check` (под тем же `Authorization: Bearer $MCP_SECRET`), скрипт `scripts/bybit-bot/bybit_precheck.py` и регламент `scripts/bybit-bot/bot_prompt.md`.
- **Утилиты (`make build-all`):**
  - `./bin/bybit-bootstrap` — проверка подключения, синхронизация часов, верификация UTA/UID, пополнение Demo Trading виртуальными USDT и превью стратегии;
  - `./bin/bybit-runner --once|--loop 15m [--dry-run]` — автономный 24/7 исполнитель стратегии (0 LLM-токенов, строго через серверный `bybitrisk.Engine`, аудит и kill-switch);
  - `scripts/bybit_smoke.sh` — полный smoke-цикл Bybit через MCP HTTP.
