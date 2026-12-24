# Удалённый MCP `invest-daddy` и эксплуатация на NAS `asustore`

Этот документ описывает **фактическую боевую инфраструктуру** `invest-daddy` и безопасные процедуры работы с удалённым MCP-сервером для людей и ИИ-агентов.

> **Важное уточнение по хостам (проверено 24.12.2026):**
> - **NAS `asustore` (`turbinastore`, `192.168.30.104`)** — **боевой хост `invest-daddy`** (`http://192.168.30.104:18080`, контейнер `invest-daddy:0.5.0`).
> - **VPS `nktelecom` (`pcqu1her.nktele.com`, `46.243.3.161:10022`)** — **`invest-daddy` там НЕТ**. Там работают только `family-budget-bot.service` и прокси-сервисы (`caddy`/`xray`).
> - [`docs/deploy-coolify.md`](deploy-coolify.md) и `deploy/systemd/` — альтернативные шаблоны деплоя (не текущий боевой хост).

---

## 1. Архитектура доступа к удалённому MCP

```mermaid
flowchart LR
    Agent["Агент (Antigravity / Orca / Codex)"] -->|"stdio JSON-RPC"| Bridge["secure_mcp.py (Mac)"]
    Bridge -->|"SSH asustore -W 127.0.0.1:18080\n+ Bearer MCP_SECRET из Keychain"| NAS["NAS asustore (192.168.30.104)"]
    Bot["Orca Bot / CLI (mcp_cli.py)"] -->|"HTTP LAN :18080\n+ Bearer MCP_SECRET"| NAS
    NAS -->|"Docker invest-daddy:0.5.0\nread_only, nonroot 65532"| TInvest["T-Invest gRPC API\ninvest-public-api.tbank.ru:443"]
```

### Параметры боевого контейнера на NAS
- **SSH-алиасы (из `~/.ssh/config`):** `asustore` (пользователь `genesis`, порт `10022`) и `asustore-root` (пользователь `root`, порт `10022` — нужен для `docker` и `/volume1/Docker/invest-daddy`).
- **Каталог на NAS:** `/volume1/Docker/invest-daddy/`
  - `docker-compose.yml` — `network_mode: host`, `user: "65532:65532"`, `read_only: true`, `cap_drop: [ALL]`, `mem_limit: 256m`, `cpus: 1.0`.
  - `.env` — права `600`, владелец `root:root`. **НИКОГДА не выводите его содержимое в терминал или чат!**
  - `data/` — смонтирован в `/data` внутри контейнера (`65532:65532`): кэш инструментов, `counters.json`, `dfa_counters.json`, `audit.jsonl`, `killswitch`.
  - `app/` — исходный код для локальной сборки образа `invest-daddy:<version>`.

---

## 2. Способы обращения к удалённому MCP

### Способ A: Нативный MCP-сервер `invest-daddy` (предпочтительный в чатах Antigravity/Orca)
- Зарегистрирован в `~/.gemini/config/mcp_config.json` через локальный адаптер `~/.local/share/orca-harness/secure_mcp.py`.
- Работает без открытого локального порта и без хранения `MCP_SECRET` в открытом тексте (секрет читается из macOS Keychain, сервис `local.orca-harness.mcp.v1`).
- Схемы lazy-тулов находятся в `<appDataDir>/mcp/invest-daddy/*.json`. Сначала проверьте список инструментов, затем читайте схему нужного инструмента.

### Способ B: Автономный CLI `scripts/orca-bot/mcp_cli.py` (для скриптов, ботов и диагностики)
На macOS всегда используйте `/opt/homebrew/bin/python3` (не `/usr/bin/python3`!):

```bash
PY="/opt/homebrew/bin/python3"
CLI="scripts/orca-bot/mcp_cli.py"

# Проверка доступности без секретов
"$PY" "$CLI" healthz

# Список инструментов на удалённом сервере
"$PY" "$CLI" tools

# Статус торговли, kill-switch, whitelist и остаток дневных лимитов
"$PY" "$CLI" trading-status

# Портфель и заявки по контуру А (2306508045, по умолчанию)
"$PY" "$CLI" portfolio
"$PY" "$CLI" orders

# Портфель и сканер по контуру Б (2303902779, ЦФА — ВСЕГДА передавать --account-id!)
"$PY" "$CLI" --account-id 2303902779 portfolio
"$PY" "$CLI" scan-dfa

# Произвольный MCP-тул (например, новые дивидендные/FORTS-тулы после обновления образа)
"$PY" "$CLI" call get_futures_margin --args '{"ticker":"MXI"}'
```

