package mcptools

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func (h *Handlers) roCtx(ctx context.Context) context.Context {
	return tinvest.WithToken(ctx, h.Cfg.ReadToken())
}

// portfolioTotalRUB вычисляет общую стоимость портфеля в рублях с трёхуровневым
// фолбэком (общий для GetPortfolio и buildSnapshot, включая «Смарт-счёт»).
func portfolioTotalRUB(pf *investapi.PortfolioResponse, positionsSum float64) float64 {
	var hasUnpricedRUBCash bool
	for _, p := range pf.GetPositions() {
		if isRUBCashPosition(p) && tinvest.MoneyToFloat(p.GetCurrentPrice()) == 0 && tinvest.QuotationToFloat(p.GetQuantity()) > 0 {
			hasUnpricedRUBCash = true
			break
		}
	}
	if v := tinvest.MoneyToFloat(pf.GetTotalAmountPortfolio()); v != 0 {
		if hasUnpricedRUBCash && positionsSum > v {
			return positionsSum
		}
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

func isRUBOrEmpty(cur string) bool {
	return cur == "" || strings.EqualFold(cur, "rub")
}

func isRUBCashPosition(p *investapi.PortfolioPosition) bool {
	if p == nil || !strings.EqualFold(p.GetInstrumentType(), "currency") {
		return false
	}
	if strings.EqualFold(p.GetCurrentPrice().GetCurrency(), "rub") {
		return true
	}
	t := strings.ToUpper(strings.TrimSpace(p.GetTicker()))
	f := strings.ToUpper(strings.TrimSpace(p.GetFigi()))
	return t == "RUB000UTSTOM" || f == "RUB000UTSTOM" || p.GetInstrumentUid() == "a92e2e25-a698-45cc-a781-167cf465257c"
}

// resolveInstrument ищет инструмент в кэше, а при промахе по UID делает точечный
// GetInstrumentBy (актуально для смарт-контрактов ЦФА debt_dfa, не входящих в bulk-списки).
func (h *Handlers) resolveInstrument(ctx context.Context, idOrTicker string) (instruments.Instrument, bool) {
	idOrTicker = strings.TrimSpace(idOrTicker)
	if idOrTicker == "" {
		return instruments.Instrument{}, false
	}
	if inst, ok := h.Cache.Resolve(idOrTicker); ok {
		return inst, true
	}
	if h.Cache.IsAmbiguousTicker(idOrTicker) || h.CL == nil || h.CL.Instruments == nil {
		return instruments.Instrument{}, false
	}
	resp, err := h.CL.Instruments.GetInstrumentBy(h.roCtx(ctx), &investapi.InstrumentRequest{
		IdType: investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID,
		Id:     idOrTicker,
	})
	if err != nil || resp == nil || resp.GetInstrument() == nil {
		return instruments.Instrument{}, false
	}
	in := resp.GetInstrument()
	if in.GetUid() == "" {
		return instruments.Instrument{}, false
	}
	cur := in.GetCurrency()
	tp := in.GetInstrumentType()
	if cur == "" && (strings.EqualFold(in.GetClassCode(), "DFA") || strings.Contains(strings.ToLower(tp), "dfa")) {
		cur = "rub"
	}
	lot := in.GetLot()
	if lot <= 0 {
		lot = 1
	}
	step := tinvest.QuotationToFloat(in.GetMinPriceIncrement())
	if step <= 0 && strings.Contains(strings.ToLower(tp), "dfa") {
		step = 0.01
	}
	inst := instruments.Instrument{
		UID:               in.GetUid(),
		FIGI:              in.GetFigi(),
		Ticker:            in.GetTicker(),
		ClassCode:         in.GetClassCode(),
		Name:              in.GetName(),
		Currency:          cur,
		Type:              tp,
		Lot:               lot,
		MinPriceIncrement: step,
	}
	h.Cache.Upsert(inst)
	return inst, true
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
	out := ListAccountsOut{Accounts: []AccountOut{}}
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
	Currency     string  `json:"currency,omitempty"`
	Lot          int32   `json:"lot,omitempty"`
	Quantity     float64 `json:"quantity"`
	AvgPrice     float64 `json:"avg_price"`
	CurrentPrice float64 `json:"current_price"`
	Value        float64 `json:"value,omitempty"`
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
		curCurrency := p.GetCurrentPrice().GetCurrency()
		if isRUBCashPosition(p) && cur == 0 {
			cur = 1.0
			curCurrency = "rub"
		}
		nkd := tinvest.MoneyToFloat(p.GetCurrentNkd())
		nkdCurrency := p.GetCurrentNkd().GetCurrency()
		if nkd != 0 && curCurrency != "" && nkdCurrency != "" && !strings.EqualFold(curCurrency, nkdCurrency) {
			nkd = 0 // не смешиваем несовпадающие валюты цены и НКД
		}
		val := qty*cur + qty*nkd
		pos := PositionOut{
			UID: p.GetInstrumentUid(), Type: p.GetInstrumentType(),
			Currency:     curCurrency,
			Quantity:     qty,
			AvgPrice:     tinvest.MoneyToFloat(p.GetAveragePositionPrice()),
			CurrentPrice: cur,
			Value:        val,
		}
		if pos.Ticker == "" && p.GetTicker() != "" {
			pos.Ticker = p.GetTicker()
		}
		if inst, ok := h.resolveInstrument(ctx, p.GetInstrumentUid()); ok {
			pos.Ticker, pos.Name, pos.Lot = inst.Ticker, inst.Name, inst.Lot
			if pos.Currency == "" {
				pos.Currency = inst.Currency
			}
		}
		// В ValueRUB и рублёвую сумму позиций включаем только рублёвые бумаги,
		// чтобы позиции в USD/CNY на мультивалютных счетах не искажали итог.
		if isRUBOrEmpty(pos.Currency) {
			pos.ValueRUB = val
			positionsSum += val
		}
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
	Lot     int32  `json:"lot,omitempty"`
	Balance int64  `json:"balance"`
	Blocked int64  `json:"blocked"`
}

type FuturePositionOut struct {
	UID            string `json:"uid"`
	Ticker         string `json:"ticker,omitempty"`
	Name           string `json:"name,omitempty"`
	ExpirationDate string `json:"expiration_date,omitempty"`
	Balance        int64  `json:"balance"`
	Blocked        int64  `json:"blocked"`
}

type GetPositionsOut struct {
	Money                   map[string]float64    `json:"money"` // валюта → остаток
	BlockedMoney            map[string]float64    `json:"blocked_money,omitempty"`
	LimitsLoadingInProgress bool                  `json:"limits_loading_in_progress,omitempty"`
	Securities              []SecurityPositionOut `json:"securities"`
	Futures                 []FuturePositionOut   `json:"futures,omitempty"`
}

func (h *Handlers) GetPositions(ctx context.Context, _ *mcp.CallToolRequest, in GetPositionsIn) (*mcp.CallToolResult, GetPositionsOut, error) {
	resp, err := h.CL.Operations.GetPositions(h.roCtx(ctx), &investapi.PositionsRequest{AccountId: in.AccountID})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return h.getPositionsFromPortfolioFallback(ctx, in.AccountID)
		}
		return nil, GetPositionsOut{}, err
	}
	_ = h.Cache.Ensure(ctx)
	out := GetPositionsOut{
		Money:                   map[string]float64{},
		LimitsLoadingInProgress: resp.GetLimitsLoadingInProgress(),
		Securities:              []SecurityPositionOut{},
	}
	for _, m := range resp.GetMoney() {
		out.Money[m.GetCurrency()] += tinvest.MoneyToFloat(m)
	}
	if len(resp.GetBlocked()) > 0 {
		out.BlockedMoney = map[string]float64{}
		for _, m := range resp.GetBlocked() {
			out.BlockedMoney[m.GetCurrency()] += tinvest.MoneyToFloat(m)
		}
	}
	for _, s := range resp.GetSecurities() {
		sec := SecurityPositionOut{UID: s.GetInstrumentUid(), Balance: s.GetBalance(), Blocked: s.GetBlocked()}
		if inst, ok := h.resolveInstrument(ctx, s.GetInstrumentUid()); ok {
			sec.Ticker, sec.Name, sec.Lot = inst.Ticker, inst.Name, inst.Lot
		}
		out.Securities = append(out.Securities, sec)
	}
	for _, fp := range resp.GetFutures() {
		fut := FuturePositionOut{UID: fp.GetInstrumentUid(), Balance: fp.GetBalance(), Blocked: fp.GetBlocked()}
		if inst, ok := h.resolveInstrument(ctx, fp.GetInstrumentUid()); ok {
			fut.Ticker, fut.Name, fut.ExpirationDate = inst.Ticker, inst.Name, inst.ExpirationDate
		}
		out.Futures = append(out.Futures, fut)
	}
	return nil, out, nil
}

