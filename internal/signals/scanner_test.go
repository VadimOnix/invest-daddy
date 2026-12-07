package signals

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
)

const testAccountID = "2306508045"
const uidTTech = "87db07bc-0e02-4e29-90bb-05e8ef791d7b"
const uidTMON = "498ec3ff-ef27-4729-9703-a5aac48d5789"

func moneyVal(cur string, v float64) *investapi.MoneyValue {
	q := tinvest.FloatToQuotation(v)
	return &investapi.MoneyValue{Currency: cur, Units: q.Units, Nano: q.Nano}
}

// buildPullbackCandles5m генерирует серию закрытых 5m-свечей за предыдущий и
// текущий торговый день МСК так, чтобы на последней закрытой свече выполнялись
// все условия MTF VWAP/EMA21 Pullback:
//   - close_5m > vwap_session, ema21_5m > ema50_5m
//   - low_5m касается ema21_5m / vwap_session
//   - 35 <= rsi14_5m <= 52 и rsi14_5m > prev_rsi14_5m
//   - close_5m > open_5m (бычья свеча разворота) и volume_ratio_5m >= 0.80
func buildPullbackCandles5m(now time.Time) []*investapi.HistoricCandle {
	mskNow := now.In(MoscowLocation())
	dayStart := time.Date(mskNow.Year(), mskNow.Month(), mskNow.Day(), 10, 0, 0, 0, MoscowLocation())
	prevDay := dayStart.Add(-24 * time.Hour)

	var out []*investapi.HistoricCandle
	add := func(ts time.Time, o, h, l, c float64, vol int64) {
		out = append(out, &investapi.HistoricCandle{
			Time:       timestamppb.New(ts.UTC()),
			Open:       tinvest.FloatToQuotation(o),
			High:       tinvest.FloatToQuotation(h),
			Low:        tinvest.FloatToQuotation(l),
			Close:      tinvest.FloatToQuotation(c),
			Volume:     vol,
			IsComplete: true,
		})
	}

	// Вчерашние 40 свечей: плавный рост 270 -> 278 для прогрева EMA50 < EMA21.
	for i := 0; i < 40; i++ {
		p := 270.0 + float64(i)*0.20
		add(prevDay.Add(time.Duration(i)*5*time.Minute), p-0.1, p+0.3, p-0.3, p, 1000)
	}
	// Сегодняшние первые 20 свечей (10:00..11:35 МСК): база у 279.0 с высоким объёмом
	// (формирует сессионный VWAP ~ 279.3), затем импульс к 282.5.
	for i := 0; i < 12; i++ {
		p := 278.8 + float64(i)*0.08
		add(dayStart.Add(time.Duration(i)*5*time.Minute), p-0.1, p+0.25, p-0.25, p, 3000)
	}
	for i := 12; i < 22; i++ {
		p := 279.8 + float64(i-12)*0.28
		add(dayStart.Add(time.Duration(i)*5*time.Minute), p-0.15, p+0.35, p-0.20, p, 1200)
	}
	// Откат на 9 свечей (11:50..12:30 МСК): охлаждает RSI14 в зону ~41..46 к поддержке EMA21/VWAP (~280.1).
	pullPrices := []float64{282.1, 281.7, 281.3, 280.95, 280.7, 280.5, 280.35, 280.2, 280.05}
	for idx, p := range pullPrices {
		ts := dayStart.Add(time.Duration(22+idx) * 5 * time.Minute)
		add(ts, p+0.20, p+0.25, p-0.10, p, 900)
	}
	// Последняя закрытая свеча: тест поддержки VWAP/EMA21 (Low=279.95) и бычий выкуп (Open=280.05 -> Close=280.18).
	add(dayStart.Add(31*5*time.Minute), 280.05, 280.25, 279.95, 280.18, 1600)
	return out
}

// buildUptrendCandles15m генерирует 30 закрытых 15m-свечей с ema9_15m > ema21_15m,
// close > ema21_15m и ATR14_15m% ~ 0.35% (внутри [0.15%, 1.20%]).
func buildUptrendCandles15m(now time.Time) []*investapi.HistoricCandle {
	start := now.Add(-30 * 15 * time.Minute)
	out := make([]*investapi.HistoricCandle, 0, 30)
	for i := 0; i < 30; i++ {
		p := 274.0 + float64(i)*0.22
		out = append(out, &investapi.HistoricCandle{
			Time:       timestamppb.New(start.Add(time.Duration(i) * 15 * time.Minute).UTC()),
			Open:       tinvest.FloatToQuotation(p - 0.2),
			High:       tinvest.FloatToQuotation(p + 0.5),
			Low:        tinvest.FloatToQuotation(p - 0.5),
			Close:      tinvest.FloatToQuotation(p),
			Volume:     4000,
			IsComplete: true,
		})
	}
	return out
}

