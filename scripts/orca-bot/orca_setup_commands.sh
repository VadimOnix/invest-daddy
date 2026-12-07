#!/usr/bin/env bash
# Verified setup commands for Orca Intraday Trading Bot ("ИИ Торговля", account 2306508045).
#
# Verified against local Orca CLI v1.4.291 and Antigravity CLI (`agy`):
#   - `orca mcp` only supports `list` (no `add`); `orca bot tools add` has no `--header` CLI flag.
#   - Antigravity natively supports Streamable HTTP MCP with Bearer auth via `agy mcp add --header`
#     (stored in ~/.gemini/config/mcp_config.json, shared by Orca's `agy acp` across chats & bots).
#   - `mcp_cli.py` is bundled as a zero-dependency bash fallback so the bot NEVER depends solely on
#     native MCP connector attachment.
#   - `orca bot create --offer` proposes a bot card in the owner's Orca chat (requires running inside
#     an Orca chat session; nothing is created until the owner clicks "Create bot").
#   - `antigravity` is a first-class supported bot agent (`BOT_AGENTS` includes 'antigravity').
#   - No built-in trading template exists in `BOT_TEMPLATES`, so omit `--template` and set fields explicitly.
#   - With `--bot`, use `--agent antigravity --model gemini-4-hydrogen --effort medium --runs-in new --results-to chat`
#     (never combine `--bot` with `--provider` or `--extra-agent-args`).
#   - Fallback project automation uses `--provider antigravity --workspace path:... --workspace-mode existing
#     --fresh-session --extra-agent-args="--model gemini-4-hydrogen --effort medium"`.
#   - CRITICAL macOS NOTE: Always invoke `/opt/homebrew/bin/python3` (Python 3.13.5), NEVER `/usr/bin/python3`,
#     because `/usr/bin/python3` blocks interactively on the Xcode license prompt in non-login shells.
#
# Security: This script NEVER prints MCP_SECRET, broker tokens, or DEEPSEEK_API_KEY.

set -euo pipefail

ORCA_BIN="${ORCA_BIN:-/Applications/Orca.app/Contents/Resources/bin/orca}"
AGY_BIN="${AGY_BIN:-/Users/vadimkorolev/.local/bin/agy}"
PYTHON_BIN="${PYTHON_BIN:-/opt/homebrew/bin/python3}"

DEFAULT_REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
REPO_DIR="${REPO_DIR:-${DEFAULT_REPO_DIR}}"
SCRIPTS_DIR="${SCRIPTS_DIR:-${REPO_DIR}/scripts/orca-bot}"
ENV_FILE="${ENV_FILE:-/Users/vadimkorolev/Documents/GitHub/invest-daddy/.env}"
INVEST_DADDY_URL="${INVEST_DADDY_URL:-http://192.168.30.104:18080}"
CACHE_FILE="${PRECHECK_CACHE_FILE:-${HOME}/.cache/invest-daddy/last_signal.json}"

BOT_NAME="${BOT_NAME:-moex-intraday-trader}"
DFA_BOT_NAME="${DFA_BOT_NAME:-moex-intraday-trader}"
DFA_ACCOUNT_ID="${DFA_ACCOUNT_ID:-2303902779}"
DFA_CACHE_FILE="${DFA_PRECHECK_CACHE_FILE:-${HOME}/.cache/invest-daddy/last_dfa_signal.json}"
DFA_CRON="${DFA_CRON:-*/20 9-21 * * 1-5}"
DFA_EVENING_SWEEP_CRON="${DFA_EVENING_SWEEP_CRON:-25 20 * * 1-5}"
TIMEZONE="Europe/Moscow"
# Main intraday scan: every 5 minutes across MOEX morning/main/evening hours (Mon-Fri MSK).
# Outside open hours or when no signal fires, --precheck exits 1 -> skipped_precheck (0 tokens).
# Note: MOEX 2026 main session is 09:00-18:54:59 MSK (closing auction 18:55-18:59:30 MSK),
# evening session 19:00-23:49:59 MSK; weekends (Sat-Sun) are intentionally excluded.
INTRADAY_CRON="${INTRADAY_CRON:-*/5 7-23 * * 1-5}"
# Optional 1x/day post-main-session summary (19:02 MSK Mon-Fri, right after 18:55-18:59:30 closing auction).
EOD_REPORT_CRON="${EOD_REPORT_CRON:-2 19 * * 1-5}"