// getPositionsFromPortfolioFallback синтезирует остатки денег и бумаг для «Цифрового счёта»
// (AccountType=7, ЦФА), где метод Operations.GetPositions в T-Invest API возвращает NotFound (50004).
func (h *Handlers) getPositionsFromPortfolioFallback(ctx context.Context, accountID string) (*mcp.CallToolResult, GetPositionsOut, error) {
	pf, err := h.CL.Operations.GetPortfolio(h.roCtx(ctx), &investapi.PortfolioRequest{
		AccountId: accountID,
		Currency:  investapi.PortfolioRequest_RUB.Enum(),
	})
	if err != nil {
		return nil, GetPositionsOut{}, err
	}
	_ = h.Cache.Ensure(ctx)
	out := GetPositionsOut{
		Money:      map[string]float64{},
		Securities: []SecurityPositionOut{},
	}
	var blockedRUB float64
	if ords, oerr := h.CL.Orders.GetOrders(h.roCtx(ctx), &investapi.GetOrdersRequest{AccountId: accountID}); oerr == nil && ords != nil {
		feeRate := h.Cfg.DFACommissionBps / 10_000.0
		for _, o := range ords.GetOrders() {
			if o.GetDirection() != investapi.OrderDirection_ORDER_DIRECTION_BUY {
				continue
			}
			switch o.GetExecutionReportStatus() {
			case investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_FILL,
				investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_REJECTED,
				investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_CANCELLED:
				continue
			}
			rem := o.GetLotsRequested() - o.GetLotsExecuted()
			if rem <= 0 {
				continue
			}
			secP := tinvest.MoneyToFloat(o.GetInitialSecurityPrice())
			if secP > 0 {
				blockedRUB += float64(rem) * secP * (1.0 + feeRate)
			}
		}
	}
	for _, p := range pf.GetPositions() {
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		if isRUBCashPosition(p) {
			free := qty - blockedRUB
			if free < 0 {
				free = 0
			}
			out.Money["rub"] += math.Round(free*100) / 100
			if blockedRUB > 0 {
				if out.BlockedMoney == nil {
					out.BlockedMoney = map[string]float64{}
				}
				out.BlockedMoney["rub"] = math.Round(blockedRUB*100) / 100
			}
			continue
		}
		if strings.EqualFold(p.GetInstrumentType(), "currency") {
			continue
		}
		blocked := int64(math.Round(tinvest.QuotationToFloat(p.GetBlockedLots())))
		tot := int64(math.Round(qty))
		bal := tot - blocked
		if bal < 0 {
			bal = 0
		}
		sec := SecurityPositionOut{
			UID:     p.GetInstrumentUid(),
			Ticker:  p.GetTicker(),
			Balance: bal,
			Blocked: blocked,
			Lot:     1,
		}
		if inst, ok := h.resolveInstrument(ctx, p.GetInstrumentUid()); ok {
			sec.Ticker, sec.Name, sec.Lot = inst.Ticker, inst.Name, inst.Lot
		}
		out.Securities = append(out.Securities, sec)
	}
	return nil, out, nil
}

