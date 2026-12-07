package dfa

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
)

const (
	testDFAAccountID = "2303902779"
	uidVIS2          = "a5c36a00-ed94-494f-9b45-250e44c3862d" // ВИС 2 (IG, VIS)
	uidVIS3          = "fb6a254b-c602-44e2-9874-7f66c13f00d7" // ВИС 3 (IG, VIS — общий лимит эмитента с ВИС 2!)
	uidGLRX3         = "1789194e-3b45-47a1-9515-d052f2656bc9" // Глоракс 3 (BBB, GLRX)
	uidYNML          = "3a97deec-9b75-42ec-b801-4a7d024c800a" // Яндекс Финтех (IG, bullet 15.75%)
	uidMDSN4         = "8795bf14-9ee4-4878-9092-977bc22abd0a" // Медскан 4 (IG, monthly 17.50%)
	uidCOLDY2        = "fb5238da-4eb6-4fb4-98d9-4c1a52b3aa78" // COLDY 2 (BBB, monthly 24.00%)
	uidRUB           = "a92e2e25-a698-45cc-a781-167cf465257c"
)

func moneyVal(cur string, v float64) *investapi.MoneyValue {
	q := tinvest.FloatToQuotation(v)
	return &investapi.MoneyValue{Currency: cur, Units: q.Units, Nano: q.Nano}
}

func TestValuationAndNetYTM(t *testing.T) {
	sp, ok := Lookup(uidYNML)
	if !ok {
		t.Fatalf("uid %s not found in catalog", uidYNML)
	}
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	val, ok := EvaluateAccrual(sp, now, time.Time{})
	if !ok {
		t.Fatal("EvaluateAccrual failed")
	}
	// IssueDate 2026-09-30 -> 2026-12-07 = 68 дней накопления, Maturity 2027-04-02 = 116 дней до погашения.
	if val.DaysAccrued != 68 || val.DaysToMaturity != 116 {
		t.Fatalf("unexpected days: accrued=%d (want 68), toMat=%d (want 116)", val.DaysAccrued, val.DaysToMaturity)
	}
	if val.FairDirtyPriceRUB < 1028.0 || val.FairDirtyPriceRUB > 1031.0 {
		t.Fatalf("unexpected fair dirty price: %.2f", val.FairDirtyPriceRUB)
	}

	maxP := MaxBuyPriceForNetYTM(val, sp.MinTargetNetYTM, 20, 0.01)
	if maxP <= 1000 || maxP >= val.TotalRemainingCashRUB {
		t.Fatalf("unexpected MaxBuyPriceForNetYTM: %.2f", maxP)
	}
	simplePct, _ := NetYTMPct(sp, val, maxP, 20)
	if math.Abs(simplePct-sp.MinTargetNetYTM) > 0.05 {
		t.Fatalf("round-trip NetYTM mismatch: got %.2f%%, want ~%.2f%%", simplePct, sp.MinTargetNetYTM)
	}
	// Проверяем, что комиссия 20 bps реально снижает Net YTM по сравнению с 0 bps.
	noFeePct, _ := NetYTMPct(sp, val, maxP, 0)
	if !(noFeePct > simplePct+0.50) {
		t.Fatalf("20 bps fee must reduce Net YTM over 116d: fee20=%.2f%% vs fee0=%.2f%%", simplePct, noFeePct)
	}
}

