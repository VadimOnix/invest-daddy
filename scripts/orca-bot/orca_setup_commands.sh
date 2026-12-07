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

REPO_DIR="${REPO_DIR:-/Users/vadimkorolev/orca/workspaces/invest-daddy/improovments-from-agy}"
SCRIPTS_DIR="${SCRIPTS_DIR:-${REPO_DIR}/scripts/orca-bot}"
ENV_FILE="${ENV_FILE:-/Users/vadimkorolev/Documents/GitHub/invest-daddy/.env}"
INVEST_DADDY_URL="${INVEST_DADDY_URL:-http://192.168.30.104:18080}"
CACHE_FILE="${PRECHECK_CACHE_FILE:-${HOME}/.cache/invest-daddy/last_signal.json}"

BOT_NAME="${BOT_NAME:-moex-intraday-trader}"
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

EOD_REPORT_PROMPT="Подведи краткий итог торгового дня по счёту 2306508045 («ИИ Торговля») после завершения аукциона закрытия основной сессии MOEX (18:55-18:59:30 МСК):
1. Вызови ${PYTHON_BIN} ${SCRIPTS_DIR}/mcp_cli.py portfolio, positions, orders и operations за сегодняшнюю дату (МСК).
2. Проверь, что открытых интрадей-позиций ПО АКЦИЯМ (type=share) и зависших заявок нет (если осталась незакрытая акция — немедленно выполни fail-safe выход на вечерке по floor_to_tick(best_bid*0.9985) и выдели предупреждением! ВАЖНО: позицию фонда парковки кэша TMON@ / 498ec3ff-ef27-4729-9703-a5aac48d5789 НЕ продавать — она специально остаётся на ночь для начисления доходности денежного рынка!).
3. Покажи запаркованный на ночь остаток в TMON@ и свободный RUB, посчитай число сделок по акциям, оборот, комиссии (0.04%/сторона на акции, 0% на TMON@) и чистый дневной PnL в ₽ и %. Выведи краткий отчёт в чат."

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
  print|--help|-h) cmd_print ;;
  *)
    echo "Unknown command: $1" >&2
    cmd_print >&2
    exit 1
    ;;
esac
