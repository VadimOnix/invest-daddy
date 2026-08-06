#!/usr/bin/env bash
# Этап 0: полный цикл против песочницы через MCP HTTP.
# Требования (.env): TINVEST_SANDBOX=true, TINVEST_TOKEN_SANDBOX, MCP_SECRET,
# ALLOWED_TRADE_ACCOUNT_ID (из sandbox-bootstrap), TRADING_ENABLED=true,
# INSTRUMENT_WHITELIST с ликвидной бумагой (например SBER).
# Сервер должен уже слушать LISTEN_ADDR (по умолчанию 127.0.0.1:8080).
set -euo pipefail

URL="http://${LISTEN_ADDR:-127.0.0.1:8080}/mcp"
AUTH="Authorization: Bearer ${MCP_SECRET}"
CT="Content-Type: application/json"
ACCEPT="Accept: application/json, text/event-stream"
ACC="${ALLOWED_TRADE_ACCOUNT_ID}"
TICKER="${SMOKE_TICKER:-SBER}"

fail() { echo "FAIL: $1" >&2; exit 1; }

rpc() { # rpc <id> <method> <params-json>
  curl -sS -X POST "$URL" -H "$AUTH" -H "$CT" -H "$ACCEPT" \
    -d "{\"jsonrpc\":\"2.0\",\"id\":$1,\"method\":\"$2\",\"params\":$3}"
}

check() { # check <label> <output>; падает при error/isError
  echo "--- $1:"; echo "$2" | head -c 1500; echo
  echo "$2" | grep -q '"error"' && fail "$1 returned protocol error"
  echo "$2" | grep -q '"isError":true' && fail "$1 returned tool error"
  return 0
}

tool() { # tool <name> <arguments-json>
  rpc 9 tools/call "{\"name\":\"$1\",\"arguments\":$2}"
}

out=$(rpc 1 initialize '{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}')
check initialize "$out"

out=$(rpc 2 tools/list '{}')
check tools/list "$out"
echo "$out" | grep -q '"post_limit_order"' || fail "trade tools not registered"
for t in list_accounts get_portfolio get_positions get_operations get_last_prices get_bond_details cancel_order get_orders get_order_state; do
  echo "$out" | grep -q "\"$t\"" || fail "tool $t missing"
done

check list_accounts "$(tool list_accounts '{}')"
check get_portfolio "$(tool get_portfolio "{\"account_id\":\"$ACC\"}")"
check get_positions "$(tool get_positions "{\"account_id\":\"$ACC\"}")"

# Лимитка глубоко ниже рынка (не исполнится), внутри MAX_ORDER_RUB.
out=$(tool post_limit_order "{\"account_id\":\"$ACC\",\"instrument_id\":\"$TICKER\",\"lots\":1,\"price\":100,\"direction\":\"buy\"}")
check post_limit_order "$out"
echo "$out" | grep -q '"order_id"' || fail "no order_id in response"
echo "order-posted"

check get_orders "$(tool get_orders "{\"account_id\":\"$ACC\"}")"

# Нарушение лимита: должно быть ОТКЛОНЕНО риск-движком (isError, текст MAX_ORDER_RUB).
out=$(tool post_limit_order "{\"account_id\":\"$ACC\",\"instrument_id\":\"$TICKER\",\"lots\":1000,\"price\":300,\"direction\":\"buy\"}")
echo "--- over-limit: $out" | head -c 1000; echo
echo "$out" | grep -q 'MAX_ORDER_RUB' || fail "risk limit did not trigger"
echo "limit-rejected"

echo "SMOKE OK"
