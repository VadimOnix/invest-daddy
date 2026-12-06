package mcptools

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func (h *Handlers) roCtx(ctx context.Context) context.Context {
	return tinvest.WithToken(ctx, h.Cfg.ReadToken())
}

// portfolioTotalRUB вычисляет общую стоимость портфеля в рублях с трёхуровневым
// фолбэком (общий для GetPortfolio и buildSnapshot, включая «Смарт-счёт»).
func portfolioTotalRUB(pf *investapi.PortfolioResponse, positionsSum float64) float64 {
	if v := tinvest.MoneyToFloat(pf.GetTotalAmountPortfolio()); v != 0 {
		return v
	}
	var classSum float64
	for _, m := range []*investapi.MoneyValue{
		pf.GetTotalAmountShares(), pf.GetTotalAmountBonds(), pf.GetTotalAmountEtf(),
		pf.GetTotalAmountCurrencies(), pf.GetTotalAmountFutures(), pf.GetTotalAmountOptions(),
		pf.GetTotalAmountSp(),
	} {
		classSum += tinvest.MoneyToFloat(m)
	}
	if classSum != 0 {
		return classSum
	}
	return positionsSum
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

	// Предварительный проход: считаем стоимость каждой позиции заранее (без
	// Share — он зависит от ещё не посчитанного TotalRUB), чтобы сумму можно
	// было использовать как третий запасной вариант для TotalRUB ниже, не
	// пересчитывая ValueRUB дважды.
	positions := make([]PositionOut, 0, len(resp.GetPositions()))
	var positionsSum float64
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
		positionsSum += pos.ValueRUB
		positions = append(positions, pos)
	}

	// total_amount_portfolio — авторитетное значение из API; сумма по классам —
	// запасной вариант на случай, если поле не заполнено (нулевое значение).
	// Если и она нулевая (напр. «Смарт-счёт»: API не заполняет ни
	// total_amount_portfolio, ни один из семи total_amount_<class>, хотя
	// позиции держат реальную стоимость), третий запасной вариант — сумма
	// стоимостей позиций.
	out.TotalRUB = portfolioTotalRUB(resp, positionsSum)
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
	for _, pos := range positions {
		if out.TotalRUB > 0 {
			pos.Share = pos.ValueRUB / out.TotalRUB
		}
		out.Positions = append(out.Positions, pos)
	}
	return nil, out, nil
}

type GetPositionsIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта из list_accounts"`
}

type SecurityPositionOut struct {
	UID     string `json:"uid"`
	Ticker  string `json:"ticker,omitempty"`
	Name    string `json:"name,omitempty"`
	Balance int64  `json:"balance"`
	Blocked int64  `json:"blocked"`
}

type GetPositionsOut struct {
	Money      map[string]float64    `json:"money"` // валюта → свободный остаток
	Securities []SecurityPositionOut `json:"securities"`
}

func (h *Handlers) GetPositions(ctx context.Context, _ *mcp.CallToolRequest, in GetPositionsIn) (*mcp.CallToolResult, GetPositionsOut, error) {
	resp, err := h.CL.Operations.GetPositions(h.roCtx(ctx), &investapi.PositionsRequest{AccountId: in.AccountID})
	if err != nil {
		return nil, GetPositionsOut{}, err
	}
	_ = h.Cache.Ensure(ctx)
	out := GetPositionsOut{Money: map[string]float64{}, Securities: []SecurityPositionOut{}}
	for _, m := range resp.GetMoney() {
		out.Money[m.GetCurrency()] += tinvest.MoneyToFloat(m)
	}
	for _, s := range resp.GetSecurities() {
		sec := SecurityPositionOut{UID: s.GetInstrumentUid(), Balance: s.GetBalance(), Blocked: s.GetBlocked()}
		if inst, ok := h.Cache.Resolve(s.GetInstrumentUid()); ok {
			sec.Ticker, sec.Name = inst.Ticker, inst.Name
		}
		out.Securities = append(out.Securities, sec)
	}
	return nil, out, nil
}

type GetLastPricesIn struct {
	InstrumentIDs []string `json:"instrument_ids" jsonschema:"список uid инструментов"`
}

type LastPriceOut struct {
	UID    string  `json:"uid"`
	Ticker string  `json:"ticker,omitempty"`
	Price  float64 `json:"price"`
	Type   string  `json:"type,omitempty" jsonschema:"тип инструмента; для bond цена — в процентах номинала, НЕ в рублях"`
}

type GetLastPricesOut struct {
	Prices []LastPriceOut `json:"prices"`
}

