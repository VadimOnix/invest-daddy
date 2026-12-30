package mcptools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// tradeDepsWithEnv строит Handlers с настоящим risk.Engine поверх временных
// файлов (счётчики/аудит) — риск-цепочка в этих тестах не подменяется, а
// исполняется по-настоящему, ровно как в бою. overrides позволяет
// переопределить отдельные переменные окружения (например, MAX_ORDERS_PER_DAY)
// для тестов, которым нужен более тесный лимит. Возвращает и *risk.CounterStore
// напрямую — Engine не отдаёт его наружу, а некоторым тестам нужно
// интроспектировать дневные счётчики, а не только наблюдаемое поведение.
func tradeDepsWithEnv(t *testing.T, f *tinvesttest.Fake, overrides map[string]string) (*Handlers, *config.Config, *risk.CounterStore) {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"MCP_SECRET":               strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":         "ro",
		"TINVEST_TOKEN_TRADE":      "trade",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": "acc-exp",
		"INSTRUMENT_WHITELIST":     "uid-sber,uid-ofz",
		"KILL_SWITCH_FILE":         filepath.Join(dir, "ks"),
		"CACHE_DIR":                dir,
		"AUDIT_LOG_FILE":           filepath.Join(dir, "audit.jsonl"),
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
				{UID: "uid-ofz", Ticker: "SU26238", Name: "ОФЗ", Lot: 1, Currency: "rub", Type: "bond"},
			}, nil
		})
	h := &Handlers{Cfg: cfg, CL: tinvest.NewClients(conn), Cache: cache,
		Risk: risk.NewEngine(cfg, counters, audit)}
	return h, cfg, counters
}

func tradeDeps(t *testing.T, f *tinvesttest.Fake) (*Handlers, *config.Config, *risk.CounterStore) {
	t.Helper()
	return tradeDepsWithEnv(t, f, nil)
}

// today — та же схема даты (UTC, "2006-01-02"), что и risk.Engine.today();
// нужна тестам, которые интроспектируют CounterStore напрямую.
func today() string { return time.Now().UTC().Format("2006-01-02") }

// tradeFake — общий каркас фейка брокера для торговых тестов: портфель на
// 100000 ₽, позиция 200 шт. (20 лотов) SBER, 50000 ₽ свободных рублей.
// PostOrderFunc по умолчанию эхом возвращает переданный OrderId
// (idempotency_key) как биржевой order_id, статус NEW, LotsRequested из
// запроса и заведомо непроверяемый (лотность фейку неизвестна) total_order_amount
// — тесты, которым нужно смоделировать отказ брокера, подменяют
// f.PostOrderFunc сами.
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
		GetOrdersFunc: func(_ context.Context, r *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		BondByFunc: func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
			return &investapi.BondResponse{Instrument: &investapi.Bond{
				Uid:      r.GetId(),
				Ticker:   "SU26238",
				Lot:      1,
				Currency: "rub",
				Nominal:  money("rub", 1000),
				AciValue: money("rub", 0),
			}}, nil
		},
	}
	f.PostOrderFunc = func(_ context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		return &investapi.PostOrderResponse{
			OrderId:               r.GetOrderId(),
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
			LotsRequested:         r.GetQuantity(),
			LotsExecuted:          0, // NEW ещё ничего не исполнила
			// Округление лотности фейку не важно — тест проверяет только
			// проброс поля через MoneyToFloat, а не финансовую точность.
			TotalOrderAmount: money("rub", float64(r.GetQuantity())*tinvest.QuotationToFloat(r.GetPrice())),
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

// authCapture захватывает Bearer-токен последнего вызова, обёрнутого
// captureAuth, не полагаясь на общий f.Auth() (который отражает только
// САМЫЙ ПОСЛЕДНИЙ вызов фейка вообще) — нужен, чтобы отдельно проверить
// токен именно на GetPortfolio/GetPositions (RO), пока PostOrder (TRADE)
// вызывается позже в том же сценарии.
type authCapture struct {
	mu    sync.Mutex
	value string
}

func (a *authCapture) capture(ctx context.Context) {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get("authorization"); len(v) > 0 {
			a.mu.Lock()
			a.value = v[0]
			a.mu.Unlock()
		}
	}
}

func (a *authCapture) get() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.value
}

func TestPostOrderHappyPath(t *testing.T) {
	f := tradeFake(t)

	var captured *investapi.PostOrderRequest
	innerPostOrder := f.PostOrderFunc
	f.PostOrderFunc = func(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		captured = r
		return innerPostOrder(ctx, r)
	}

	portfolioAuth, positionsAuth := &authCapture{}, &authCapture{}
	innerPortfolio := f.GetPortfolioFunc
	f.GetPortfolioFunc = func(ctx context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
		portfolioAuth.capture(ctx)
		return innerPortfolio(ctx, r)
	}
	innerPositions := f.GetPositionsFunc
	f.GetPositionsFunc = func(ctx context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
		positionsAuth.capture(ctx)
		return innerPositions(ctx, r)
	}

	h, _, _ := tradeDeps(t, f)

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
	if captured.GetPriceType() != investapi.PriceType_PRICE_TYPE_CURRENCY {
		t.Errorf("price type: got %v, want PRICE_TYPE_CURRENCY (else broker may read price as points/%% of nominal)", captured.GetPriceType())
	}

	if out.OrderID != key || out.IdempotencyKey != key {
		t.Errorf("out ids: %+v", out)
	}
	if out.Status != "EXECUTION_REPORT_STATUS_NEW" {
		t.Errorf("status: %q", out.Status)
	}
	if out.LotsRequested != 2 {
		t.Errorf("lots_requested: got %d, want 2", out.LotsRequested)
	}
	if out.LotsExecuted != 0 {
		t.Errorf("lots_executed: got %d, want 0 (status is NEW)", out.LotsExecuted)
	}
	if out.TotalOrderAmountRUB != 500 { // fake echoes Quantity(2) * Price(250)
		t.Errorf("total_order_amount_rub: got %v, want 500", out.TotalOrderAmountRUB)
	}

	if portfolioAuth.get() != "Bearer ro" {
		t.Errorf("get_portfolio must use the RO token, got %q", portfolioAuth.get())
	}
	if positionsAuth.get() != "Bearer ro" {
		t.Errorf("get_positions must use the RO token, got %q", positionsAuth.get())
	}
	if f.Auth() != "Bearer trade" {
		t.Errorf("auth of last call (PostOrder) must be the TRADE token, got %q", f.Auth())
	}
}

