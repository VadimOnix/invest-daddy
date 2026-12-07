package bybitstrategy

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybit/bybittest"
	"github.com/VadimOnix/invest-daddy/internal/bybitrisk"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/risk"
)

func synthKlines(startPx, dailyDrift float64, days int, end time.Time) []bybit.Kline {
	ks := make([]bybit.Kline, 0, days)
	px := startPx
	base := end.AddDate(0, 0, -days).Truncate(24 * time.Hour)
	for i := 0; i < days; i++ {
		o := px
		// Лёгкая детерминированная осцилляция, чтобы RV20 и ATR14 были реалистичными
		wiggle := 0.008 * math.Sin(float64(i)*1.3)
		c := o * (1.0 + dailyDrift + wiggle)
		h := math.Max(o, c) * 1.015
		l := math.Min(o, c) * 0.985
		ks = append(ks, bybit.Kline{
			StartTimeMS: base.AddDate(0, 0, i).UnixMilli(),
			Open:        o, High: h, Low: l, Close: c, Volume: 1000, Turnover: 1000 * c,
		})
		px = c
	}
	return ks
}

func synthFunding(sym string, rate float64, count, intervalHours int, end time.Time) []bybit.FundingRatePoint {
	pts := make([]bybit.FundingRatePoint, 0, count)
	for i := 0; i < count; i++ {
		t := end.Add(-time.Duration(count-i) * time.Duration(intervalHours) * time.Hour)
		pts = append(pts, bybit.FundingRatePoint{Symbol: sym, TimestampMS: t.UnixMilli(), Rate: rate})
	}
	return pts
}

