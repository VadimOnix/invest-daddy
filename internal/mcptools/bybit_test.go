package mcptools

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybit/bybittest"
	"github.com/VadimOnix/invest-daddy/internal/bybitrisk"
	"github.com/VadimOnix/invest-daddy/internal/bybitstrategy"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/risk"
)

func newTestBybitHandlers(t *testing.T, paperMode bool) (*BybitHandlers, *bybittest.Fake) {
	t.Helper()
	dir := t.TempDir()
	f := bybittest.NewDefaultFake()
	_, cl := f.Start(t)

	cfg := &config.BybitConfig{
		Enabled:               true,
		Env:                   "demo",
		TradingEnabled:        true,
		PaperTrading:          paperMode,
		AllowedUID:            f.UserID,
		KillSwitchFile:        filepath.Join(dir, "ks"),
		Whitelist:             map[string]struct{}{"BTCUSDT": {}, "ETHUSDT": {}, "XAUTUSDT": {}},
		MaxOrderUSDT:          2000,
		MaxPositionShare:      0.28,
		MaxGrossLeverage:      1.35,
		MaxLeverage:           2.0,
		MaxOrdersPerDay:       20,
		MaxTurnoverPerDayUSDT: 15000,
		MaxPriceDeviationPct:  3.0,
		MaxDailyLossPct:       3.0,
		MaxDrawdownPct:        12.0,
		AllowShorts:           true,
		PaperInitialUSDT:      10000,
		Strategy: config.BybitStrategyConfig{
			Universe:       []string{"BTCUSDT", "ETHUSDT", "XAUTUSDT"},
			TargetVol:      0.15,
			TopLong:        4,
			TopShort:       3,
			HoldBuffer:     2,
			RebalDeadband:  0.05,
			ATRStopMult:    4.0,
			BreadthRegime:  true,
			CarryEnabled:   true,
			CarryEntryAPR:  0.12,
			CarryExitAPR:   0.03,
			CarryMaxAlloc:  0.65,
			DDThrottleFrom: 0.03,
			DDThrottleFull: 0.12,
			DDMinScale:     0.35,
		},
	}

	cache := bybit.NewInstrumentCache(filepath.Join(dir, "inst.json"), time.Hour, bybit.FetchAllInstruments(cl))
	counters, err := risk.NewCounterStore(filepath.Join(dir, "c.json"))
	if err != nil {
		t.Fatal(err)
	}
	audit, err := risk.OpenAudit(filepath.Join(dir, "a.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audit.Close() })
	eq, err := bybitrisk.NewEquityTracker(filepath.Join(dir, "eq.json"))
	if err != nil {
		t.Fatal(err)
	}
	riskEng := bybitrisk.NewEngine(cfg, counters, audit, eq)

	var pb *bybitrisk.PaperBroker
	if paperMode {
		pb, err = bybitrisk.NewPaperBroker(filepath.Join(dir, "paper.json"), 10000)
		if err != nil {
			t.Fatal(err)
		}
	}

	sc := &bybitstrategy.Scanner{Cfg: cfg, Client: cl, Cache: cache, Risk: riskEng, Paper: pb}
	return &BybitHandlers{Cfg: cfg, Client: cl, Cache: cache, Risk: riskEng, Paper: pb, Scanner: sc}, f
}

func TestBybitMCPReadAndLiveTradeFlow(t *testing.T) {
	bh, f := newTestBybitHandlers(t, false)
	ctx := context.Background()

	// 1. Read account & status
	_, acc, err := bh.GetAccount(ctx, nil, struct{}{})
	if err != nil {
		t.Fatalf("GetAccount: %v", err)
	}
	if acc.Wallet.TotalEquity != 10000 || acc.APIKeyInfo == nil || acc.APIKeyInfo.UserID != "12345678" {
		t.Fatalf("unexpected account: %+v", acc)
	}

	_, st, err := bh.GetTradingStatus(ctx, nil, struct{}{})
	if err != nil || !st.TradingAllowed || st.Mode != "live_demo" {
		t.Fatalf("unexpected status: %+v err=%v", st, err)
	}

	// 2. Leverage capped at 2.0x
	if _, _, err := bh.SetLeverage(ctx, nil, BybitSetLeverageIn{Symbol: "BTCUSDT", Leverage: 10}); !errors.Is(err, bybitrisk.ErrLeverageTooHigh) {
		t.Fatalf("want ErrLeverageTooHigh, got %v", err)
	}
	if _, out, err := bh.SetLeverage(ctx, nil, BybitSetLeverageIn{Symbol: "BTCUSDT", Leverage: 2.0}); err != nil || out.Leverage != 2.0 {
		t.Fatalf("SetLeverage 2x failed: %+v err=%v", out, err)
	}

	// 3. Place valid limit order
	_, po, err := bh.PlaceOrder(ctx, nil, BybitPlaceOrderIn{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideBuy,
		Qty: 0.02, Price: 49900, TimeInForce: bybit.TIFPostOnly, StopLoss: 45000,
	})
	if err != nil || po.OrderID == "" || po.OrderLinkID == "" || po.Status != "ACCEPTED" {
		t.Fatalf("PlaceOrder failed: %+v err=%v", po, err)
	}
	if len(f.PlacedOrders) != 1 || f.PlacedOrders[0].StopLoss != "45000.0" {
		t.Fatalf("fake placed orders mismatch: %+v", f.PlacedOrders)
	}

	// 4. Risk rejection (price collar violation >3%)
	if _, _, err := bh.PlaceOrder(ctx, nil, BybitPlaceOrderIn{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideBuy,
		Qty: 0.01, Price: 40000, TimeInForce: bybit.TIFGTC,
	}); !errors.Is(err, bybitrisk.ErrPriceCollar) {
		t.Fatalf("want ErrPriceCollar, got %v", err)
	}

	// 5. Definitive rejection releases counter reservation!
	ordersBefore, _ := bh.Risk.Counters().Get(bh.Risk.Today())
	f.PlaceOrderErrCode = 110007
	f.PlaceOrderErrMsg = "insufficient balance"
	_, _, err = bh.PlaceOrder(ctx, nil, BybitPlaceOrderIn{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideBuy,
		Qty: 0.01, Price: 49900,
	})
	if err == nil {
		t.Fatal("want error on 110007")
	}
	ordersAfterDef, _ := bh.Risk.Counters().Get(bh.Risk.Today())
	if ordersAfterDef != ordersBefore {
		t.Errorf("definitive rejection must release reservation: before=%d after=%d", ordersBefore, ordersAfterDef)
	}

	// 6. Ambiguous HTTP 502 keeps reservation and returns structured OrderLinkID + Status=UNKNOWN!
	f.PlaceOrderErrCode = 0
	f.PlaceOrderHTTP = 502
	res, outUnk, err := bh.PlaceOrder(ctx, nil, BybitPlaceOrderIn{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideBuy,
		Qty: 0.01, Price: 49900, OrderLinkID: "ambig-key-1",
	})
	if err != nil {
		t.Fatalf("ambiguous outcome must return IsError result, not Go err: %v", err)
	}
	if res == nil || !res.IsError || outUnk.Status != "UNKNOWN" || outUnk.OrderLinkID != "ambig-key-1" {
		t.Fatalf("unexpected ambiguous result: res=%+v out=%+v", res, outUnk)
	}
	ordersAfterAmb, _ := bh.Risk.Counters().Get(bh.Risk.Today())
	if ordersAfterAmb != ordersBefore+1 {
		t.Errorf("ambiguous outcome MUST retain reservation: before=%d after=%d", ordersBefore, ordersAfterAmb)
	}
}

func TestBybitMCPPaperModeNeverTouchesExchange(t *testing.T) {
	bh, f := newTestBybitHandlers(t, true)
	ctx := context.Background()

	_, po, err := bh.PlaceOrder(ctx, nil, BybitPlaceOrderIn{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideBuy,
		Qty: 0.02, Price: 50050, TimeInForce: bybit.TIFGTC, StopLoss: 46000,
	})
	if err != nil || !po.Paper || po.Status != "Filled" {
		t.Fatalf("paper fill failed: %+v err=%v", po, err)
	}
	if len(f.PlacedOrders) != 0 {
		t.Fatalf("paper mode must NOT call real exchange, got %d orders", len(f.PlacedOrders))
	}

	_, pos, err := bh.GetPositions(ctx, nil, BybitPositionsIn{})
	if err != nil || len(pos.LinearPositions) != 1 || pos.LinearPositions[0].Symbol != "BTCUSDT" {
		t.Fatalf("paper positions mismatch: %+v err=%v", pos, err)
	}
}
