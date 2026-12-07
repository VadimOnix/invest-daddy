#!/usr/bin/env bash
# Setup & management script for the 24/7 Orca Bot ("bybit-allweather-trader").
#
# Architecture:
#   - Bot chat & 21:00 MSK daily digest: antigravity / gemini-4-hydrogen (fast, low-cost)
#   - 24/7 Trading Loop (every 15m):     antigravity / gemini-4-neon --effort xhigh
#   - Zero-token --precheck (`bybit_orca_tick.py --dry-run`) runs `bin/bybit-runner --once --dry-run --json`
#     via /opt/homebrew/bin/python3: updates mark-to-market & paper fills at 0 LLM tokens,
#     and wakes `gemini-4-neon xhigh` ONLY when an actionable trade/exit/SL/fill/regime-flip/alert fires!
#
# Security: NEVER prints BYBIT_API_KEY, BYBIT_API_SECRET, or MCP_SECRET.

set -euo pipefail

ORCA_BIN="${ORCA_BIN:-/Applications/Orca.app/Contents/Resources/bin/orca}"
PYTHON_BIN="${PYTHON_BIN:-/opt/homebrew/bin/python3}"

REPO_DIR="${REPO_DIR:-/Users/vadimkorolev/orca/workspaces/invest-daddy/bybit-plugin}"
SCRIPTS_DIR="${SCRIPTS_DIR:-${REPO_DIR}/scripts/bybit-bot}"
ENV_FILE="${ENV_FILE:-${REPO_DIR}/.env}"
CACHE_FILE="${CACHE_FILE:-${HOME}/.cache/invest-daddy/bybit_last_tick.json}"

BOT_NAME="${BOT_NAME:-bybit-allweather-trader}"
TIMEZONE="Europe/Moscow"
LOOP_CRON="${LOOP_CRON:-*/15 * * * *}"
DIGEST_CRON="${DIGEST_CRON:-0 21 * * *}"

TRADE_MODEL="${TRADE_MODEL:-gemini-4-neon}"
TRADE_EFFORT="${TRADE_EFFORT:-xhigh}"
DIGEST_MODEL="${DIGEST_MODEL:-gemini-4-hydrogen}"
DIGEST_EFFORT="${DIGEST_EFFORT:-low}"

PRECHECK_CMD="${PYTHON_BIN} ${SCRIPTS_DIR}/bybit_orca_tick.py --repo ${REPO_DIR} --env-file ${ENV_FILE} --cache-file ${CACHE_FILE} --dry-run"

WAKE_PROMPT="Ты — торговый контур Bybit All-Weather (модель neon xhigh). Ты проснулся по 24/7 сигналу.
1. Прочитай свежий dry-run снимок ${CACHE_FILE} и строго следуй своему SOUL.md (${SCRIPTS_DIR}/bot_prompt.md).
2. Проверь ${REPO_DIR}/data/bybit_risk_state.json, ${REPO_DIR}/data/bybit_counters.json, последние 15 строк ${REPO_DIR}/data/bybit_audit.jsonl и ${REPO_DIR}/data/bybit_paper_state.json (если режим paper).
3. Проведи глубокую проверку запланированных действий (dry_run_actions), режима рынка, просадки и стоп-лоссов:
   - Приоритеты 1–2 (CANCEL_STALE_ORDER, STOP_LOSS_SYNC, CARRY_DELTA_REPAIR, CLOSE_DIRECTIONAL, EXIT_CARRY) исполняются безусловно.
   - Приоритеты 3–4 (OPEN_DIRECTIONAL, REBALANCE_DIRECTIONAL, ENTER_CARRY) исполняются, если нет критических аномалий риска.
4. Для исполнения выполни: cd ${REPO_DIR} && set -a && . ./.env && set +a && ./bin/bybit-runner --once --json (СТРОГО без печати секретов!).
5. Если тик сработал только из-за уже случившегося maker-fill / смены режима / алерта (dry_run_actions нет) — зафиксируй и отчитайся в чат.
6. Ответь коротким структурированным отчётом на русском."

DIGEST_PROMPT="Ежедневный 21:00 МСК отчёт Bybit All-Weather 24/7.
1. Прочитай ${CACHE_FILE}, ${REPO_DIR}/data/bybit_risk_state.json, ${REPO_DIR}/data/bybit_counters.json, ${REPO_DIR}/data/bybit_paper_state.json (если paper) и последние 20 строк ${REPO_DIR}/data/bybit_audit.jsonl.
2. Подготовь краткий дневной итог на русском: режим (paper/live), рыночная фаза и широта, Equity / HWM / дневной PnL / просадка и Throttle, открытые позиции с текущими StopLoss, открытые лимитки, сделки и комиссии за день, статус kill-switch.
3. НИКОГДА не выводи секреты из .env."

