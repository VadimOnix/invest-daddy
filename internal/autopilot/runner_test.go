package autopilot

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/dividend"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/signals"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
)

func money(cur string, v float64) *investapi.MoneyValue {
	q := tinvest.FloatToQuotation(v)
	return &investapi.MoneyValue{Currency: cur, Units: q.GetUnits(), Nano: q.GetNano()}
}

func makeAutopilotTestEnv(t *testing.T, f *tinvesttest.Fake, now time.Time, extraEnv map[string]string) (*Runner, *mcptools.Handlers, *dividend.JournalStore, string) {
	t.Helper()
	dir := t.TempDir()
	env := map[string]string{
		"MCP_SECRET":                     "0123456789abcdef0123456789abcdef",
		"TINVEST_TOKEN_RO":               "ro-tok",
		"TINVEST_TOKEN_TRADE":            "tr-tok",
		"ALLOWED_TRADE_ACCOUNT_ID":       "2306508045",
		"ALLOWED_DFA_ACCOUNT_ID":         "2303902779",
		"TRADING_ENABLED":                "true",
		"DFA_TRADING_ENABLED":            "true",
		"DFA_ALLOW_SELL":                 "false",
		"ALLOW_HEDGED_FUTURES":           "true",
		"CASH_PARKING_UID":               "d608ce11-401c-4052-9aba-c72d61146337",
		"CASH_PARKING_BUFFER_RUB":        "500",
		"CASH_PARKING_MIN_SWEEP_RUB":     "5000",
		"CASH_PARKING_MAX_SPREAD_BPS":    "10",
		"CASH_PARKING_FEE_BPS":           "4",
		"MAX_ORDER_RUB":                  "150000",
		"MAX_POSITION_SHARE":             "0.25",
		"MAX_ORDERS_PER_DAY":             "32",
		"MAX_TURNOVER_PER_DAY":           "1500000",
		"COMMISSION_BPS":                 "4",
		"INSTRUMENT_WHITELIST":           "uid-sber,d608ce11-401c-4052-9aba-c72d61146337,uid-mmh7,uid-mmm7",
		"DFA_WHITELIST":                  "8795bf14-9ee4-4878-9092-977bc22abd0a",
		"DIVIDEND_AUTOPILOT_ENABLED":     "true",
		"DFA_AUTOPILOT_ENABLED":          "true",
		"CACHE_DIR":                      dir,
		"AUDIT_LOG_FILE":                 filepath.Join(dir, "audit.jsonl"),
		"KILL_SWITCH_FILE":               filepath.Join(dir, "killswitch"),
		"AUTOPILOT_LOG_FILE":             filepath.Join(dir, "autopilot.jsonl"),
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	conn := f.Start(t)
	cl := tinvest.NewClients(conn)
	audit, err := risk.OpenAudit(cfg.AuditLogFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	cs, err := risk.NewCounterStore(filepath.Join(dir, "counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	dfaCS, err := risk.NewCounterStore(filepath.Join(dir, "dfa_counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng := risk.NewEngine(cfg, cs, audit)
	eng.AttachDFACounters(dfaCS)

	cache := instruments.New(filepath.Join(dir, "inst.json"), 24*time.Hour, func(context.Context) ([]instruments.Instrument, error) {
		return []instruments.Instrument{
			{UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Currency: "rub", Type: "share", Lot: 1, MinPriceIncrement: 0.01},
			{UID: "d608ce11-401c-4052-9aba-c72d61146337", Ticker: "SBFR", ClassCode: "TQBR", Currency: "rub", Type: "etf", Lot: 1, MinPriceIncrement: 0.002},
			{UID: "uid-mmh7", Ticker: "MMH7", ClassCode: "SPBFUT", Currency: "rub", Type: "future", Lot: 1, BasicAsset: "Индекс московской биржи", ExpirationDate: "2027-03-19", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50, InitialMarginOnSell: 2661.43, ShortEnabled: true},
			{UID: "uid-mmm7", Ticker: "MMM7", ClassCode: "SPBFUT", Currency: "rub", Type: "future", Lot: 1, BasicAsset: "Индекс московской биржи", ExpirationDate: "2027-06-18", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50, InitialMarginOnSell: 2700.00, ShortEnabled: true},
			{UID: "8795bf14-9ee4-4878-9092-977bc22abd0a", Ticker: "NDM_MDSN-PP-FIXPRCNT-04.27", ClassCode: "DFA", Currency: "rub", Type: "debt_dfa", Lot: 1, MinPriceIncrement: 0.01},
		}, nil
	})
	journal, err := dividend.OpenJournal(filepath.Join(dir, "journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	paper, err := dividend.OpenPaperStore(filepath.Join(dir, "paper.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := &mcptools.Handlers{
		Cfg:        cfg,
		CL:         cl,
		Cache:      cache,
		Risk:       eng,
		DivJournal: journal,
		DivPaper:   paper,
		Now:        func() time.Time { return now },
	}
	ap := New(cfg, h, nil)
	ap.Now = func() time.Time { return now }
	ap.FillPollStep = 2 * time.Millisecond
	ap.FillWaitTimeout = 20 * time.Millisecond
	return ap, h, journal, dir
}

func TestDividendAutopilotEntryPairThreeLegsOrderAndPriceType(t *testing.T) {
	now := time.Date(2027, 3, 2, 13, 0, 0, 0, signals.MoscowLocation())

	var mu sync.Mutex
	freeRUB := 500.0
	sbfrLots := int64(37_000)
	sberLots := int64(0)
	mmh7Lots := int64(0)
	var posted []*investapi.PostOrderRequest

	f := &tinvesttest.Fake{
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			var out []*investapi.GetTradingStatusResponse
			for _, id := range r.GetInstrumentId() {
				out = append(out, &investapi.GetTradingStatusResponse{
					InstrumentUid:           id,
					TradingStatus:           investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING,
					ApiTradeAvailableFlag:   true,
					LimitOrderAvailableFlag: true,
				})
			}
			return &investapi.GetTradingStatusesResponse{TradingStatuses: out}, nil
		},
		GetPortfolioFunc: func(_ context.Context, _ *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			positions := []*investapi.PortfolioPosition{
				{InstrumentUid: "d608ce11-401c-4052-9aba-c72d61146337", Ticker: "SBFR", InstrumentType: "etf", Quantity: tinvest.FloatToQuotation(float64(sbfrLots)), CurrentPrice: money("rub", 16.20)},
			}
			if sberLots > 0 {
				positions = append(positions, &investapi.PortfolioPosition{
					InstrumentUid: "uid-sber", Ticker: "SBER", InstrumentType: "share", Quantity: tinvest.FloatToQuotation(float64(sberLots)), CurrentPrice: money("rub", 300),
				})
			}
			if mmh7Lots != 0 {
				positions = append(positions, &investapi.PortfolioPosition{
					InstrumentUid: "uid-mmh7", Ticker: "MMH7", InstrumentType: "futures", Quantity: tinvest.FloatToQuotation(float64(mmh7Lots)), CurrentPrice: money("pt", 2220),
				})
			}
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: money("rub", 600_000),
				Positions:            positions,
			}, nil
		},
		GetPositionsFunc: func(_ context.Context, _ *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			secs := []*investapi.PositionsSecurities{{InstrumentUid: "d608ce11-401c-4052-9aba-c72d61146337", Balance: sbfrLots}}
			if sberLots > 0 {
				secs = append(secs, &investapi.PositionsSecurities{InstrumentUid: "uid-sber", Balance: sberLots})
			}
			var futs []*investapi.PositionsFutures
			if mmh7Lots != 0 {
				futs = append(futs, &investapi.PositionsFutures{InstrumentUid: "uid-mmh7", Balance: mmh7Lots})
			}
			return &investapi.PositionsResponse{
				Money:      []*investapi.MoneyValue{money("rub", freeRUB)},
				Securities: secs,
				Futures:    futs,
			}, nil
		},
		GetOrdersFunc: func(_ context.Context, _ *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			px := map[string]float64{
				"uid-sber":                             300,
				"d608ce11-401c-4052-9aba-c72d61146337": 16.20,
				"uid-mmh7":                             2220,
			}
			var out []*investapi.LastPrice
			for _, id := range r.GetInstrumentId() {
				if v, ok := px[id]; ok {
					out = append(out, &investapi.LastPrice{InstrumentUid: id, Price: tinvest.FloatToQuotation(v)})
				}
			}
			return &investapi.GetLastPricesResponse{LastPrices: out}, nil
		},
		GetFuturesMarginFunc: func(_ context.Context, _ *investapi.GetFuturesMarginRequest) (*investapi.GetFuturesMarginResponse, error) {
			return &investapi.GetFuturesMarginResponse{
				InitialMarginOnBuy:      money("rub", 2661.43),
				InitialMarginOnSell:     money("rub", 2661.43),
				MinPriceIncrement:       tinvest.FloatToQuotation(0.05),
				MinPriceIncrementAmount: tinvest.FloatToQuotation(0.50),
			}, nil
		},
		GetCandlesFunc: func(_ context.Context, _ *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			var cs []*investapi.HistoricCandle
			for d := 22; d >= 1; d-- {
				cs = append(cs, &investapi.HistoricCandle{
					Close:      tinvest.FloatToQuotation(300),
					Volume:     1_000_000,
					Time:       timestamppb.New(now.UTC().AddDate(0, 0, -d)),
					IsComplete: true,
				})
			}
			return &investapi.GetCandlesResponse{Candles: cs}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			switch r.GetInstrumentId() {
			case "d608ce11-401c-4052-9aba-c72d61146337":
				return &investapi.GetOrderBookResponse{
					InstrumentUid: r.GetInstrumentId(),
					Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(16.20), Quantity: 50_000}},
					Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(16.202), Quantity: 50_000}},
				}, nil
			case "uid-sber":
				return &investapi.GetOrderBookResponse{
					InstrumentUid: r.GetInstrumentId(),
					Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(299.90), Quantity: 5_000}},
					Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(300.00), Quantity: 5_000}},
				}, nil
			case "uid-mmh7":
				return &investapi.GetOrderBookResponse{
					InstrumentUid: r.GetInstrumentId(),
					Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(2220.00), Quantity: 200}},
					Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(2220.50), Quantity: 200}},
				}, nil
			}
			return &investapi.GetOrderBookResponse{InstrumentUid: r.GetInstrumentId()}, nil
		},
		PostOrderFunc: func(_ context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			posted = append(posted, r)
			px := tinvest.QuotationToFloat(r.GetPrice())
			switch r.GetInstrumentId() {
			case "d608ce11-401c-4052-9aba-c72d61146337":
				if r.GetDirection() == investapi.OrderDirection_ORDER_DIRECTION_SELL {
					sbfrLots -= r.GetQuantity()
					freeRUB += float64(r.GetQuantity()) * px
				}
			case "uid-sber":
				if r.GetDirection() == investapi.OrderDirection_ORDER_DIRECTION_BUY {
					sberLots += r.GetQuantity()
					freeRUB -= float64(r.GetQuantity()) * px
				}
			case "uid-mmh7":
				if r.GetDirection() == investapi.OrderDirection_ORDER_DIRECTION_SELL {
					mmh7Lots -= r.GetQuantity()
				}
			}
			return &investapi.PostOrderResponse{
				OrderId:               "ord-" + r.GetInstrumentId(),
				ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_FILL,
				LotsRequested:         r.GetQuantity(),
				LotsExecuted:          r.GetQuantity(),
			}, nil
		},
	}

	ap, _, journal, dir := makeAutopilotTestEnv(t, f, now, nil)
	_, err := journal.Upsert(dividend.UpsertInput{
		Ticker:           "SBER",
		UID:              "uid-sber",
		DividendRUB:      30.0,
		AnnouncementDate: "2027-03-01",
		RecordDate:       "2027-03-22",
		Status:           dividend.StatusRecommended,
		Source:           "tinvest_api",
		BrokerVerified:   true,
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	// 1. При активном killswitch автопилот не отправляет ни одной заявки.
	if err := os.WriteFile(filepath.Join(dir, "killswitch"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ap.RunDividendTick(context.Background())
	if len(posted) != 0 {
		t.Fatalf("expected 0 orders under killswitch, got %d", len(posted))
	}
	_ = os.Remove(filepath.Join(dir, "killswitch"))

	// 2. В боевом режиме автопилот исполняет ровно 3 ноги: SELL SBFR -> BUY SBER -> SELL MMH7 (PRICE_TYPE_POINT)!
	ap.RunDividendTick(context.Background())
	if len(posted) != 3 {
		t.Fatalf("expected 3 legs (unpark SBFR -> buy SBER -> sell MMH7), got %d: %+v", len(posted), posted)
	}
	if posted[0].GetInstrumentId() != "d608ce11-401c-4052-9aba-c72d61146337" || posted[0].GetDirection() != investapi.OrderDirection_ORDER_DIRECTION_SELL {
		t.Fatalf("leg 1 must be SELL SBFR, got %+v", posted[0])
	}
	if posted[1].GetInstrumentId() != "uid-sber" || posted[1].GetDirection() != investapi.OrderDirection_ORDER_DIRECTION_BUY || posted[1].GetPriceType() != investapi.PriceType_PRICE_TYPE_CURRENCY {
		t.Fatalf("leg 2 must be BUY SBER (CURRENCY), got %+v", posted[1])
	}
	if posted[2].GetInstrumentId() != "uid-mmh7" || posted[2].GetDirection() != investapi.OrderDirection_ORDER_DIRECTION_SELL || posted[2].GetPriceType() != investapi.PriceType_PRICE_TYPE_POINT {
		t.Fatalf("leg 3 must be SELL MMH7 (POINT), got %+v", posted[2])
	}
	if posted[2].GetQuantity() != 4 {
		t.Fatalf("expected 4 MXI contracts on 600k deposit, got %d", posted[2].GetQuantity())
	}
}

func TestDividendAutopilotPausesIfLeg1NotFilled(t *testing.T) {
	now := time.Date(2027, 3, 2, 13, 0, 0, 0, signals.MoscowLocation())
	var postCount int

	f := &tinvesttest.Fake{
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			var out []*investapi.GetTradingStatusResponse
			for _, id := range r.GetInstrumentId() {
				out = append(out, &investapi.GetTradingStatusResponse{
					InstrumentUid:           id,
					TradingStatus:           investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING,
					ApiTradeAvailableFlag:   true,
					LimitOrderAvailableFlag: true,
				})
			}
			return &investapi.GetTradingStatusesResponse{TradingStatuses: out}, nil
		},
		GetPortfolioFunc: func(_ context.Context, _ *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: money("rub", 600_000),
				Positions: []*investapi.PortfolioPosition{
					{InstrumentUid: "d608ce11-401c-4052-9aba-c72d61146337", Ticker: "SBFR", InstrumentType: "etf", Quantity: tinvest.FloatToQuotation(37_000), CurrentPrice: money("rub", 16.20)},
				},
			}, nil
		},
		GetPositionsFunc: func(_ context.Context, _ *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money:      []*investapi.MoneyValue{money("rub", 500)},
				Securities: []*investapi.PositionsSecurities{{InstrumentUid: "d608ce11-401c-4052-9aba-c72d61146337", Balance: 37_000}},
			}, nil
		},
		GetOrdersFunc: func(_ context.Context, _ *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			px := map[string]float64{"uid-sber": 300, "d608ce11-401c-4052-9aba-c72d61146337": 16.20, "uid-mmh7": 2220}
			var out []*investapi.LastPrice
			for _, id := range r.GetInstrumentId() {
				if v, ok := px[id]; ok {
					out = append(out, &investapi.LastPrice{InstrumentUid: id, Price: tinvest.FloatToQuotation(v)})
				}
			}
			return &investapi.GetLastPricesResponse{LastPrices: out}, nil
		},
		GetFuturesMarginFunc: func(_ context.Context, _ *investapi.GetFuturesMarginRequest) (*investapi.GetFuturesMarginResponse, error) {
			return &investapi.GetFuturesMarginResponse{
				InitialMarginOnBuy: money("rub", 2661.43), InitialMarginOnSell: money("rub", 2661.43),
				MinPriceIncrement: tinvest.FloatToQuotation(0.05), MinPriceIncrementAmount: tinvest.FloatToQuotation(0.50),
			}, nil
		},
		GetCandlesFunc: func(_ context.Context, _ *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			var cs []*investapi.HistoricCandle
			for d := 22; d >= 1; d-- {
				cs = append(cs, &investapi.HistoricCandle{Close: tinvest.FloatToQuotation(300), Volume: 1_000_000, Time: timestamppb.New(now.UTC().AddDate(0, 0, -d)), IsComplete: true})
			}
			return &investapi.GetCandlesResponse{Candles: cs}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			switch r.GetInstrumentId() {
			case "d608ce11-401c-4052-9aba-c72d61146337":
				return &investapi.GetOrderBookResponse{InstrumentUid: r.GetInstrumentId(), Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(16.20), Quantity: 50_000}}, Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(16.202), Quantity: 50_000}}}, nil
			case "uid-sber":
				return &investapi.GetOrderBookResponse{InstrumentUid: r.GetInstrumentId(), Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(299.90), Quantity: 5_000}}, Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(300.00), Quantity: 5_000}}}, nil
			default:
				return &investapi.GetOrderBookResponse{InstrumentUid: r.GetInstrumentId(), Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(2220.00), Quantity: 200}}, Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(2220.50), Quantity: 200}}}, nil
			}
		},
		PostOrderFunc: func(_ context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
			postCount++
			return &investapi.PostOrderResponse{
				OrderId:               "unfilled-1",
				ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
				LotsRequested:         r.GetQuantity(),
				LotsExecuted:          0,
			}, nil
		},
		GetOrderStateFunc: func(_ context.Context, _ *investapi.GetOrderStateRequest) (*investapi.OrderState, error) {
			return &investapi.OrderState{
				OrderId:               "unfilled-1",
				ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
				LotsRequested:         1000,
				LotsExecuted:          0,
			}, nil
		},
	}

	ap, _, journal, _ := makeAutopilotTestEnv(t, f, now, nil)
	_, _ = journal.Upsert(dividend.UpsertInput{
		Ticker: "SBER", UID: "uid-sber", DividendRUB: 30.0,
		AnnouncementDate: "2027-03-01", RecordDate: "2027-03-22", Status: dividend.StatusRecommended,
	}, now)

	ap.RunDividendTick(context.Background())
	if postCount != 1 {
		t.Fatalf("must stop after leg 1 when leg 1 stays NEW, got %d PostOrder calls", postCount)
	}
}