func TestPostOrderGeneratesKey(t *testing.T) {
	f := tradeFake(t)
	h, _, _ := tradeDeps(t, f)

	_, out, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err != nil {
		t.Fatalf("must pass: %v", err)
	}
	if len(out.IdempotencyKey) != 36 {
		t.Errorf("want generated 36-char uuid, got %q (len %d)", out.IdempotencyKey, len(out.IdempotencyKey))
	}
}

func TestPostOrderIdempotencyKeyTooLong(t *testing.T) {
	f := tradeFake(t)
	h, _, _ := tradeDeps(t, f)

	key := strings.Repeat("k", 37) // ровно на 1 символ больше допустимых 36
	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.IdempotencyKey = key }))
	if !errors.Is(err, risk.ErrInvalidOrder) {
		t.Fatalf("want ErrInvalidOrder for a 37-char key, got %v", err)
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("too-long key must be rejected before reaching PostOrder, got %d calls", f.CallCount("PostOrder"))
	}
}

func TestPostOrderWrongAccountNoAPICall(t *testing.T) {
	f := tradeFake(t)
	h, _, _ := tradeDeps(t, f)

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
	h, _, _ := tradeDeps(t, f)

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
	h, cfg, _ := tradeDeps(t, f)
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

// CRITICAL 1 — без явного PriceType брокер трактует цену облигации как
// PRICE_TYPE_POINT (пункты, т.е. % номинала), а не как рубли, которые
// посчитал риск-движок: та же лимитная цена значила бы на бирже совсем
// другую сумму. PostOrderRequest обязан нести PRICE_TYPE_CURRENCY, а
// риск-лимиты обязаны применяться к рублёвой цене независимо от типа
// инструмента.
func TestPostOrderBondCurrencyPriceType(t *testing.T) {
	t.Run("within limit uses PRICE_TYPE_CURRENCY", func(t *testing.T) {
		f := tradeFake(t)
		var captured *investapi.PostOrderRequest
		inner := f.PostOrderFunc
		f.PostOrderFunc = func(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
			captured = r
			return inner(ctx, r)
		}
		h, _, _ := tradeDeps(t, f)

		// 9 лотов (лотность ОФЗ = 1) * 1000 ₽ = 9000 ₽ ≤ MAX_ORDER_RUB (10000 ₽).
		_, _, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
			AccountID: "acc-exp", InstrumentID: "uid-ofz", Lots: 9, Price: 1000, Direction: "buy",
		})
		if err != nil {
			t.Fatalf("bond buy within limits must pass: %v", err)
		}
		if captured == nil {
			t.Fatal("PostOrder was not called")
		}
		if captured.GetPriceType() != investapi.PriceType_PRICE_TYPE_CURRENCY {
			t.Errorf("bond order must set PRICE_TYPE_CURRENCY (else broker reads price as points/%% of nominal), got %v", captured.GetPriceType())
		}
	})

	t.Run("still enforces MAX_ORDER_RUB in rubles", func(t *testing.T) {
		f := tradeFake(t)
		h, _, _ := tradeDeps(t, f)

		// 11 лотов * 1000 ₽ = 11000 ₽ > MAX_ORDER_RUB (10000 ₽) — риск-движок
		// обязан считать сумму в рублях независимо от PriceType на проводе.
		_, _, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
			AccountID: "acc-exp", InstrumentID: "uid-ofz", Lots: 11, Price: 1000, Direction: "buy",
		})
		if !errors.Is(err, risk.ErrOrderTooBig) {
			t.Fatalf("want ErrOrderTooBig (11 * 1 * 1000 = 11000 > 10000), got %v", err)
		}
		if f.CallCount("PostOrder") != 0 {
			t.Errorf("risk-rejected bond order must not reach PostOrder, got %d calls", f.CallCount("PostOrder"))
		}
	})
}

// CRITICAL 2 — два параллельных post_limit_order не должны читать один и
// тот же снапшот позиций: продажа всей позиции (20 лотов из 20 доступных)
// запущенная дважды одновременно обязана дать РОВНО один успех и один
// ErrShortForbidden, а не два успеха (реальный двойной шорт у брокера).
// GetPositionsFunc здесь ЗАВИСИМ от состояния (Balance 200 до PostOrder,
// 0 — после), чтобы сделать гонку наблюдаемой: если бы обе горутины читали
// снапшот ДО того, как первая заявка дошла до брокера, обе увидели бы
// Balance=200 и обе прошли бы проверку шорта.
func TestPostOrderSerializedAcrossConcurrentSells(t *testing.T) {
	f := tradeFake(t)

	var mu sync.Mutex
	posted := false
	f.GetPositionsFunc = func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
		mu.Lock()
		bal := int64(200)
		if posted {
			bal = 0
		}
		mu.Unlock()
		return &investapi.PositionsResponse{
			Money:      []*investapi.MoneyValue{money("rub", 50000)},
			Securities: []*investapi.PositionsSecurities{{InstrumentUid: "uid-sber", Balance: bal}},
		}, nil
	}
	f.PostOrderFunc = func(_ context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		time.Sleep(30 * time.Millisecond) // имитация сетевой задержки брокера
		mu.Lock()
		posted = true
		mu.Unlock()
		return &investapi.PostOrderResponse{
			OrderId:               r.GetOrderId(),
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
		}, nil
	}
	h, _, _ := tradeDeps(t, f)

	// 20 лотов * 10 шт/лот * 40 ₽ = 8000 ₽ ≤ MAX_ORDER_RUB — сумма не мешает
	// продать все 20 доступных лотов позиции.
	sellAll := func() (in PostLimitOrderIn) {
		return PostLimitOrderIn{AccountID: "acc-exp", InstrumentID: "uid-sber", Lots: 20, Price: 40, Direction: "sell"}
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := h.PostLimitOrder(context.Background(), nil, sellAll())
			errs[i] = err
		}(i)
	}
	wg.Wait()

	var successes, shortRejects int
	for _, err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, risk.ErrShortForbidden):
			shortRejects++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if successes != 1 || shortRejects != 1 {
		t.Fatalf("want exactly 1 success and 1 ErrShortForbidden, got %d successes, %d short-rejects (errs=%v)", successes, shortRejects, errs)
	}
	if f.CallCount("PostOrder") != 1 {
		t.Errorf("want exactly 1 PostOrder call (the second must be rejected before reaching the broker), got %d", f.CallCount("PostOrder"))
	}
}