PRECHECK_CMD="${PYTHON_BIN} ${SCRIPTS_DIR}/intraday_precheck.py --env-file ${ENV_FILE} --cache-file ${CACHE_FILE}"

WAKE_PROMPT="Ты проснулся по торговому триггеру MOEX интрадей для счёта 2306508045 («ИИ Торговля»).
1. Прочитай свежий кэш сигнала ${CACHE_FILE} и строго следуй регламенту ${SCRIPTS_DIR}/bot_prompt.md (и своему SOUL.md).
2. Вызови ${PYTHON_BIN} ${SCRIPTS_DIR}/mcp_cli.py trading-status, portfolio, positions, orders и scan-signals (или эквивалентные MCP-инструменты invest-daddy).
3. ПРИОРИТЕТ №1 — защита риска и управление открытыми позициями ПО АКЦИЯМ (share) и заявками: STOP_LOSS, TAKE_PROFIT, TIME_STOP, TIME_STOP_EOD (обязательно закрыть все АКЦИИ лимитками в окне 18:35-18:54 МСК: 18:35-18:47 по best_bid, >=18:48 и на вечерке floor_to_tick(best_bid*0.9985); отменить неисполненные BUY по акциям) и STALE_ORDER. ВАЖНО: БПИФ денежного рынка TMON@ (498ec3ff-ef27-4729-9703-a5aac48d5789) НЕ является интрадей-акцией и НИКОГДА не закрывается на EOD — он держится через ночь! НИКОГДА не двигай SL в безубыток раньше времени.
4. ПРИОРИТЕТ №2 — новые входы BUY_CANDIDATE (только 10:00-18:00 МСК, Пн-Пт, до 3 позиций по акциям, целевой размер <=0.24*TotalRUB) ТОЛЬКО если trading_allowed=true, daily_loss_halted=false, entry_window_open=true, соблюдён резерв дневных лимитов и проверен свежий стакан акции (spread_bps<=6, imbalance>=-0.15, ask_vol_top5_rub>=5*target). Если free_rub < required_cash_rub (или unpark_lots > 0), сначала продай недостающие лоты TMON@ (498ec3ff-ef27-4729-9703-a5aac48d5789) лимиткой по best_bid, убедись в FILL и сразу выставляй BUY по акции!
5. ПРИОРИТЕТ №3 — автопарковка кэша CASH_PARK: если нет выходов и нет BUY_CANDIDATE, а scan-signals вернул CASH_PARK по TMON@ (498ec3ff-ef27-4729-9703-a5aac48d5789), проверь стакан TMON@ (spread_bps<=3.0) и запаркуй свободный кэш (оставив >=200 ₽ буфера) лимитной покупкой TMON@ по best_ask.
6. ВСЕГДА передавай instrument_id как точный UID бумаги и указывай уникальный idempotency_key (<=36 символов). СТРОГО ЗАПРЕЩЕНО трогать любые счета кроме 2306508045, торговать в шорт/плечо или выводить секреты из .env.
7. Ответь коротким структурированным отчётом: состояние счёта (включая Free RUB и Parked TMON@), проверенный сигнал, выполненное действие (order_id / cancel / skip) и причина."