func TestDFAAutopilotNightCancelWindowCancelsAndBlocksBuys(t *testing.T) {
	// 20:25 МСК в будний день -> night_cancel_window=true!
	now := time.Date(2026, 12, 30, 20, 25, 0, 0, signals.MoscowLocation())
	var cancelled []string
	var posted int

	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(_ context.Context, _ *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: money("rub", 166_000),
				Positions: []*investapi.PortfolioPosition{
					{InstrumentUid: "a92e2e25-a698-45cc-a781-167cf465257c", Ticker: "RUB000UTSTOM", InstrumentType: "currency", Quantity: tinvest.FloatToQuotation(20_000), CurrentPrice: money("rub", 1)},
				},
			}, nil
		},
		GetOrdersFunc: func(_ context.Context, _ *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{
				Orders: []*investapi.OrderState{{
					OrderId:               "dfa-night-ord-1",
					InstrumentUid:         "8795bf14-9ee4-4878-9092-977bc22abd0a",
					Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
					ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
					LotsRequested:         10,
					LotsExecuted:          0,
					InitialSecurityPrice:  money("rub", 1005.00),
					OrderDate:             timestamppb.New(now.Add(-2 * time.Hour)),
				}},
			}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			return &investapi.GetOrderBookResponse{
				InstrumentUid: r.GetInstrumentId(),
				Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(1005.00), Quantity: 10}},
				Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(1015.00), Quantity: 20}},
			}, nil
		},
		CancelOrderFunc: func(_ context.Context, r *investapi.CancelOrderRequest) (*investapi.CancelOrderResponse, error) {
			cancelled = append(cancelled, r.GetOrderId())
			return &investapi.CancelOrderResponse{Time: timestamppb.New(now)}, nil
		},
		PostOrderFunc: func(_ context.Context, _ *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
			posted++
			return &investapi.PostOrderResponse{}, nil
		},
	}

	ap, _, _, _ := makeAutopilotTestEnv(t, f, now, nil)
	ap.RunDFATick(context.Background())

	if len(cancelled) != 1 || cancelled[0] != "dfa-night-ord-1" {
		t.Fatalf("expected DFA night cancel of dfa-night-ord-1, got %v", cancelled)
	}
	if posted != 0 {
		t.Fatalf("must NOT place new BUY orders in DFA night_cancel_window, got %d", posted)
	}
}

