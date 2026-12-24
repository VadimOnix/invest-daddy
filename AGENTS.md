# AGENTS.md — Инструкция для ИИ-агентов в `invest-daddy`

Этот файл — единая точка входа для всех coding/research/ops-агентов (Antigravity, Codex, Claude, Orca bots), работающих с репозиторием `invest-daddy`.
Держите его компактным и актуальным; детали архитектуры вынесены в [`docs/architecture.md`](docs/architecture.md), а эксплуатация удалённого MCP на NAS — в [`docs/remote-mcp-and-nas.md`](docs/remote-mcp-and-nas.md).

---

## 1. Назначение репозитория и карта бинарников

`invest-daddy` — Go-сервер Streamable HTTP MCP и автономные раннеры для **T-Invest API (MOEX + FORTS + ЦФА Атомайз)** и **Bybit V5 (UTA)**. Все жёсткие торговые риск-лимиты находятся в Go-коде сервера (`internal/risk`, `internal/bybitrisk`), а не в промптах.

| Бинарник / каталог | Назначение |
|---|---|
| `cmd/tinvest-mcp` | Основной HTTP/MCP-сервер (`/mcp`, `/healthz`, `/signals/check`, `/dfa/check`, `/bybit/signals/check`) |
| `cmd/sandbox-bootstrap` | Одноразовая инициализация песочницы T-Invest (этап 0) |
| `cmd/bybit-bootstrap` | Проверка подключения Bybit UTA / Demo и превью стратегии |
| `cmd/bybit-runner` | Автономный 24/7 исполнитель всепогодной стратегии Bybit (`--once`/`--loop`/`--dry-run`) |
| `cmd/rebalance-29dec` | Локальная пофазная CLI-утилита ребалансировки (`--dry-run` по умолчанию, `CurrencyTransfer`, аудит) |
| `internal/*` | Ядро: `config`, `tinvest`, `instruments`, `risk`, `signals`, `dfa`, `dividend`, `mcptools`, `server`, `bybit*` |
| `scripts/orca-bot/` | Автономный CLI `mcp_cli.py`, zero-token пречеки и регламенты Orca-бота (`bot_prompt.md`) |
| `scripts/bybit-bot/` | Пречеки и регламент Bybit-бота |
| `scripts/agent_doctor.sh` | Быстрая read-only диагностика среды и удалённого MCP без вывода секретов |
| `scripts/check_repo_invariants.py` | Машинная проверка инвариантов репозитория (`.env.example`, `Makefile`, CI, ссылки, гигиена секретов) |
| `research/` | Воспроизводимые бэктесты дивидендной и хеджированной стратегий (`C4 Post`, `P5 Post`) |

Подробная карта зависимостей, локов и всех MCP-тулов: [`docs/architecture.md`](docs/architecture.md).

---

## 2. Реальная топология продакшена и удалённый MCP

> **Критически важно:** боевой `invest-daddy` работает **НЕ на VPS `nktelecom`** (на `nktelecom` / `46.243.3.161` крутится только `family-budget-bot.service`), а на **домашнем NAS `asustore` (`turbinastore`, `192.168.30.104`)**!

- **Контейнер на NAS (`asustore-root`):** `invest-daddy` (образ `invest-daddy:0.5.0`, `network_mode: host`, `user: 65532:65532`, `read_only: true`).
- **Каталог деплоя на NAS:** `/volume1/Docker/invest-daddy/` (`docker-compose.yml`, `.env` `chmod 600`, `./data:/data`).
- **HTTP-эндпоинт в LAN:** `http://192.168.30.104:18080` (`GET /healthz` без авторизации; `/mcp`, `/signals/check`, `/dfa/check` — с `Authorization: Bearer $MCP_SECRET`).
- **Нативный MCP в Antigravity / Orca:** проксируется через `~/.local/share/orca-harness/secure_mcp.py` по SSH-туннелю `asustore -W 127.0.0.1:18080` (токен берётся из macOS Keychain, открытых секретов в конфиге MCP нет).
- **Аварийная остановка боевой торговли (kill-switch):**
  ```bash
  ssh asustore-root 'touch /volume1/Docker/invest-daddy/data/killswitch'
  ```
  Чтение (`list_accounts`, `get_portfolio` и т.д.) при этом продолжает работать, а любые `post_limit_order` / `cancel_order` блокируются мгновенно.

Полный регламент работы с удалённым MCP, логами, `mcp_cli.py` и безопасным обновлением контейнера на NAS см. в [`docs/remote-mcp-and-nas.md`](docs/remote-mcp-and-nas.md).

---

## 3. Железные инварианты безопасности (нарушать ЗАПРЕЩЕНО)