EOD_REPORT_PROMPT="Подведи краткий сводный итог дня по ОБОИМ подконтрольным счетам Т-Инвестиций после закрытия основной сессии MOEX (18:55-18:59:30 МСК):
1. Контур А — счёт 2306508045 («ИИ Торговля»): вызови ${PYTHON_BIN} ${SCRIPTS_DIR}/mcp_cli.py --account-id 2306508045 portfolio, positions, orders и operations за сегодняшнюю дату (МСК). Проверь, что открытых интрадей-позиций ПО АКЦИЯМ (type=share) и зависших заявок нет (если осталась незакрытая акция — немедленно выполни fail-safe выход на вечерке по floor_to_tick(best_bid*0.9985) и выдели предупреждением! Позицию TMON@ / 498ec3ff-ef27-4729-9703-a5aac48d5789 НЕ продавать — она остаётся на ночь).
2. Контур Б — счёт ${DFA_ACCOUNT_ID} («Цифровой счет», ЦФА Атомайз): вызови ${PYTHON_BIN} ${SCRIPTS_DIR}/mcp_cli.py dfa-check, --account-id ${DFA_ACCOUNT_ID} portfolio, --account-id ${DFA_ACCOUNT_ID} orders и operations за сегодняшнюю дату. Покажи оценку ЦФА-портфеля, удерживаемые смарт-контракты, ближайшие погашения/купоны и активные/исполненные за день лимитки BUY (напомни, что неисполненные BUY по ЦФА автоматически снимутся на вечернем проходе в 20:25 МСК).
3. Выведи общую сводку в чат: оценка каждого счёта, совокупный капитал под управлением (2306508045 + ${DFA_ACCOUNT_ID}), сделки/комиссии и дневной результат."

DFA_PRECHECK_CMD="${PYTHON_BIN} ${SCRIPTS_DIR}/dfa_precheck.py --env-file ${ENV_FILE} --cache-file ${DFA_CACHE_FILE}"

DFA_WAKE_PROMPT="Ты проснулся по триггеру доходности смарт-контрактов ЦФА (Атомайз) для Контура Б — счёта ${DFA_ACCOUNT_ID} («Цифровой счет»).
1. Прочитай свежий кэш ${DFA_CACHE_FILE} и строго следуй разделу 4 своего SOUL.md (${SCRIPTS_DIR}/bot_prompt.md).
2. Вызови ${PYTHON_BIN} ${SCRIPTS_DIR}/mcp_cli.py scan-dfa и ${PYTHON_BIN} ${SCRIPTS_DIR}/mcp_cli.py --account-id ${DFA_ACCOUNT_ID} orders (ВСЕГДА явно передавай --account-id ${DFA_ACCOUNT_ID}!).
3. ПРИОРИТЕТ №1 — DFA_DISTRESS_ALERT: если best_bid удерживаемой бумаги < 960 ₽, НЕ продавай позицию, проверь стакан и сразу выведи заметный алерт владельцу.
4. ПРИОРИТЕТ №2 — DFA_STALE_ORDER: сними все указанные заявки через cancel-order --account-id ${DFA_ACCOUNT_ID} --order-id <ID> (особенно в окне >= 20:20 МСК перед ночной/утренней купонной отсечкой!). В night_cancel_window новые BUY не ставь.
5. ПРИОРИТЕТ №3 — DFA_SNIPE_BUY и DFA_PASSIVE_BUY (только active_window=true, только direction=buy, строго Buy-to-Maturity — продажи ЗАПРЕЩЕНЫ!): проверь живой order-book <UID> --depth 5, убедись что цена не превышает max_passive_buy_price / max_snipe_buy_price и нет дубля активного ордера по этому UID, соблюдены лимиты <=25% на эмитента и <=20% на корзину BBB+, и выстави post-limit-order --account-id ${DFA_ACCOUNT_ID} --instrument <UID> --direction buy --lots <N> --price <P> --idempotency-key <UUID4>.
6. Счёт акций 2306508045 на этом тике не трогай; любые прочие счета (БС, ИИС) категорически запрещены. Ответь в чат кратким отчётом по Цифровому счёту (${DFA_ACCOUNT_ID})."

