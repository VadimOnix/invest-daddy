# invest-daddy

MCP-сервер для T-Invest API: чтение портфелей + лимитная торговля строго на одном
экспериментальном счёте. Все риск-лимиты — в коде сервера, не в промпте.

## Запуск

    cp .env.example .env        # заполнить токены и MCP_SECRET
    set -a; source .env; set +a
    make build && ./bin/tinvest-mcp

MCP-эндпоинт: `http://127.0.0.1:8080/mcp`, заголовок `Authorization: Bearer $MCP_SECRET`.

## Инструменты

Чтение (RO-токен): `list_accounts`, `get_portfolio`, `get_positions`, `get_operations`,
`get_last_prices`, `get_bond_details`.

Торговля (TRADE-токен, только `ALLOWED_TRADE_ACCOUNT_ID`): `post_limit_order`
(только лимитные заявки; `lots` — лоты, не штуки; `idempotency_key` возвращается и
переиспользуется при ретрае), `cancel_order`, `get_orders`, `get_order_state`.

## Риск-лимиты (серверные, обойти нельзя)

`MAX_ORDER_RUB`, `MAX_POSITION_SHARE`, `MAX_ORDERS_PER_DAY`, `MAX_TURNOVER_PER_DAY`,
`INSTRUMENT_WHITELIST` (пусто = торговля запрещена), запрет шортов и маржи, только
RUB-инструменты, идемпотентные заявки, дневные счётчики переживают рестарт.
Аудит: `AUDIT_LOG_FILE` (JSONL, каждая проверка и заявка).

Kill switch: `touch $KILL_SWITCH_FILE` — торговля мгновенно отключается, чтение
продолжает работать. Отказ записи аудита тоже блокирует торговлю (fail-closed).

## Этапы запуска

0. **Песочница**: `TINVEST_SANDBOX=true`, `TINVEST_TOKEN_SANDBOX`;
   `go run ./cmd/sandbox-bootstrap` создаёт счёт и зачисляет 100 000 ₽;
   `scripts/sandbox_smoke.sh` гоняет полный цикл.
1. **Боевой счёт, только чтение**: `TRADING_ENABLED=false`.
2. **Paper-режим**: решения логируются, не исполняются.
3. **Живая торговля**: `MAX_ORDER_RUB` 5000–10000. Размер заявки не увеличивать
   по итогам серии удачных сделок.

## Деплой

`deploy/systemd/tinvest-mcp.service` (EnvironmentFile `/etc/tinvest-mcp.env`,
chmod 600; данные в `/var/lib/tinvest-mcp`: `CACHE_DIR`, `AUDIT_LOG_FILE`,
`KILL_SWITCH_FILE`). Внешний доступ — `deploy/cloudflared/config.yml`
(Cloudflare Tunnel + Access, входящие порты не открываются).

Сборка: `CGO_ENABLED=0` (статический бинарник), см. `Makefile`.

## Токены

`TINVEST_TOKEN_RO` — только чтение (все read-методы). `TINVEST_TOKEN_TRADE` —
исключительно торговые методы. Торговый токен действует на ВСЕ счета владельца —
единственная граница между экспериментом и основным портфелем — этот сервер.
