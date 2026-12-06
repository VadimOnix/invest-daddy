#!/usr/bin/env bash
# Этап 0: полный цикл против песочницы через MCP HTTP.
# Требования (.env): TINVEST_SANDBOX=true, TINVEST_TOKEN_SANDBOX, MCP_SECRET,
# ALLOWED_TRADE_ACCOUNT_ID (из sandbox-bootstrap), TRADING_ENABLED=true,
# INSTRUMENT_WHITELIST с ликвидной бумагой (например SBER).
# Сервер должен уже слушать LISTEN_ADDR (по умолчанию 127.0.0.1:8080).
set -euo pipefail

RAW_ADDR="${LISTEN_ADDR:-127.0.0.1:8080}"
case "$RAW_ADDR" in
  :*)           CONNECT_ADDR="127.0.0.1${RAW_ADDR}" ;;
  0.0.0.0:*)    CONNECT_ADDR="127.0.0.1:${RAW_ADDR#0.0.0.0:}" ;;
  \[::\]:*)     CONNECT_ADDR="[::1]:${RAW_ADDR#\[::\]:}" ;;
  *)            CONNECT_ADDR="$RAW_ADDR" ;;
esac
URL="http://${CONNECT_ADDR}/mcp"
AUTH="Authorization: Bearer ${MCP_SECRET}"
CT="Content-Type: application/json"
ACCEPT="Accept: application/json, text/event-stream"
ACC="${ALLOWED_TRADE_ACCOUNT_ID}"
TICKER="${SMOKE_TICKER:-SBER}"

fail() { echo "FAIL: $1" >&2; exit 1; }

RPC_ID=0
SID=""
HDRS=$(mktemp)
trap 'rm -f "$HDRS"' EXIT

# rpc <method> <params-json> — растущий id запроса (не хардкод). Сервер
# (mcp-go-sdk StreamableHTTPHandler) трактует POST без заголовка
# Mcp-Session-Id как запрос НОВОЙ, ещё не инициализированной сессии — любой
# метод, кроме initialize, в такой сессии отклоняется с protocol-level
# error "invalid during session initialization". Поэтому после initialize
# (где SID уже известен) заголовок обязателен на каждом следующем вызове;
# notifications/initialized сессии не требуется — go-sdk проверяет только
# сам факт initialize (empirically verified, см. отчёт задачи).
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

check() { # check <label> <output>; падает при protocol error или isError
  echo "--- $1:"; echo "$2" | head -c 1500; echo
  echo "$2" | grep -Eq '"jsonrpc":"2\.0".*"error"[[:space:]]*:' && fail "$1 returned protocol error"
  echo "$2" | grep -q '"isError":true' && fail "$1 returned tool error"
  return 0
}

tool() { # tool <name> <arguments-json>
  rpc tools/call "{\"name\":\"$1\",\"arguments\":$2}"
}

out=$(rpc initialize '{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}')
check initialize "$out"
SID=$(awk 'tolower($1)=="mcp-session-id:"{print $2}' "$HDRS" | tr -d '\r')
[ -n "$SID" ] || fail "no Mcp-Session-Id header in initialize response"
echo "session: $SID"

out=$(rpc tools/list '{}')
check tools/list "$out"
echo "$out" | grep -q '"post_limit_order"' || fail "trade tools not registered"
for t in list_accounts get_portfolio get_positions get_operations get_last_prices get_order_book get_bond_details search_instruments get_trading_status cancel_order get_orders get_order_state; do
  echo "$out" | grep -q "\"$t\"" || fail "tool $t missing"
done

check list_accounts "$(tool list_accounts '{}')"
check get_trading_status "$(tool get_trading_status '{}')"
check search_instruments "$(tool search_instruments "{\"query\":\"$TICKER\"}")"
check get_portfolio "$(tool get_portfolio "{\"account_id\":\"$ACC\"}")"
check get_positions "$(tool get_positions "{\"account_id\":\"$ACC\"}")"

ob_out=$(tool get_order_book "{\"instrument_id\":\"$TICKER\",\"depth\":1}")
check get_order_book "$ob_out"

# Берём нижнюю планку цены из стакана (limit_down_rub / limit_down), если биржа её отдала,
# иначе используем 100 ₽ — заявка гарантированно в допустимом коридоре и ниже рынка.
PRICE=$(echo "$ob_out" | sed -n 's/.*"limit_down_rub":\([0-9.]*\).*/\1/p' | head -n 1)
if [ -z "$PRICE" ] || [ "$PRICE" = "0" ]; then
  PRICE="${SMOKE_PRICE:-100}"
fi

out=$(tool post_limit_order "{\"account_id\":\"$ACC\",\"instrument_id\":\"$TICKER\",\"lots\":1,\"price\":$PRICE,\"direction\":\"buy\"}")
check post_limit_order "$out"
ORDER_ID=$(echo "$out" | sed -n 's/.*"order_id":"\([^"]*\)".*/\1/p' | head -n 1)
[ -n "$ORDER_ID" ] || fail "no order_id in response"
echo "order-posted: $ORDER_ID"

check get_orders "$(tool get_orders "{\"account_id\":\"$ACC\"}")"
check cancel_order "$(tool cancel_order "{\"account_id\":\"$ACC\",\"order_id\":\"$ORDER_ID\"}")"

# Нарушение лимита: должно быть ОТКЛОНЕНО риск-движком (isError, текст MAX_ORDER_RUB).
out=$(tool post_limit_order "{\"account_id\":\"$ACC\",\"instrument_id\":\"$TICKER\",\"lots\":1000,\"price\":300,\"direction\":\"buy\"}")
echo "--- over-limit: $out" | head -c 1000; echo
echo "$out" | grep -q 'MAX_ORDER_RUB' || fail "risk limit did not trigger"
echo "limit-rejected"

echo "SMOKE OK"