func (h *Handlers) GetLastPrices(ctx context.Context, _ *mcp.CallToolRequest, in GetLastPricesIn) (*mcp.CallToolResult, GetLastPricesOut, error) {
	resp, err := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: in.InstrumentIDs})
	if err != nil {
		return nil, GetLastPricesOut{}, err
	}
	_ = h.Cache.Ensure(ctx)
	out := GetLastPricesOut{Prices: []LastPriceOut{}}
	for _, p := range resp.GetLastPrices() {
		lp := LastPriceOut{UID: p.GetInstrumentUid(), Price: tinvest.QuotationToFloat(p.GetPrice())}
		if inst, ok := h.Cache.Resolve(p.GetInstrumentUid()); ok {
			lp.Ticker, lp.Type = inst.Ticker, inst.Type
		}
		out.Prices = append(out.Prices, lp)
	}
	return nil, out, nil
}

type GetOperationsIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта из list_accounts"`
	From      string `json:"from" jsonschema:"начало периода, YYYY-MM-DD или RFC3339"`
	To        string `json:"to" jsonschema:"конец периода, YYYY-MM-DD или RFC3339; при дате без времени включает весь день"`
	Cursor    string `json:"cursor,omitempty" jsonschema:"курсор из предыдущего ответа"`
	Limit     int32  `json:"limit,omitempty" jsonschema:"размер страницы, по умолчанию 100, максимум 1000"`
}

type OperationOut struct {
	Cursor     string  `json:"cursor"`
	Date       string  `json:"date"`
	Type       string  `json:"type"`
	PaymentRUB float64 `json:"payment_rub"`
}

