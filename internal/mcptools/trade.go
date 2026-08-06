package mcptools

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func (h *Handlers) tradeCtx(ctx context.Context) context.Context {
	return tinvest.WithToken(ctx, h.Cfg.TradeToken())
}

// guardAccount — обязательная первая проверка каждого торгового хендлера:
// торговать можно ТОЛЬКО со счётом, заданным оператором в
// ALLOWED_TRADE_ACCOUNT_ID, а не с тем, что прислала модель в аргументах
// вызова. Проверка выполняется до любого обращения к кэшу, API брокера или
// риск-движку — заявка/запрос на чужой счёт не должны оставить след в виде
// сетевого вызова или израсходованного дневного лимита.
func (h *Handlers) guardAccount(accountID string) error {
	if accountID == "" || accountID != h.Cfg.AllowedTradeAccountID {
		return fmt.Errorf("%w: %q", risk.ErrAccountForbidden, accountID)
	}
	return nil
}

// isDefinitiveRejection отличает ОКОНЧАТЕЛЬНЫЙ отказ брокера (заявка точно
// не создана — бронь дневных лимитов можно и нужно освободить) от
// неоднозначного исхода (таймаут/недоступность/внутренняя ошибка — заявка
// могла в действительности дойти до брокера, и бронь обязана остаться:
// повторная отправка с тем же idempotency_key при недо-освобождённой броне
// безопаснее повторного расходования лимита на заявку, которая уже была
// выставлена один раз).
//
// status.Code возвращает codes.Unknown для НЕ-gRPC ошибок (в том числе для
// nil, что здесь недостижимо, т.к. вызывается только при err != nil) — это
// тоже неоднозначный случай и корректно попадает в default (бронь остаётся).
func isDefinitiveRejection(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.FailedPrecondition, codes.PermissionDenied,
		codes.NotFound, codes.AlreadyExists, codes.OutOfRange, codes.Unauthenticated:
		return true
	}
	return false
}

func directionEnum(direction string) investapi.OrderDirection {
	if direction == "sell" {
		return investapi.OrderDirection_ORDER_DIRECTION_SELL
	}
	return investapi.OrderDirection_ORDER_DIRECTION_BUY
}

// buildSnapshot собирает risk.Snapshot ИСКЛЮЧИТЕЛЬНО через RO-токен: снапшот
// нужен только для проверки лимитов и права торговать не даёт.
//
// PositionLots заполняется из GetPositions().Securities[].Balance (штуки
// брокера ЗА ВЫЧЕТОМ заблокированных под открытые sell-заявки), а НЕ из
// Quantity в GetPortfolio — см. risk.Snapshot.PositionLots о том, почему
// использование Quantity открыло бы обход запрета шортов.
func (h *Handlers) buildSnapshot(ctx context.Context, accountID string) (risk.Snapshot, error) {
	snap := risk.Snapshot{PositionValueRUB: map[string]float64{}, PositionLots: map[string]int64{}}

	pf, err := h.CL.Operations.GetPortfolio(h.roCtx(ctx),
		&investapi.PortfolioRequest{AccountId: accountID, Currency: investapi.PortfolioRequest_RUB.Enum()})
	if err != nil {
		return risk.Snapshot{}, fmt.Errorf("get portfolio: %w", err)
	}
	// total_amount_portfolio — авторитетное значение из API; сумма по классам —
	// запасной вариант на случай, если поле не заполнено (нулевое значение).
	// Тот же приоритет, что и в GetPortfolio read-инструменте.
	if v := tinvest.MoneyToFloat(pf.GetTotalAmountPortfolio()); v != 0 {
		snap.TotalRUB = v
	} else {
		for _, m := range []*investapi.MoneyValue{
			pf.GetTotalAmountShares(), pf.GetTotalAmountBonds(), pf.GetTotalAmountEtf(),
			pf.GetTotalAmountCurrencies(), pf.GetTotalAmountFutures(), pf.GetTotalAmountOptions(),
			pf.GetTotalAmountSp(),
		} {
			snap.TotalRUB += tinvest.MoneyToFloat(m)
		}
	}
	for _, p := range pf.GetPositions() {
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		cur := tinvest.MoneyToFloat(p.GetCurrentPrice())
		nkd := tinvest.MoneyToFloat(p.GetCurrentNkd()) // nil-safe: 0 для не-облигаций
		snap.PositionValueRUB[p.GetInstrumentUid()] = qty*cur + qty*nkd
	}

	pos, err := h.CL.Operations.GetPositions(h.roCtx(ctx), &investapi.PositionsRequest{AccountId: accountID})
	if err != nil {
		return risk.Snapshot{}, fmt.Errorf("get positions: %w", err)
	}
	for _, m := range pos.GetMoney() {
		if m.GetCurrency() == "rub" {
			snap.FreeRUB += tinvest.MoneyToFloat(m)
		}
	}
	for _, s := range pos.GetSecurities() {
		inst, ok := h.Cache.Resolve(s.GetInstrumentUid())
		if !ok || inst.Lot <= 0 {
			continue // без известной лотности позицию в лоты не пересчитать — пропускаем, а не гадаем
		}
		snap.PositionLots[s.GetInstrumentUid()] = s.GetBalance() / int64(inst.Lot)
	}
	return snap, nil
}