DFA_EVENING_PROMPT="Вечерний контроль «Цифрового счёта» (${DFA_ACCOUNT_ID}, ЦФА Атомайз) в 20:25 МСК:
1. Вызови ${PYTHON_BIN} ${SCRIPTS_DIR}/mcp_cli.py scan-dfa, --account-id ${DFA_ACCOUNT_ID} orders и --account-id ${DFA_ACCOUNT_ID} operations за сегодняшнюю дату.
2. ОБЯЗАТЕЛЬНО сними любые оставшиеся активные лимитные заявки BUY (cancel-order --account-id ${DFA_ACCOUNT_ID}), чтобы ни одна «грязная» лимитка не осталась на ночь перед возможной купонной отсечкой!
3. Выведи краткий вечерний дайджест по счёту ${DFA_ACCOUNT_ID}: оценка портфеля Total RUB, свободный кэш, удерживаемые выпуски ЦФА и ближайшие погашения/купоны, исполненные за день покупки и подтверждение отсутствия ночных висящих ордеров."

require_python() {
  if [ ! -x "$PYTHON_BIN" ]; then
    echo "ERROR: ${PYTHON_BIN} not found or not executable. Install Homebrew Python 3 (do NOT use /usr/bin/python3)." >&2
    exit 1
  fi
}

read_mcp_secret() {
  set +x
  require_python
  "$PYTHON_BIN" - "$ENV_FILE" <<'PY'
import pathlib, sys
p = pathlib.Path(sys.argv[1])
if not p.is_file():
    sys.exit(2)
for line in p.read_text(encoding="utf-8").splitlines():
    s = line.strip()
    if not s or s.startswith("#"):
        continue
    if s.startswith("export "):
        s = s[7:].strip()
    if "=" not in s:
        continue
    k, v = s.split("=", 1)
    if k.strip() == "MCP_SECRET":
        v = v.strip()
        if len(v) >= 2 and v[0] == v[-1] and v[0] in ("'", '"'):
            v = v[1:-1]
        sys.stdout.write(v)
        sys.exit(0)
sys.exit(3)
PY
}

cmd_setup_mcp() {
  set +x
  require_python
  if [ ! -x "$AGY_BIN" ]; then
    echo "ERROR: agy binary not found at ${AGY_BIN}" >&2
    exit 1
  fi
  local secret
  secret="$(read_mcp_secret)" || {
    echo "ERROR: MCP_SECRET not found in ${ENV_FILE}" >&2
    exit 1
  }
  if [ -z "$secret" ]; then
    echo "ERROR: MCP_SECRET is empty in ${ENV_FILE}" >&2
    exit 1
  fi
  mkdir -p "${HOME}/.gemini/config"
  chmod 700 "${HOME}/.gemini/config"
  "$AGY_BIN" mcp add --type http --header "Authorization: Bearer ${secret}" invest-daddy "${INVEST_DADDY_URL}/mcp"
  unset secret
  if [ -f "${HOME}/.gemini/config/mcp_config.json" ]; then
    chmod 600 "${HOME}/.gemini/config/mcp_config.json"
  fi
  echo "OK: invest-daddy MCP registered in ~/.gemini/config/mcp_config.json (chmod 600 applied)."
  "$AGY_BIN" mcp list
}

cmd_test_cli() {
  require_python
  echo "=== healthz ==="
  "$PYTHON_BIN" "${SCRIPTS_DIR}/mcp_cli.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" healthz
  echo "=== trading-status ==="
  "$PYTHON_BIN" "${SCRIPTS_DIR}/mcp_cli.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" trading-status
  echo "=== portfolio ==="
  "$PYTHON_BIN" "${SCRIPTS_DIR}/mcp_cli.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" portfolio
  echo "=== orders ==="
  "$PYTHON_BIN" "${SCRIPTS_DIR}/mcp_cli.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" orders
}

