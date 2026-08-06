package mcptools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// tradeDepsWithEnv строит Handlers с настоящим risk.Engine поверх временных
// файлов (счётчики/аудит) — риск-цепочка в этих тестах не подменяется, а
// исполняется по-настоящему, ровно как в бою. overrides позволяет
// переопределить отдельные переменные окружения (например, MAX_ORDERS_PER_DAY)
// для тестов, которым нужен более тесный лимит.
func tradeDepsWithEnv(t *testing.T, f *tinvesttest.Fake, overrides map[string]string) (*Handlers, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"MCP_SECRET":               strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":         "ro",
		"TINVEST_TOKEN_TRADE":      "trade",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": "acc-exp",
		"INSTRUMENT_WHITELIST":     "uid-sber",
		"KILL_SWITCH_FILE":         filepath.Join(dir, "ks"),
		"MAX_ORDER_RUB":            "10000",
		"MAX_POSITION_SHARE":       "0.9",
		"MAX_ORDERS_PER_DAY":       "10",
		"MAX_TURNOVER_PER_DAY":     "50000",
	}
	for k, v := range overrides {
		m[k] = v
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	audit, err := risk.OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	counters, err := risk.NewCounterStore(filepath.Join(dir, "counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	cache := instruments.New(filepath.Join(dir, "i.json"), 24*time.Hour,
		func(context.Context) ([]instruments.Instrument, error) {
			return []instruments.Instrument{
				{UID: "uid-sber", Ticker: "SBER", Name: "Сбербанк", Lot: 10, Currency: "rub", Type: "share"},
			}, nil
		})
	h := &Handlers{Cfg: cfg, CL: tinvest.NewClients(conn), Cache: cache,
		Risk: risk.NewEngine(cfg, counters, audit)}
	return h, cfg
}

func tradeDeps(t *testing.T, f *tinvesttest.Fake) (*Handlers, *config.Config) {
	t.Helper()
	return tradeDepsWithEnv(t, f, nil)
}

// tradeFake — общий каркас фейка брокера для торговых тестов: портфель на
// 100000 ₽, позиция 200 шт. (20 лотов) SBER, 50000 ₽ свободных рублей.
// PostOrderFunc по умолчанию эхом возвращает переданный OrderId
// (idempotency_key) как биржевой order_id и статус NEW — тесты, которым
// нужно смоделировать отказ брокера, подменяют f.PostOrderFunc сами.
func tradeFake(t *testing.T) *tinvesttest.Fake {
	t.Helper()
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio:  money("rub", 100000),
				TotalAmountShares:     money("rub", 50000),
				TotalAmountCurrencies: money("rub", 50000),
				Positions: []*investapi.PortfolioPosition{{
					InstrumentUid:  "uid-sber",
					InstrumentType: "share",
					Quantity:       tinvest.FloatToQuotation(200),
					CurrentPrice:   money("rub", 250),
				}},
			}, nil
		},
		GetPositionsFunc: func(_ context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money:      []*investapi.MoneyValue{money("rub", 50000)},
				Securities: []*investapi.PositionsSecurities{{InstrumentUid: "uid-sber", Balance: 200}},
			}, nil
		},
	}
	f.PostOrderFunc = func(_ context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		return &investapi.PostOrderResponse{
			OrderId:               r.GetOrderId(),
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
		}, nil
	}
	return f
}

func buyIn(overrides ...func(*PostLimitOrderIn)) PostLimitOrderIn {
	in := PostLimitOrderIn{AccountID: "acc-exp", InstrumentID: "uid-sber", Lots: 2, Price: 250, Direction: "buy"}
	for _, o := range overrides {
		o(&in)
	}
	return in
}

func TestPostOrderHappyPath(t *testing.T) {
	f := tradeFake(t)
	var captured *investapi.PostOrderRequest
	inner := f.PostOrderFunc
	f.PostOrderFunc = func(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		captured = r
		return inner(ctx, r)
	}
	h, _ := tradeDeps(t, f)

	key := strings.Repeat("a", 36)
	_, out, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.IdempotencyKey = key }))
	if err != nil {
		t.Fatalf("must pass: %v", err)
	}

	if captured == nil {
		t.Fatal("PostOrder was not called")
	}
	if captured.GetQuantity() != 2 {
		t.Errorf("quantity (lots): got %d, want 2", captured.GetQuantity())
	}
	if captured.GetOrderId() != key {
		t.Errorf("order id (idempotency key): got %q, want %q", captured.GetOrderId(), key)
	}
	if captured.GetOrderType() != investapi.OrderType_ORDER_TYPE_LIMIT {
		t.Errorf("order type: got %v, want LIMIT", captured.GetOrderType())
	}
	if captured.GetAccountId() != "acc-exp" {
		t.Errorf("account id: got %q", captured.GetAccountId())
	}
	if got := tinvest.QuotationToFloat(captured.GetPrice()); got != 250 {
		t.Errorf("price roundtrip: got %v, want 250", got)
	}

	if out.OrderID != key || out.IdempotencyKey != key {
		t.Errorf("out ids: %+v", out)
	}
	if out.Status != "EXECUTION_REPORT_STATUS_NEW" {
		t.Errorf("status: %q", out.Status)
	}
	if f.Auth() != "Bearer trade" {
		t.Errorf("auth of last call: %q", f.Auth())
	}
}

