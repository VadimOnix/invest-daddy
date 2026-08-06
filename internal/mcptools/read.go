package mcptools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func (h *Handlers) roCtx(ctx context.Context) context.Context {
	return tinvest.WithToken(ctx, h.Cfg.ReadToken())
}

type AccountOut struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	AccessLevel string `json:"access_level"`
}

type ListAccountsOut struct {
	Accounts []AccountOut `json:"accounts"`
}

func (h *Handlers) ListAccounts(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ListAccountsOut, error) {
	resp, err := h.CL.Users.GetAccounts(h.roCtx(ctx), &investapi.GetAccountsRequest{})
	if err != nil {
		return nil, ListAccountsOut{}, err
	}
	out := ListAccountsOut{}
	for _, a := range resp.GetAccounts() {
		out.Accounts = append(out.Accounts, AccountOut{
			ID: a.GetId(), Name: a.GetName(),
			Type: a.GetType().String(), Status: a.GetStatus().String(),
			AccessLevel: a.GetAccessLevel().String(),
		})
	}
	return nil, out, nil
}

type GetPortfolioIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта из list_accounts"`
}

type PositionOut struct {
	UID          string  `json:"uid"`
	Ticker       string  `json:"ticker,omitempty"`
	Name         string  `json:"name,omitempty"`
	Type         string  `json:"type"`
	Quantity     float64 `json:"quantity"`
	AvgPrice     float64 `json:"avg_price"`
	CurrentPrice float64 `json:"current_price"`
	ValueRUB     float64 `json:"value_rub"`
	Share        float64 `json:"share_of_portfolio"`
}

type AggregateOut struct {
	ValueRUB float64 `json:"value_rub"`
	Share    float64 `json:"share"`
}

type GetPortfolioOut struct {
	AccountID  string                  `json:"account_id"`
	TotalRUB   float64                 `json:"total_rub"`
	Aggregates map[string]AggregateOut `json:"aggregates"`
	Positions  []PositionOut           `json:"positions"`
}

func (h *Handlers) GetPortfolio(ctx context.Context, _ *mcp.CallToolRequest, in GetPortfolioIn) (*mcp.CallToolResult, GetPortfolioOut, error) {
	req := &investapi.PortfolioRequest{AccountId: in.AccountID, Currency: investapi.PortfolioRequest_RUB.Enum()}
	resp, err := h.CL.Operations.GetPortfolio(h.roCtx(ctx), req)
	if err != nil {
		return nil, GetPortfolioOut{}, err
	}
	_ = h.Cache.Ensure(ctx) // деградация без кэша: позиции без тикеров

	classes := map[string]*investapi.MoneyValue{
		"shares": resp.GetTotalAmountShares(), "bonds": resp.GetTotalAmountBonds(),
		"etf": resp.GetTotalAmountEtf(), "currencies": resp.GetTotalAmountCurrencies(),
		"futures": resp.GetTotalAmountFutures(), "options": resp.GetTotalAmountOptions(),
		"sp": resp.GetTotalAmountSp(),
	}
	out := GetPortfolioOut{AccountID: in.AccountID, Aggregates: map[string]AggregateOut{}, Positions: []PositionOut{}}

	// total_amount_portfolio — авторитетное значение из API; сумма по классам —
	// запасной вариант на случай, если поле не заполнено (нулевое значение).
	if v := tinvest.MoneyToFloat(resp.GetTotalAmountPortfolio()); v != 0 {
		out.TotalRUB = v
	} else {
		for _, m := range classes {
			out.TotalRUB += tinvest.MoneyToFloat(m)
		}
	}
	for name, m := range classes {
		v := tinvest.MoneyToFloat(m)
		if v == 0 {
			continue
		}
		agg := AggregateOut{ValueRUB: v}
		if out.TotalRUB > 0 {
			agg.Share = v / out.TotalRUB
		}
		out.Aggregates[name] = agg
	}
	for _, p := range resp.GetPositions() {
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		cur := tinvest.MoneyToFloat(p.GetCurrentPrice())
		nkd := tinvest.MoneyToFloat(p.GetCurrentNkd()) // nil-safe: 0 для не-облигаций
		pos := PositionOut{
			UID: p.GetInstrumentUid(), Type: p.GetInstrumentType(),
			Quantity: qty, AvgPrice: tinvest.MoneyToFloat(p.GetAveragePositionPrice()),
			CurrentPrice: cur,
			// НКД включён в стоимость облигаций; точный масштаб (за облигацию
			// или за лот) подтверждается на этапе 0 в песочнице.
			ValueRUB: qty*cur + qty*nkd,
		}
		if inst, ok := h.Cache.Resolve(p.GetInstrumentUid()); ok {
			pos.Ticker, pos.Name = inst.Ticker, inst.Name
		}
		if out.TotalRUB > 0 {
			pos.Share = pos.ValueRUB / out.TotalRUB
		}
		out.Positions = append(out.Positions, pos)
	}
	return nil, out, nil
}

// RegisterRead вешает read-инструменты на MCP-сервер (RO-токен).
func RegisterRead(s *mcp.Server, h *Handlers) {
	mcp.AddTool(s, &mcp.Tool{Name: "list_accounts",
		Description: "Список счетов владельца токена: id, название, тип, статус, уровень доступа."}, h.ListAccounts)
	mcp.AddTool(s, &mcp.Tool{Name: "get_portfolio",
		Description: "Портфель по счёту: позиции с тикерами и названиями, стоимость, доли, агрегация по классам активов."}, h.GetPortfolio)
}
