# Деплой через Coolify

Сервер поставляется как OCI-образ `ghcr.io/vadimonix/invest-daddy`. Образ собирает и
пушит `.github/workflows/release.yml` при каждом пуше тега `vX.Y.Z` (см. `Dockerfile`
в корне — multi-stage build, финальный слой `distroless/static-debian12:nonroot`, то
есть **внутри контейнера нет ни шелла, ни `curl`** — это важно для шагов 6 и 7 ниже.

**Прежде чем окончательно привязываться к хосту** — прогоните проверку доступности
T-Invest API из его локации (шаг 7). Гео-блок вне РФ — реальный риск, дешевле проверить
до переноса секретов и volume, чем после.

1. **Ресурс в Coolify**: New Resource → Docker Image → образ `ghcr.io/vadimonix/invest-daddy:latest`
   (или конкретный тег, например `v0.1.0`). Если репозиторий/пакет приватный — добавить
   registry credentials (GitHub PAT с правом `read:packages`) в Coolify (Settings →
   Registries, либо прямо в форме создания ресурса).
2. **Порт и домен**: контейнер слушает `8080` (задано образом через `LISTEN_ADDR`).
   Домен вешается штатно через Coolify — Traefik сам выпускает TLS (Let's Encrypt).
3. **Persistent Storage**: volume → `/data`. Туда пишутся кэш инструментов, дневные
   счётчики риск-лимитов, `audit.jsonl` и kill switch — без volume всё это состояние
   теряется на каждом редеплое. Для именованного Docker-volume права `65532:65532`
   (`nonroot`) копируются из образа автоматически; если вместо именованного volume
   монтируется каталог хоста (bind-mount), перед запуском выставить владельца на хосте:
   `chown -R 65532:65532 /path/on/host`.
4. **Переменные окружения** (задавать как secrets в Coolify UI, не запекать в образ):
   - `MCP_SECRET` — случайная строка, ≥32 символов;
   - `TINVEST_TOKEN_RO` — токен на чтение T-Invest API;
   - `TINVEST_SANDBOX=false`;
   - `TRADING_ENABLED=false` (для этапа 2 включить `PAPER_TRADING=true` и указать `ALLOWED_TRADE_ACCOUNT_ID` + `INSTRUMENT_WHITELIST`);
   - `LISTEN_ADDR=0.0.0.0:8080` — уже установлено в образе, дублировать не обязательно;
   - `CACHE_DIR` / `AUDIT_LOG_FILE` / `KILL_SWITCH_FILE` — уже указывают на пути внутри
     `/data` в образе, трогать не нужно, если volume смонтирован именно на `/data`.
5. **Healthcheck**: образ уже содержит встроенный `HEALTHCHECK CMD ["/tinvest-mcp", "-healthcheck"]`
   (проверяет `GET /healthz` на `LISTEN_ADDR` без `curl`/`wget` внутри distroless). Если в UI
   Coolify переопределяется команда контейнерного healthcheck, указывать `["/tinvest-mcp", "-healthcheck"]`,
   а не `curl` (в distroless нет шелла и `curl`). Сам HTTP-эндпоинт `GET /healthz` на порту `8080`
   сознательно не аутентифицирован и отдаёт только `{"status":"ok","version":"..."}`.
6. **Kill switch**: `touch /data/killswitch` — торговля отключается немедленно, чтение
   продолжает работать. Выполнять из терминала **хоста**, а не самого контейнера —
   `docker exec` в distroless-образ не даст шелл. Путь на хосте — тот, что указан в
   Persistent Storage (шаг 3); для именованного Docker-volume его можно найти через
   `docker volume inspect <volume>` (поле `Mountpoint`).
7. **Проверка доступности T-Invest API из локации хоста, до деплоя** (гео-блок
   возможен): в терминале хоста, которым управляет Coolify —

   ```bash
   curl -sv --connect-timeout 5 https://invest-public-api.tbank.ru:443 2>&1 | head -20
   ```

   TLS handshake должен пройти. Если нет — API из этой локации недоступен, нужен
   RU-хост или прокси перед тем, как продолжать.
8. **Обновление**: пуш нового тега → Actions собирает и пушит образ в ghcr.io → в
   Coolify запустить Redeploy (или включить авто-пулл `latest`, если Coolify настроен
   на отслеживание тега).

## Дополнительно

MCP-эндпоинт будет доступен по адресу `https://<домен>/mcp` с заголовком
`Authorization: Bearer <MCP_SECRET>`.

Латентность из Германии до T-Invest API — порядка 40–60 мс: приемлемо для чтения и
paper-режима (этап 2). Для этапа 3 (живая торговля) качество исполнения будет хуже,
чем с московского VPS — учитывать при выборе хоста для этого этапа.
