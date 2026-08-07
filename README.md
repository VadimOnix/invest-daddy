# invest-daddy

MCP-сервер для T-Invest API: чтение портфелей + лимитная торговля строго на одном
экспериментальном счёте. Все риск-лимиты — в коде сервера, не в промпте.

## Запуск

    cp .env.example .env        # заполнить токены и MCP_SECRET
    set -a; source .env; set +a
    make build && ./bin/tinvest-mcp

`source` — башизм; в POSIX `sh` тот же эффект даёт встроенная команда `.`:
`set -a; . .env; set +a`.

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

Через Coolify из образа `ghcr.io/vadimonix/invest-daddy` (GitHub Actions собирает его
на пуш тега) — см. `docs/deploy-coolify.md`. Ниже — альтернативный путь: голый бинарник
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

`AUDIT_LOG_FILE` — только дозапись (append-only); сервер сам его не ротирует
и не бэкапит. Настроить `logrotate` (или аналог) и резервное копирование
каталога отдельно.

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