// IMPORTANT 3 — свободные деньги обязаны учитывать Blocked (сумму,
// заблокированную под уже выставленные заявки/расчёты), а не только
// валовый остаток Money.
func TestPostOrderFreeRUBSubtractsBlocked(t *testing.T) {
	f := tradeFake(t)
	f.GetPortfolioFunc = func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
		return &investapi.PortfolioResponse{TotalAmountPortfolio: money("rub", 1000000)}, nil
	}
	f.GetPositionsFunc = func(_ context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
		return &investapi.PositionsResponse{
			Money:   []*investapi.MoneyValue{money("rub", 50000)},
			Blocked: []*investapi.MoneyValue{money("rub", 20000)},
		}, nil
	}
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDER_RUB": "100000"})

	// 16 лотов * 10 шт/лот * 250 ₽ = 40000 ₽ > FreeRUB (50000 - 20000 = 30000 ₽).
	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.Lots = 16 }))
	if !errors.Is(err, risk.ErrInsufficientCash) {
		t.Fatalf("want ErrInsufficientCash (free = money - blocked = 30000 < 40000), got %v", err)
	}
}

// IMPORTANT 4 — повтор с тем же idempotency_key безопасен от дублирования
// РЕАЛЬНОЙ заявки (брокер отклонит дубль AlreadyExists, бронь освободится),
// но КАЖДАЯ попытка расходует свой дневной слот — это осознанный
// fail-closed компромисс, а не баг: сервер не может дёшево отличить
// "намеренный ретрай" от "новая заявка" без обращения к брокеру.
func TestPostOrderSameKeyRetryBurnsSlotButReleasesOnDuplicateRejection(t *testing.T) {
	f := tradeFake(t)
	calls := 0
	succeed := f.PostOrderFunc
	f.PostOrderFunc = func(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		calls++
		if calls == 1 {
			return succeed(ctx, r)
		}
		return nil, status.Error(codes.AlreadyExists, "duplicate order_id")
	}
	h, _, counters := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "2"})

	key := strings.Repeat("b", 36)
	_, out1, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.IdempotencyKey = key }))
	if err != nil {
		t.Fatalf("first call must pass: %v", err)
	}
	if out1.IdempotencyKey != key {
		t.Fatalf("out1: %+v", out1)
	}

	_, _, err = h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.IdempotencyKey = key }))
	if err == nil {
		t.Fatal("expected AlreadyExists rejection on retry with the same key")
	}

	orders, _ := counters.Get(today())
	if orders != 1 {
		t.Errorf("want exactly 1 reserved order after the duplicate-rejected retry released its slot, got %d", orders)
	}
	if f.CallCount("PostOrder") != 2 {
		t.Errorf("want 2 PostOrder calls (both attempts reached the broker), got %d", f.CallCount("PostOrder"))
	}
}

// IMPORTANT 5 + original ambiguous-keeps-reservation coverage — an ambiguous
// PostOrder failure must NOT be returned as a Go error (the SDK drops the
// structured Out on error — see toolForErr in the go-sdk), but as
// (CallToolResult{IsError:true}, Out{...}, nil), so the idempotency_key
// reaches the caller in machine-readable form. The reservation must stay
// held (a second attempt hits ErrTooManyOrders as a real Go error, since
// that's a risk-engine rejection, not a broker-call outcome).
func TestPostOrderAmbiguousKeepsReservation(t *testing.T) {
	f := tradeFake(t)
	f.PostOrderFunc = func(context.Context, *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		return nil, status.Error(codes.Unavailable, "broker unreachable")
	}
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

	key := strings.Repeat("c", 36)
	result, out, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.IdempotencyKey = key }))
	if err != nil {
		t.Fatalf("ambiguous failure must NOT be a Go error (the SDK would drop the structured Out on error), got: %v", err)
	}
	if result == nil || !result.IsError {
		t.Fatalf("want a CallToolResult with IsError=true, got %+v", result)
	}
	if out.IdempotencyKey != key {
		t.Errorf("out must carry the idempotency key for a safe retry, got %+v", out)
	}
	if out.Status != "UNKNOWN" {
		t.Errorf("status: got %q, want UNKNOWN", out.Status)
	}
	if !strings.Contains(out.Message, "idempotency_key") {
		t.Errorf("message should mention idempotency_key, got %q", out.Message)
	}

	_, _, err = h.PostLimitOrder(context.Background(), nil, buyIn())
	if !errors.Is(err, risk.ErrTooManyOrders) {
		t.Fatalf("want ErrTooManyOrders (reservation must have been kept), got %v", err)
	}
	if f.CallCount("PostOrder") != 1 {
		t.Errorf("second call must be rejected by risk before reaching PostOrder again, got %d calls", f.CallCount("PostOrder"))
	}
}

