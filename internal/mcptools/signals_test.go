package mcptools

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/signals"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
)

func testSignalHandlers(t *testing.T, f *tinvesttest.Fake, now time.Time) *Handlers {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"MCP_SECRET":               strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":         "ro",
		"TINVEST_TOKEN_TRADE":      "tr",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": "2306508045",
		"INSTRUMENT_WHITELIST":     "SBER,87db07bc-0e02-4e29-90bb-05e8ef791d7b",
		"MAX_ORDER_RUB":            "15000",
		"MAX_POSITION_SHARE":       "0.25",
		"MAX_ORDERS_PER_DAY":       "24",
		"MAX_TURNOVER_PER_DAY":     "180000",
		"COMMISSION_BPS":           "4",
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	cache := instruments.New(filepath.Join(dir, "i.json"), 24*time.Hour,
		func(context.Context) ([]instruments.Instrument, error) {
			return []instruments.Instrument{
				{UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Name: "Сбербанк", Lot: 10, Currency: "rub", Type: "share", MinPriceIncrement: 0.01},
				{UID: "uid-att", Ticker: "T", ClassCode: "SPBXM", Name: "AT&T", Lot: 1, Currency: "usd", Type: "share", MinPriceIncrement: 0.01},
				{UID: "87db07bc-0e02-4e29-90bb-05e8ef791d7b", Ticker: "T", ClassCode: "TQBR", Name: "Т-Технологии", Lot: 1, Currency: "rub", Type: "share", MinPriceIncrement: 0.2},
			}, nil
		})
	audit, err := risk.OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	counters, err := risk.NewCounterStore(filepath.Join(dir, "counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	return &Handlers{
		Cfg:   cfg,
		CL:    tinvest.NewClients(conn),
		Cache: cache,
		Risk:  risk.NewEngine(cfg, counters, audit),
		Now:   func() time.Time { return now },
	}
}

func TestGetCandlesToolValidationAndIndicators(t *testing.T) {
	now := time.Date(2026, 12, 7, 13, 0, 0, 0, signals.MoscowLocation())
	f := &tinvesttest.Fake{
		GetCandlesFunc: func(_ context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			if r.GetInstrumentId() != "uid-sber" {
				t.Errorf("want uid-sber, got %s", r.GetInstrumentId())
			}
			if r.GetInterval() != investapi.CandleInterval_CANDLE_INTERVAL_5_MIN {
				t.Errorf("want 5m interval, got %v", r.GetInterval())
			}
			// 60 закрытых свечей за текущий день МСК -> прогреты EMA9/21/50, RSI14, ATR14, VWAPSession, VolumeRatio.
			start := time.Date(2026, 12, 7, 7, 0, 0, 0, signals.MoscowLocation())
			out := make([]*investapi.HistoricCandle, 0, 60)
			for i := 0; i < 60; i++ {
				p := 275.0 + float64(i)*0.10
				out = append(out, &investapi.HistoricCandle{
					Time:       timestamppb.New(start.Add(time.Duration(i) * 5 * time.Minute).UTC()),
					Open:       tinvest.FloatToQuotation(p - 0.05),
					High:       tinvest.FloatToQuotation(p + 0.20),
					Low:        tinvest.FloatToQuotation(p - 0.20),
					Close:      tinvest.FloatToQuotation(p),
					Volume:     1000,
					IsComplete: true,
				})
			}
			return &investapi.GetCandlesResponse{Candles: out}, nil
		},
	}

	h := testSignalHandlers(t, f, now)
	_, out, err := h.GetCandles(context.Background(), nil, GetCandlesIn{
		ID:       "SBER",
		Interval: "5m",
		Count:    25,
	})
	if err != nil {
		t.Fatalf("GetCandles failed: %v", err)
	}
	if out.UID != "uid-sber" || out.Ticker != "SBER" || len(out.Candles) != 25 || out.Count != 25 {
		t.Fatalf("unexpected GetCandles output: uid=%s ticker=%s count=%d len=%d", out.UID, out.Ticker, out.Count, len(out.Candles))
	}
	// Хотя запрошено только 25 свечей, EMA50 обязана быть рассчитана по полной истории прогрева (60 свечей)!
	if out.Indicators.EMA50 <= 0 || out.Indicators.VWAPSession <= 0 || out.Indicators.RSI14 != 100 || math.Abs(out.Indicators.VolumeRatio-1.0) > 1e-6 {
		t.Errorf("unexpected indicators: %+v", out.Indicators)
	}
	if f.Auth() != "Bearer ro" {
		t.Errorf("GetCandles must use RO token, got %q", f.Auth())
	}

	// Валидация параметров: count < 20, count > 300, плохой interval, неоднозначный тикер T без UID.
	if _, _, err := h.GetCandles(context.Background(), nil, GetCandlesIn{ID: "SBER", Interval: "5m", Count: 10}); err == nil {
		t.Error("expected error for count=10 (<20)")
	}
	if _, _, err := h.GetCandles(context.Background(), nil, GetCandlesIn{ID: "SBER", Interval: "5m", Count: 301}); err == nil {
		t.Error("expected error for count=301 (>300)")
	}
	if _, _, err := h.GetCandles(context.Background(), nil, GetCandlesIn{ID: "SBER", Interval: "2m", Count: 30}); err == nil {
		t.Error("expected error for unsupported interval 2m")
	}
	if _, _, err := h.GetCandles(context.Background(), nil, GetCandlesIn{ID: "T", Interval: "5m", Count: 30}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected ambiguous ticker error for raw 'T', got %v", err)
	}
}

func TestGetMarketStatusAndScanIntradaySignalsTools(t *testing.T) {
	now := time.Date(2026, 12, 7, 14, 0, 0, 0, signals.MoscowLocation())
	f := &tinvesttest.Fake{
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			var list []*investapi.GetTradingStatusResponse
			for _, uid := range r.GetInstrumentId() {
				list = append(list, &investapi.GetTradingStatusResponse{
					InstrumentUid:           uid,
					TradingStatus:           investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING,
					ApiTradeAvailableFlag:   true,
					LimitOrderAvailableFlag: true,
				})
			}
			return &investapi.GetTradingStatusesResponse{TradingStatuses: list}, nil
		},
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{TotalAmountPortfolio: money("rub", 50126)}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{Money: []*investapi.MoneyValue{money("rub", 50126)}}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetOpsByCursorFunc: func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			return &investapi.GetOperationsByCursorResponse{}, nil
		},
		GetCandlesFunc: func(context.Context, *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			return &investapi.GetCandlesResponse{}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			return &investapi.GetOrderBookResponse{InstrumentUid: r.GetInstrumentId()}, nil
		},
	}

	h := testSignalHandlers(t, f, now)

	// Пустой ids -> весь INSTRUMENT_WHITELIST (SBER + Т-Технологии по UID).
	_, stOut, err := h.GetMarketStatus(context.Background(), nil, GetMarketStatusIn{})
	if err != nil {
		t.Fatalf("GetMarketStatus failed: %v", err)
	}
	if !stOut.MarketOpen || stOut.SessionPhase != signals.PhaseMain || !stOut.EntryWindowOpen || len(stOut.Instruments) != 2 {
		t.Fatalf("unexpected market status: %+v", stOut)
	}
	for _, item := range stOut.Instruments {
		if !item.TradableNow || !item.NormalTrading {
			t.Errorf("instrument should be tradable now: %+v", item)
		}
	}

	_, scanOut, err := h.ScanIntradaySignals(context.Background(), nil, ScanIntradaySignalsIn{})
	if err != nil {
		t.Fatalf("ScanIntradaySignals failed: %v", err)
	}
	if !scanOut.OK || len(scanOut.Tickers) != 2 || scanOut.AccountID != "2306508045" {
		t.Fatalf("unexpected ScanIntradaySignals output: %+v", scanOut)
	}
}