func testBybitCfg(dir string) config.BybitConfig {
	return config.BybitConfig{
		Enabled:               true,
		Env:                   "demo",
		TradingEnabled:        true,
		KillSwitchFile:        filepath.Join(dir, "ks"),
		Whitelist:             map[string]struct{}{"BTCUSDT": {}, "ETHUSDT": {}, "SOLUSDT": {}, "XAUTUSDT": {}},
		MaxOrderUSDT:          3000,
		MaxPositionShare:      0.28,
		MaxGrossLeverage:      1.35,
		MaxLeverage:           2.0,
		MaxOrdersPerDay:       30,
		MaxTurnoverPerDayUSDT: 20000,
		MaxPriceDeviationPct:  3.0,
		MaxDailyLossPct:       3.0,
		MaxDrawdownPct:        12.0,
		AllowShorts:           true,
		Strategy: config.BybitStrategyConfig{
			Universe:       []string{"BTCUSDT", "ETHUSDT", "SOLUSDT", "XAUTUSDT"},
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
}

func TestIndicatorsAndFundingIntervalAccuracy(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	ks := synthKlines(100, 0.005, 80, now)

	// 8h funding: rate 0.0002 -> 0.0002 * 3 * 365 = 21.9% APR
	f8 := synthFunding("BTCUSDT", 0.0002, 30, 8, now)
	m8 := ComputeAssetMetrics("BTCUSDT", ks, f8, 480, ks[len(ks)-1].Close, ks[len(ks)-1].Close, 0.0002)
	if !m8.Valid {
		t.Fatal("metrics must be valid")
	}
	if math.Abs(m8.FundingAPR7d-0.219) > 0.001 {
		t.Errorf("8h FundingAPR7d=%.4f want 0.219", m8.FundingAPR7d)
	}
	if m8.CompositeScore <= 0 || m8.EMA20 <= m8.EMA50 {
		t.Errorf("uptrend should have positive score and EMA20>EMA50: %+v", m8)
	}

	// 4h funding (like XAUTUSDT): rate 0.0001 -> 0.0001 * 6 * 365 = 21.9% APR!
	f4 := synthFunding("XAUTUSDT", 0.0001, 50, 4, now)
	m4 := ComputeAssetMetrics("XAUTUSDT", ks, f4, 240, ks[len(ks)-1].Close, ks[len(ks)-1].Close, 0.0001)
	if math.Abs(m4.FundingAPR7d-0.219) > 0.001 {
		t.Errorf("4h FundingAPR7d=%.4f want 0.219 (6x/day)", m4.FundingAPR7d)
	}
}

func TestSmoothDrawdownScaleMonotonic(t *testing.T) {
	prev := 1.1
	for dd := 0.0; dd <= 0.15; dd += 0.01 {
		sc := SmoothDrawdownScale(dd, 0.03, 0.12, 0.35)
		if sc > prev+1e-12 {
			t.Fatalf("non-monotonic at dd=%.2f: %v > %v", dd, sc, prev)
		}
		prev = sc
	}
	if sc := SmoothDrawdownScale(0.02, 0.03, 0.12, 0.35); sc != 1.0 {
		t.Errorf("dd=2%% scale=%v want 1.0", sc)
	}
	if sc := SmoothDrawdownScale(0.12, 0.03, 0.12, 0.35); math.Abs(sc-0.35) > 1e-9 {
		t.Errorf("dd=12%% scale=%v want 0.35", sc)
	}
}

func TestEvaluateBearRegimeProtectsXAUTAndOpensShorts(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	cfg := testBybitCfg(t.TempDir())

	mkInst := func(cat, sym string, tick, step float64) bybit.Instrument {
		return bybit.Instrument{Category: cat, Symbol: sym, BaseCoin: sym[:len(sym)-4], QuoteCoin: "USDT",
			Status: "Trading", TickSize: tick, TickSizeStr: "0.01", QtyStep: step, QtyStepStr: "0.001", MinOrderQty: step, MinNotional: 5}
	}

	// Crypto crashing, Gold (XAUTUSDT) downtrending slightly too — XAUT MUST NEVER be shorted!
	btcK := synthKlines(60000, -0.006, 80, now)
	ethK := synthKlines(2500, -0.007, 80, now)
	solK := synthKlines(100, -0.008, 80, now)
	xautK := synthKlines(3800, -0.002, 80, now)

	assets := map[string]AssetMarketInput{}
	for sym, ks := range map[string][]bybit.Kline{"BTCUSDT": btcK, "ETHUSDT": ethK, "SOLUSDT": solK, "XAUTUSDT": xautK} {
		last := ks[len(ks)-1].Close
		met := ComputeAssetMetrics(sym, ks, synthFunding(sym, 0.00005, 30, 8, now), 480, last, last, 0.00005)
		assets[sym] = AssetMarketInput{
			Symbol:     sym,
			Metrics:    met,
			LinearInst: mkInst(bybit.CategoryLinear, sym, 0.01, 0.001),
			HasLinear:  true,
			SpotInst:   mkInst(bybit.CategorySpot, sym, 0.01, 0.001),
			HasSpot:    true,
			LinearBook: bybit.Orderbook{BestBid: last * 0.9999, BestAsk: last * 1.0001},
		}
	}

	plan := Evaluate(cfg, EvalInput{
		Now:        now,
		EquityUSDT: 10000,
		Assets:     assets,
		Holdings:   map[string]CurrentHolding{},
	})

	if plan.Regime != RegimeBear {
		t.Fatalf("regime=%s want BEAR", plan.Regime)
	}
	if !plan.Actionable || len(plan.Actions) == 0 {
		t.Fatal("expected actionable short entries in BEAR regime")
	}
	for _, a := range plan.Assets {
		if a.Symbol == SafeHavenSymbol && a.TargetDirWeight < 0 {
			t.Fatalf("XAUTUSDT must NEVER be shorted, got weight=%v", a.TargetDirWeight)
		}
	}
	for _, act := range plan.Actions {
		if act.Symbol == SafeHavenSymbol && act.Side == bybit.SideSell {
			t.Fatalf("emitted short order for XAUTUSDT: %+v", act)
		}
		if act.Type == ActionOpenDirectional && act.StopLoss <= 0 {
			t.Errorf("directional entry %s missing catastrophe StopLoss", act.Symbol)
		}
		if len(act.OrderLinkID) > 36 {
			t.Errorf("OrderLinkID too long (%d): %s", len(act.OrderLinkID), act.OrderLinkID)
		}
	}
}

func TestEvaluateDeltaNeutralCarryOverlayAndStaleCancel(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	cfg := testBybitCfg(t.TempDir())

	// BTC choppy/sideways: prior mild drift keeps EMA20 > EMA50, while last bar dips just below EMA50
	// -> neither directional LONG (needs Close > EMA50) nor SHORT (needs EMA20 < EMA50) -> FLAT -> eligible for Carry!
	flatK := synthKlines(50000, 0.001, 80, now)
	flatK[len(flatK)-1].Close = flatK[len(flatK)-1].Close * 0.96
	highF := synthFunding("BTCUSDT", 0.00025, 30, 8, now) // 27.375% APR, 100% positive!

	last := flatK[len(flatK)-1].Close
	met := ComputeAssetMetrics("BTCUSDT", flatK, highF, 480, last, last, 0.00025)

	assets := map[string]AssetMarketInput{
		"BTCUSDT": {
			Symbol:     "BTCUSDT",
			Metrics:    met,
			LinearInst: bybit.Instrument{Category: bybit.CategoryLinear, Symbol: "BTCUSDT", BaseCoin: "BTC", QuoteCoin: "USDT", Status: "Trading", TickSize: 0.1, TickSizeStr: "0.1", QtyStep: 0.001, QtyStepStr: "0.001", MinOrderQty: 0.001, MinNotional: 5},
			HasLinear:  true,
			SpotInst:   bybit.Instrument{Category: bybit.CategorySpot, Symbol: "BTCUSDT", BaseCoin: "BTC", QuoteCoin: "USDT", Status: "Trading", TickSize: 0.1, TickSizeStr: "0.1", QtyStep: 0.0001, QtyStepStr: "0.0001", MinOrderQty: 0.0001, MinNotional: 5},
			HasSpot:    true,
			LinearBook: bybit.Orderbook{BestBid: last - 1, BestAsk: last + 1},
			SpotBook:   bybit.Orderbook{BestBid: last - 1, BestAsk: last + 1},
		},
	}

	// Include a 4-hour-old stale open order -> must emit Priority-1 CANCEL_STALE_ORDER!
	staleOrder := bybit.Order{
		Category: bybit.CategoryLinear, OrderID: "old-1", Symbol: "BTCUSDT", Side: bybit.SideBuy,
		Price: last - 500, Qty: 0.01, CreatedTime: now.Add(-4 * time.Hour).UnixMilli(),
	}

	plan := Evaluate(cfg, EvalInput{
		Now:        now,
		EquityUSDT: 10000,
		Assets:     assets,
		Holdings: map[string]CurrentHolding{
			"BTCUSDT": {Symbol: "BTCUSDT", OpenOrders: []bybit.Order{staleOrder}},
		},
	})

	var sawCancel, sawSpotCarry, sawLinCarry bool
	var spotQty, linQty float64
	for _, act := range plan.Actions {
		switch act.Type {
		case ActionCancelStaleOrder:
			sawCancel = true
		case ActionEnterCarry:
			if act.Category == bybit.CategorySpot && act.Side == bybit.SideBuy {
				sawSpotCarry = true
				spotQty = act.Qty
			}
			if act.Category == bybit.CategoryLinear && act.Side == bybit.SideSell {
				sawLinCarry = true
				linQty = act.Qty
			}
		}
	}
	if !sawCancel {
		t.Error("expected ActionCancelStaleOrder for 4h old order")
	}
	if !sawSpotCarry || !sawLinCarry {
		t.Fatalf("expected paired Spot Buy + Linear Short carry actions, got %+v", plan.Actions)
	}
	if math.Abs(spotQty-linQty) > 1e-9 {
		t.Errorf("carry legs MUST have identical base qty (zero delta!), got spot=%v linear=%v", spotQty, linQty)
	}
}

func TestScannerAndExecutorEndToEndAgainstFakeAndPaper(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	f := bybittest.NewDefaultFake()
	// Populate uptrending BTC & XAUT klines + funding in Fake
	btcK := synthKlines(40000, 0.005, 85, now.AddDate(0, 0, -1))
	ethK := synthKlines(1500, 0.004, 85, now.AddDate(0, 0, -1))
	xautK := synthKlines(3200, 0.003, 85, now.AddDate(0, 0, -1))
	f.Klines["linear:BTCUSDT:D"] = btcK
	f.Klines["linear:ETHUSDT:D"] = ethK
	f.Klines["linear:XAUTUSDT:D"] = xautK
	f.Funding["BTCUSDT"] = synthFunding("BTCUSDT", 0.0001, 30, 8, now)
	f.Funding["ETHUSDT"] = synthFunding("ETHUSDT", 0.0001, 30, 8, now)
	f.Funding["XAUTUSDT"] = synthFunding("XAUTUSDT", 0.00005, 50, 4, now)
	// Sync ticker prices to latest kline closes so price collar passes cleanly!
	f.Tickers[bybit.CategoryLinear] = []bybit.Ticker{
		{Category: bybit.CategoryLinear, Symbol: "BTCUSDT", LastPrice: btcK[len(btcK)-1].Close, MarkPrice: btcK[len(btcK)-1].Close, FundingRate: 0.0001, FundingIntervalHour: 8},
		{Category: bybit.CategoryLinear, Symbol: "ETHUSDT", LastPrice: ethK[len(ethK)-1].Close, MarkPrice: ethK[len(ethK)-1].Close, FundingRate: 0.0001, FundingIntervalHour: 8},
		{Category: bybit.CategoryLinear, Symbol: "XAUTUSDT", LastPrice: xautK[len(xautK)-1].Close, MarkPrice: xautK[len(xautK)-1].Close, FundingRate: 0.00005, FundingIntervalHour: 4},
	}

	_, cl := f.Start(t)
	cfg := testBybitCfg(dir)
	cfg.Strategy.Universe = []string{"BTCUSDT", "ETHUSDT", "XAUTUSDT"}
	cfg.PaperTrading = true

	cache := bybit.NewInstrumentCache(filepath.Join(dir, "inst.json"), time.Hour, bybit.FetchAllInstruments(cl))
	counters, _ := risk.NewCounterStore(filepath.Join(dir, "c.json"))
	audit, _ := risk.OpenAudit(filepath.Join(dir, "a.jsonl"))
	defer audit.Close()
	eq, _ := bybitrisk.NewEquityTracker(filepath.Join(dir, "eq.json"))
	riskEng := bybitrisk.NewEngine(&cfg, counters, audit, eq)
	paper, _ := bybitrisk.NewPaperBroker(filepath.Join(dir, "paper.json"), 10000)

	scanner := &Scanner{Cfg: &cfg, Client: cl, Cache: cache, Risk: riskEng, Paper: paper, Now: func() time.Time { return now }}
	exec := &Executor{Cfg: &cfg, Client: cl, Cache: cache, Risk: riskEng, Paper: paper, Scanner: scanner}

	scan, reports, err := exec.Execute(context.Background(), false)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if scan.Plan.Regime != RegimeBull {
		t.Errorf("regime=%s want BULL", scan.Plan.Regime)
	}
	if len(reports) == 0 {
		t.Fatal("expected executed paper orders")
	}
	for _, r := range reports {
		if r.Status != "executed" {
			t.Errorf("unexpected report status=%s msg=%s (%+v)", r.Status, r.Message, r.Action)
		}
	}
	// Verify real exchange was NOT touched in paper mode!
	if len(f.PlacedOrders) != 0 {
		t.Errorf("paper mode must NOT send real orders to Bybit, got %d", len(f.PlacedOrders))
	}
	// Verify second immediate tick does NOT duplicate resting orders!
	_, reports2, err := exec.Execute(context.Background(), false)
	if err != nil {
		t.Fatalf("second Execute failed: %v", err)
	}
	if len(reports2) != 0 {
		t.Errorf("second tick must not duplicate already resting open orders, got %d reports: %+v", len(reports2), reports2)
	}
}