type PostLimitOrderIn struct {
	AccountID      string  `json:"account_id" jsonschema:"идентификатор счёта, должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
	InstrumentID   string  `json:"instrument_id" jsonschema:"uid или тикер инструмента из whitelist"`
	Lots           int64   `json:"lots" jsonschema:"количество ЛОТОВ (не штук!)"`
	Price          float64 `json:"price" jsonschema:"лимитная цена за 1 инструмент, ₽"`
	Direction      string  `json:"direction" jsonschema:"buy или sell"`
	IdempotencyKey string  `json:"idempotency_key,omitempty" jsonschema:"ключ идемпотентности (до 36 символов); если не задан — будет сгенерирован. При повторной попытке того же намерения (например, после таймаута) передайте тот же ключ, что вернул предыдущий вызов"`
}

type PostLimitOrderOut struct {
	OrderID        string `json:"order_id"`
	IdempotencyKey string `json:"idempotency_key"`
	Status         string `json:"status"`
	Message        string `json:"message,omitempty"`
}

// PostLimitOrder — самый чувствительный путь всего сервера: единственный,
// который оставляет реальный след у брокера. Порядок шагов фиксирован и не
// подлежит реорганизации без пересмотра тестов:
//
//  1. guard счёта;
//  2. вся локальная валидация входа (направление, idempotency_key) — ДО
//     обращения к риск-движку: ошибка валидации после CheckOrder сожгла бы
//     дневной лимит на заявку, которая никогда не будет отправлена;
//  3. резолв инструмента через кэш;
//  4. снапшот счёта (RO-токен);
//  5. риск-движок — атомарно проверяет лимиты и резервирует дневные счётчики;
//  6. аудит запроса ДО отправки брокеру — без следа в аудите торговли не
//     будет: бронь освобождается, а вызов отклоняется;
//  7. отправка брокеру (TRADE-токен);
//  8. на ошибке брокера — аудит (best effort) и решение release/keep брони
//     по типу ошибки; на успехе — аудит ответа и фиксация брони как
//     потраченной.
func (h *Handlers) PostLimitOrder(ctx context.Context, _ *mcp.CallToolRequest, in PostLimitOrderIn) (*mcp.CallToolResult, PostLimitOrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, PostLimitOrderOut{}, err
	}

	if in.Direction != "buy" && in.Direction != "sell" {
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: direction must be \"buy\" or \"sell\", got %q", risk.ErrInvalidOrder, in.Direction)
	}
	key := in.IdempotencyKey
	switch {
	case key == "":
		key = uuid.NewString()
	case len(key) > 36:
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: idempotency_key too long (max 36 chars), got %d", risk.ErrInvalidOrder, len(key))
	}

	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, PostLimitOrderOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	inst, ok := h.Cache.Resolve(in.InstrumentID)
	if !ok {
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: instrument %q not found", risk.ErrInvalidOrder, in.InstrumentID)
	}

	snap, err := h.buildSnapshot(ctx, in.AccountID)
	if err != nil {
		return nil, PostLimitOrderOut{}, fmt.Errorf("build snapshot: %w", err)
	}

	intent := risk.OrderIntent{
		AccountID: in.AccountID, InstrumentID: inst.UID,
		Lots: in.Lots, Price: in.Price, Direction: in.Direction,
	}
	res, err := h.Risk.CheckOrder(intent, inst, snap)
	if err != nil {
		return nil, PostLimitOrderOut{}, err
	}

	req := &investapi.PostOrderRequest{
		AccountId:    in.AccountID,
		InstrumentId: inst.UID,
		Quantity:     in.Lots, // ЛОТЫ, не штуки — так же, как и на входе инструмента
		Price:        tinvest.FloatToQuotation(in.Price),
		Direction:    directionEnum(in.Direction),
		OrderType:    investapi.OrderType_ORDER_TYPE_LIMIT,
		OrderId:      key,
	}

	// Аудит запроса ДО отправки брокеру: без следа в аудите — не торгуем.
	// Раз заявка ещё НЕ отправлена, бронь безопасно освобождается целиком.
	if logErr := h.Risk.Audit().Log("order_post", req); logErr != nil {
		_ = res.Release()
		return nil, PostLimitOrderOut{}, fmt.Errorf("audit unavailable, order refused: %w", logErr)
	}

	resp, err := h.CL.Orders.PostOrder(h.tradeCtx(ctx), req)
	if err != nil {
		// Аудит ошибки — best effort (ошибку игнорируем): к этому моменту
		// заявка уже могла уйти брокеру, откатывать нечего, а отказ
		// аудит-лога здесь не должен подменять настоящую причину отказа.
		_ = h.Risk.Audit().Log("order_error", map[string]any{
			"idempotency_key": key, "account_id": in.AccountID,
			"instrument_id": inst.UID, "error": err.Error(),
		})
		if isDefinitiveRejection(err) {
			_ = res.Release()
		} // иначе (неоднозначный исход) бронь сознательно остаётся занятой
		return nil, PostLimitOrderOut{}, fmt.Errorf(
			"post order failed (idempotency_key=%s is safe to retry with the same key): %w", key, err)
	}

	_ = h.Risk.Audit().Log("order_response", resp) // best effort: заявка уже выставлена, откатывать нечего
	h.Risk.AuditPosted(intent, res.Sum)

	return nil, PostLimitOrderOut{
		OrderID:        resp.GetOrderId(),
		IdempotencyKey: key,
		Status:         resp.GetExecutionReportStatus().String(),
		Message:        resp.GetMessage(),
	}, nil
}

type CancelOrderIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта, должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
	OrderID   string `json:"order_id" jsonschema:"биржевой идентификатор заявки"`
}

type CancelOrderOut struct {
	CancelledAt string `json:"cancelled_at,omitempty"`
}

func (h *Handlers) CancelOrder(ctx context.Context, _ *mcp.CallToolRequest, in CancelOrderIn) (*mcp.CallToolResult, CancelOrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, CancelOrderOut{}, err
	}
	// Fail-closed: тот же принцип, что и для order_post — без следа в
	// аудите отмену не выполняем.
	if logErr := h.Risk.Audit().Log("order_cancel", in); logErr != nil {
		return nil, CancelOrderOut{}, fmt.Errorf("audit unavailable, cancel refused: %w", logErr)
	}
	resp, err := h.CL.Orders.CancelOrder(h.tradeCtx(ctx), &investapi.CancelOrderRequest{AccountId: in.AccountID, OrderId: in.OrderID})
	if err != nil {
		return nil, CancelOrderOut{}, err
	}
	out := CancelOrderOut{}
	if t := resp.GetTime(); t != nil {
		out.CancelledAt = t.AsTime().Format(time.RFC3339)
	}
	return nil, out, nil
}

type OrderOut struct {
	OrderID       string  `json:"order_id"`
	InstrumentUID string  `json:"instrument_uid"`
	Ticker        string  `json:"ticker,omitempty"`
	Direction     string  `json:"direction"`
	Status        string  `json:"status"`
	LotsRequested int64   `json:"lots_requested"`
	LotsExecuted  int64   `json:"lots_executed"`
	InitialPrice  float64 `json:"initial_price"`
}

// mapOrderState — общее представление одной заявки для get_orders и
// get_order_state.
func (h *Handlers) mapOrderState(o *investapi.OrderState) OrderOut {
	out := OrderOut{
		OrderID: o.GetOrderId(), InstrumentUID: o.GetInstrumentUid(),
		Direction: o.GetDirection().String(), Status: o.GetExecutionReportStatus().String(),
		LotsRequested: o.GetLotsRequested(), LotsExecuted: o.GetLotsExecuted(),
		InitialPrice: tinvest.MoneyToFloat(o.GetInitialSecurityPrice()),
	}
	if inst, ok := h.Cache.Resolve(o.GetInstrumentUid()); ok {
		out.Ticker = inst.Ticker
	}
	return out
}

type GetOrdersIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта, должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
}

type GetOrdersOut struct {
	Orders []OrderOut `json:"orders"`
}

func (h *Handlers) GetOrders(ctx context.Context, _ *mcp.CallToolRequest, in GetOrdersIn) (*mcp.CallToolResult, GetOrdersOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, GetOrdersOut{}, err
	}
	_ = h.Cache.Ensure(ctx) // best effort: деградация без кэша — заявки без тикеров
	resp, err := h.CL.Orders.GetOrders(h.tradeCtx(ctx), &investapi.GetOrdersRequest{AccountId: in.AccountID})
	if err != nil {
		return nil, GetOrdersOut{}, err
	}
	out := GetOrdersOut{Orders: []OrderOut{}}
	for _, o := range resp.GetOrders() {
		out.Orders = append(out.Orders, h.mapOrderState(o))
	}
	return nil, out, nil
}

type GetOrderStateIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта, должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
	OrderID   string `json:"order_id" jsonschema:"биржевой идентификатор заявки"`
}

func (h *Handlers) GetOrderState(ctx context.Context, _ *mcp.CallToolRequest, in GetOrderStateIn) (*mcp.CallToolResult, OrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, OrderOut{}, err
	}
	_ = h.Cache.Ensure(ctx) // best effort
	resp, err := h.CL.Orders.GetOrderState(h.tradeCtx(ctx), &investapi.GetOrderStateRequest{AccountId: in.AccountID, OrderId: in.OrderID})
	if err != nil {
		return nil, OrderOut{}, err
	}
	return nil, h.mapOrderState(resp), nil
}

// RegisterTrade вешает торговые инструменты на MCP-сервер. Заявки и их
// статусы идут через TRADE-токен, снапшот для риск-проверки — через RO
// (см. buildSnapshot). Ограничение по счёту и все риск-лимиты — на стороне
// сервера и не могут быть обойдены со стороны модели/промпта.
func RegisterTrade(s *mcp.Server, h *Handlers) {
	mcp.AddTool(s, &mcp.Tool{Name: "post_limit_order",
		Description: "Выставить ЛИМИТНУЮ заявку. lots — количество ЛОТОВ (не штук). " +
			"Риск-лимиты (сумма заявки, дневные лимиты числа заявок и оборота, доля позиции в портфеле, запрет шортов) " +
			"проверяются на сервере и не могут быть обойдены моделью. idempotency_key возвращается в ответе; " +
			"при повторной попытке того же намерения (например, после таймаута или сетевой ошибки) " +
			"переиспользуйте тот же ключ, чтобы не задвоить заявку."}, h.PostLimitOrder)
	mcp.AddTool(s, &mcp.Tool{Name: "cancel_order",
		Description: "Отменить активную заявку по счёту и её идентификатору."}, h.CancelOrder)
	mcp.AddTool(s, &mcp.Tool{Name: "get_orders",
		Description: "Список активных заявок по счёту."}, h.GetOrders)
	mcp.AddTool(s, &mcp.Tool{Name: "get_order_state",
		Description: "Статус одной заявки по счёту и идентификатору."}, h.GetOrderState)
}