> **Нюанс прокси/VPN:** `mcp_cli.py` автоматически отключает системные HTTP-прокси для локальных/LAN-адресов (`192.168.30.104`).
> **Нюанс `.env` и worktree:** по умолчанию `mcp_cli.py` и `scripts/orca-bot/orca_setup_commands.sh` ссылаются на `/Users/vadimkorolev/Documents/GitHub/invest-daddy/.env` и LAN URL `http://192.168.30.104:18080`. При запуске из другого git worktree передавайте `--env-file` и `--url` явно.
> **Контракт кодов возврата и сессии `/mcp`:** прямой Streamable HTTP вызов `/mcp` требует рукопожатия `initialize` с сохранением заголовка `Mcp-Session-Id` до закрытия сессии (`mcp_cli.py` делает это автоматически). Коды выхода `mcp_cli.py`: `0` — успех, `1` — транспортная/CLI-ошибка (`MCPCLIError`), `2` — ошибка MCP-инструмента (подробности и `idempotency_key` при `UNKNOWN` находятся в JSON-поле `result`).

---

## 3. Операционные команды на NAS `asustore`

### Read-only диагностика (безопасно всегда)
```bash
# Быстрая проверка локальной среды + NAS /healthz + kill-switch
make doctor

# Проверка состояния контейнера на NAS
ssh asustore-root 'docker ps --filter name=invest-daddy --format "{{.Names}}\t{{.Image}}\t{{.Status}}"'

# Проверка liveness без секретов
curl -sS --max-time 3 http://192.168.30.104:18080/healthz

# Последние 30 строк логов контейнера (без секретов)
ssh asustore-root 'docker logs --tail 30 invest-daddy'

# Проверка наличия kill-switch (НЕ создаёт и НЕ удаляет файл)
ssh asustore-root 'ls -la /volume1/Docker/invest-daddy/data/killswitch 2>/dev/null || echo "killswitch: OFF"'

# Последние 10 записей аудит-лога
ssh asustore-root 'tail -n 10 /volume1/Docker/invest-daddy/data/audit.jsonl'
```

### Аварийная остановка торговли (Kill Switch)
Создаёт файл `/data/killswitch` — `post_limit_order` и `cancel_order` мгновенно отклоняются, чтение продолжает работать:
```bash
# ВКЛЮЧИТЬ kill-switch (остановить торговлю на 2306508045 и 2303902779)
ssh asustore-root 'touch /volume1/Docker/invest-daddy/data/killswitch'

# Проверить через MCP, что trading_allowed=false и dfa_trading_allowed=false
/opt/homebrew/bin/python3 scripts/orca-bot/mcp_cli.py trading-status

# СНЯТЬ kill-switch (только после подтверждения владельца!)
ssh asustore-root 'rm -f /volume1/Docker/invest-daddy/data/killswitch'
```

> **Важно перед паузой бота:** убедитесь через `get_portfolio` / `get_orders` на `2306508045`, что на счёте нет незакрытой интрадей-позиции по акциям (`type=share`) и висящих заявок. При активном `killswitch` бот не сможет закрыть открытую акцию на EOD.

---

## 4. Обновление боевого контейнера на NAS (только по поручению владельца)

1. Локально прогнать полный гейт `make verify` и убедиться в зелёном CI/тестах.
2. Поставить паузу (`touch .../killswitch`) или дождаться закрытой торговой сессии (вне `10:00–18:55` МСК) без открытых акций.
3. Синхронизировать код ветки/тега в `/volume1/Docker/invest-daddy/app` (не затирая `.env` и `data/`!), обновить `VERSION` в `docker-compose.yml` при смене версии.
4. Пересобрать и перезапустить контейнер на NAS:
   ```bash
   ssh asustore-root 'cd /volume1/Docker/invest-daddy && docker compose up -d --build'
   ```
5. Проверить `/healthz` (версия обновилась), `docker ps` (`healthy`), `trading-status` и `tools` (новые MCP-инструменты появились).
6. Только после проверки снять `killswitch` (если он ставился на время релиза).

---

## 5. Правила работы с токенами T-Invest

| Токен / переменная | Где живёт | Права | Назначение |
|---|---|---|---|
| `TINVEST_TOKEN_RO` | NAS `/volume1/Docker/invest-daddy/.env` | Только чтение (все счета) | Все read-методы MCP и аналитика |
| `TINVEST_TOKEN_TRADE` | NAS `/volume1/Docker/invest-daddy/.env` | Торговля **без переводов** | Только `2306508045` и `2303902779` внутри `tinvest-mcp` |
| `TINVEST_TOKEN_REBALANCE` | Локально на Mac `~/.config/invest-daddy/rebalance.env` (`chmod 600`) | Торговля + переводы (временный) | Локальная пофазная утилита `cmd/rebalance-29dec`; не копировать в Git и на сервер 24/7 |