func TestPostOrderGeneratesKey(t *testing.T) {
	f := tradeFake(t)
	h, _ := tradeDeps(t, f)

	_, out, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err != nil {
		t.Fatalf("must pass: %v", err)
	}
	if len(out.IdempotencyKey) != 36 {
		t.Errorf("want generated 36-char uuid, got %q (len %d)", out.IdempotencyKey, len(out.IdempotencyKey))
	}
}

func TestPostOrderWrongAccountNoAPICall(t *testing.T) {
	f := tradeFake(t)
	h, _ := tradeDeps(t, f)

	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.AccountID = "acc-main" }))
	if !errors.Is(err, risk.ErrAccountForbidden) {
		t.Fatalf("want ErrAccountForbidden, got %v", err)
	}
	if n := f.CallCount("PostOrder") + f.CallCount("GetPortfolio") + f.CallCount("GetPositions"); n != 0 {
		t.Errorf("wrong account must not touch API, got %d calls", n)
	}
}

func TestPostOrderRiskRejectNoAPICall(t *testing.T) {
	f := tradeFake(t)
	h, _ := tradeDeps(t, f)

	// 10 лотов * 10 шт/лот * 250 ₽ = 25000 ₽ > MAX_ORDER_RUB (10000 ₽).
	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.Lots = 10 }))
	if !errors.Is(err, risk.ErrOrderTooBig) {
		t.Fatalf("want ErrOrderTooBig, got %v", err)
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("risk-rejected order must not reach PostOrder, got %d calls", f.CallCount("PostOrder"))
	}
}

func TestKillSwitchBlocksTrade(t *testing.T) {
	f := tradeFake(t)
	h, cfg := tradeDeps(t, f)
	if err := os.WriteFile(cfg.KillSwitchFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err == nil || !strings.Contains(err.Error(), "kill switch") {
		t.Fatalf("want error mentioning kill switch, got %v", err)
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("kill switch must block before PostOrder, got %d calls", f.CallCount("PostOrder"))
	}
}

// Определённый (не сетевой/не таймаут) отказ брокера обязан освободить
// бронь дневного лимита: со свободным единственным слотом (MAX_ORDERS_PER_DAY=1)
// вторая, валидная, заявка обязана пройти риск-проверку и дойти до PostOrder.
func TestPostOrderDefinitiveRejectionReleases(t *testing.T) {
	f := tradeFake(t)
	calls := 0
	succeed := f.PostOrderFunc
	f.PostOrderFunc = func(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		calls++
		if calls == 1 {
			return nil, status.Error(codes.InvalidArgument, "bad price")
		}
		return succeed(ctx, r)
	}
	h, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err == nil {
		t.Fatal("expected definitive rejection error")
	}

	_, out, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err != nil {
		t.Fatalf("second order must pass risk (slot released by definitive rejection): %v", err)
	}
	if out.OrderID == "" {
		t.Errorf("expected a real order id from the second, successful call: %+v", out)
	}
	if f.CallCount("PostOrder") != 2 {
		t.Errorf("want 2 PostOrder calls, got %d", f.CallCount("PostOrder"))
	}
}

// Неоднозначный отказ (таймаут/недоступность) НЕ освобождает бронь: заявка
// могла в реальности дойти до брокера. С MAX_ORDERS_PER_DAY=1 вторая заявка
// обязана упереться в ErrTooManyOrders, а не пройти риск-проверку заново.
func TestPostOrderAmbiguousKeepsReservation(t *testing.T) {
	f := tradeFake(t)
	f.PostOrderFunc = func(context.Context, *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		return nil, status.Error(codes.Unavailable, "broker unreachable")
	}
	h, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err == nil {
		t.Fatal("expected ambiguous-failure error")
	}
	if !strings.Contains(err.Error(), "idempotency") {
		t.Errorf("error must mention the idempotency key is safe to retry with, got: %v", err)
	}

	_, _, err = h.PostLimitOrder(context.Background(), nil, buyIn())
	if !errors.Is(err, risk.ErrTooManyOrders) {
		t.Fatalf("want ErrTooManyOrders (reservation must have been kept), got %v", err)
	}
	if f.CallCount("PostOrder") != 1 {
		t.Errorf("second call must be rejected by risk before reaching PostOrder again, got %d calls", f.CallCount("PostOrder"))
	}
}

// Невалидное направление отклоняется ДО обращения к риск-движку: ничего не
// резервируется, поэтому со свободным единственным слотом следующая,
// валидная, заявка обязана пройти.
func TestPostOrderInvalidDirectionBeforeReserve(t *testing.T) {
	f := tradeFake(t)
	h, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.Direction = "hold" }))
	if !errors.Is(err, risk.ErrInvalidOrder) {
		t.Fatalf("want ErrInvalidOrder, got %v", err)
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("invalid direction must never reach PostOrder, got %d calls", f.CallCount("PostOrder"))
	}

	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err != nil {
		t.Fatalf("valid order must pass — nothing was reserved by the invalid attempt: %v", err)
	}
}