cmd_test_tick() {
  set +e
  "$PYTHON_BIN" "${SCRIPTS_DIR}/bybit_orca_tick.py" --repo "$REPO_DIR" --env-file "$ENV_FILE" --cache-file "$CACHE_FILE" --dry-run
  local rc=$?
  set -e
  echo "tick exit code: ${rc} (0=wake neon xhigh, 1=skip/0 tokens)"
  if [ -f "$CACHE_FILE" ]; then
    ls -la "$CACHE_FILE"
  fi
}

cmd_install_soul() {
  local bot_selector="${1:-$BOT_NAME}"
  local target_dir="${2:-}"
  if [ -z "$target_dir" ]; then
    target_dir="$("$ORCA_BIN" bot list --environment local --json 2>/dev/null | "$PYTHON_BIN" - "$bot_selector" <<'PY' || true
import json, pathlib, sys
selector = sys.argv[1].strip().lower()
raw = sys.stdin.read().strip()
if not raw:
    sys.exit(0)
data = json.loads(raw)
for b in (data.get("result") or {}).get("bots") or []:
    names = {str(b.get(k) or "").strip().lower() for k in ("name", "folder", "id")}
    if selector in names:
        for pk in ("homeDir", "folderPath", "path"):
            p = b.get(pk)
            if isinstance(p, str) and p.strip():
                print(p.strip()); sys.exit(0)
        folder = str(b.get("folder") or "").strip()
        if folder:
            print(str(pathlib.Path.home() / ".orca" / "bots" / folder)); sys.exit(0)
PY
)"
  fi
  if [ -z "$target_dir" ]; then
    # Fallback standard Orca bots path ~/.orca/bots/<name>
    local std_dir="${HOME}/.orca/bots/${bot_selector}"
    if [ -d "$std_dir" ]; then
      target_dir="$std_dir"
    else
      echo "ERROR: bot '${bot_selector}' directory not found. Create bot in Orca UI first or pass dir." >&2
      exit 1
    fi
  fi
  mkdir -p "$target_dir"
  install -m 600 "${SCRIPTS_DIR}/bot_prompt.md" "${target_dir}/SOUL.md"
  echo "OK: Installed SOUL.md to ${target_dir}/SOUL.md"
}

cmd_create_bot_automations() {
  local bot_selector="${1:-$BOT_NAME}"
  echo "Creating 24/7 15m TRADING automation (${TRADE_MODEL} ${TRADE_EFFORT}) on bot '${bot_selector}'..."
  "$ORCA_BIN" automations create \
    --name "Bybit All-Weather 24/7 Trading (Neon XHigh)" \
    --bot "$bot_selector" \
    --trigger "$LOOP_CRON" \
    --timezone "$TIMEZONE" \
    --agent antigravity \
    --model "$TRADE_MODEL" \
    --effort "$TRADE_EFFORT" \
    --runs-in new \
    --results-to chat \
    --precheck "$PRECHECK_CMD" \
    --precheck-timeout 50 \
    --missed-run-grace-minutes 10 \
    --prompt "$WAKE_PROMPT" \
    --json

  echo "Creating 21:00 MSK Daily Digest (${DIGEST_MODEL} ${DIGEST_EFFORT}) on bot '${bot_selector}'..."
  "$ORCA_BIN" automations create \
    --name "Bybit All-Weather Daily Digest" \
    --bot "$bot_selector" \
    --trigger "$DIGEST_CRON" \
    --timezone "$TIMEZONE" \
    --agent antigravity \
    --model "$DIGEST_MODEL" \
    --effort "$DIGEST_EFFORT" \
    --runs-in new \
    --results-to chat \
    --missed-run-grace-minutes 30 \
    --prompt "$DIGEST_PROMPT" \
    --json
}

cmd_finish_bot() {
  local bot_selector="${1:-$BOT_NAME}"
  cmd_install_soul "$bot_selector"
  cmd_create_bot_automations "$bot_selector"
}

case "${1:-help}" in
  test-tick) cmd_test_tick ;;
  install-soul) cmd_install_soul "${2:-$BOT_NAME}" "${3:-}" ;;
  create-bot-automations) cmd_create_bot_automations "${2:-$BOT_NAME}" ;;
  finish-bot) cmd_finish_bot "${2:-$BOT_NAME}" ;;
  *)
    cat <<EOF
Usage: $0 <command> [bot-name]
  test-tick                     Run one 0-token --dry-run tick & inspect cache/exit code
  install-soul [bot] [dir]      Install bot_prompt.md as SOUL.md for bot
  create-bot-automations [bot]  Attach 24/7 Neon XHigh trading loop + 21:00 MSK Hydrogen digest to bot
  finish-bot [bot]              Run install-soul + create-bot-automations in one shot
EOF
    ;;
esac
