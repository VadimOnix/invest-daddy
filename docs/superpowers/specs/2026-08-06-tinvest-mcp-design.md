# T-Invest MCP Server — дизайн

Дата: 2026-08-06. Основа: спецификация пользователя (полный текст в конце). Здесь — распределение по коду и решения, которые спека оставила открытыми.

## Цель

MCP-сервер (Go, streamable-http, `127.0.0.1:8080`) для T-Invest API через gRPC:
чтение всех счетов + торговля лимитками строго на одном экспериментальном счёте.
Граница безопасности — код сервера, не промпт.

## Структура пакетов

```
cmd/tinvest-mcp/main.go     — сборка зависимостей, запуск HTTP
internal/config/            — env-парсинг, валидация, kill-switch файл
internal/tinvest/           — gRPC-соединение, auth-интерцептор (per-call токен),
                              ретраи/бэкофф на 429, конвертация {units,nano}
internal/instruments/       — кэш справочника (JSON на диске, TTL 24ч),
                              резолв uid → тикер/название/лотность/валюта
internal/risk/              — риск-движок: все лимиты раздела «Риск-лимиты»,
                              дневные счётчики, аудит-лог (JSONL)
internal/mcptools/          — обработчики MCP-инструментов (read + trade)
internal/server/            — MCP-сервер, HTTP middleware Authorization
deploy/systemd/tinvest-mcp.service
deploy/cloudflared/config.yml
.env.example
```

Каждый пакет тестируется отдельно; gRPC-бэкенд в тестах — in-memory фейк.

## Конфигурация (env)

| Переменная | Назначение |
|---|---|
| `TINVEST_TOKEN_RO` | все read-методы |
| `TINVEST_TOKEN_TRADE` | только торговые методы |
| `TINVEST_SANDBOX` | `true` → эндпоинт песочницы, токен `TINVEST_TOKEN_SANDBOX` |
| `ALLOWED_TRADE_ACCOUNT_ID` | единственный торговый счёт |
| `MCP_SECRET` | Bearer-секрет, сравнение constant-time |
| `LISTEN_ADDR` | по умолчанию `127.0.0.1:8080` |
| `TRADING_ENABLED` | по умолчанию `false` |
| `KILL_SWITCH_FILE` | существует → торговля отключена, чтение работает |
| `MAX_ORDER_RUB`, `MAX_POSITION_SHARE`, `MAX_ORDERS_PER_DAY`, `MAX_TURNOVER_PER_DAY` | лимиты |
| `INSTRUMENT_WHITELIST` | список uid/тикеров; **пусто = торговля запрещена** |
| `CACHE_DIR`, `AUDIT_LOG_FILE` | пути данных |

## Инструменты MCP

Read (RO-токен): `list_accounts`, `get_portfolio` (тикеры+названия, агрегация по классам),
`get_positions`, `get_operations` (GetOperationsByCursor, пагинация),
`get_last_prices`, `get_bond_details` (купоны, оферта, дюрация, амортизация).

Trade (TRADE-токен, только разрешённый счёт): `post_limit_order`, `cancel_order`,
`get_orders`, `get_order_state`. Рыночных заявок нет. Шорты и маржа отсекаются валидацией.

## Порядок проверок торгового вызова

1. `account_id == ALLOWED_TRADE_ACCOUNT_ID` — на входе в handler, до всего.
2. `TRADING_ENABLED` и отсутствие kill-switch файла.
3. Инструмент в whitelist; лотность из кэша; `lots × lot × price ≤ MAX_ORDER_RUB`.
4. Дневные счётчики заявок и оборота.
5. Продажа: итоговая позиция ≥ 0. Покупка: свободных рублей достаточно.
6. Доля инструмента после исполнения ≤ `MAX_POSITION_SHARE`.
7. Аудит-лог: полное тело запроса, ответ, timestamp — до и после вызова API.

`order_id` — идемпотентный UUID: параметр `idempotency_key`; сервер генерирует,
возвращает клиенту, ретраи шлют тот же. `quantity` в PostOrder — лоты; пересчёт и
проверка через справочник обязательны.

## Решения по умолчанию (спека оставляла выбор)

| Вопрос | Решение | Почему |
|---|---|---|
| Кэш справочника | JSON на диске, не BoltDB | одна структура, читаемо, без CGO и зависимостей |
| Protobuf | готовый пакет `russianinvestments/invest-api-go-sdk` (сгенерированные stubs) | без своей protoc-цепочки; тонкая обёртка своя |
| Формат секрета | заголовок `Authorization: Bearer <MCP_SECRET>` | стандарт, совместим с Cloudflare Access |
| Whitelist по умолчанию | пустой = запрет торговли | safe-by-default |
| Деньги | `{units,nano} → float64` в одном хелпере | по спеке; точность достаточна для валидации лимитов |
| Внешний доступ | Cloudflare Tunnel (конфиг в deploy/) | вариант с Caddy — вне скоупа кода |

## Этапы (из спеки, без изменений)

0 — песочница, полный цикл; 1 — боевой счёт, `TRADING_ENABLED=false`;
2 — paper-режим; 3 — живая торговля с `MAX_ORDER_RUB` 5–10 тыс.
Код пишется сразу полный; этапы — конфигурация, не ветки кода.

## Тестирование

TDD. Юнит-тесты: риск-движок (каждый лимит — отдельный отказ), конвертация денег,
идемпотентность, middleware (401), кэш. Интеграционные: фейковый gRPC-сервер
в памяти, полный цикл инструментов. Ручная проверка этапа 0 — песочница по
`TINVEST_TOKEN_SANDBOX` (докупить из developer.tbank.ru/invest/api актуальный
эндпоинт песочницы при реализации).

---

## Исходная спецификация пользователя

(сохранена как приложение; полный текст — в истории сессии, здесь ключевое:
разделы 1–9 спеки применяются как написано; отступления перечислены выше в
«Решениях по умолчанию».)