type GetLastPricesIn struct {
	InstrumentIDs []string `json:"instrument_ids" jsonschema:"список uid или тикеров инструментов"`
}

type LastPriceOut struct {
	UID                  string  `json:"uid"`
	Ticker               string  `json:"ticker,omitempty"`
	Price                float64 `json:"price"`
	PriceRUB             float64 `json:"price_rub,omitempty" jsonschema:"цена за 1 бумагу в рублях (для рублёвых облигаций уже пересчитана из % номинала)"`
	Currency             string  `json:"currency,omitempty"`
	Lot                  int32   `json:"lot,omitempty"`
	MinPriceIncrement    float64 `json:"min_price_increment,omitempty"`
	MinPriceIncrementRUB float64 `json:"min_price_increment_rub,omitempty"`
	Type                 string  `json:"type,omitempty" jsonschema:"тип инструмента; для bond поле price — в % номинала, а price_rub — в рублях"`
}

type GetLastPricesOut struct {
	Prices []LastPriceOut `json:"prices"`
}

func (h *Handlers) GetLastPrices(ctx context.Context, _ *mcp.CallToolRequest, in GetLastPricesIn) (*mcp.CallToolResult, GetLastPricesOut, error) {
	_ = h.Cache.Ensure(ctx)
	ids := make([]string, 0, len(in.InstrumentIDs))
	for _, raw := range in.InstrumentIDs {
		if inst, ok := h.Cache.Resolve(raw); ok {
			ids = append(ids, inst.UID)
		} else {
			ids = append(ids, raw)
		}
	}
	resp, err := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: ids})
	if err != nil {
		return nil, GetLastPricesOut{}, err
	}
	out := GetLastPricesOut{Prices: []LastPriceOut{}}
	for _, p := range resp.GetLastPrices() {
		lp := LastPriceOut{UID: p.GetInstrumentUid(), Price: tinvest.QuotationToFloat(p.GetPrice())}
		if inst, ok := h.Cache.Resolve(p.GetInstrumentUid()); ok {
			lp.Ticker = inst.Ticker
			lp.Type = inst.Type
			lp.Currency = inst.Currency
			lp.Lot = inst.Lot
			lp.MinPriceIncrement = inst.MinPriceIncrement
			lp.MinPriceIncrementRUB = minStepRUB(inst, true)
			lp.PriceRUB = toRubPrice(lp.Price, inst, true)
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
	ID                 string  `json:"id,omitempty"`
	Cursor             string  `json:"cursor"`
	Date               string  `json:"date"`
	Type               string  `json:"type"`
	State              string  `json:"state,omitempty"`
	InstrumentUID      string  `json:"instrument_uid,omitempty"`
	Ticker             string  `json:"ticker,omitempty"`
	Name               string  `json:"name,omitempty"`
	Description        string  `json:"description,omitempty"`
	Quantity           int64   `json:"quantity,omitempty"`
	Price              float64 `json:"price,omitempty"`
	PriceCurrency      string  `json:"price_currency,omitempty"`
	Commission         float64 `json:"commission,omitempty"`
	CommissionCurrency string  `json:"commission_currency,omitempty"`
	Payment            float64 `json:"payment"`
	Currency           string  `json:"currency,omitempty"`
	PaymentRUB         float64 `json:"payment_rub,omitempty"`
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
	if from.After(to) {
		return nil, GetOperationsOut{}, fmt.Errorf("from (%s) must not be after to (%s)", in.From, in.To)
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
	_ = h.Cache.Ensure(ctx)
	out := GetOperationsOut{Operations: []OperationOut{}, HasNext: resp.GetHasNext(), NextCursor: resp.GetNextCursor()}
	for _, op := range resp.GetItems() {
		pay := tinvest.MoneyToFloat(op.GetPayment())
		cur := op.GetPayment().GetCurrency()
		item := OperationOut{
			ID:                 op.GetId(),
			Cursor:             op.GetCursor(),
			Type:               op.GetType().String(),
			InstrumentUID:      op.GetInstrumentUid(),
			Name:               op.GetName(),
			Description:        op.GetDescription(),
			Quantity:           op.GetQuantity(),
			Price:              tinvest.MoneyToFloat(op.GetPrice()),
			PriceCurrency:      op.GetPrice().GetCurrency(),
			Commission:         tinvest.MoneyToFloat(op.GetCommission()),
			CommissionCurrency: op.GetCommission().GetCurrency(),
			Payment:            pay,
			Currency:           cur,
		}
		if op.GetDate() != nil {
			item.Date = op.GetDate().AsTime().Format(time.RFC3339)
		}
		if op.GetState() != investapi.OperationState_OPERATION_STATE_UNSPECIFIED {
			item.State = op.GetState().String()
		}
		if isRUBOrEmpty(cur) {
			item.PaymentRUB = pay
		}
		if inst, ok := h.Cache.Resolve(op.GetInstrumentUid()); ok {
			item.Ticker = inst.Ticker
			if item.Name == "" {
				item.Name = inst.Name
			}
		}
		out.Operations = append(out.Operations, item)
	}
	return nil, out, nil
}

type GetBondDetailsIn struct {
	InstrumentID string `json:"instrument_id" jsonschema:"uid или тикер облигации"`
}

type CouponOut struct {
	Number        int64   `json:"number"`
	Date          string  `json:"date"`
	PayOneBond    float64 `json:"pay_one_bond"`
	Currency      string  `json:"currency,omitempty"`
	PayOneBondRUB float64 `json:"pay_one_bond_rub,omitempty"`
}

type GetBondDetailsOut struct {
	UID             string      `json:"uid"`
	Ticker          string      `json:"ticker"`
	Name            string      `json:"name"`
	Currency        string      `json:"currency,omitempty"`
	Nominal         float64     `json:"nominal"`
	NominalCurrency string      `json:"nominal_currency,omitempty"`
	NominalRUB      float64     `json:"nominal_rub,omitempty"`
	Aci             float64     `json:"aci"` // накопленный купонный доход
	AciCurrency     string      `json:"aci_currency,omitempty"`
	AciRUB          float64     `json:"aci_rub,omitempty"`
	MaturityDate    string      `json:"maturity_date,omitempty"`
	OfferDate       string      `json:"offer_date,omitempty" jsonschema:"дата оферты (call), пусто если нет"`
	CouponsPerYear  int32       `json:"coupons_per_year"`
	Amortization    bool        `json:"amortization"`
	FloatingCoupon  bool        `json:"floating_coupon"`
	Coupons         []CouponOut `json:"coupons"` // от сегодня до погашения
}

func (h *Handlers) GetBondDetails(ctx context.Context, _ *mcp.CallToolRequest, in GetBondDetailsIn) (*mcp.CallToolResult, GetBondDetailsOut, error) {
	_ = h.Cache.Ensure(ctx)
	uid := in.InstrumentID
	if inst, ok := h.Cache.Resolve(in.InstrumentID); ok {
		uid = inst.UID
	}
	rctx := h.roCtx(ctx)
	resp, err := h.CL.Instruments.BondBy(rctx, &investapi.InstrumentRequest{
		IdType: investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID, Id: uid,
	})
	if err != nil {
		return nil, GetBondDetailsOut{}, err
	}
	b := resp.GetInstrument()
	if b == nil {
		return nil, GetBondDetailsOut{}, fmt.Errorf("bond %q not found", in.InstrumentID)
	}
	nom := tinvest.MoneyToFloat(b.GetNominal())
	nomCur := b.GetNominal().GetCurrency()
	aci := tinvest.MoneyToFloat(b.GetAciValue())
	aciCur := b.GetAciValue().GetCurrency()
	out := GetBondDetailsOut{
		UID: b.GetUid(), Ticker: b.GetTicker(), Name: b.GetName(),
		Currency:        b.GetCurrency(),
		Nominal:         nom,
		NominalCurrency: nomCur,
		Aci:             aci,
		AciCurrency:     aciCur,
		CouponsPerYear:  b.GetCouponQuantityPerYear(),
		Amortization:    b.GetAmortizationFlag(), FloatingCoupon: b.GetFloatingCouponFlag(),
		Coupons: []CouponOut{},
	}
	if isRUBOrEmpty(nomCur) {
		out.NominalRUB = nom
	}
	if isRUBOrEmpty(aciCur) {
		out.AciRUB = aci
	}
	if b.GetMaturityDate() != nil {
		out.MaturityDate = b.GetMaturityDate().AsTime().Format("2006-01-02")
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
	// У вечных (MaturityDate == nil) и уже погашенных (MaturityDate < today)
	// облигаций будущих купонов нет — запрос GetBondCoupons с пустой или
	// инвертированной правой границей упал бы на стороне API.
	if b.GetMaturityDate() != nil && !b.GetMaturityDate().AsTime().Before(today) {
		coupons, err := h.CL.Instruments.GetBondCoupons(rctx, &investapi.GetBondCouponsRequest{
			InstrumentId: uid,
			From:         timestamppb.New(today),
			To:           b.GetMaturityDate(),
		})
		if err != nil {
			return nil, GetBondDetailsOut{}, fmt.Errorf("get bond coupons: %w", err)
		}
		for _, c := range coupons.GetEvents() {
			pay := tinvest.MoneyToFloat(c.GetPayOneBond())
			cur := c.GetPayOneBond().GetCurrency()
			cpn := CouponOut{
				Number:     c.GetCouponNumber(),
				PayOneBond: pay,
				Currency:   cur,
			}
			if c.GetCouponDate() != nil {
				cpn.Date = c.GetCouponDate().AsTime().Format("2006-01-02")
			}
			if isRUBOrEmpty(cur) {
				cpn.PayOneBondRUB = pay
			}
			out.Coupons = append(out.Coupons, cpn)
		}
	}
	return nil, out, nil
}

type SearchInstrumentsIn struct {
	Query           string `json:"query,omitempty" jsonschema:"тикер, uid, figi или подстрока названия (без учёта регистра)"`
	Type            string `json:"type,omitempty" jsonschema:"фильтр по типу: share, bond, etf, currency, debt_dfa, future"`
	WhitelistedOnly bool   `json:"whitelisted_only,omitempty" jsonschema:"вернуть только инструменты из INSTRUMENT_WHITELIST"`
	Limit           int    `json:"limit,omitempty" jsonschema:"максимум результатов (по умолчанию 20, максимум 100)"`
}

type InstrumentInfoOut struct {
	UID                  string  `json:"uid"`
	FIGI                 string  `json:"figi,omitempty"`
	Ticker               string  `json:"ticker"`
	ClassCode            string  `json:"class_code,omitempty"`
	Name                 string  `json:"name"`
	Type                 string  `json:"type"`
	Currency             string  `json:"currency"`
	Lot                  int32   `json:"lot"`
	MinPriceIncrement    float64 `json:"min_price_increment"`
	MinPriceIncrementRUB float64 `json:"min_price_increment_rub,omitempty"`
	Nominal              float64 `json:"nominal,omitempty"`
	NominalCurrency      string  `json:"nominal_currency,omitempty"`
	AciValue             float64 `json:"aci_value,omitempty"`
	Whitelisted          bool    `json:"whitelisted"`
}

type SearchInstrumentsOut struct {
	Instruments []InstrumentInfoOut `json:"instruments"`
}

func (h *Handlers) isTradableWhitelisted(inst instruments.Instrument) bool {
	if h.Cfg.InWhitelist(inst.UID) {
		return true
	}
	return h.Cfg.InWhitelist(inst.Ticker) && !h.Cache.IsAmbiguousTicker(inst.Ticker)
}

func (h *Handlers) SearchInstruments(ctx context.Context, _ *mcp.CallToolRequest, in SearchInstrumentsIn) (*mcp.CallToolResult, SearchInstrumentsOut, error) {
	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, SearchInstrumentsOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	var filter func(instruments.Instrument) bool
	if in.WhitelistedOnly {
		filter = h.isTradableWhitelisted
	}
	found := h.Cache.Search(in.Query, in.Type, filter, in.Limit)
	out := SearchInstrumentsOut{Instruments: make([]InstrumentInfoOut, 0, len(found))}
	for _, inst := range found {
		out.Instruments = append(out.Instruments, InstrumentInfoOut{
			UID:                  inst.UID,
			FIGI:                 inst.FIGI,
			Ticker:               inst.Ticker,
			ClassCode:            inst.ClassCode,
			Name:                 inst.Name,
			Type:                 inst.Type,
			Currency:             inst.Currency,
			Lot:                  inst.Lot,
			MinPriceIncrement:    inst.MinPriceIncrement,
			MinPriceIncrementRUB: minStepRUB(inst, true),
			Nominal:              inst.Nominal,
			NominalCurrency:      inst.NominalCurrency,
			AciValue:             inst.AciValue,
			Whitelisted:          h.isTradableWhitelisted(inst),
		})
	}
	return nil, out, nil
}

type GetOrderBookIn struct {
	InstrumentID string `json:"instrument_id" jsonschema:"uid или тикер инструмента"`
	Depth        int32  `json:"depth,omitempty" jsonschema:"глубина стакана (округляется к 1, 10, 20, 30, 40 или 50; по умолчанию 10)"`
}

type OrderBookLevelOut struct {
	Price    float64 `json:"price"`
	PriceRUB float64 `json:"price_rub,omitempty"`
	Lots     int64   `json:"lots"`
}

type GetOrderBookOut struct {
	UID                  string              `json:"uid"`
	Ticker               string              `json:"ticker,omitempty"`
	Type                 string              `json:"type,omitempty"`
	Currency             string              `json:"currency,omitempty"`
	Lot                  int32               `json:"lot,omitempty"`
	MinPriceIncrement    float64             `json:"min_price_increment,omitempty"`
	MinPriceIncrementRUB float64             `json:"min_price_increment_rub,omitempty"`
	Depth                int32               `json:"depth"`
	LastPrice            float64             `json:"last_price,omitempty"`
	LastPriceRUB         float64             `json:"last_price_rub,omitempty"`
	LimitUp              float64             `json:"limit_up,omitempty"`
	LimitUpRUB           float64             `json:"limit_up_rub,omitempty"`
	LimitDown            float64             `json:"limit_down,omitempty"`
	LimitDownRUB         float64             `json:"limit_down_rub,omitempty"`
	Bids                 []OrderBookLevelOut `json:"bids"`
	Asks                 []OrderBookLevelOut `json:"asks"`
}

func snapOrderBookDepth(d int32) int32 {
	switch {
	case d <= 0:
		return 10
	case d == 1:
		return 1
	case d <= 10:
		return 10
	case d <= 20:
		return 20
	case d <= 30:
		return 30
	case d <= 40:
		return 40
	default:
		return 50
	}
}

func toRubPrice(rawPrice float64, inst instruments.Instrument, resolved bool) float64 {
	if !resolved || rawPrice == 0 {
		return 0
	}
	if inst.Type == "bond" {
		if inst.Nominal > 0 && isRUBOrEmpty(inst.NominalCurrency) && isRUBOrEmpty(inst.Currency) {
			return math.Round((rawPrice/100.0)*inst.Nominal*1e6) / 1e6
		}
		return 0
	}
	if inst.Type == "future" {
		if ptVal := inst.PointValueRUB(); ptVal > 0 && isRUBOrEmpty(inst.Currency) {
			return math.Round(rawPrice*ptVal*1e6) / 1e6
		}
		return 0
	}
	if isRUBOrEmpty(inst.Currency) {
		return rawPrice
	}
	return 0
}

func minStepRUB(inst instruments.Instrument, resolved bool) float64 {
	if !resolved || inst.MinPriceIncrement <= 0 {
		return 0
	}
	if inst.Type == "bond" {
		if inst.Nominal > 0 && isRUBOrEmpty(inst.NominalCurrency) && isRUBOrEmpty(inst.Currency) {
			return math.Round((inst.MinPriceIncrement/100.0)*inst.Nominal*1e9) / 1e9
		}
		return 0
	}
	if inst.Type == "future" {
		if inst.MinPriceIncrementAmount > 0 && isRUBOrEmpty(inst.Currency) {
			return inst.MinPriceIncrementAmount
		}
		return 0
	}
	if isRUBOrEmpty(inst.Currency) {
		return inst.MinPriceIncrement
	}
	return 0
}

func (h *Handlers) GetOrderBook(ctx context.Context, _ *mcp.CallToolRequest, in GetOrderBookIn) (*mcp.CallToolResult, GetOrderBookOut, error) {
	_ = h.Cache.Ensure(ctx)
	uid := in.InstrumentID
	inst, resolved := h.Cache.Resolve(in.InstrumentID)
	if resolved {
		uid = inst.UID
	}
	depth := snapOrderBookDepth(in.Depth)
	resp, err := h.CL.MarketData.GetOrderBook(h.roCtx(ctx), &investapi.GetOrderBookRequest{
		InstrumentId: proto.String(uid),
		Depth:        depth,
	})
	if err != nil {
		return nil, GetOrderBookOut{}, err
	}
	if !resolved && resp.GetInstrumentUid() != "" {
		inst, resolved = h.Cache.Resolve(resp.GetInstrumentUid())
	}
	outUID := resp.GetInstrumentUid()
	if outUID == "" {
		outUID = uid
	}
	lastPrice := tinvest.QuotationToFloat(resp.GetLastPrice())
	limUp := tinvest.QuotationToFloat(resp.GetLimitUp())
	limDown := tinvest.QuotationToFloat(resp.GetLimitDown())
	out := GetOrderBookOut{
		UID:          outUID,
		Depth:        resp.GetDepth(),
		LastPrice:    lastPrice,
		LastPriceRUB: toRubPrice(lastPrice, inst, resolved),
		LimitUp:      limUp,
		LimitUpRUB:   toRubPrice(limUp, inst, resolved),
		LimitDown:    limDown,
		LimitDownRUB: toRubPrice(limDown, inst, resolved),
		Bids:         make([]OrderBookLevelOut, 0, len(resp.GetBids())),
		Asks:         make([]OrderBookLevelOut, 0, len(resp.GetAsks())),
	}
	if resolved {
		out.Ticker = inst.Ticker
		out.Type = inst.Type
		out.Currency = inst.Currency
		out.Lot = inst.Lot
		out.MinPriceIncrement = inst.MinPriceIncrement
		out.MinPriceIncrementRUB = minStepRUB(inst, true)
	}
	for _, b := range resp.GetBids() {
		p := tinvest.QuotationToFloat(b.GetPrice())
		out.Bids = append(out.Bids, OrderBookLevelOut{
			Price: p, PriceRUB: toRubPrice(p, inst, resolved), Lots: b.GetQuantity(),
		})
	}
	for _, a := range resp.GetAsks() {
		p := tinvest.QuotationToFloat(a.GetPrice())
		out.Asks = append(out.Asks, OrderBookLevelOut{
			Price: p, PriceRUB: toRubPrice(p, inst, resolved), Lots: a.GetQuantity(),
		})
	}
	return nil, out, nil
}

type TradingStatusOut struct {
	Mode                      string   `json:"mode"` // disabled | paper | live
	Sandbox                   bool     `json:"sandbox"`
	TradingAllowed            bool     `json:"trading_allowed"`
	Reason                    string   `json:"reason,omitempty"`
	AllowedAccountID           string   `json:"allowed_account_id,omitempty"`
	CashParkingUID             string   `json:"cash_parking_uid,omitempty"`
	AllowHedgedFutures         bool     `json:"allow_hedged_futures"`
	HedgedFuturesMarginReserve float64  `json:"hedged_futures_margin_reserve,omitempty"`
	HedgedFuturesCashCushion   float64  `json:"hedged_futures_cash_cushion,omitempty"`
	DividendParkingUID         string   `json:"dividend_parking_uid,omitempty"`
	DividendMaxSlots           int      `json:"dividend_max_slots,omitempty"`
	Whitelist                  []string `json:"whitelist"`
	MaxOrderRUB               float64  `json:"max_order_rub"`
	MaxPositionShare          float64  `json:"max_position_share"`
	MaxOrdersPerDay           int      `json:"max_orders_per_day"`
	MaxTurnoverPerDayRUB      float64  `json:"max_turnover_per_day_rub"`
	CommissionBps             float64  `json:"commission_bps"`
	OrdersUsedToday           int      `json:"orders_used_today"`
	OrdersRemainingToday      int      `json:"orders_remaining_today"`
	TurnoverUsedTodayRUB      float64  `json:"turnover_used_today_rub"`
	TurnoverRemainingTodayRUB float64  `json:"turnover_remaining_today_rub"`
	AllowedDFAAccountID       string   `json:"allowed_dfa_account_id,omitempty"`
	DFATradingAllowed         bool     `json:"dfa_trading_allowed,omitempty"`
	DFAOrdersRemainingToday   int      `json:"dfa_orders_remaining_today,omitempty"`
	DFATurnoverRemainingRUB   float64  `json:"dfa_turnover_remaining_today_rub,omitempty"`
}

func (h *Handlers) GetTradingStatus(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, TradingStatusOut, error) {
	allowed, reason := h.Cfg.TradingAllowed()
	wl := make([]string, 0, len(h.Cfg.Whitelist))
	for k := range h.Cfg.Whitelist {
		wl = append(wl, k)
	}
	sort.Strings(wl)

	ordersUsed, turnoverUsed := h.Risk.TodayUsage()
	ordersRem := h.Cfg.MaxOrdersPerDay - ordersUsed
	if ordersRem < 0 {
		ordersRem = 0
	}
	turnoverRem := h.Cfg.MaxTurnoverPerDay - turnoverUsed
	if turnoverRem < 0 {
		turnoverRem = 0
	}

	dfaAllowed, _ := h.Cfg.DFATradingAllowed()
	dfaOrdersUsed, dfaTurnoverUsed := h.Risk.DFATodayUsage()
	dfaOrdersRem := h.Cfg.DFAMaxOrdersPerDay - dfaOrdersUsed
	if dfaOrdersRem < 0 {
		dfaOrdersRem = 0
	}
	dfaTurnoverRem := h.Cfg.DFAMaxTurnoverPerDay - dfaTurnoverUsed
	if dfaTurnoverRem < 0 {
		dfaTurnoverRem = 0
	}

	return nil, TradingStatusOut{
		Mode:                      h.Cfg.Mode(),
		Sandbox:                   h.Cfg.Sandbox,
		TradingAllowed:            allowed,
		Reason:                    reason,
		AllowedAccountID:           h.Cfg.AllowedTradeAccountID,
		CashParkingUID:             h.Cfg.CashParkingUID,
		AllowHedgedFutures:         h.Cfg.AllowHedgedFutures,
		HedgedFuturesMarginReserve: h.Cfg.HedgedFuturesMarginReserve,
		HedgedFuturesCashCushion:   h.Cfg.HedgedFuturesCashCushion,
		DividendParkingUID:         h.Cfg.DividendParkingUID,
		DividendMaxSlots:           h.Cfg.DividendMaxSlots,
		Whitelist:                  wl,
		MaxOrderRUB:               h.Cfg.MaxOrderRUB,
		MaxPositionShare:          h.Cfg.MaxPositionShare,
		MaxOrdersPerDay:           h.Cfg.MaxOrdersPerDay,
		MaxTurnoverPerDayRUB:      h.Cfg.MaxTurnoverPerDay,
		CommissionBps:             h.Cfg.CommissionBps,
		OrdersUsedToday:           ordersUsed,
		OrdersRemainingToday:      ordersRem,
		TurnoverUsedTodayRUB:      turnoverUsed,
		TurnoverRemainingTodayRUB: turnoverRem,
		AllowedDFAAccountID:       h.Cfg.AllowedDFAAccountID,
		DFATradingAllowed:         dfaAllowed,
		DFAOrdersRemainingToday:   dfaOrdersRem,
		DFATurnoverRemainingRUB:   dfaTurnoverRem,
	}, nil
}

// RegisterRead вешает read-инструменты на MCP-сервер (RO-токен).
func RegisterRead(s *mcp.Server, h *Handlers) {
	roAnn := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(s, &mcp.Tool{Name: "list_accounts", Annotations: roAnn,
		Description: "Список счетов владельца токена: id, название, тип, статус, уровень доступа."}, h.ListAccounts)
	mcp.AddTool(s, &mcp.Tool{Name: "get_portfolio", Annotations: roAnn,
		Description: "Портфель по счёту: позиции с тикерами и названиями, стоимость, доли, агрегация по классам активов."}, h.GetPortfolio)
	mcp.AddTool(s, &mcp.Tool{Name: "get_positions", Annotations: roAnn,
		Description: "Остатки по счёту: свободные и заблокированные деньги по валютам и бумаги (balance/blocked в штуках, лотность)."}, h.GetPositions)
	mcp.AddTool(s, &mcp.Tool{Name: "get_last_prices", Annotations: roAnn,
		Description: "Последние цены по списку uid или тикеров инструментов. Для облигаций поле price — в % номинала, а price_rub — уже пересчитанная цена в рублях."}, h.GetLastPrices)
	mcp.AddTool(s, &mcp.Tool{Name: "get_order_book", Annotations: roAnn,
		Description: "Биржевой стакан (bids/asks в лотах, спред, лимиты цен) по uid или тикеру инструмента."}, h.GetOrderBook)
	mcp.AddTool(s, &mcp.Tool{Name: "get_operations", Annotations: roAnn,
		Description: "Операции по счёту за период с курсорной пагинацией (тикер, валюта, сумма, количество, комиссия)."}, h.GetOperations)
	mcp.AddTool(s, &mcp.Tool{Name: "get_bond_details", Annotations: roAnn,
		Description: "Паспорт облигации по uid или тикеру: номинал, валюта, НКД, погашение, оферта, амортизация, будущие купоны."}, h.GetBondDetails)
	mcp.AddTool(s, &mcp.Tool{Name: "search_instruments", Annotations: roAnn,
		Description: "Поиск инструментов в кэше справочника по тикеру, uid, figi или названию: возвращает uid, лотность, шаг цены, валюту и признак whitelist."}, h.SearchInstruments)
	mcp.AddTool(s, &mcp.Tool{Name: "get_trading_status", Annotations: roAnn,
		Description: "Текущий режим торговли (disabled/paper/live), статус kill switch, разрешённый счёт, whitelist, риск-лимиты и остаток дневного бюджета."}, h.GetTradingStatus)
	mcp.AddTool(s, &mcp.Tool{Name: "get_candles", Annotations: roAnn,
		Description: "Исторические свечи (1m, 5m, 15m, 1h, 1d; от 20 до 300 свечей) по uid или тикеру инструмента плюс рассчитанные индикаторы (сессионный VWAP с 00:00 МСК, EMA9/21/50, RSI14, ATR14, ATR%, VolumeRatio)."}, h.GetCandles)
	mcp.AddTool(s, &mcp.Tool{Name: "get_market_status", Annotations: roAnn,
		Description: "Статус торгов каждого инструмента (NORMAL_TRADING, доступность API и лимитных заявок), фаза сессии Мосбиржи (Europe/Moscow), окна входа/EOD и минуты до закрытия основной и вечерней сессий."}, h.GetMarketStatus)
	mcp.AddTool(s, &mcp.Tool{Name: "scan_intraday_signals", Annotations: roAnn,
		Description: "Полный интрадей-скан whitelist и текущих позиций/ордеров на ALLOWED_TRADE_ACCOUNT_ID: сигналы управления риском (STOP_LOSS, TAKE_PROFIT, TIME_STOP_EOD, TIME_STOP, STALE_ORDER), кандидаты BUY_CANDIDATE и детальные метрики 5m/15m + стакана по каждому тикеру."}, h.ScanIntradaySignals)
	mcp.AddTool(s, &mcp.Tool{Name: "scan_dfa_signals", Annotations: roAnn,
		Description: "Полный скан «Цифрового счёта» (ALLOWED_DFA_ACCOUNT_ID, смарт-контракты ЦФА Атомайз): текущие позиции и ближайшие погашения, расчёт встроенного НКД (Fair Dirty Price) и чистой доходности Net YTM (после 0.20% комиссии), контроль лимитов эмитента (<=25%) и корзины BBB+ (<=20%), сигналы DFA_SNIPE_BUY, DFA_PASSIVE_BUY, DFA_STALE_ORDER и DFA_DISTRESS_ALERT."}, h.ScanDFASignals)
	mcp.AddTool(s, &mcp.Tool{Name: "get_futures_margin", Annotations: roAnn,
		Description: "Живое гарантийное обеспечение (ГО покупки/продажи), шаг цены, номинал, дата экспирации и автоподбор ближайшего ликвидного мини-фьючерса MXI (MM*) и вечного IMOEXF на срочном рынке FORTS."}, h.GetFuturesMargin)
	mcp.AddTool(s, &mcp.Tool{Name: "scan_dividend_signals", Annotations: roAnn,
		Description: "Zero-lookahead скан теневого журнала дивидендных событий MOEX (C4 Post / C4 Pre / P5 Post): проверка ADV20 >= 50 млн ₽, дивдоходности 5–15%, статуса торгов, живого ГО MXI и расчёт целых лотов акций и контрактов MXI без выставления заявок."}, h.ScanDividendSignals)
	localAnn := &mcp.ToolAnnotations{ReadOnlyHint: false}
	mcp.AddTool(s, &mcp.Tool{Name: "record_dividend_event", Annotations: localAnn,
		Description: "Запись/обновление версионированного дивидендного события (рекомендация СД, утверждение, изменение, отмена ГОСА) в локальный теневой журнал с авторасчётом дат T+1 и RO-сверкой против GetDividends брокера. Заявок на биржу не отправляет."}, h.RecordDividendEvent)
	mcp.AddTool(s, &mcp.Tool{Name: "sync_broker_dividends", Annotations: localAnn,
		Description: "Синхронизация и RO-сверка официального календаря дивидендов T-Invest GetDividends по акциям из INSTRUMENT_WHITELIST с локальным журналом dividend_journal.json (добавляет новые выплаты, фиксирует отмены и BrokerMismatch, не перетирая исходную дату объявления). Заявок на биржу не отправляет."}, h.SyncBrokerDividends)
	mcp.AddTool(s, &mcp.Tool{Name: "dividend_paper_step", Annotations: localAnn,
		Description: "Просмотр или дневной шаг параллельных виртуальных бумажных портфелей (P5_POST_50K, P5_POST_300K, C4_POST_300K, C4_PRE_300K, C4_POST_600K, BENCH_SBFR/LQDT/TMON@) по рыночным ценам с проверкой баланса до копейки. Заявок на биржу не отправляет."}, h.DividendPaperStep)
}