func newTestScanner(t *testing.T, f *tinvesttest.Fake, envOverrides map[string]string) (*Scanner, *risk.CounterStore) {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"MCP_SECRET":               strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":         "ro-tok",
		"TINVEST_TOKEN_TRADE":      "tr-tok",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": testAccountID,
		"INSTRUMENT_WHITELIST":     "SBER," + uidTTech,
		"MAX_ORDER_RUB":            "15000",
		"MAX_POSITION_SHARE":       "0.25",
		"MAX_ORDERS_PER_DAY":       "24",
		"MAX_TURNOVER_PER_DAY":     "150000",
		"COMMISSION_BPS":           "4",
	}
	for k, v := range envOverrides {
		m[k] = v
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	cache := instruments.New(filepath.Join(dir, "inst.json"), 24*time.Hour, func(context.Context) ([]instruments.Instrument, error) {
		return []instruments.Instrument{
			{UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Name: "Сбербанк", Currency: "rub", Type: "share", Lot: 10, MinPriceIncrement: 0.01},
			// Две бумаги с одинаковым тикером "T" (AT&T USD + Т-Технологии RUB) — проверка защиты по UID!
			{UID: "uid-att-usd", Ticker: "T", ClassCode: "SPBXM", Name: "AT&T", Currency: "usd", Type: "share", Lot: 1, MinPriceIncrement: 0.01},
			{UID: uidTTech, Ticker: "T", ClassCode: "TQBR", Name: "Т-Технологии", Currency: "rub", Type: "share", Lot: 1, MinPriceIncrement: 0.2},
			{UID: uidTMON, Ticker: "TMON@", ClassCode: "SPBRU", Name: "Денежный рынок", Currency: "rub", Type: "etf", Lot: 1, MinPriceIncrement: 0.01},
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
	eng := risk.NewEngine(cfg, counters, audit)
	return NewScanner(cfg, tinvest.NewClients(conn), cache, eng), counters
}

func TestScannerBuyCandidateAndAmbiguousUIDResolution(t *testing.T) {
	now := mskDate(2026, 12, 7, 12, 30) // Понедельник 12:30 МСК (внутри 10:00..18:00)

	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio:  moneyVal("rub", 50126),
				TotalAmountCurrencies: moneyVal("rub", 50126),
			}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money: []*investapi.MoneyValue{moneyVal("rub", 50126)},
			}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetOpsByCursorFunc: func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			return &investapi.GetOperationsByCursorResponse{}, nil
		},
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			out := make([]*investapi.GetTradingStatusResponse, 0, len(r.GetInstrumentId()))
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
		GetCandlesFunc: func(_ context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			if r.GetInterval() == investapi.CandleInterval_CANDLE_INTERVAL_15_MIN {
				return &investapi.GetCandlesResponse{Candles: buildUptrendCandles15m(now)}, nil
			}
			return &investapi.GetCandlesResponse{Candles: buildPullbackCandles5m(now)}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			return &investapi.GetOrderBookResponse{
				InstrumentUid: r.GetInstrumentId(),
				Depth:         10,
				LastPrice:     tinvest.FloatToQuotation(280.75),
				Bids: []*investapi.Order{
					{Price: tinvest.FloatToQuotation(280.70), Quantity: 500},
					{Price: tinvest.FloatToQuotation(280.69), Quantity: 500},
				},
				Asks: []*investapi.Order{
					{Price: tinvest.FloatToQuotation(280.80), Quantity: 400}, // spread ~ 3.56 bps <= 6 bps
					{Price: tinvest.FloatToQuotation(280.81), Quantity: 400},
				},
			}, nil
		},
	}

	sc, _ := newTestScanner(t, f, nil)
	res, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatalf("ScanAt failed: %v", err)
	}
	if !res.OK || !res.MarketOpen || !res.EntryWindowOpen || !res.Actionable {
		t.Fatalf("expected actionable scan result, got: %+v", res)
	}
	if len(res.Signals) != 2 {
		t.Fatalf("expected 2 BUY_CANDIDATE signals (SBER and T-Tech by UID), got %d: %+v (tickers=%+v)", len(res.Signals), res.Signals, res.Tickers)
	}

	seenT := false
	for _, sig := range res.Signals {
		if sig.Type != SignalBuyCandidate || sig.Direction != "buy" {
			t.Errorf("unexpected signal type/dir: %+v", sig)
		}
		if sig.UID == uidTTech {
			seenT = true
		}
		if sig.SuggestedLots <= 0 || sig.SuggestedLimitPrice <= 0 || sig.StopPrice <= 0 || sig.TakeProfitPrice <= sig.SuggestedLimitPrice {
			t.Errorf("invalid sizing/levels on signal: %+v", sig)
		}
		// Таргет входа обязан оставаться <= 0.24 * 50126 (~12030 ₽) и оставлять запас до MAX_ORDER_RUB=15000 на продажу по TP.
		notional := float64(sig.SuggestedLots) * float64(sig.Lot) * sig.SuggestedLimitPrice
		if notional > 0.245*50126 {
			t.Errorf("entry notional %.2f exceeds safe 24%% share target", notional)
		}
		exitAtTP := float64(sig.SuggestedLots) * float64(sig.Lot) * sig.TakeProfitPrice
		if exitAtTP > 15000 {
			t.Errorf("exit notional at TP %.2f would exceed MAX_ORDER_RUB=15000", exitAtTP)
		}
	}
	if !seenT {
		t.Errorf("expected ambiguous ticker T to resolve cleanly via UID %s", uidTTech)
	}
}