func TestCancelGetOrdersGuard(t *testing.T) {
	f := tradeFake(t)
	f.CancelOrderFunc = func(context.Context, *investapi.CancelOrderRequest) (*investapi.CancelOrderResponse, error) {
		return &investapi.CancelOrderResponse{Time: timestamppb.New(time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC))}, nil
	}
	f.GetOrdersFunc = func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
		return &investapi.GetOrdersResponse{Orders: []*investapi.OrderState{{
			OrderId: "ord-1", InstrumentUid: "uid-sber",
			Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
			LotsRequested:         2, LotsExecuted: 1,
			InitialSecurityPrice: money("rub", 250),
		}}}, nil
	}
	f.GetOrderStateFunc = func(context.Context, *investapi.GetOrderStateRequest) (*investapi.OrderState, error) {
		return &investapi.OrderState{
			OrderId: "ord-1", InstrumentUid: "uid-sber",
			Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
			LotsRequested:         2, LotsExecuted: 1,
			InitialSecurityPrice: money("rub", 250),
		}, nil
	}
	h, _ := tradeDeps(t, f)

	// Guard: чужой account_id — отказ до любого вызова API.
	if _, _, err := h.CancelOrder(context.Background(), nil, CancelOrderIn{AccountID: "acc-main", OrderID: "x"}); !errors.Is(err, risk.ErrAccountForbidden) {
		t.Errorf("cancel_order: want ErrAccountForbidden, got %v", err)
	}
	if _, _, err := h.GetOrders(context.Background(), nil, GetOrdersIn{AccountID: "acc-main"}); !errors.Is(err, risk.ErrAccountForbidden) {
		t.Errorf("get_orders: want ErrAccountForbidden, got %v", err)
	}
	if _, _, err := h.GetOrderState(context.Background(), nil, GetOrderStateIn{AccountID: "acc-main", OrderID: "x"}); !errors.Is(err, risk.ErrAccountForbidden) {
		t.Errorf("get_order_state: want ErrAccountForbidden, got %v", err)
	}
	if n := f.CallCount("CancelOrder") + f.CallCount("GetOrders") + f.CallCount("GetOrderState"); n != 0 {
		t.Fatalf("wrong-account calls must not reach API, got %d calls", n)
	}

	// Happy paths, correct account.
	_, ordersOut, err := h.GetOrders(context.Background(), nil, GetOrdersIn{AccountID: "acc-exp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ordersOut.Orders) != 1 {
		t.Fatalf("orders: %+v", ordersOut.Orders)
	}
	o := ordersOut.Orders[0]
	if o.OrderID != "ord-1" || o.InstrumentUID != "uid-sber" || o.Ticker != "SBER" {
		t.Errorf("mapped order ids: %+v", o)
	}
	if o.Direction != "ORDER_DIRECTION_BUY" || o.Status != "EXECUTION_REPORT_STATUS_NEW" {
		t.Errorf("mapped order enums: %+v", o)
	}
	if o.LotsRequested != 2 || o.LotsExecuted != 1 || o.InitialPrice != 250 {
		t.Errorf("mapped order quantities: %+v", o)
	}

	_, state, err := h.GetOrderState(context.Background(), nil, GetOrderStateIn{AccountID: "acc-exp", OrderID: "ord-1"})
	if err != nil {
		t.Fatal(err)
	}
	if state.OrderID != "ord-1" || state.Ticker != "SBER" || state.Status != "EXECUTION_REPORT_STATUS_NEW" {
		t.Errorf("get_order_state mapping: %+v", state)
	}

	_, cancelOut, err := h.CancelOrder(context.Background(), nil, CancelOrderIn{AccountID: "acc-exp", OrderID: "ord-1"})
	if err != nil {
		t.Fatal(err)
	}
	if cancelOut.CancelledAt != "2026-08-06T12:00:00Z" {
		t.Errorf("cancelled_at: %q", cancelOut.CancelledAt)
	}
	if f.Auth() != "Bearer trade" {
		t.Errorf("auth of last call: %q", f.Auth())
	}
}