func newTestDFAScanner(t *testing.T, f *tinvesttest.Fake, whitelist []string) *Scanner {
	t.Helper()
	m := map[string]string{
		"MCP_SECRET":              strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":        "ro-tok",
		"TINVEST_TOKEN_TRADE":     "tr-tok",
		"ALLOWED_DFA_ACCOUNT_ID":  testDFAAccountID,
		"DFA_TRADING_ENABLED":     "true",
		"DFA_ALLOW_SELL":          "false",
		"DFA_WHITELIST":           strings.Join(whitelist, ","),
		"DFA_MAX_ORDER_RUB":       "35000",
		"DFA_MAX_ISSUER_SHARE":    "0.25",
		"DFA_MAX_BBB_SHARE":       "0.20",
		"DFA_MAX_ORDERS_PER_DAY":  "16",
		"DFA_MAX_TURNOVER_PER_DAY": "180000",
		"DFA_COMMISSION_BPS":      "20",
		"DFA_MIN_SWEEP_RUB":       "2000",
		"DFA_DISTRESS_BID_PCT":    "96.0",
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	return &Scanner{
		Cfg: cfg,
		CL:  tinvest.NewClients(conn),
		Usage: func() (int, float64) {
			return 0, 0
		},
	}
}

func TestDFAScanner_LiveAccountProfile_IssuerAndBBBCaps(t *testing.T) {
	// Моделируем реальный срез «Цифрового счёта» 2303902779:
	// - RUB000UTSTOM = 43 716.63 ₽ с пустым current_price (баг T-Invest Smart Account!)
	// - ВИС 2 = 100 шт. @ 1007.00 ₽ = 100 700.00 ₽ (эмитент VIS = 61.17% > 25%)
	// - Глоракс 3 = 20 шт. @ 1010.53 ₽ = 20 210.60 ₽ (корзина BBB = 12.28%, остаток до 20% = 12 714.85 ₽)
	whitelist := []string{uidVIS3, uidYNML, uidMDSN4, uidCOLDY2}
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				// Брокер на AccountType=7 может не включить RUB с current_price=0 в TotalAmountPortfolio
				TotalAmountPortfolio: moneyVal("rub", 120910.60),
				Positions: []*investapi.PortfolioPosition{
					{
						InstrumentUid:  uidRUB,
						Ticker:         "RUB000UTSTOM",
						InstrumentType: "currency",
						Quantity:       tinvest.FloatToQuotation(43716.63),
						CurrentPrice:   &investapi.MoneyValue{}, // 0 price quirk!
					},
					{
						InstrumentUid:        uidVIS2,
						Ticker:               "NDM_VIS-PP-FIXPRCNT-12.26",
						InstrumentType:       "debt_dfa",
						Quantity:             tinvest.FloatToQuotation(100),
						AveragePositionPrice: moneyVal("rub", 1000),
						CurrentPrice:         moneyVal("rub", 1007.00),
					},
					{
						InstrumentUid:        uidGLRX3,
						Ticker:               "NDM_GLRX-PP-FIXPRCNT-06.27",
						InstrumentType:       "debt_dfa",
						Quantity:             tinvest.FloatToQuotation(20),
						AveragePositionPrice: moneyVal("rub", 1000),
						CurrentPrice:         moneyVal("rub", 1010.53),
					},
				},
			}, nil
		},
		GetOrdersFunc: func(_ context.Context, _ *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			var list []*investapi.GetTradingStatusResponse
			for _, id := range r.GetInstrumentId() {
				list = append(list, &investapi.GetTradingStatusResponse{
					InstrumentUid:           id,
					TradingStatus:           investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING,
					ApiTradeAvailableFlag:   true,
					LimitOrderAvailableFlag: true,
				})
			}
			return &investapi.GetTradingStatusesResponse{TradingStatuses: list}, nil
		},
		GetCandlesFunc: func(_ context.Context, _ *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			return &investapi.GetCandlesResponse{}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			id := r.GetInstrumentId()
			switch id {
			case uidVIS2, uidGLRX3:
				return &investapi.GetOrderBookResponse{
					Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(1001.00), Quantity: 50}},
					Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(1012.00), Quantity: 50}},
				}, nil
			case uidYNML:
				// Дисконтный Ask = 1020.00 ₽ (5 лотов) — должен сработать DFA_SNIPE_BUY!
				return &investapi.GetOrderBookResponse{
					Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(1015.00), Quantity: 20}},
					Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(1020.00), Quantity: 5}},
				}, nil
			case uidCOLDY2:
				// Пассивный стакан COLDY 2 (BBB+, 24%): bid 1000.50, ask 1025.00 — должен быть ограничен остатком корзины BBB (~12 лотов)!
				return &investapi.GetOrderBookResponse{
					Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(1000.50), Quantity: 15}},
					Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(1025.00), Quantity: 30}},
				}, nil
			default:
				return &investapi.GetOrderBookResponse{
					Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(1001.00), Quantity: 10}},
					Asks: []*investapi.Order{{Price: tinvest.FloatToQuotation(1020.00), Quantity: 20}},
				}, nil
			}
		},
	}

	sc := newTestDFAScanner(t, f, whitelist)
	// Понедельник 07.12.2026 13:30 МСК (10:30 UTC) — внутри активного окна.
	now := time.Date(2026, 12, 7, 10, 30, 0, 0, time.UTC)
	res, err := sc.ScanAt(context.Background(), now)
	if err != nil {
		t.Fatalf("ScanAt failed: %v", err)
	}

	if math.Abs(res.TotalRUB-164627.23) > 0.02 {
		t.Fatalf("TotalRUB must include RUB000UTSTOM (0 price fix): got %.2f, want 164627.23", res.TotalRUB)
	}
	if math.Abs(res.GrossFreeRUB-43716.63) > 0.02 {
		t.Fatalf("GrossFreeRUB mismatch: got %.2f, want 43716.63", res.GrossFreeRUB)
	}
	if len(res.UpcomingRedemptions) == 0 {
		t.Fatalf("expected UpcomingRedemptions to report ВИС 2 maturing in Dec 2026")
	}
	if !res.Actionable || len(res.Signals) == 0 {
		t.Fatalf("expected actionable signals, got reasons=%v", res.Reasons)
	}

	// 1. ВИС 3 обязан быть заблокирован по лимиту эмитента VIS (ВИС 2 уже занимает 61.17% > 25%).
	for _, sg := range res.Signals {
		if sg.UID == uidVIS3 {
			t.Fatalf("ВИС 3 must be blocked by issuer_cap_reached, but got signal: %+v", sg)
		}
	}
	var vis3Found bool
	for _, c := range res.Candidates {
		if c.UID == uidVIS3 {
			vis3Found = true
			if c.Eligible {
				t.Fatalf("ВИС 3 must not be eligible while ВИС 2 holds 61%% of account")
			}
		}
	}
	if !vis3Found {
		t.Fatal("ВИС 3 missing from candidates")
	}

	// 2. Первый сигнал обязан быть DFA_SNIPE_BUY на Яндекс Финтех (5 лотов @ 1020.00 ₽).
	first := res.Signals[0]
	if first.Type != SignalDFASnipeBuy || first.UID != uidYNML || first.SuggestedLots != 5 {
		t.Fatalf("expected first signal DFA_SNIPE_BUY 5 lots on YNML, got %+v", first)
	}

	// 3. Суммарная предложенная покупка BBB+ (COLDY 2) не должна превышать остаток 20%-й корзины (~12 714.85 ₽).
	var bbbSuggestedRUB float64
	var totalRequiredCash float64
	for _, sg := range res.Signals {
		if sg.Direction == "buy" {
			totalRequiredCash += sg.RequiredCashRUB
			if sg.Tier == TierBBB {
				bbbSuggestedRUB += float64(sg.SuggestedLots) * sg.SuggestedLimitPrice
			}
		}
	}
	if bbbSuggestedRUB <= 0 {
		t.Fatalf("expected COLDY 2 (BBB+) passive buy allocation within remaining BBB bucket")
	}
	if (20210.60+bbbSuggestedRUB)/res.TotalRUB > 0.2001 {
		t.Fatalf("BBB bucket cap violated: existing 20210.60 + new %.2f exceeds 20%% of %.2f", bbbSuggestedRUB, res.TotalRUB)
	}
	if totalRequiredCash > res.GrossFreeRUB+0.01 {
		t.Fatalf("allocated cash %.2f exceeds free RUB %.2f", totalRequiredCash, res.GrossFreeRUB)
	}
}