func TestScannerOpenPositionExitsAndStaleOrdersBypassEntryBlocks(t *testing.T) {
	// 18:50 МСК — окно входа ДАВНО ЗАКРЫТО, плюс сработал дневной лимит убытка (-800 ₽ <= -750 ₽),
	// но выходные сигналы (STOP_LOSS, TIME_STOP_EOD, STALE_ORDER) обязаны генерироваться безусловно!
	now := mskDate(2026, 12, 7, 18, 50)

	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: moneyVal("rub", 49200),
				Positions: []*investapi.PortfolioPosition{
					{
						InstrumentUid:        "uid-sber",
						InstrumentType:       "share",
						Quantity:             tinvest.FloatToQuotation(40), // 4 лота по 10 акций
						AveragePositionPrice: moneyVal("rub", 280.00),
						CurrentPrice:         moneyVal("rub", 279.80), // не дошло до SL, но сейчас 18:50 МСК -> hard TIME_STOP_EOD!
					},
					{
						InstrumentUid:        uidTTech,
						InstrumentType:       "share",
						Quantity:             tinvest.FloatToQuotation(4), // 4 лота по 1 акции
						AveragePositionPrice: moneyVal("rub", 2600.0),
						CurrentPrice:         moneyVal("rub", 2520.0), // -3.08% -> STOP_LOSS (приоритетнее TIME_STOP_EOD)!
					},
				},
			}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money: []*investapi.MoneyValue{moneyVal("rub", 27600)},
				Securities: []*investapi.PositionsSecurities{
					{InstrumentUid: "uid-sber", Balance: 40},
					{InstrumentUid: uidTTech, Balance: 4},
				},
			}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{
				Orders: []*investapi.OrderState{
					{
						OrderId:               "ord-stale-sell-1",
						InstrumentUid:         "uid-sber",
						Direction:             investapi.OrderDirection_ORDER_DIRECTION_SELL,
						ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
						LotsRequested:         2,
						LotsExecuted:          0,
						InitialSecurityPrice:  moneyVal("rub", 283.00),
						OrderDate:             timestamppb.New(now.Add(-90 * time.Second)), // >= 60s для SELL -> STALE_ORDER!
					},
				},
			}, nil
		},
		GetOpsByCursorFunc: func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			// Зафиксированный убыток за день -850 ₽ (триггерит circuit breaker -750 ₽).
			return &investapi.GetOperationsByCursorResponse{
				Items: []*investapi.OperationItem{
					{
						Type:          investapi.OperationType_OPERATION_TYPE_BUY,
						State:         investapi.OperationState_OPERATION_STATE_EXECUTED,
						InstrumentUid: "uid-sber",
						Quantity:      100,
						Payment:       moneyVal("rub", -29000),
						Date:          timestamppb.New(now.Add(-4 * time.Hour)),
					},
					{
						Type:          investapi.OperationType_OPERATION_TYPE_SELL,
						State:         investapi.OperationState_OPERATION_STATE_EXECUTED,
						InstrumentUid: "uid-sber",
						Quantity:      100,
						Payment:       moneyVal("rub", 28150), // -850 ₽ realized
						Date:          timestamppb.New(now.Add(-3 * time.Hour)),
					},
				},
			}, nil
		},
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
		GetCandlesFunc: func(_ context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			if r.GetInterval() == investapi.CandleInterval_CANDLE_INTERVAL_15_MIN {
				return &investapi.GetCandlesResponse{Candles: buildUptrendCandles15m(now)}, nil
			}
			return &investapi.GetCandlesResponse{Candles: buildPullbackCandles5m(now)}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			if r.GetInstrumentId() == uidTTech {
				return &investapi.GetOrderBookResponse{
					InstrumentUid: uidTTech,
					Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(2520.0), Quantity: 50}},
					Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(2520.8), Quantity: 50}},
				}, nil
			}
			return &investapi.GetOrderBookResponse{
				InstrumentUid: "uid-sber",
				Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(279.80), Quantity: 200}},
				Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(279.85), Quantity: 200}},
			}, nil
		},
	}

	sc, _ := newTestScanner(t, f, nil)
	res, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatalf("ScanAt failed: %v", err)
	}
	if !res.DailyLossHalted {
		t.Errorf("expected DailyLossHalted=true (daily_pnl=%.2f)", res.DailyPnLRUB)
	}
	if res.OpenPositions != 2 || res.OpenOrders != 1 {
		t.Errorf("open_positions=%d open_orders=%d, want 2 and 1", res.OpenPositions, res.OpenOrders)
	}

	byType := map[string]Signal{}
	for _, s := range res.Signals {
		byType[s.Type+":"+s.UID] = s
	}
	if sl, ok := byType[SignalStopLoss+":"+uidTTech]; !ok {
		t.Errorf("missing STOP_LOSS for T-Tech, got signals: %+v", res.Signals)
	} else {
		// floor_to_tick(2520.0 * 0.9990, 0.2) = floor_to_tick(2517.48, 0.2) = 2517.4
		if math.Abs(sl.SuggestedLimitPrice-2517.4) > 1e-6 {
			t.Errorf("STOP_LOSS suggested_limit_price = %v, want 2517.4", sl.SuggestedLimitPrice)
		}
	}
	if eod, ok := byType[SignalTimeStopEOD+":uid-sber"]; !ok {
		t.Errorf("missing TIME_STOP_EOD for SBER at 18:50 MSK, got signals: %+v", res.Signals)
	} else {
		// Hard EOD (>= 18:48 MSK): floor_to_tick(279.80 * 0.9985, 0.01) = floor(279.3803) = 279.38
		if math.Abs(eod.SuggestedLimitPrice-279.38) > 1e-6 {
			t.Errorf("hard TIME_STOP_EOD suggested_limit_price = %v, want 279.38", eod.SuggestedLimitPrice)
		}
	}
	if stale, ok := byType[SignalStaleOrder+":uid-sber"]; !ok || stale.OrderID != "ord-stale-sell-1" {
		t.Errorf("missing STALE_ORDER for ord-stale-sell-1, got: %+v", res.Signals)
	}
}