cmd_test_precheck() {
  require_python
  set +e
  "$PYTHON_BIN" "${SCRIPTS_DIR}/intraday_precheck.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" --cache-file "$CACHE_FILE"
  local rc=$?
  set -e
  echo "precheck exit code: ${rc} (0=wake bot, 1=skip/0 tokens)"
  if [ -f "$CACHE_FILE" ]; then
    ls -la "$CACHE_FILE"
  fi
}

cmd_offer_bot() {
  # Must be invoked from an active Orca chat session (proposes a card to the owner).
  "$ORCA_BIN" bot create --offer \
    --name "$BOT_NAME" \
    --agent antigravity \
    --purpose "Интрадей-трейдинг акциями Мосбиржи (long-only, лимитные заявки) строго на счёте «ИИ Торговля» (2306508045) через invest-daddy NAS Signal Engine." \
    --watches "Сигналы GET ${INVEST_DADDY_URL}/signals/check каждые 5 минут в торговые часы MOEX (МСК), открытые позиции и активные заявки счёта 2306508045." \
    --does "Проверяет стакан, спред и риск-лимиты; управляет стопами/тейками и принудительным закрытием в окне 18:35-18:54 МСК; выставляет лимитные заявки по точному UID с idempotency_key через invest-daddy MCP / mcp_cli.py." \
    --reports "Отчитывается в чате бота о каждом сработавшем сигнале, выставленной/отменённой заявке, причинах пропуска и дневном итоге PnL." \
    --worktree "path:${REPO_DIR}" \
    --json
}

cmd_install_soul() {
  local target_dir=""
  local bot_selector="$BOT_NAME"
  while [ $# -gt 0 ]; do
    case "$1" in
      --dir)
        shift
        target_dir="${1:-}"
        ;;
      *)
        if [ -z "$target_dir" ] && [ -d "$1" ]; then
          target_dir="$1"
        else
          bot_selector="$1"
        fi
        ;;
    esac
    shift || true
  done

  if [ -z "$target_dir" ]; then
    # Try auto-discovery via `orca bot list --json` when invoked from an Orca session.
    if [ -x "$ORCA_BIN" ] && [ -x "$PYTHON_BIN" ]; then
      target_dir="$("$ORCA_BIN" bot list --environment local --json 2>/dev/null | "$PYTHON_BIN" - "$bot_selector" <<'PY' || true
import json, pathlib, sys
selector = sys.argv[1].strip().lower()
raw = sys.stdin.read().strip()
if not raw:
    sys.exit(0)
try:
    data = json.loads(raw)
except Exception:
    sys.exit(0)
bots = (data.get("result") or {}).get("bots") if isinstance(data, dict) else None
if not isinstance(bots, list):
    sys.exit(0)
for b in bots:
    if not isinstance(b, dict):
        continue
    names = {str(b.get(k) or "").strip().lower() for k in ("name", "folder", "id")}
    if selector in names:
        for pk in ("homeDir", "folderPath", "path"):
            p = b.get(pk)
            if isinstance(p, str) and p.strip():
                print(p.strip())
                sys.exit(0)
        folder = str(b.get("folder") or "").strip()
        if folder:
            print(str(pathlib.Path.home() / ".orca" / "bots" / folder))
            sys.exit(0)
PY
)"
    fi
  fi

  if [ -z "$target_dir" ]; then
    target_dir="${HOME}/.orca/bots/${bot_selector}"
  fi

  if [ ! -d "$target_dir" ]; then
    echo "ERROR: Bot directory '${target_dir}' does not exist yet." >&2
    echo "Hint: Click 'Create bot' in Orca first, or pass explicit path: $0 install-soul --dir /path/to/bot/home" >&2
    exit 1
  fi
  cp "${SCRIPTS_DIR}/bot_prompt.md" "${target_dir}/SOUL.md"
  chmod 600 "${target_dir}/SOUL.md"
  echo "OK: Installed SOUL.md to ${target_dir}/SOUL.md"
}