func TestDividendAutopilotExitPairClosesMXIFirst(t *testing.T) {
	// В день ExDate (2027-03-22) в 17:15 МСК: закрываем сначала шорт MMH7 (BUY POINT), затем продаём SBER (SELL CURRENCY).
	now := time.Date(2027, 3, 22, 17, 15, 0, 0, signals.MoscowLocation())
	var mu sync.Mutex
	sberLots := int64(300)
	mmh7Lots := int64(-4)
	var posted []*investapi.PostOrderRequest

	f := &tinvesttest.Fake{
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			var out []*investapi.GetTradingStatusResponse
			for _, id := range r.GetInstrumentId() {
				out = append(out, &investapi.GetTradingStatusResponse{
					InstrumentUid: id, TradingStatus: investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING,
					ApiTradeAvailableFlag: true, LimitOrderAvailableFlag: true,
				})
			}
			return &investapi.GetTradingStatusesResponse{TradingStatuses: out}, nil
		},
		GetPortfolioFunc: func(_ context.Context, _ *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			var pos []*investapi.PortfolioPosition
			if sberLots > 0 {
				pos = append(pos, &investapi.PortfolioPosition{InstrumentUid: "uid-sber", Ticker: "SBER", InstrumentType: "share", Quantity: tinvest.FloatToQuotation(float64(sberLots)), CurrentPrice: money("rub", 290)})
			}
			if mmh7Lots != 0 {
				pos = append(pos, &investapi.PortfolioPosition{InstrumentUid: "uid-mmh7", Ticker: "MMH7", InstrumentType: "futures", Quantity: tinvest.FloatToQuotation(float64(mmh7Lots)), CurrentPrice: money("pt", 2220)})
			}
			return &investapi.PortfolioResponse{TotalAmountPortfolio: money("rub", 605_000), Positions: pos}, nil
		},
		GetPositionsFunc: func(_ context.Context, _ *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			var secs []*investapi.PositionsSecurities
			if sberLots > 0 {
				secs = append(secs, &investapi.PositionsSecurities{InstrumentUid: "uid-sber", Balance: sberLots})
			}
			var futs []*investapi.PositionsFutures
			if mmh7Lots != 0 {
				futs = append(futs, &investapi.PositionsFutures{InstrumentUid: "uid-mmh7", Balance: mmh7Lots})
			}
			return &investapi.PositionsResponse{Money: []*investapi.MoneyValue{money("rub", 60_000)}, Securities: secs, Futures: futs}, nil
		},
		GetOrdersFunc: func(_ context.Context, _ *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			px := map[string]float64{"uid-sber": 290, "uid-mmh7": 2220, "uid-mmm7": 2260, "d608ce11-401c-4052-9aba-c72d61146337": 16.20}
			var out []*investapi.LastPrice
			for _, id := range r.GetInstrumentId() {
				if v, ok := px[id]; ok {
					out = append(out, &investapi.LastPrice{InstrumentUid: id, Price: tinvest.FloatToQuotation(v)})
				}
			}
			return &investapi.GetLastPricesResponse{LastPrices: out}, nil
		},
		GetFuturesMarginFunc: func(_ context.Context, _ *investapi.GetFuturesMarginRequest) (*investapi.GetFuturesMarginResponse, error) {
			return &investapi.GetFuturesMarginResponse{
				InitialMarginOnBuy: money("rub", 2661.43), InitialMarginOnSell: money("rub", 2661.43),
				MinPriceIncrement: tinvest.FloatToQuotation(0.05), MinPriceIncrementAmount: tinvest.FloatToQuotation(0.50),
			}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			if r.GetInstrumentId() == "uid-mmh7" {
				return &investapi.GetOrderBookResponse{InstrumentUid: r.GetInstrumentId(), Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(2219.50), Quantity: 50}}, Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(2220.00), Quantity: 50}}}, nil
			}
			return &investapi.GetOrderBookResponse{InstrumentUid: r.GetInstrumentId(), Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(290.00), Quantity: 1000}}, Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(290.10), Quantity: 1000}}}, nil
		},
		PostOrderFunc: func(_ context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			posted = append(posted, r)
			if r.GetInstrumentId() == "uid-mmh7" && r.GetDirection() == investapi.OrderDirection_ORDER_DIRECTION_BUY {
				mmh7Lots += r.GetQuantity()
			}
			if r.GetInstrumentId() == "uid-sber" && r.GetDirection() == investapi.OrderDirection_ORDER_DIRECTION_SELL {
				sberLots -= r.GetQuantity()
			}
			return &investapi.PostOrderResponse{
				OrderId: "exit-" + r.GetInstrumentId(), ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_FILL,
				LotsRequested: r.GetQuantity(), LotsExecuted: r.GetQuantity(),
			}, nil
		},
	}

	ap, _, journal, _ := makeAutopilotTestEnv(t, f, now, nil)
	// Чтобы MMH7 не попал в DIV_ROLL_HEDGE в тесте выхода, задаём ему дальнюю экспирацию в кэше.
	ap.h.Cache = instruments.New(filepath.Join(t.TempDir(), "inst.json"), 24*time.Hour, func(context.Context) ([]instruments.Instrument, error) {
		return []instruments.Instrument{
			{UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Currency: "rub", Type: "share", Lot: 1, MinPriceIncrement: 0.01},
			{UID: "d608ce11-401c-4052-9aba-c72d61146337", Ticker: "SBFR", ClassCode: "TQBR", Currency: "rub", Type: "etf", Lot: 1, MinPriceIncrement: 0.002},
			{UID: "uid-mmh7", Ticker: "MMH7", ClassCode: "SPBFUT", Currency: "rub", Type: "future", Lot: 1, BasicAsset: "Индекс московской биржи", ExpirationDate: "2027-06-18", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50, InitialMarginOnSell: 2661.43, ShortEnabled: true},
		}, nil
	})
	_, _ = journal.Upsert(dividend.UpsertInput{
		Ticker: "SBER", UID: "uid-sber", DividendRUB: 30.0,
		AnnouncementDate: "2027-03-01", RecordDate: "2027-03-22", Status: dividend.StatusApproved,
	}, now)

	ap.RunDividendTick(context.Background())
	if len(posted) != 2 {
		t.Fatalf("expected 2 exit legs (BUY MMH7 -> SELL SBER), got %d: %+v", len(posted), posted)
	}
	if posted[0].GetInstrumentId() != "uid-mmh7" || posted[0].GetDirection() != investapi.OrderDirection_ORDER_DIRECTION_BUY || posted[0].GetPriceType() != investapi.PriceType_PRICE_TYPE_POINT {
		t.Fatalf("exit leg 1 must be BUY MMH7 (POINT), got %+v", posted[0])
	}
	if posted[1].GetInstrumentId() != "uid-sber" || posted[1].GetDirection() != investapi.OrderDirection_ORDER_DIRECTION_SELL || posted[1].GetPriceType() != investapi.PriceType_PRICE_TYPE_CURRENCY {
		t.Fatalf("exit leg 2 must be SELL SBER (CURRENCY), got %+v", posted[1])
	}
}