// Invalid direction is rejected before risk reserves anything, so with
// MAX_ORDERS_PER_DAY=1 a subsequent valid order must still pass.
func TestPostOrderInvalidDirectionBeforeReserve(t *testing.T) {
	f := tradeFake(t)
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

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
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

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

// IMPORTANT 7 — ResourceExhausted (429) on PostOrder means the gateway
// rejected the call before the broker's matching engine ever saw it (and
// PostOrder is deliberately excluded from transport-level retries — see
// internal/tinvest/client.go — so this is guaranteed to be the only
// attempt): treat it as definitive, same as TestPostOrderDefinitiveRejectionReleases.
func TestPostOrderResourceExhaustedReleases(t *testing.T) {
	f := tradeFake(t)
	calls := 0
	succeed := f.PostOrderFunc
	f.PostOrderFunc = func(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		calls++
		if calls == 1 {
			return nil, status.Error(codes.ResourceExhausted, "rate limited at gateway")
		}
		return succeed(ctx, r)
	}
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err == nil {
		t.Fatal("expected a ResourceExhausted rejection error")
	}
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err != nil {
		t.Fatalf("second order must pass (slot released), got %v", err)
	}
	if f.CallCount("PostOrder") != 2 {
		t.Errorf("want 2 PostOrder calls, got %d", f.CallCount("PostOrder"))
	}
}

func TestIsDefinitiveRejection(t *testing.T) {
	definitive := []codes.Code{
		codes.InvalidArgument, codes.FailedPrecondition, codes.PermissionDenied,
		codes.NotFound, codes.AlreadyExists, codes.OutOfRange, codes.Unauthenticated,
		codes.ResourceExhausted, codes.Unimplemented,
	}
	for _, c := range definitive {
		if !isDefinitiveRejection(status.Error(c, "x")) {
			t.Errorf("%v: want definitive (release the reservation)", c)
		}
	}

	ambiguous := []codes.Code{codes.DeadlineExceeded, codes.Canceled, codes.Unavailable, codes.Unknown, codes.Internal}
	for _, c := range ambiguous {
		if isDefinitiveRejection(status.Error(c, "x")) {
			t.Errorf("%v: want ambiguous (keep the reservation)", c)
		}
	}

	if isDefinitiveRejection(errors.New("plain non-grpc error")) {
		t.Error("a non-grpc error must be treated as ambiguous: status.Code returns codes.Unknown for it")
	}
}

// IMPORTANT 6 — PostOrder can return (resp, nil) with the broker having
// nonetheless rejected the order at the business level (ExecutionReportStatus
// REJECTED): that must NOT be treated as success — the reservation must be
// released and the caller must see an error, exactly like an RPC-level
// definitive rejection.
func TestPostOrderRejectedStatusReleasesReservation(t *testing.T) {
	f := tradeFake(t)
	calls := 0
	succeed := f.PostOrderFunc
	f.PostOrderFunc = func(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		calls++
		if calls == 1 {
			return &investapi.PostOrderResponse{
				OrderId:               r.GetOrderId(),
				ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_REJECTED,
				Message:               "not enough liquidity",
			}, nil
		}
		return succeed(ctx, r)
	}
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err == nil {
		t.Fatal("expected an error for a broker-rejected execution status")
	}
	if !strings.Contains(err.Error(), "not enough liquidity") {
		t.Errorf("error should surface the broker's message, got: %v", err)
	}

	_, out2, err2 := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err2 != nil {
		t.Fatalf("second order must pass (slot released after a rejected status): %v", err2)
	}
	if out2.Status != "EXECUTION_REPORT_STATUS_NEW" {
		t.Errorf("second order status: %+v", out2)
	}
	if f.CallCount("PostOrder") != 2 {
		t.Errorf("want 2 PostOrder calls, got %d", f.CallCount("PostOrder"))
	}
}

// MINOR — TotalAmountPortfolio unset (zero value) must fall back to the sum
// of the 7 per-class totals, not silently leave TotalRUB at 0 (which would
// fail-closed the position-share check for every buy).
func TestPostOrderSnapshotTotalFallsBackToClassSum(t *testing.T) {
	f := tradeFake(t)
	f.GetPortfolioFunc = func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
		return &investapi.PortfolioResponse{
			// TotalAmountPortfolio нарочно не задан (нулевой) — TotalRUB обязан
			// посчитаться как сумма по классам: 6000 + 4000 = 10000.
			TotalAmountShares:     money("rub", 6000),
			TotalAmountCurrencies: money("rub", 4000),
		}, nil
	}
	h, _, _ := tradeDeps(t, f)

	// buy 2 * 10 * 250 = 5000 ₽; если TotalRUB корректно упал на fallback
	// 10000, доля = 0.5 ≤ MAX_POSITION_SHARE (0.9) — заявка проходит. Если бы
	// fallback был сломан (TotalRUB остался 0), buy отказал бы fail-closed
	// с ErrPositionShare ("portfolio total unknown").
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err != nil {
		t.Fatalf("want pass via the 7-class fallback total, got %v", err)
	}
}

// MINOR — an instrument entirely absent from GetPositions().Securities
// (never held, or the fake omits it) must be treated as zero available
// lots, not as "unknown → allow": any sell must be forbidden as a short.
func TestPostOrderSellMissingFromSecuritiesForbidden(t *testing.T) {
	f := tradeFake(t)
	f.GetPositionsFunc = func(_ context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
		return &investapi.PositionsResponse{
			Money: []*investapi.MoneyValue{money("rub", 50000)},
			// Securities нарочно пустой — uid-sber отсутствует, PositionLots[uid] == 0.
		}, nil
	}
	h, _, _ := tradeDeps(t, f)

	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.Direction = "sell"; in.Lots = 1 }))
	if !errors.Is(err, risk.ErrShortForbidden) {
		t.Fatalf("want ErrShortForbidden for an instrument missing from Securities, got %v", err)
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
	h, _, _ := tradeDeps(t, f)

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

func TestPostOrderOpenBuyOrdersCountTowardPositionShare(t *testing.T) {
	f := tradeFake(t)
	// Портфель 100 000 ₽, текущей позиции SBER нет (0 ₽), но в стакане уже висит
	// активная BUY-лимитка на 3 лота * 10 шт * 250 ₽ = 7 500 ₽.
	f.GetPortfolioFunc = func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
		return &investapi.PortfolioResponse{
			TotalAmountPortfolio:  money("rub", 100000),
			TotalAmountCurrencies: money("rub", 100000),
		}, nil
	}
	f.GetOrdersFunc = func(_ context.Context, r *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
		return &investapi.GetOrdersResponse{Orders: []*investapi.OrderState{{
			OrderId:               "open-buy-1",
			InstrumentUid:         "uid-sber",
			Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
			LotsRequested:         3,
			LotsExecuted:          0,
			InitialSecurityPrice:  money("rub", 250),
		}}}, nil
	}
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_POSITION_SHARE": "0.10"})

	// Новая покупка на 5 000 ₽ вместе с открытой заявкой (7 500 ₽) даст 12 500 ₽ = 12.5% > 10%.
	_, _, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if !errors.Is(err, risk.ErrPositionShare) {
		t.Fatalf("want ErrPositionShare when open BUY + new BUY > MAX_POSITION_SHARE, got %v", err)
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("PostOrder must not be called, got %d", f.CallCount("PostOrder"))
	}
}