type GetOperationsOut struct {
	Operations []OperationOut `json:"operations"`
	HasNext    bool           `json:"has_next"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

const dateOnlyLayout = "2006-01-02"

func parseDate(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse(dateOnlyLayout, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid date %q: want YYYY-MM-DD or RFC3339", s)
}

// isDateOnly сообщает, что s распознаётся форматом YYYY-MM-DD, а не RFC3339
// с явным временем. Используется, чтобы сдвинуть конец периода `to` на
// начало следующих суток и не отрезать последний день диапазона.
func isDateOnly(s string) bool {
	_, err := time.Parse(dateOnlyLayout, s)
	return err == nil
}

func (h *Handlers) GetOperations(ctx context.Context, _ *mcp.CallToolRequest, in GetOperationsIn) (*mcp.CallToolResult, GetOperationsOut, error) {
	from, err := parseDate(in.From)
	if err != nil {
		return nil, GetOperationsOut{}, fmt.Errorf("from: %w", err)
	}
	to, err := parseDate(in.To)
	if err != nil {
		return nil, GetOperationsOut{}, fmt.Errorf("to: %w", err)
	}
	if isDateOnly(in.To) {
		// Дата без времени — конец периода включительно: "2026-08-06" должно
		// охватывать весь день, а не обрываться в его начале (00:00:00).
		to = to.Add(24 * time.Hour)
	}
	limit := in.Limit
	switch {
	case limit <= 0:
		limit = 100
	case limit > 1000:
		limit = 1000
	}
	// Cursor/Limit — *string/*int32 в протобафе (proto3 optional): значение
	// оборачивается через proto.String/proto.Int32, а не присваивается напрямую.
	req := &investapi.GetOperationsByCursorRequest{
		AccountId: in.AccountID,
		From:      timestamppb.New(from),
		To:        timestamppb.New(to),
		Limit:     proto.Int32(limit),
	}
	if in.Cursor != "" {
		req.Cursor = proto.String(in.Cursor)
	}
	resp, err := h.CL.Operations.GetOperationsByCursor(h.roCtx(ctx), req)
	if err != nil {
		return nil, GetOperationsOut{}, err
	}
	out := GetOperationsOut{Operations: []OperationOut{}, HasNext: resp.GetHasNext(), NextCursor: resp.GetNextCursor()}
	for _, op := range resp.GetItems() {
		out.Operations = append(out.Operations, OperationOut{
			Cursor: op.GetCursor(), Date: op.GetDate().AsTime().Format(time.RFC3339),
			Type: op.GetType().String(), PaymentRUB: tinvest.MoneyToFloat(op.GetPayment()),
		})
	}
	return nil, out, nil
}

type GetBondDetailsIn struct {
	InstrumentID string `json:"instrument_id" jsonschema:"uid облигации"`
}

type CouponOut struct {
	Number        int64   `json:"number"`
	Date          string  `json:"date"`
	PayOneBondRUB float64 `json:"pay_one_bond_rub"`
}

type GetBondDetailsOut struct {
	UID            string      `json:"uid"`
	Ticker         string      `json:"ticker"`
	Name           string      `json:"name"`
	NominalRUB     float64     `json:"nominal_rub"`
	AciRUB         float64     `json:"aci_rub"` // накопленный купонный доход
	MaturityDate   string      `json:"maturity_date"`
	OfferDate      string      `json:"offer_date,omitempty" jsonschema:"дата оферты (call), пусто если нет"`
	CouponsPerYear int32       `json:"coupons_per_year"`
	Amortization   bool        `json:"amortization"`
	FloatingCoupon bool        `json:"floating_coupon"`
	Coupons        []CouponOut `json:"coupons"` // от сегодня до погашения
}

func (h *Handlers) GetBondDetails(ctx context.Context, _ *mcp.CallToolRequest, in GetBondDetailsIn) (*mcp.CallToolResult, GetBondDetailsOut, error) {
	rctx := h.roCtx(ctx)
	resp, err := h.CL.Instruments.BondBy(rctx, &investapi.InstrumentRequest{
		IdType: investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID, Id: in.InstrumentID,
	})
	if err != nil {
		return nil, GetBondDetailsOut{}, err
	}
	b := resp.GetInstrument()
	out := GetBondDetailsOut{
		UID: b.GetUid(), Ticker: b.GetTicker(), Name: b.GetName(),
		NominalRUB: tinvest.MoneyToFloat(b.GetNominal()), AciRUB: tinvest.MoneyToFloat(b.GetAciValue()),
		MaturityDate:   b.GetMaturityDate().AsTime().Format("2006-01-02"),
		CouponsPerYear: b.GetCouponQuantityPerYear(),
		Amortization:   b.GetAmortizationFlag(), FloatingCoupon: b.GetFloatingCouponFlag(),
		Coupons: []CouponOut{},
	}
	// GetCallDate — proto3 optional: nil, если у облигации нет оферты. Не
	// вызывать .AsTime() на нём безусловно (нулевой таймстамп отформатировался
	// бы в 0001-01-01 — вводящее в заблуждение значение вместо пустого поля).
	if b.GetCallDate() != nil {
		out.OfferDate = b.GetCallDate().AsTime().Format("2006-01-02")
	}
	// "От сегодня" — включительно: купон, уже выплаченный сегодня, должен
	// остаться в списке, поэтому From — начало текущих суток UTC, а не
	// текущий момент (time.Now()) внутри дня.
	today := time.Now().UTC().Truncate(24 * time.Hour)
	coupons, err := h.CL.Instruments.GetBondCoupons(rctx, &investapi.GetBondCouponsRequest{
		InstrumentId: in.InstrumentID,
		From:         timestamppb.New(today),
		To:           b.GetMaturityDate(),
	})
	if err != nil {
		return nil, GetBondDetailsOut{}, fmt.Errorf("get bond coupons: %w", err)
	}
	for _, c := range coupons.GetEvents() {
		out.Coupons = append(out.Coupons, CouponOut{
			Number: c.GetCouponNumber(), Date: c.GetCouponDate().AsTime().Format("2006-01-02"),
			PayOneBondRUB: tinvest.MoneyToFloat(c.GetPayOneBond()),
		})
	}
	return nil, out, nil
}

// RegisterRead вешает read-инструменты на MCP-сервер (RO-токен).
func RegisterRead(s *mcp.Server, h *Handlers) {
	mcp.AddTool(s, &mcp.Tool{Name: "list_accounts",
		Description: "Список счетов владельца токена: id, название, тип, статус, уровень доступа."}, h.ListAccounts)
	mcp.AddTool(s, &mcp.Tool{Name: "get_portfolio",
		Description: "Портфель по счёту: позиции с тикерами и названиями, стоимость, доли, агрегация по классам активов."}, h.GetPortfolio)
	mcp.AddTool(s, &mcp.Tool{Name: "get_positions",
		Description: "Остатки по счёту: свободные деньги по валютам и бумаги (balance/blocked, в штуках)."}, h.GetPositions)
	mcp.AddTool(s, &mcp.Tool{Name: "get_last_prices",
		Description: "Последние цены по списку uid инструментов. Для облигаций цена — в процентах номинала, " +
			"НЕ подставлять её в post_limit_order напрямую."}, h.GetLastPrices)
	mcp.AddTool(s, &mcp.Tool{Name: "get_operations",
		Description: "Операции по счёту за период с курсорной пагинацией (has_next/next_cursor)."}, h.GetOperations)
	mcp.AddTool(s, &mcp.Tool{Name: "get_bond_details",
		Description: "Паспорт облигации: номинал, НКД, погашение, амортизация, будущие купоны."}, h.GetBondDetails)
}