func TestScannerBlocksNewBuysWhenExitOrderReserveLowAndIsRaceSafe(t *testing.T) {
	now := mskDate(2026, 12, 7, 12, 30)
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: moneyVal("rub", 50126),
				Positions: []*investapi.PortfolioPosition{{
					InstrumentUid:        "uid-sber",
					InstrumentType:       "share",
					Quantity:             tinvest.FloatToQuotation(40),
					AveragePositionPrice: moneyVal("rub", 280.50),
					CurrentPrice:         moneyVal("rub", 280.75),
				}},
			}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money:      []*investapi.MoneyValue{moneyVal("rub", 38900)},
				Securities: []*investapi.PositionsSecurities{{InstrumentUid: "uid-sber", Balance: 40}},
			}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetOpsByCursorFunc: func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			// Открытая сегодня покупка на 11 220 ₽ НЕ должна считаться убытком -11 220 ₽!
			return &investapi.GetOperationsByCursorResponse{
				Items: []*investapi.OperationItem{{
					Type:          investapi.OperationType_OPERATION_TYPE_BUY,
					State:         investapi.OperationState_OPERATION_STATE_EXECUTED,
					InstrumentUid: "uid-sber",
					Quantity:      40,
					Payment:       moneyVal("rub", -11220),
					Date:          timestamppb.New(now.Add(-30 * time.Minute)),
				}},
			}, nil
		},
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
		GetCandlesFunc: func(_ context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			if r.GetInterval() == investapi.CandleInterval_CANDLE_INTERVAL_15_MIN {
				return &investapi.GetCandlesResponse{Candles: buildUptrendCandles15m(now)}, nil
			}
			return &investapi.GetCandlesResponse{Candles: buildPullbackCandles5m(now)}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			return &investapi.GetOrderBookResponse{
				InstrumentUid: r.GetInstrumentId(),
				Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(280.70), Quantity: 500}},
				Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(280.80), Quantity: 500}},
			}, nil
		},
	}

	// MAX_ORDERS_PER_DAY=6 и уже израсходовано 2 -> осталось 4 слота.
	// При open_positions=1 порог резерва 2*open_positions + 2 = 4 (4 <= 4) обязан заблокировать новые BUY_CANDIDATE!
	sc, counters := newTestScanner(t, f, map[string]string{"MAX_ORDERS_PER_DAY": "6"})
	todayUTC := time.Now().UTC().Format("2006-01-02")
	if err := counters.Reserve(todayUTC, 5000, 6, 150000); err != nil {
		t.Fatal(err)
	}
	if err := counters.Reserve(todayUTC, 5000, 6, 150000); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := sc.ScanAt(context.Background(), nil, now)
			if err != nil {
				t.Errorf("concurrent ScanAt error: %v", err)
				return
			}
			if res.DailyLossHalted {
				t.Errorf("still-open buy position must not trigger false daily loss halt, got pnl=%.2f", res.DailyPnLRUB)
			}
			for _, sig := range res.Signals {
				if sig.Type == SignalBuyCandidate {
					t.Errorf("expected BUY_CANDIDATE blocked by exit order reserve, got: %+v", sig)
				}
			}
		}()
	}
	wg.Wait()
}