func TestPostOrderSmartAccountZeroTotalsFallsBackToPositions(t *testing.T) {
	f := tradeFake(t)
	f.GetPortfolioFunc = func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
		return &investapi.PortfolioResponse{
			// Смарт-счёт: все агрегаты nil/0, но позиции стоят 100 000 ₽.
			Positions: []*investapi.PortfolioPosition{{
				InstrumentUid:  "uid-ofz",
				InstrumentType: "bond",
				Quantity:       tinvest.FloatToQuotation(100),
				CurrentPrice:   money("rub", 1000),
			}},
		}, nil
	}
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"MAX_POSITION_SHARE": "0.10"})

	// Покупка SBER на 5 000 ₽ при стоимости позиций 100 000 ₽ (доля 5% <= 10%) обязана пройти.
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err != nil {
		t.Fatalf("smart account fallback total must allow buy within share limit, got %v", err)
	}
}

func TestPostOrderLimitsLoadingInProgressFailsClosed(t *testing.T) {
	f := tradeFake(t)
	f.GetPositionsFunc = func(_ context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
		return &investapi.PositionsResponse{
			LimitsLoadingInProgress: true,
			Money:                   []*investapi.MoneyValue{money("rub", 50000)},
		}, nil
	}
	h, _, _ := tradeDeps(t, f)

	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err == nil {
		t.Fatal("want error when broker LimitsLoadingInProgress is true")
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("PostOrder must not be called while limits are loading, got %d", f.CallCount("PostOrder"))
	}
}

func TestPostOrderBondFetchesLiveACIAndRejectsOverLimit(t *testing.T) {
	f := tradeFake(t)
	f.BondByFunc = func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
		return &investapi.BondResponse{Instrument: &investapi.Bond{
			Uid:      "uid-ofz",
			Ticker:   "SU26238",
			Currency: "rub",
			Nominal:  money("rub", 1000),
			AciValue: money("rub", 25), // живой НКД = 25 ₽ на бумагу
		}}, nil
	}
	h, _, _ := tradeDeps(t, f)

	// 10 * (980 + 25) = 10 050 ₽ > MAX_ORDER_RUB (10 000 ₽).
	_, _, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID: "acc-exp", InstrumentID: "uid-ofz", Lots: 10, Price: 980, Direction: "buy",
	})
	if !errors.Is(err, risk.ErrOrderTooBig) {
		t.Fatalf("want ErrOrderTooBig with live bond ACI included, got %v", err)
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("PostOrder must not be called, got %d", f.CallCount("PostOrder"))
	}
}

func TestPostOrderPreCanceledCtxReleasesReservation(t *testing.T) {
	f := tradeFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	innerPositions := f.GetPositionsFunc
	f.GetPositionsFunc = func(c context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
		resp, err := innerPositions(c, r)
		cancel() // контекст отменяется сразу после сборки снапшота, ДО отправки PostOrder
		return resp, err
	}
	h, _, counters := tradeDepsWithEnv(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "1"})

	_, _, err := h.PostLimitOrder(ctx, nil, buyIn())
	if err == nil {
		t.Fatal("want error when ctx is canceled before PostOrder")
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("PostOrder must not be called on pre-canceled ctx, got %d", f.CallCount("PostOrder"))
	}
	orders, _ := counters.Get(today())
	if orders != 0 {
		t.Errorf("daily reservation must be released when PostOrder never started, got %d", orders)
	}
}

func TestPaperTradingSimulatesOrderWithoutCallingBroker(t *testing.T) {
	f := tradeFake(t)
	h, cfg, counters := tradeDepsWithEnv(t, f, map[string]string{
		"TRADING_ENABLED":     "false",
		"PAPER_TRADING":       "true",
		"TINVEST_TOKEN_TRADE": "", // в paper-режиме торговый токен не нужен вообще
	})

	_, out, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err != nil {
		t.Fatalf("paper order within limits must succeed: %v", err)
	}
	if out.Status != "PAPER_SIMULATED" || !strings.HasPrefix(out.OrderID, "paper-") {
		t.Errorf("unexpected paper out: %+v", out)
	}
	if f.CallCount("PostOrder") != 0 {
		t.Errorf("paper mode must NEVER call PostOrder, got %d", f.CallCount("PostOrder"))
	}
	orders, turnover := counters.Get(today())
	if orders != 1 || turnover != 5000 {
		t.Errorf("paper mode must still reserve daily counters: orders=%d turnover=%v", orders, turnover)
	}
	auditBytes, _ := os.ReadFile(cfg.AuditLogFile)
	if !strings.Contains(string(auditBytes), `"event":"order_paper"`) {
		t.Errorf("audit log must contain order_paper event, got: %s", auditBytes)
	}

	// Нарушение лимита в paper-режиме отклоняется точно так же, как в бою.
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) { in.Lots = 10 })); !errors.Is(err, risk.ErrOrderTooBig) {
		t.Fatalf("want ErrOrderTooBig in paper mode, got %v", err)
	}

	// Чтение заявок в paper-режиме без TRADE-токена идёт через RO-токен.
	if _, _, err := h.GetOrders(context.Background(), nil, GetOrdersIn{AccountID: "acc-exp"}); err != nil {
		t.Fatalf("GetOrders in paper mode without trade token must work via RO token: %v", err)
	}
	if f.Auth() != "Bearer ro" {
		t.Errorf("GetOrders without trade token must use RO token, got %q", f.Auth())
	}
}