1. **Секреты:** НИКОГДА не читайте для вывода, не печатайте и не коммитьте `.env`, `/volume1/Docker/invest-daddy/.env`, `~/.config/invest-daddy/rebalance.env`, `MCP_SECRET`, `TINVEST_TOKEN_*`, `BYBIT_API_*`, заголовки `Authorization`. Допустимы только проверки существования/прав (`ls -l`) и имён ключей без значений.
2. **Изоляция счетов T-Invest:**
   - Боевой MCP-сервер торгует **строго** на двух изолированных счетах: `ALLOWED_TRADE_ACCOUNT_ID=2306508045` («ИИ Торговля») и `ALLOWED_DFA_ACCOUNT_ID=2303902779` («Цифровой счет», ЦФА, `DFA_ALLOW_SELL=false`).
   - Основной БС (`2021027814`) и ИИС (`2289015430`) **запрещены** для боевого MCP-сервера. Любые операции по ним возможны только по явному поручению владельца через отдельные локальные утилиты с `--dry-run` по умолчанию (`cmd/rebalance-29dec`).
   - В `tinvest-mcp` никогда не ослабляйте `guardAccount`, `risk.Engine`, `ALLOW_HEDGED_FUTURES=false` (дефолт) или fail-closed аудит (`AUDIT_LOG_FILE`).
3. **Разделение чтения, торговли и `UNKNOWN`-исходов:** перед любыми правками или проверками сначала используйте read-only MCP-тулы (`get_trading_status`, `get_portfolio`, `get_positions`, `get_orders`, `get_market_status`). Никогда не выставляйте боевые заявки и не запускайте `--execute` (или `bybit-runner --once` без `--dry-run`) без прямого подтверждения владельца. При неоднозначном `UNKNOWN`-ответе на `post_limit_order` **не освобождайте** резерв и сначала сверьте заявки у брокера; повтор допустим строго с тем же `idempotency_key` (для Bybit — `order_link_id`).
4. **Конвертация денег, `PriceType` и ловушки путей:**
   - Вся конвертация `{units, nano} ⇄ float64` в Go идёт строго через [`internal/tinvest/money.go`](internal/tinvest/money.go).
   - В `tinvest-mcp` лимитная цена в рублях передаётся с явным `PRICE_TYPE_CURRENCY`. Локальная утилита `cmd/rebalance-29dec` работает вне MCP-гарда и для сырых котировок стакана облигаций (включая валютно-номинальные вроде `RU000A10FC62`) передаёт `Quotation` из `GetOrderBook` с `PRICE_TYPE_POINT` — держите её строго изолированной и локальной.
   - Тикер `T` неоднозначен — всегда передавайте точный `uid` (`87db07bc-0e02-4e29-90bb-05e8ef791d7b` для `Т-Технологии` TQBR).
   - На счёте ЦФА (`2303902779`, `AccountType=7`) метод `GetPositions` возвращает `50004 NotFound` — используйте `get_portfolio` (см. fallback в [`internal/mcptools/trade.go`](internal/mcptools/trade.go)).
   - В скриптах [`scripts/orca-bot/`](scripts/orca-bot/mcp_cli.py) и [`scripts/bybit-bot/`](scripts/bybit-bot/bybit_orca_tick.py) есть дефолтные пути к конкретным checkout (`~/Documents/GitHub/invest-daddy`, `.../bybit-plugin`) — в других worktree всегда проверяйте/передавайте явные `--env-file`, `--url`, `--repo`.
5. **macOS Python:** в локальных командах и скриптах на macOS используйте `/opt/homebrew/bin/python3` (или `python3` из `PATH` в Linux CI), **никогда** `/usr/bin/python3` (блокируется лицензией Xcode в неинтерактивном шелле).
6. **Git-гигиена:** никогда не добавляйте `Co-Authored-By` в коммиты и PR; не делайте `git commit`, `git push`, `merge` или деплой на NAS без явного поручения владельца.

---

## 4. Стандартный цикл разработки и проверки

Перед началом нетривиальной задачи:
```bash
make doctor          # read-only диагностика среды, git и доступности NAS /healthz
```

Перед завершением любых правок в репозитории (единый обязательный гейт):
```bash
make verify          # go vet + go test -race + сборка всех cmd/* + Python-тесты + check_repo_invariants.py
```
*(Если на macOS запуск `make` или `go test -race` упирается в лицензию Xcode при установленных Command Line Tools, используйте `DEVELOPER_DIR=/Library/Developer/CommandLineTools make verify`.)*

Дополнительные правила:
- При добавлении/изменении переменной окружения в `internal/config/*.go` **обязательно** документируйте её в [`.env.example`](.env.example) (это проверяется автоматически в `scripts/check_repo_invariants.py`).
- При добавлении нового бинарника в `cmd/*` добавьте его в `Makefile` (`build-all`) и `.github/workflows/ci.yml`.
- Для финансовых и бэктест-исследований в `research/` запрещён look-ahead bias (сигнал не может смотреть на цену исполнения или будущие даты дивгэпа); все выводы проверяйте на календарных датах и реальных котировках с учётом комиссий и НДФЛ.
- Язык общения с пользователем — русский; идентификаторы в коде — на английском; комментарии в Go-коде допустимы на русском в стиле существующих пакетов.