func TestDFAScanner_NightCancelBeforeExCoupon_AndDistressAlert(t *testing.T) {
	whitelist := []string{uidMDSN4}
	orderTime := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(_ context.Context, _ *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: moneyVal("rub", 40000),
				Positions: []*investapi.PortfolioPosition{
					{
						InstrumentUid:  uidRUB,
						Ticker:         "RUB000UTSTOM",
						InstrumentType: "currency",
						Quantity:       tinvest.FloatToQuotation(20000),
					},
					{
						InstrumentUid:  uidGLRX3,
						Ticker:         "NDM_GLRX-PP-FIXPRCNT-06.27",
						InstrumentType: "debt_dfa",
						Quantity:       tinvest.FloatToQuotation(20),
						CurrentPrice:   moneyVal("rub", 1000),
					},
				},
			}, nil
		},
		GetOrdersFunc: func(_ context.Context, _ *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{
				Orders: []*investapi.OrderState{
					{
						OrderId:               "ord-dfa-night-1",
						InstrumentUid:         uidMDSN4,
						Direction:             investapi.OrderDirection_ORDER_DIRECTION_BUY,
						ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
						LotsRequested:         10,
						LotsExecuted:          0,
						InitialSecurityPrice:  moneyVal("rub", 1005.00),
						OrderDate:             timestamppb.New(orderTime),
					},
				},
			}, nil
		},
		GetTradingStatusesFunc: func(_ context.Context, _ *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			return &investapi.GetTradingStatusesResponse{}, nil
		},
		GetCandlesFunc: func(_ context.Context, _ *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			return &investapi.GetCandlesResponse{}, nil
		},
		GetOrderBookFunc: func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			if r.GetInstrumentId() == uidGLRX3 {
				// Просадка BestBid удерживаемой бумаги ниже 960 ₽ (96% номинала) -> критический алерт!
				return &investapi.GetOrderBookResponse{
					Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(915.00), Quantity: 10}},
				}, nil
			}
			return &investapi.GetOrderBookResponse{
				Bids: []*investapi.Order{{Price: tinvest.FloatToQuotation(1004.00), Quantity: 10}},
			}, nil
		},
	}

	sc := newTestDFAScanner(t, f, whitelist)
	// 20:30 МСК (17:30 UTC) — окно снятия заявок перед ночью / отсечкой купонов.
	now := time.Date(2026, 12, 7, 17, 30, 0, 0, time.UTC)
	res, err := sc.ScanAt(context.Background(), now)
	if err != nil {
		t.Fatalf("ScanAt failed: %v", err)
	}
	if !res.NightCancelWindow || res.ActiveWindow {
		t.Fatalf("expected NightCancelWindow=true, ActiveWindow=false at 20:30 MSK")
	}
	if len(res.Signals) != 2 {
		t.Fatalf("expected 2 signals (DFA_DISTRESS_ALERT + DFA_STALE_ORDER), got %+v", res.Signals)
	}
	if res.Signals[0].Type != SignalDFADistressAlert || res.Signals[0].Urgency != "critical" {
		t.Fatalf("expected critical DFA_DISTRESS_ALERT first, got %+v", res.Signals[0])
	}
	if res.Signals[1].Type != SignalDFAStaleOrder || res.Signals[1].OrderID != "ord-dfa-night-1" {
		t.Fatalf("expected DFA_STALE_ORDER for ord-dfa-night-1 second, got %+v", res.Signals[1])
	}
}