func TestCancelOrderBlockedWhenDisabledOrKillSwitchAndValidatesOrderID(t *testing.T) {
	f := tradeFake(t)
	f.CancelOrderFunc = func(context.Context, *investapi.CancelOrderRequest) (*investapi.CancelOrderResponse, error) {
		return &investapi.CancelOrderResponse{}, nil
	}

	// 1. В режиме disabled (TRADING_ENABLED=false, PAPER_TRADING=false) отмена запрещена даже при наличии ALLOWED_TRADE_ACCOUNT_ID.
	hDisabled, _, _ := tradeDepsWithEnv(t, f, map[string]string{"TRADING_ENABLED": "false"})
	if _, _, err := hDisabled.CancelOrder(context.Background(), nil, CancelOrderIn{AccountID: "acc-exp", OrderID: "ord-1"}); !errors.Is(err, risk.ErrTradingDisabled) {
		t.Fatalf("CancelOrder in disabled mode must return ErrTradingDisabled, got %v", err)
	}
	if f.CallCount("CancelOrder") != 0 {
		t.Errorf("CancelOrder RPC must not be called when trading is disabled, got %d", f.CallCount("CancelOrder"))
	}

	// 2. Пустой OrderID отклоняется локально до аудита и брокера.
	hLive, cfgLive, _ := tradeDeps(t, f)
	if _, _, err := hLive.CancelOrder(context.Background(), nil, CancelOrderIn{AccountID: "acc-exp", OrderID: "   "}); !errors.Is(err, risk.ErrInvalidOrder) {
		t.Fatalf("empty OrderID must return ErrInvalidOrder, got %v", err)
	}

	// 3. Активный KILL_SWITCH_FILE блокирует и CancelOrder.
	_ = os.WriteFile(cfgLive.KillSwitchFile, nil, 0o600)
	if _, _, err := hLive.CancelOrder(context.Background(), nil, CancelOrderIn{AccountID: "acc-exp", OrderID: "ord-1"}); !errors.Is(err, risk.ErrTradingDisabled) {
		t.Fatalf("CancelOrder with active kill switch must return ErrTradingDisabled, got %v", err)
	}
	if f.CallCount("CancelOrder") != 0 {
		t.Errorf("CancelOrder RPC must not be called under kill switch, got %d", f.CallCount("CancelOrder"))
	}
}

func TestGetOrdersAlwaysUsesReadTokenAndSnapshotFiltersForeignAndZeroPriceOrders(t *testing.T) {
	f := tradeFake(t)
	ordersAuth := &authCapture{}
	f.GetOrdersFunc = func(ctx context.Context, r *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
		ordersAuth.capture(ctx)
		return &investapi.GetOrdersResponse{}, nil
	}
	h, _, _ := tradeDeps(t, f) // в live-режиме заданы и RO, и TRADE токены

	if _, _, err := h.GetOrders(context.Background(), nil, GetOrdersIn{AccountID: "acc-exp"}); err != nil {
		t.Fatal(err)
	}
	if ordersAuth.get() != "Bearer ro" {
		t.Errorf("GetOrders must always use least-privilege RO token, got %q", ordersAuth.get())
	}

	// Активная BUY-заявка с нулевой ценой (рыночная/bestprice) в стакане — fail-closed при сборке снапшота.
	f.GetOrdersFunc = func(ctx context.Context, r *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
		return &investapi.GetOrdersResponse{Orders: []*investapi.OrderState{{
			OrderId:               "mkt-1",
			InstrumentUid:         "uid-sber",
			Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
			LotsRequested:         1,
		}}}, nil
	}
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err == nil {
		t.Fatal("open buy order with zero price must fail closed in buildSnapshot")
	}
}

func TestPaperTradingTracksVirtualCashAndPositionShareAcrossOrders(t *testing.T) {
	f := tradeFake(t)
	f.GetPortfolioFunc = func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
		return &investapi.PortfolioResponse{
			TotalAmountPortfolio:  money("rub", 100000),
			TotalAmountCurrencies: money("rub", 100000),
		}, nil
	}
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{
		"TRADING_ENABLED":     "false",
		"PAPER_TRADING":       "true",
		"TINVEST_TOKEN_TRADE": "",
		"MAX_POSITION_SHARE":  "0.08", // максимум 8 000 ₽ в SBER
	})

	// 1-я paper-покупка на 5 000 ₽ (5% <= 8%) проходит.
	_, out1, err := h.PostLimitOrder(context.Background(), nil, buyIn())
	if err != nil {
		t.Fatalf("first paper buy must pass: %v", err)
	}
	// 2-я paper-покупка ещё на 5 000 ₽ должна увидеть виртуальную открытую заявку (5 000 + 5 000 = 10% > 8%)!
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); !errors.Is(err, risk.ErrPositionShare) {
		t.Fatalf("second paper buy must hit ErrPositionShare via virtual paper state, got %v", err)
	}
	// После отмены первой paper-заявки лимит позиции снова свободен!
	if _, _, err := h.CancelOrder(context.Background(), nil, CancelOrderIn{AccountID: "acc-exp", OrderID: out1.OrderID}); err != nil {
		t.Fatalf("paper cancel must succeed: %v", err)
	}
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err != nil {
		t.Fatalf("paper buy after cancelling previous paper order must pass: %v", err)
	}
}