cmd_create_bot_automations() {
  local bot_selector="${1:-$BOT_NAME}"
  echo "Creating main 5m intraday automation on bot '${bot_selector}'..."
  "$ORCA_BIN" automations create \
    --name "MOEX Intraday Signal Loop" \
    --bot "$bot_selector" \
    --trigger "$INTRADAY_CRON" \
    --timezone "$TIMEZONE" \
    --agent antigravity \
    --model gemini-4-hydrogen \
    --effort medium \
    --runs-in new \
    --results-to chat \
    --precheck "$PRECHECK_CMD" \
    --precheck-timeout 25 \
    --missed-run-grace-minutes 3 \
    --prompt "$WAKE_PROMPT" \
    --json

  echo "Creating 19:02 MSK daily EOD summary automation on bot '${bot_selector}'..."
  "$ORCA_BIN" automations create \
    --name "MOEX Daily EOD Report" \
    --bot "$bot_selector" \
    --trigger "$EOD_REPORT_CRON" \
    --timezone "$TIMEZONE" \
    --agent antigravity \
    --model gemini-4-hydrogen \
    --effort low \
    --runs-in new \
    --results-to chat \
    --missed-run-grace-minutes 10 \
    --prompt "$EOD_REPORT_PROMPT" \
    --json
}

cmd_create_project_automation() {
  # Immediate fallback automation while waiting for the owner to click "Create bot" on the offer card.
  # Note: --extra-agent-args requires --fresh-session (cannot be combined with --reuse-session).
  echo "Creating fallback project automation in workspace '${REPO_DIR}'..."
  "$ORCA_BIN" automations create \
    --name "MOEX Intraday Signal Loop (Workspace Fallback)" \
    --provider antigravity \
    --workspace "path:${REPO_DIR}" \
    --workspace-mode existing \
    --fresh-session \
    --extra-agent-args="--model gemini-4-hydrogen --effort medium" \
    --trigger "$INTRADAY_CRON" \
    --timezone "$TIMEZONE" \
    --precheck "$PRECHECK_CMD" \
    --precheck-timeout 25 \
    --missed-run-grace-minutes 3 \
    --prompt "$WAKE_PROMPT" \
    --json
}

cmd_test_dfa_cli() {
  require_python
  echo "=== dfa-check ==="
  "$PYTHON_BIN" "${SCRIPTS_DIR}/mcp_cli.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" dfa-check
  echo "=== DFA portfolio (${DFA_ACCOUNT_ID}) ==="
  "$PYTHON_BIN" "${SCRIPTS_DIR}/mcp_cli.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" --account-id "$DFA_ACCOUNT_ID" portfolio
  echo "=== DFA positions (${DFA_ACCOUNT_ID}) ==="
  "$PYTHON_BIN" "${SCRIPTS_DIR}/mcp_cli.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" --account-id "$DFA_ACCOUNT_ID" positions
  echo "=== DFA orders (${DFA_ACCOUNT_ID}) ==="
  "$PYTHON_BIN" "${SCRIPTS_DIR}/mcp_cli.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" --account-id "$DFA_ACCOUNT_ID" orders
}

cmd_test_dfa_precheck() {
  require_python
  set +e
  "$PYTHON_BIN" "${SCRIPTS_DIR}/dfa_precheck.py" --env-file "$ENV_FILE" --url "$INVEST_DADDY_URL" --cache-file "$DFA_CACHE_FILE"
  local rc=$?
  set -e
  echo "dfa_precheck exit code: ${rc} (0=wake dfa-yield-sniper, 1=skip/0 tokens)"
  if [ -f "$DFA_CACHE_FILE" ]; then
    ls -la "$DFA_CACHE_FILE"
  fi
}