func TestScannerTakeProfitIntradayTimeStopAndBuyDriftStaleOrder(t *testing.T) {
	now := mskDate(2026, 12, 7, 15, 0) // 15:00 МСК

	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: moneyVal("rub", 50500),
				Positions: []*investapi.PortfolioPosition{
					{
						// SBER: вход 275.00, сейчас bid 280.70 (+2.07%) -> TAKE_PROFIT!
						InstrumentUid:        "uid-sber",
						InstrumentType:       "share",
						Quantity:             tinvest.FloatToQuotation(30),
						AveragePositionPrice: moneyVal("rub", 275.00),
						CurrentPrice:         moneyVal("rub", 280.70),
					},
					{
						// T-Tech: куплен 200 минут назад (>= 180m) по 280.60, сейчас bid 280.70 (+0.036% < +0.15%) -> TIME_STOP!
						InstrumentUid:        uidTTech,
						InstrumentType:       "share",
						Quantity:             tinvest.FloatToQuotation(4),
						AveragePositionPrice: moneyVal("rub", 280.60),
						CurrentPrice:         moneyVal("rub", 280.70),
					},
				},
			}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money: []*investapi.MoneyValue{moneyVal("rub", 40000)},
				Securities: []*investapi.PositionsSecurities{
					{InstrumentUid: "uid-sber", Balance: 30},
					{InstrumentUid: uidTTech, Balance: 4},
				},
			}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{
				Orders: []*investapi.OrderState{{
					// Свежая BUY-заявка (30s < 180s), но рынок ушёл вверх на >15 bps от лимита (279.50 vs ask 280.80 -> ~46 bps) -> STALE_ORDER!
					OrderId:               "ord-buy-drifted",
					InstrumentUid:         "uid-sber",
					Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
					ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
					LotsRequested:         1,
					LotsExecuted:          0,
					InitialSecurityPrice:  moneyVal("rub", 279.50),
					OrderDate:             timestamppb.New(now.Add(-30 * time.Second)),
				}},
			}, nil
		},
		GetOpsByCursorFunc: func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			return &investapi.GetOperationsByCursorResponse{
				Items: []*investapi.OperationItem{{
					Type:          investapi.OperationType_OPERATION_TYPE_BUY,
					State:         investapi.OperationState_OPERATION_STATE_EXECUTED,
					InstrumentUid: uidTTech,
					Quantity:      4,
					Payment:       moneyVal("rub", -1122.4),
					Date:          timestamppb.New(now.Add(-200 * time.Minute)), // 200m >= 180m
				}},
			}, nil
		},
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
		GetCandlesFunc: func(_ context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			if r.GetInterval() == investapi.CandleInterval_CANDLE_INTERVAL_15_MIN {
				return &investapi.GetCandlesResponse{Candles: buildUptrendCandles15m(now)}, nil
			}
			return &investapi.GetCandlesResponse{Candles: buildPullbackCandles5m(now)}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			return &investapi.GetOrderBookResponse{
				InstrumentUid: r.GetInstrumentId(),
				Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(280.70), Quantity: 500}},
				Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(280.80), Quantity: 500}},
			}, nil
		},
	}

	sc, _ := newTestScanner(t, f, nil)
	res, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatalf("ScanAt failed: %v", err)
	}

	seen := map[string]bool{}
	for _, s := range res.Signals {
		seen[s.Type+":"+s.UID] = true
	}
	if !seen[SignalTakeProfit+":uid-sber"] {
		t.Errorf("expected TAKE_PROFIT for uid-sber, got: %+v", res.Signals)
	}
	if !seen[SignalTimeStop+":"+uidTTech] {
		t.Errorf("expected TIME_STOP for stagnant 200m hold on %s, got: %+v", uidTTech, res.Signals)
	}
	if !seen[SignalStaleOrder+":uid-sber"] {
		t.Errorf("expected STALE_ORDER for drifted BUY order, got: %+v", res.Signals)
	}
}

