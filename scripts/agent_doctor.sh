#!/usr/bin/env bash
# Read-only диагностика среды разработки и удалённого MCP invest-daddy для ИИ-агентов.
# НИКОГДА не читает и не печатает секреты, токены и содержимое .env.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NAS_HOST="${INVEST_DADDY_NAS_HOST:-192.168.30.104}"
NAS_PORT="${INVEST_DADDY_NAS_PORT:-18080}"
NAS_SSH_ALIAS="${INVEST_DADDY_NAS_SSH:-asustore-root}"
REBALANCE_ENV="${HOME}/.config/invest-daddy/rebalance.env"

ok()   { printf "  [OK]   %s\n" "$1"; }
warn() { printf "  [WARN] %s\n" "$1"; }
fail() { printf "  [FAIL] %s\n" "$1"; }

echo "=== invest-daddy agent doctor (read-only) ==="
echo "Repo: ${REPO_ROOT}"

echo ""
echo "1. Toolchain & Git"
if command -v go >/dev/null 2>&1; then
  ok "go: $(go version)"
else
  fail "go не найден в PATH"
fi

if [ -x /opt/homebrew/bin/python3 ]; then
  ok "Homebrew python3: $(/opt/homebrew/bin/python3 --version)"
elif command -v python3 >/dev/null 2>&1; then
  PY_PATH="$(command -v python3)"
  if [ "$PY_PATH" = "/usr/bin/python3" ] && [ "$(uname -s)" = "Darwin" ]; then
    warn "python3 указывает на /usr/bin/python3 (на macOS используйте /opt/homebrew/bin/python3)"
  else
    ok "python3: $(python3 --version) (${PY_PATH})"
  fi
else
  warn "python3 не найден"
fi

if git -C "$REPO_ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  BRANCH="$(git -C "$REPO_ROOT" branch --show-current 2>/dev/null || echo detached)"
  HEAD_SHA="$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
  DIRTY_CNT="$(git -C "$REPO_ROOT" status --porcelain | wc -l | tr -d ' ')"
  ok "git: branch=${BRANCH} head=${HEAD_SHA} changed_paths=${DIRTY_CNT}"
else
  warn "не git-репозиторий"
fi

echo ""
echo "2. Удалённый MCP на NAS (${NAS_HOST}:${NAS_PORT})"
HEALTH_URL="http://${NAS_HOST}:${NAS_PORT}/healthz"
if HEALTH_OUT="$(curl -sS --noproxy '*' --max-time 3 "$HEALTH_URL" 2>/dev/null)"; then
  ok "GET ${HEALTH_URL} -> ${HEALTH_OUT}"
else
  warn "GET ${HEALTH_URL} недоступен (возможно, вы вне домашней LAN или NAS выключен)"
fi

if command -v ssh >/dev/null 2>&1; then
  if KS_STATE="$(ssh -o BatchMode=yes -o ConnectTimeout=3 "$NAS_SSH_ALIAS" \
      'test -f /volume1/Docker/invest-daddy/data/killswitch && echo ACTIVE || echo OFF' 2>/dev/null)"; then
    if [ "$KS_STATE" = "ACTIVE" ]; then
      warn "NAS killswitch: ACTIVE (/volume1/Docker/invest-daddy/data/killswitch)"
    else
      ok "NAS killswitch: OFF"
    fi
  else
    warn "SSH ${NAS_SSH_ALIAS} недоступен без интерактива (проверка killswitch пропущена)"
  fi
fi

echo ""
echo "3. Гигиена секретов и прав файлов (значения НЕ читаются)"
if git -C "$REPO_ROOT" ls-files --error-unmatch .env >/dev/null 2>&1; then
  fail ".env отслеживается в Git! Немедленно уберите из индекса (git rm --cached .env)"
else
  ok ".env не отслеживается в Git"
fi

check_perm_600() {
  local p="$1"
  local label="$2"
  if [ ! -e "$p" ]; then
    echo "  [INFO] ${label}: не существует (${p})"
    return
  fi
  local mode
  if [ "$(uname -s)" = "Darwin" ]; then
    mode="$(stat -f '%Lp' "$p")"
  else
    mode="$(stat -c '%a' "$p")"
  fi
  if [ "$mode" = "600" ] || [ "$mode" = "400" ]; then
    ok "${label}: права ${mode} (${p})"
  else
    warn "${label}: небезопасные права ${mode}, рекомендуется chmod 600 (${p})"
  fi
}

check_perm_600 "${REPO_ROOT}/.env" "Локальный .env"
check_perm_600 "${REBALANCE_ENV}" "Локальный rebalance.env"
check_perm_600 "${HOME}/.gemini/config/mcp_config.json" "Antigravity mcp_config.json"

echo ""
echo "Готово. Для полной проверки кода и инвариантов запустите: make verify"