func TestPaperTradingDuplicateIdempotencyKeyRejectsAndReleasesSlot(t *testing.T) {
	f := tradeFake(t)
	h, _, counters := tradeDepsWithEnv(t, f, map[string]string{
		"TRADING_ENABLED":     "false",
		"PAPER_TRADING":       "true",
		"TINVEST_TOKEN_TRADE": "",
		"MAX_ORDERS_PER_DAY":  "2",
	})

	key := "dup-paper-key-1"
	// Первая заявка на 2 лота (5 000 ₽) проходит.
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) {
		in.IdempotencyKey = key
		in.Lots = 2
	})); err != nil {
		t.Fatalf("first paper order must pass: %v", err)
	}

	// Повтор с тем же idempotency_key (даже с другим lots=1) обязан быть отклонён как дубль,
	// освободить дневной слот и НЕ затереть размер первой paper-заявки!
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn(func(in *PostLimitOrderIn) {
		in.IdempotencyKey = key
		in.Lots = 1
	})); err == nil {
		t.Fatal("duplicate idempotency_key in paper mode must be rejected")
	}

	orders, turnover := counters.Get(today())
	if orders != 1 || turnover != 5000 {
		t.Errorf("duplicate paper retry must release its slot: got orders=%d turnover=%v, want 1/5000", orders, turnover)
	}

	_, st, err := h.GetOrderState(context.Background(), nil, GetOrderStateIn{AccountID: "acc-exp", OrderID: "paper-" + key})
	if err != nil || st.LotsRequested != 2 {
		t.Errorf("original paper order must remain intact (LotsRequested=2): got %+v err=%v", st, err)
	}
}

func TestSnapshotSkipsUncachedForeignBuyOrderWithEmptyTopLevelCurrency(t *testing.T) {
	f := tradeFake(t)
	// Иностранная активная заявка: OrderState.Currency пуст, но InitialSecurityPrice в USD,
	// а сам инструмент отсутствует в RUB-кэше — не должна валить buildSnapshot.
	f.GetOrdersFunc = func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
		return &investapi.GetOrdersResponse{Orders: []*investapi.OrderState{{
			OrderId:               "usd-ord",
			InstrumentUid:         "uid-uncached-foreign",
			Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
			LotsRequested:         1,
			InitialSecurityPrice:  money("usd", 150),
		}}}, nil
	}
	h, _, _ := tradeDeps(t, f)
	if _, _, err := h.PostLimitOrder(context.Background(), nil, buyIn()); err != nil {
		t.Fatalf("uncached foreign active order must be skipped cleanly, got: %v", err)
	}
}

func TestDFASmartAccount_GetPositions50004Fallback_ZeroPriceRUB_AndPostLimitOrder(t *testing.T) {
	const (
		dfaAcc  = "2303902779"
		uidYNML = "3a97deec-9b75-42ec-b801-4a7d024c800a"
		uidRUB  = "a92e2e25-a698-45cc-a781-167cf465257c"
	)
	f := tradeFake(t)
	// Имитируем реальные особенности AccountType=7 («Цифровой счёт»):
	// 1) Operations.GetPositions возвращает rpc error NotFound (50004);
	// 2) В GetPortfolio у RUB000UTSTOM пустой CurrentPrice (0 ₽);
	// 3) Сам ЦФА отсутствует в базовом Shares/Bonds/Etfs кэше и резолвится через GetInstrumentBy(UID).
	f.GetPositionsFunc = func(_ context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
		if r.GetAccountId() == dfaAcc {
			return nil, status.Error(codes.NotFound, "50004")
		}
		return &investapi.PositionsResponse{Money: []*investapi.MoneyValue{money("rub", 50000)}}, nil
	}
	f.GetPortfolioFunc = func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
		return &investapi.PortfolioResponse{
			TotalAmountPortfolio: money("rub", 100700), // брокер не включил RUB с 0 ценой
			Positions: []*investapi.PortfolioPosition{
				{
					InstrumentUid:  uidRUB,
					Ticker:         "RUB000UTSTOM",
					InstrumentType: "currency",
					Quantity:       tinvest.FloatToQuotation(43716.63),
					CurrentPrice:   &investapi.MoneyValue{},
				},
				{
					InstrumentUid:  "a5c36a00-ed94-494f-9b45-250e44c3862d",
					Ticker:         "NDM_VIS-PP-FIXPRCNT-12.26",
					InstrumentType: "debt_dfa",
					Quantity:       tinvest.FloatToQuotation(100),
					CurrentPrice:   money("rub", 1007),
				},
			},
		}, nil
	}
	f.GetInstrumentByFunc = func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.InstrumentResponse, error) {
		if r.GetId() != uidYNML {
			return nil, status.Error(codes.NotFound, "50002")
		}
		return &investapi.InstrumentResponse{
			Instrument: &investapi.Instrument{
				Uid:               uidYNML,
				Ticker:            "NDM_YNML-PP-FIXPRCNT-04.27",
				ClassCode:         "DFA",
				Name:              "Яндекс Финтех",
				Lot:               1,
				Currency:          "rub",
				InstrumentType:    "debt_dfa",
				MinPriceIncrement: tinvest.FloatToQuotation(0.01),
			},
		}, nil
	}

	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{
		"ALLOWED_DFA_ACCOUNT_ID": dfaAcc,
		"DFA_TRADING_ENABLED":    "true",
		"DFA_ALLOW_SELL":         "false",
		"DFA_WHITELIST":          uidYNML,
		"DFA_MAX_ORDER_RUB":      "35000",
		"DFA_COMMISSION_BPS":     "20",
	})

	// 1. GetPortfolio должен корректно оценить RUB000UTSTOM по 1.00 ₽ -> TotalRUB = 144416.63 ₽.
	_, pfOut, err := h.GetPortfolio(context.Background(), nil, GetPortfolioIn{AccountID: dfaAcc})
	if err != nil {
		t.Fatalf("GetPortfolio on DFA account failed: %v", err)
	}
	if pfOut.TotalRUB < 144416.60 || pfOut.TotalRUB > 144416.66 {
		t.Fatalf("GetPortfolio TotalRUB must include RUB000UTSTOM: got %.2f, want 144416.63", pfOut.TotalRUB)
	}

	// 2. GetPositions должен прозрачно отработать через фолбэк GetPortfolio+GetOrders без ошибки 50004.
	_, posOut, err := h.GetPositions(context.Background(), nil, GetPositionsIn{AccountID: dfaAcc})
	if err != nil {
		t.Fatalf("GetPositions fallback on 50004 failed: %v", err)
	}
	if posOut.Money["rub"] < 43716.60 || len(posOut.Securities) != 1 {
		t.Fatalf("unexpected fallback positions: %+v", posOut)
	}

	// 3. PostLimitOrder BUY на ЦФА должен резолвить инструмент через GetInstrumentBy, пройти checkDFA и отправить заявку!
	_, ordOut, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID:    dfaAcc,
		InstrumentID: uidYNML,
		Lots:         10,
		Price:        1020.00,
		Direction:    "buy",
	})
	if err != nil {
		t.Fatalf("PostLimitOrder on DFA account failed: %v", err)
	}
	if ordOut.Status != "EXECUTION_REPORT_STATUS_NEW" || ordOut.LotsRequested != 10 {
		t.Fatalf("unexpected PostLimitOrder output: %+v", ordOut)
	}
}