func TestScannerCooldownOpsFailClosedEODBuyCancelAndRiskCap(t *testing.T) {
	now := mskDate(2026, 12, 7, 13, 0)

	var opsErr error
	var lastSellTime time.Time

	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: moneyVal("rub", 50126),
			}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money: []*investapi.MoneyValue{moneyVal("rub", 50126)},
			}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetOpsByCursorFunc: func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			if opsErr != nil {
				return nil, opsErr
			}
			if !lastSellTime.IsZero() {
				return &investapi.GetOperationsByCursorResponse{
					Items: []*investapi.OperationItem{{
						Type:          investapi.OperationType_OPERATION_TYPE_SELL,
						State:         investapi.OperationState_OPERATION_STATE_EXECUTED,
						InstrumentUid: "uid-sber",
						Quantity:      10,
						Payment:       moneyVal("rub", 2800),
						Date:          timestamppb.New(lastSellTime),
					}},
				}, nil
			}
			return &investapi.GetOperationsByCursorResponse{}, nil
		},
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
		GetCandlesFunc: func(_ context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			if r.GetInterval() == investapi.CandleInterval_CANDLE_INTERVAL_15_MIN {
				return &investapi.GetCandlesResponse{Candles: buildUptrendCandles15m(now)}, nil
			}
			return &investapi.GetCandlesResponse{Candles: buildPullbackCandles5m(now)}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			return &investapi.GetOrderBookResponse{
				InstrumentUid: r.GetInstrumentId(),
				Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(280.70), Quantity: 800}},
				Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(280.80), Quantity: 800}},
			}, nil
		},
	}

	sc, _ := newTestScanner(t, f, map[string]string{
		"INSTRUMENT_WHITELIST": "SBER",
		// Высокий нижний порог стопа 1.20% (120 bps): riskCap = 0.006 * 50126 / 0.012 = 25 063 ₽,
		// а если поднять MAX_POSITION_SHARE=0.80 и SIGNAL_TARGET_POSITION_SHARE=0.80 и MAX_ORDER_RUB=40000,
		// именно riskCap (25 063 ₽ < 40 100 ₽) ограничит размер позиции!
		"MAX_ORDER_RUB":                "40000",
		"MAX_POSITION_SHARE":           "0.80",
		"SIGNAL_TARGET_POSITION_SHARE": "0.80",
		"SIGNAL_MIN_STOP_PCT":          "1.20",
		"SIGNAL_MAX_STOP_PCT":          "1.20",
	})

	// 1. Проверка riskCap <= 0.60% * TotalRUB / (sl_bps/10000) = 25 063 ₽.
	resRisk, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(resRisk.Signals) != 1 || resRisk.Signals[0].Type != SignalBuyCandidate {
		t.Fatalf("expected 1 BUY_CANDIDATE, got: %+v", resRisk.Signals)
	}
	notional := float64(resRisk.Signals[0].SuggestedLots) * float64(resRisk.Signals[0].Lot) * resRisk.Signals[0].SuggestedLimitPrice
	if notional > 25100 {
		t.Errorf("riskCap failed to cap notional at ~25063 RUB, got %.2f RUB", notional)
	}

	// 2. 15-минутный кулдаун после закрытия позиции по SBER (10 минут назад < 15 минут).
	lastSellTime = now.Add(-10 * time.Minute)
	resCD, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(resCD.Signals) != 0 || resCD.Signals == nil {
		t.Fatalf("expected empty non-nil signals during 15m post-exit cooldown, got: %+v", resCD.Signals)
	}

	// 3. Сбой GetOperationsByCursor (не Unimplemented) -> fail-closed для новых входов.
	lastSellTime = time.Time{}
	opsErr = context.DeadlineExceeded
	resFailClosed, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if resFailClosed.EntryWindowOpen || len(resFailClosed.Signals) != 0 {
		t.Fatalf("expected fail-closed entry block on GetOperationsByCursor failure, got: %+v", resFailClosed)
	}

	// 4. Свежая BUY-заявка (10s, без дрейфа цены) в окне EOD (18:40 МСК) обязана сразу получить STALE_ORDER (cancel).
	opsErr = nil
	eodNow := mskDate(2026, 12, 7, 18, 40)
	f.GetOrdersFunc = func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
		return &investapi.GetOrdersResponse{
			Orders: []*investapi.OrderState{{
				OrderId:               "ord-buy-at-eod",
				InstrumentUid:         "uid-sber",
				Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
				ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
				LotsRequested:         2,
				LotsExecuted:          0,
				InitialSecurityPrice:  moneyVal("rub", 280.80),
				OrderDate:             timestamppb.New(eodNow.Add(-10 * time.Second)),
			}},
		}, nil
	}
	resEOD, err := sc.ScanAt(context.Background(), nil, eodNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(resEOD.Signals) != 1 || resEOD.Signals[0].Type != SignalStaleOrder || resEOD.Signals[0].OrderID != "ord-buy-at-eod" {
		t.Fatalf("expected immediate STALE_ORDER cancel for active BUY in EOD window, got: %+v", resEOD.Signals)
	}
}

