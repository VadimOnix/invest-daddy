#!/usr/bin/env bash
# Этап 0 (Bybit): полный цикл проверки Bybit-плагина через MCP HTTP + /bybit/signals/check.
# Требования (.env): MCP_SECRET, BYBIT_ENABLED=true, BYBIT_ENV=demo (или BYBIT_PAPER_TRADING=true),
# BYBIT_SYMBOL_WHITELIST с BTCUSDT. Сервер должен уже слушать LISTEN_ADDR (по умолчанию 127.0.0.1:8080).
set -euo pipefail

BASE="http://${LISTEN_ADDR:-127.0.0.1:8080}"
URL="${BASE}/mcp"
AUTH="Authorization: Bearer ${MCP_SECRET}"
CT="Content-Type: application/json"
ACCEPT="Accept: application/json, text/event-stream"
SYMBOL="${BYBIT_SMOKE_SYMBOL:-BTCUSDT}"

fail() { echo "FAIL: $1" >&2; exit 1; }

RPC_ID=0
SID=""
HDRS=$(mktemp)
trap 'rm -f "$HDRS"' EXIT

rpc() {
  RPC_ID=$((RPC_ID + 1))
  local method="$1" params="$2"
  local body="{\"jsonrpc\":\"2.0\",\"id\":$RPC_ID,\"method\":\"$method\",\"params\":$params}"
  if [ -n "$SID" ]; then
    curl -sS -D "$HDRS" -X POST "$URL" -H "$AUTH" -H "$CT" -H "$ACCEPT" -H "Mcp-Session-Id: $SID" -d "$body"
  else
    curl -sS -D "$HDRS" -X POST "$URL" -H "$AUTH" -H "$CT" -H "$ACCEPT" -d "$body"
  fi
}

check() {
  echo "--- $1:"; echo "$2" | head -c 1500; echo
  echo "$2" | grep -q '"error"' && fail "$1 returned protocol error"
  echo "$2" | grep -q '"isError":true' && fail "$1 returned tool error"
  return 0
}

tool() {
  rpc tools/call "{\"name\":\"$1\",\"arguments\":$2}"
}

echo "--- /healthz:"
curl -sSf "${BASE}/healthz" && echo

echo "--- /bybit/signals/check (unauth must be 401):"
code=$(curl -sS -o /dev/null -w "%{http_code}" "${BASE}/bybit/signals/check")
[ "$code" = "401" ] || fail "expected 401 on unauth /bybit/signals/check, got $code"
echo "401 OK"

echo "--- /bybit/signals/check (auth):"
sig_out=$(curl -sSf -H "$AUTH" "${BASE}/bybit/signals/check")
echo "$sig_out" | head -c 1200; echo
echo "$sig_out" | grep -q '"ok":true' || fail "/bybit/signals/check did not return ok:true"

out=$(rpc initialize '{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"bybit-smoke","version":"1"}}')
check initialize "$out"
SID=$(awk 'tolower($1)=="mcp-session-id:"{print $2}' "$HDRS" | tr -d '\r')
[ -n "$SID" ] || fail "no Mcp-Session-Id header in initialize response"
echo "session: $SID"

out=$(rpc tools/list '{}')
check tools/list "$out"
for t in bybit_get_account bybit_get_positions bybit_get_market_data bybit_get_funding_history bybit_get_executions bybit_get_trading_status bybit_scan_strategy bybit_place_order bybit_cancel_order bybit_get_orders bybit_set_leverage bybit_set_trading_stop; do
  echo "$out" | grep -q "\"$t\"" || fail "tool $t missing"
done

check bybit_get_trading_status "$(tool bybit_get_trading_status '{}')"
check bybit_get_account "$(tool bybit_get_account '{}')"
check bybit_get_positions "$(tool bybit_get_positions '{}')"
check bybit_get_market_data "$(tool bybit_get_market_data "{\"symbol\":\"$SYMBOL\"}")"
check bybit_scan_strategy "$(tool bybit_scan_strategy '{}')"

# Проверка серверного риск-лимита: плечо 20x обязано быть отклонено BYBIT_MAX_LEVERAGE
out=$(tool bybit_set_leverage "{\"symbol\":\"$SYMBOL\",\"leverage\":20}")
echo "--- over-leverage guard: $out" | head -c 800; echo
echo "$out" | grep -q 'BYBIT_MAX_LEVERAGE' || fail "leverage risk limit did not trigger"
echo "leverage-guard OK"

# Проверка серверного риск-лимита: fat-finger цена (1000 USDT за BTC, notional=$20 > minNotional) обязана быть отклонена price collar
out=$(tool bybit_place_order "{\"category\":\"linear\",\"symbol\":\"$SYMBOL\",\"side\":\"Buy\",\"qty\":0.02,\"price\":1000,\"time_in_force\":\"PostOnly\"}")
echo "--- price-collar guard: $out" | head -c 800; echo
echo "$out" | grep -qi 'deviates\|disabled' || fail "price collar guard did not trigger"
echo "price-collar OK"

echo "BYBIT SMOKE OK"