cmd_offer_dfa_bot() {
  "$ORCA_BIN" bot create --offer \
    --name "$DFA_BOT_NAME" \
    --agent antigravity \
    --purpose "Управление смарт-контрактами ЦФА (ОИС Атомайз, Buy-to-Maturity + снайпер дисконтных заявок) строго на «Цифровом счёте» (2303902779) через invest-daddy DFA Yield Engine." \
    --watches "Сигналы GET ${INVEST_DADDY_URL}/dfa/check каждые 20 минут (Пн-Пт МСК), стаканы грязных цен ЦФА из DFA_WHITELIST, лимиты эмитентов (<=25%) и корзины BBB+ (<=20%), купонные отсечки и погашения счёта 2303902779." \
    --does "Выкупает дисконтные оферты Ask и собирает лесенку погашений пассивными лимитными BUY с расчётом чистой Net YTM после комиссии 0.20%; никогда не продаёт в рынок; снимает неисполненные BUY после 20:20 МСК перед купонными отсечками." \
    --reports "Отчитывается в чате бота о покупках смарт-контрактов, расчётной чистой доходности к погашению, вечернем снятии заявок, погашениях/купонах и любых кредитных алертах." \
    --json
}

cmd_install_dfa_soul() {
  local target_dir="${1:-${HOME}/.orca/bots/${DFA_BOT_NAME}}"
  if [ ! -d "$target_dir" ]; then
    echo "ERROR: DFA Bot directory '${target_dir}' does not exist yet." >&2
    echo "Hint: Click 'Create bot' on the '${DFA_BOT_NAME}' card in Orca first." >&2
    exit 1
  fi
  cp "${SCRIPTS_DIR}/dfa_bot_prompt.md" "${target_dir}/SOUL.md"
  chmod 600 "${target_dir}/SOUL.md"
  echo "OK: Installed DFA SOUL.md to ${target_dir}/SOUL.md"
}

cmd_create_dfa_bot_automations() {
  local bot_selector="${1:-$DFA_BOT_NAME}"
  echo "Creating 20m DFA Yield Sniper loop on bot '${bot_selector}'..."
  "$ORCA_BIN" automations create \
    --name "DFA Yield Sniper Loop" \
    --bot "$bot_selector" \
    --trigger "$DFA_CRON" \
    --timezone "$TIMEZONE" \
    --agent antigravity \
    --model gemini-4-hydrogen \
    --effort medium \
    --runs-in new \
    --results-to chat \
    --precheck "$DFA_PRECHECK_CMD" \
    --precheck-timeout 25 \
    --missed-run-grace-minutes 8 \
    --prompt "$DFA_WAKE_PROMPT" \
    --json

  echo "Creating 20:25 MSK daily DFA night-cancel & digest automation on bot '${bot_selector}'..."
  "$ORCA_BIN" automations create \
    --name "DFA Evening Order Sweep & Digest" \
    --bot "$bot_selector" \
    --trigger "$DFA_EVENING_SWEEP_CRON" \
    --timezone "$TIMEZONE" \
    --agent antigravity \
    --model gemini-4-hydrogen \
    --effort low \
    --runs-in new \
    --results-to chat \
    --missed-run-grace-minutes 15 \
    --prompt "$DFA_EVENING_PROMPT" \
    --json
}

cmd_create_dfa_project_automations() {
  echo "Creating immediate 20m DFA Yield Sniper workspace automation..."
  "$ORCA_BIN" automations create \
    --name "DFA Yield Sniper Loop (2303902779)" \
    --provider antigravity \
    --workspace "path:${REPO_DIR}" \
    --workspace-mode existing \
    --fresh-session \
    --extra-agent-args="--model gemini-4-hydrogen --effort medium" \
    --trigger "$DFA_CRON" \
    --timezone "$TIMEZONE" \
    --precheck "$DFA_PRECHECK_CMD" \
    --precheck-timeout 25 \
    --missed-run-grace-minutes 8 \
    --prompt "$DFA_WAKE_PROMPT" \
    --json

  echo "Creating 20:25 MSK DFA Evening Order Sweep & Digest workspace automation..."
  "$ORCA_BIN" automations create \
    --name "DFA Evening Order Sweep & Digest (2303902779)" \
    --provider antigravity \
    --workspace "path:${REPO_DIR}" \
    --workspace-mode existing \
    --fresh-session \
    --extra-agent-args="--model gemini-4-hydrogen --effort low" \
    --trigger "$DFA_EVENING_SWEEP_CRON" \
    --timezone "$TIMEZONE" \
    --missed-run-grace-minutes 15 \
    --prompt "$DFA_EVENING_PROMPT" \
    --json
}