func TestScannerCashParkingSweepAndUnparkOnBuyCandidate(t *testing.T) {
	now := mskDate(2026, 12, 7, 13, 30)

	var freeRUB float64 = 50126
	var parkedLots int64 = 0
	var sberSetupActive bool = false
	var ops []*investapi.OperationItem

	flatCandles := func(base time.Time, step time.Duration, n int) []*investapi.HistoricCandle {
		out := make([]*investapi.HistoricCandle, 0, n)
		start := base.Add(-time.Duration(n) * step)
		for i := 0; i < n; i++ {
			// Падающая серия ниже VWAP -> BUY_CANDIDATE не возникает.
			p := 285.0 - float64(i)*0.15
			out = append(out, &investapi.HistoricCandle{
				Time:       timestamppb.New(start.Add(time.Duration(i) * step).UTC()),
				Open:       tinvest.FloatToQuotation(p + 0.05),
				High:       tinvest.FloatToQuotation(p + 0.10),
				Low:        tinvest.FloatToQuotation(p - 0.10),
				Close:      tinvest.FloatToQuotation(p),
				Volume:     1000,
				IsComplete: true,
			})
		}
		return out
	}

	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			var positions []*investapi.PortfolioPosition
			tmonVal := float64(parkedLots) * 169.17
			if parkedLots > 0 {
				positions = append(positions, &investapi.PortfolioPosition{
					InstrumentUid:        uidTMON,
					InstrumentType:       "etf",
					Quantity:             tinvest.FloatToQuotation(float64(parkedLots)),
					CurrentPrice:         moneyVal("rub", 169.17),
					AveragePositionPrice: moneyVal("rub", 169.18),
				})
			}
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio:  moneyVal("rub", freeRUB+tmonVal),
				TotalAmountCurrencies: moneyVal("rub", freeRUB),
				TotalAmountEtf:        moneyVal("rub", tmonVal),
				Positions:             positions,
			}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			var secs []*investapi.PositionsSecurities
			if parkedLots > 0 {
				secs = append(secs, &investapi.PositionsSecurities{
					InstrumentUid: uidTMON,
					Balance:       parkedLots,
				})
			}
			return &investapi.PositionsResponse{
				Money:      []*investapi.MoneyValue{moneyVal("rub", freeRUB)},
				Securities: secs,
			}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetOpsByCursorFunc: func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			return &investapi.GetOperationsByCursorResponse{Items: ops}, nil
		},
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			out := make([]*investapi.GetTradingStatusResponse, 0, len(r.GetInstrumentId()))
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
		GetCandlesFunc: func(_ context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			if !sberSetupActive {
				if r.GetInterval() == investapi.CandleInterval_CANDLE_INTERVAL_15_MIN {
					return &investapi.GetCandlesResponse{Candles: flatCandles(now, 15*time.Minute, 30)}, nil
				}
				return &investapi.GetCandlesResponse{Candles: flatCandles(now, 5*time.Minute, 60)}, nil
			}
			if r.GetInterval() == investapi.CandleInterval_CANDLE_INTERVAL_15_MIN {
				return &investapi.GetCandlesResponse{Candles: buildUptrendCandles15m(now)}, nil
			}
			return &investapi.GetCandlesResponse{Candles: buildPullbackCandles5m(now)}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			if r.GetInstrumentId() == uidTMON {
				return &investapi.GetOrderBookResponse{
					InstrumentUid: uidTMON,
					Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(169.17), Quantity: 20_000_000}},
					Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(169.18), Quantity: 20_000_000}},
				}, nil
			}
			return &investapi.GetOrderBookResponse{
				InstrumentUid: r.GetInstrumentId(),
				Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(280.15), Quantity: 5000}},
				Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(280.18), Quantity: 5000}},
			}, nil
		},
	}

	sc, _ := newTestScanner(t, f, map[string]string{
		"INSTRUMENT_WHITELIST":       "SBER",
		"CASH_PARKING_UID":           uidTMON,
		"CASH_PARKING_BUFFER_RUB":    "200",
		"CASH_PARKING_MIN_SWEEP_RUB": "1000",
		"MAX_ORDERS_PER_DAY":         "32",
		"MAX_TURNOVER_PER_DAY":       "300000",
	})

	// 1. Нет сетапов по SBER, на счёте 50 126 ₽ кэшем -> генерируется CASH_PARK на 295 лотов TMON@ по 169.18 ₽.
	res1, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res1.Signals) != 1 || res1.Signals[0].Type != SignalCashPark {
		t.Fatalf("expected 1 CASH_PARK signal, got: %+v", res1.Signals)
	}
	if res1.Signals[0].SuggestedLots != 295 || math.Abs(res1.Signals[0].SuggestedLimitPrice-169.18) > 1e-6 {
		t.Fatalf("expected 295 lots @ 169.18, got %d @ %.4f", res1.Signals[0].SuggestedLots, res1.Signals[0].SuggestedLimitPrice)
	}

	// 2. Деньги запаркованы (295 лотов TMON@, FreeRUB = 217.90 ₽):
	//    - OpenPositions обязан быть 0 (TMON@ НЕ считается открытой интрадей-позицией);
	//    - в тишине сигналов нет (0 токенов);
	//    - в EOD-окне 18:40 МСК TMON@ НЕ продаётся по TIME_STOP_EOD!
	freeRUB = 217.90
	parkedLots = 295
	resParked, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if resParked.OpenPositions != 0 || len(resParked.Signals) != 0 || resParked.ParkedCashLots != 295 {
		t.Fatalf("expected 0 open_positions and 0 signals when parked, got open_pos=%d signals=%+v", resParked.OpenPositions, resParked.Signals)
	}
	resEODParked, err := sc.ScanAt(context.Background(), nil, mskDate(2026, 12, 7, 18, 40))
	if err != nil {
		t.Fatal(err)
	}
	if len(resEODParked.Signals) != 0 {
		t.Fatalf("TMON@ must NEVER be flattened at EOD, got signals: %+v", resEODParked.Signals)
	}

	// 3. Появляется BUY_CANDIDATE по SBER при запаркованном кэше -> рассчитывается полный сайзинг и unpark_lots по TMON@.
	sberSetupActive = true
	resBuy, err := sc.ScanAt(context.Background(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(resBuy.Signals) != 1 || resBuy.Signals[0].Type != SignalBuyCandidate {
		t.Fatalf("expected BUY_CANDIDATE funded via TMON@ unpark, got: %+v", resBuy.Signals)
	}
	bs := resBuy.Signals[0]
	if bs.UnparkUID != uidTMON || bs.UnparkLots < 60 || math.Abs(bs.UnparkLimitPrice-169.17) > 1e-6 {
		t.Fatalf("expected TMON@ unpark instructions (~65+ lots @ 169.17), got uid=%q lots=%d price=%.2f", bs.UnparkUID, bs.UnparkLots, bs.UnparkLimitPrice)
	}

	// 4. Гистерезис: после 1 закрытой сделки по SBER сегодня освободилось 12 100 ₽ (1 слот):
	//    в 15:00 МСК НЕ гоняем 1 слот обратно в TMON@, а в 18:10 МСК (после закрытия окна входов) — паркуем на ночь!
	sberSetupActive = false
	freeRUB = 12100
	parkedLots = 225
	ops = []*investapi.OperationItem{
		{
			InstrumentUid: "uid-sber",
			Type:          investapi.OperationType_OPERATION_TYPE_BUY,
			State:         investapi.OperationState_OPERATION_STATE_EXECUTED,
			Quantity:      40,
			Payment:       moneyVal("rub", -11200),
			Date:          timestamppb.New(mskDate(2026, 12, 7, 12, 0).UTC()),
		},
		{
			InstrumentUid: "uid-sber",
			Type:          investapi.OperationType_OPERATION_TYPE_SELL,
			State:         investapi.OperationState_OPERATION_STATE_EXECUTED,
			Quantity:      40,
			Payment:       moneyVal("rub", 11290),
			Date:          timestamppb.New(mskDate(2026, 12, 7, 13, 0).UTC()),
		},
	}
	resMiddaySlot, err := sc.ScanAt(context.Background(), nil, mskDate(2026, 12, 7, 15, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(resMiddaySlot.Signals) != 0 {
		t.Fatalf("expected 1 hot slot (12100 RUB) to stay in RUB during entry window after active trade, got: %+v", resMiddaySlot.Signals)
	}
	resAfter1800, err := sc.ScanAt(context.Background(), nil, mskDate(2026, 12, 7, 18, 10))
	if err != nil {
		t.Fatal(err)
	}
	if len(resAfter1800.Signals) != 1 || resAfter1800.Signals[0].Type != SignalCashPark {
		t.Fatalf("expected overnight CASH_PARK sweep after 18:00 MSK, got: %+v", resAfter1800.Signals)
	}
}
