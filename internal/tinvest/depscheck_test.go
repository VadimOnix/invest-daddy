package tinvest

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

// Компилируемость ключевых символов обоих SDK. Файл удаляется в Task 4.
func TestDeps(t *testing.T) {
	_ = investapi.NewUsersServiceClient
	_ = investapi.NewOperationsServiceClient
	_ = investapi.NewInstrumentsServiceClient
	_ = investapi.NewMarketDataServiceClient
	_ = investapi.NewOrdersServiceClient
	_ = investapi.NewSandboxServiceClient
	_ = investapi.OrderType_ORDER_TYPE_LIMIT
	_ = investapi.OrderDirection_ORDER_DIRECTION_BUY
	_ = mcp.NewServer
	_ = mcp.NewStreamableHTTPHandler
	var _ *investapi.PostOrderRequest
	var _ *investapi.MoneyValue
}