func TestPostLimitOrderFutureUsesPriceTypePointAndRefreshesMargin(t *testing.T) {
	const acc = "2306508045"
	const uidSber = "uid-sber"
	const uidMMH7 = "uid-mmh7"

	var capturedReq *investapi.PostOrderRequest
	var marginRefreshed bool

	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(_ context.Context, _ *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: money("rub", 600_000),
				Positions: []*investapi.PortfolioPosition{
					{
						InstrumentUid:  uidSber,
						Ticker:         "SBER",
						InstrumentType: "share",
						Quantity:       tinvest.FloatToQuotation(300),
						CurrentPrice:   money("rub", 300),
					},
					{
						InstrumentUid:  uidMMH7,
						Ticker:         "MMH7",
						InstrumentType: "futures",
						Quantity:       tinvest.FloatToQuotation(-2),
						CurrentPrice:   money("pt", 2220), // валюта "pt" не должна отбрасываться в buildSnapshot!
					},
				},
			}, nil
		},
		GetPositionsFunc: func(_ context.Context, _ *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money:      []*investapi.MoneyValue{money("rub", 90_000)},
				Securities: []*investapi.PositionsSecurities{{InstrumentUid: uidSber, Balance: 300}},
				Futures:    []*investapi.PositionsFutures{{InstrumentUid: uidMMH7, Balance: -2}},
			}, nil
		},
		GetOrdersFunc: func(_ context.Context, _ *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			return &investapi.GetLastPricesResponse{
				LastPrices: []*investapi.LastPrice{{InstrumentUid: uidMMH7, Price: tinvest.FloatToQuotation(2220)}},
			}, nil
		},
		GetFuturesMarginFunc: func(_ context.Context, r *investapi.GetFuturesMarginRequest) (*investapi.GetFuturesMarginResponse, error) {
			marginRefreshed = true
			return &investapi.GetFuturesMarginResponse{
				InitialMarginOnBuy:      money("rub", 2661.43),
				InitialMarginOnSell:     money("rub", 2661.43),
				MinPriceIncrement:       tinvest.FloatToQuotation(0.05),
				MinPriceIncrementAmount: tinvest.FloatToQuotation(0.50),
			}, nil
		},
		PostOrderFunc: func(_ context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
			capturedReq = r
			return &investapi.PostOrderResponse{
				OrderId:               "fut-ord-1",
				ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
				LotsRequested:         r.GetQuantity(),
			}, nil
		},
	}

	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{
		"ALLOWED_TRADE_ACCOUNT_ID": acc,
		"TRADING_ENABLED":          "true",
		"ALLOW_HEDGED_FUTURES":     "true",
		"INSTRUMENT_WHITELIST":     uidSber + "," + uidMMH7,
		"MAX_ORDER_RUB":            "150000",
		"MAX_TURNOVER_PER_DAY":     "1500000",
		"MAX_ORDERS_PER_DAY":       "32",
	})
	h.Cache = instruments.New(filepath.Join(t.TempDir(), "inst.json"), 24*time.Hour, func(context.Context) ([]instruments.Instrument, error) {
		return []instruments.Instrument{
			{UID: uidSber, Ticker: "SBER", ClassCode: "TQBR", Currency: "rub", Type: "share", Lot: 1, MinPriceIncrement: 0.01},
			{UID: uidMMH7, Ticker: "MMH7", ClassCode: "SPBFUT", Currency: "rub", Type: "future", Lot: 1, BasicAsset: "Индекс московской биржи", ExpirationDate: "2099-03-19", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50},
		}, nil
	})

	// 1. GetPositions должен отдавать открытые фьючерсы в поле Futures.
	_, posOut, err := h.GetPositions(context.Background(), nil, GetPositionsIn{AccountID: acc})
	if err != nil {
		t.Fatalf("GetPositions failed: %v", err)
	}
	if len(posOut.Futures) != 1 || posOut.Futures[0].Ticker != "MMH7" || posOut.Futures[0].Balance != -2 {
		t.Fatalf("expected MMH7 in GetPositions.Futures, got %+v", posOut.Futures)
	}

	// 2. Попытка продать SBER до закрытия шорта MMH7 должна блокироваться (подтверждает, что currency="pt" учтён в FutureShortNotionalRUB!).
	if _, _, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID: acc, InstrumentID: uidSber, Lots: 200, Price: 300.00, Direction: "sell",
	}); !errors.Is(err, risk.ErrSpotHedgeLocked) {
		t.Fatalf("expected ErrSpotHedgeLocked when short MMH7 has currency=pt, got %v", err)
	}

	// 3. Добор ещё 2 контрактов шорта MMH7: должен вызвать GetFuturesMargin и передать PRICE_TYPE_POINT!
	_, out, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID: acc, InstrumentID: uidMMH7, Lots: 2, Price: 2220.05, Direction: "sell",
	})
	if err != nil {
		t.Fatalf("PostLimitOrder future sell failed: %v", err)
	}
	if !marginRefreshed {
		t.Fatal("expected GetFuturesMargin refresh before future CheckOrder")
	}
	if capturedReq == nil || capturedReq.GetPriceType() != investapi.PriceType_PRICE_TYPE_POINT {
		t.Fatalf("expected PRICE_TYPE_POINT for future order, got %v", capturedReq.GetPriceType())
	}
	if out.OrderID != "fut-ord-1" {
		t.Fatalf("unexpected order out: %+v", out)
	}
}