cmd_print() {
  cat <<EOF
Usage: $0 <command> [args]

Commands:
  setup-mcp                          Register invest-daddy HTTP MCP in Antigravity (~/.gemini/config/mcp_config.json, 0600)
  test-cli                           Run read-only smoke test via mcp_cli.py against ${INVEST_DADDY_URL}
  test-precheck                      Run intraday_precheck.py once and print exit code (0=wake, 1=skip)
  offer-bot                          Propose Orca Bot card via \`orca bot create --offer\` (run from Orca chat)
  install-soul [bot|--dir <path>]    Copy bot_prompt.md to bot's SOUL.md (auto-discovers or uses --dir)
  create-bot-automations [bot-name]  Attach 5m signal loop + 19:02 MSK EOD report to Orca Bot (gemini-4-hydrogen)
  create-project-automation          Create immediate workspace fallback automation (before bot is accepted)
  test-dfa-cli                       Run read-only DFA smoke test via mcp_cli.py for account ${DFA_ACCOUNT_ID}
  test-dfa-precheck                  Run dfa_precheck.py once and print exit code (0=wake, 1=skip)
  offer-dfa-bot                      Propose Orca Bot card '${DFA_BOT_NAME}' via \`orca bot create --offer\`
  install-dfa-soul [dir]             Copy dfa_bot_prompt.md to ${DFA_BOT_NAME}'s SOUL.md (0600)
  create-dfa-bot-automations [bot]   Attach 20m DFA Yield Sniper loop + 20:25 MSK evening sweep to '${DFA_BOT_NAME}'
  create-dfa-project-automations     Create immediate workspace DFA automations (while '${DFA_BOT_NAME}' bot is pending UI creation)

Resolved paths:
  ORCA_BIN=${ORCA_BIN}
  AGY_BIN=${AGY_BIN}
  PYTHON_BIN=${PYTHON_BIN}
  SCRIPTS_DIR=${SCRIPTS_DIR}
  ENV_FILE=${ENV_FILE}
  CACHE_FILE=${CACHE_FILE}
  INTRADAY_CRON=${INTRADAY_CRON} (${TIMEZONE})
  PRECHECK_CMD=${PRECHECK_CMD}
EOF
}

case "${1:-print}" in
  setup-mcp) cmd_setup_mcp ;;
  test-cli) cmd_test_cli ;;
  test-precheck) cmd_test_precheck ;;
  offer-bot) cmd_offer_bot ;;
  install-soul) shift; cmd_install_soul "$@" ;;
  create-bot-automations) cmd_create_bot_automations "${2:-$BOT_NAME}" ;;
  create-project-automation) cmd_create_project_automation ;;
  test-dfa-cli) cmd_test_dfa_cli ;;
  test-dfa-precheck) cmd_test_dfa_precheck ;;
  offer-dfa-bot) cmd_offer_dfa_bot ;;
  install-dfa-soul) cmd_install_dfa_soul "${2:-}" ;;
  create-dfa-bot-automations) cmd_create_dfa_bot_automations "${2:-$DFA_BOT_NAME}" ;;
  create-dfa-project-automations) cmd_create_dfa_project_automations ;;
  print|--help|-h) cmd_print ;;
  *)
    echo "Unknown command: $1" >&2
    cmd_print >&2
    exit 1
    ;;
esac
