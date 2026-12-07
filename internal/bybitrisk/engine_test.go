package bybitrisk

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/risk"
)

func testEnv(t *testing.T) (*Engine, *config.BybitConfig, *risk.Audit, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.BybitConfig{
		Enabled:               true,
		Env:                   "demo",
		TradingEnabled:        true,
		AllowedUID:            "uid-1",
		KillSwitchFile:        filepath.Join(dir, "ks"),
		Whitelist:             map[string]struct{}{"BTCUSDT": {}, "ETHUSDT": {}},
		MaxOrderUSDT:          2000,
		MaxPositionShare:      0.28,
		MaxGrossLeverage:      1.35,
		MaxLeverage:           2.0,
		MaxOrdersPerDay:       10,
		MaxTurnoverPerDayUSDT: 8000,
		MaxPriceDeviationPct:  3.0,
		MaxDailyLossPct:       3.0,
		MaxDrawdownPct:        12.0,
		AllowShorts:           true,
	}
	counters, err := risk.NewCounterStore(filepath.Join(dir, "counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	audit, err := risk.OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audit.Close() })
	eq, err := NewEquityTracker(filepath.Join(dir, "eq.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, counters, audit, eq)
	eng.today = func() string { return "2026-12-07" }
	return eng, cfg, audit, dir
}

func btcLinear() bybit.Instrument {
	return bybit.Instrument{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", BaseCoin: "BTC", QuoteCoin: "USDT",
		Status: "Trading", TickSize: 0.1, QtyStep: 0.001, MinOrderQty: 0.001, MaxOrderQty: 100, MinNotional: 5,
	}
}

func baseSnap() AccountSnapshot {
	return AccountSnapshot{
		AccountUID:          "uid-1",
		TotalEquityUSDT:     10000,
		AvailableMarginUSDT: 9000,
		FreeUSDT:            9000,
		LinearSignedQty:     map[string]float64{},
		LinearValueUSDT:     map[string]float64{},
		SpotBalance:         map[string]float64{},
		SpotValueUSDT:       map[string]float64{},
	}
}

func TestRiskGuardsComprehensive(t *testing.T) {
	eng, cfg, _, _ := testEnv(t)
	inst := btcLinear()
	snap := baseSnap()

	valid := OrderIntent{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideBuy,
		OrderType: bybit.OrderTypeLimit, TimeInForce: bybit.TIFPostOnly,
		Qty: 0.02, Price: 50000, RefPrice: 50000, // $1000 notional (10% equity)
	}

	// 1. Valid order passes & reserves counter
	res, err := eng.CheckOrder(valid, inst, snap)
	if err != nil {
		t.Fatalf("valid order failed: %v", err)
	}
	if res.NotionalUSDT != 1000 {
		t.Errorf("notional=%v want 1000", res.NotionalUSDT)
	}
	_ = res.Release()

	// 2. Wrong UID blocked
	badUID := snap
	badUID.AccountUID = "wrong-uid"
	if _, err := eng.CheckOrder(valid, inst, badUID); !errors.Is(err, ErrUIDMismatch) {
		t.Errorf("want ErrUIDMismatch, got %v", err)
	}

	// 3. Not whitelisted blocked
	solInst := inst
	solInst.Symbol = "SOLUSDT"
	solIn := valid
	solIn.Symbol = "SOLUSDT"
	if _, err := eng.CheckOrder(solIn, solInst, snap); !errors.Is(err, ErrNotWhitelisted) {
		t.Errorf("want ErrNotWhitelisted, got %v", err)
	}

	// 4. Market order forbidden
	mkt := valid
	mkt.OrderType = bybit.OrderTypeMarket
	if _, err := eng.CheckOrder(mkt, inst, snap); !errors.Is(err, ErrInvalidOrder) {
		t.Errorf("want ErrInvalidOrder for Market, got %v", err)
	}

	// 5. Fat-finger price collar (>3% away)
	fat := valid
	fat.Price = 53000 // +6%
	if _, err := eng.CheckOrder(fat, inst, snap); !errors.Is(err, ErrPriceCollar) {
		t.Errorf("want ErrPriceCollar, got %v", err)
	}

	// 6. Tick/qty step violation
	badTick := valid
	badTick.Price = 50000.05
	if _, err := eng.CheckOrder(badTick, inst, snap); !errors.Is(err, ErrInvalidOrder) {
		t.Errorf("want ErrInvalidOrder for bad tick, got %v", err)
	}

	// 7. MaxOrderUSDT exceeded ($2500 > $2000)
	big := valid
	big.Qty = 0.05
	if _, err := eng.CheckOrder(big, inst, snap); !errors.Is(err, ErrOrderTooBig) {
		t.Errorf("want ErrOrderTooBig, got %v", err)
	}

	// 8. MaxPositionShare exceeded (already hold 0.05 BTC = $2500, adding $1000 -> 35% > 28%)
	sShare := baseSnap()
	sShare.LinearSignedQty["BTCUSDT"] = 0.05
	sShare.LinearValueUSDT["BTCUSDT"] = 2500
	if _, err := eng.CheckOrder(valid, inst, sShare); !errors.Is(err, ErrPositionShare) {
		t.Errorf("want ErrPositionShare, got %v", err)
	}

	// 9. MaxGrossLeverage exceeded (existing ETH $13000 + new BTC $1000 = 1.40x > 1.35x)
	sGross := baseSnap()
	sGross.LinearValueUSDT["ETHUSDT"] = 13000
	if _, err := eng.CheckOrder(valid, inst, sGross); !errors.Is(err, ErrGrossLeverage) {
		t.Errorf("want ErrGrossLeverage, got %v", err)
	}

	// 10. Short forbidden when AllowShorts=false, EXCEPT when 1:1 hedged by Spot (Funding Carry!)
	cfg.AllowShorts = false
	shortIn := valid
	shortIn.Side = bybit.SideSell
	if _, err := eng.CheckOrder(shortIn, inst, snap); !errors.Is(err, ErrShortForbidden) {
		t.Errorf("want ErrShortForbidden for unhedged short, got %v", err)
	}
	sHedged := baseSnap()
	sHedged.SpotBalance["BTC"] = 0.02
	sHedged.SpotValueUSDT["BTCUSDT"] = 1000
	resH, err := eng.CheckOrder(shortIn, inst, sHedged)
	if err != nil {
		t.Fatalf("hedged carry short must be allowed even with AllowShorts=false: %v", err)
	}
	_ = resH.Release()
	cfg.AllowShorts = true

	// 11. Leverage guard
	if err := eng.CheckLeverage("BTCUSDT", 5.0, "uid-1"); !errors.Is(err, ErrLeverageTooHigh) {
		t.Errorf("want ErrLeverageTooHigh for 5x, got %v", err)
	}
	if err := eng.CheckLeverage("BTCUSDT", 2.0, "uid-1"); err != nil {
		t.Errorf("2x leverage should pass: %v", err)
	}

	// 12. Inverted StopLoss / TakeProfit rejected
	invSL := valid
	invSL.StopLoss = 55000 // Buy with SL > price!
	if _, err := eng.CheckOrder(invSL, inst, snap); !errors.Is(err, ErrInvalidOrder) {
		t.Errorf("want ErrInvalidOrder for inverted buy StopLoss, got %v", err)
	}
	invSellSL := valid
	invSellSL.Side = bybit.SideSell
	invSellSL.StopLoss = 45000 // Sell with SL < price!
	if _, err := eng.CheckOrder(invSellSL, inst, snap); !errors.Is(err, ErrInvalidOrder) {
		t.Errorf("want ErrInvalidOrder for inverted sell StopLoss, got %v", err)
	}

	// 13. Cannot unwind spot hedge before closing linear short when AllowShorts=false
	cfg.AllowShorts = false
	spotInst := bybit.Instrument{
		Category: bybit.CategorySpot, Symbol: "BTCUSDT", BaseCoin: "BTC", QuoteCoin: "USDT",
		Status: "Trading", TickSize: 0.1, QtyStep: 0.0001, MinOrderQty: 0.0001, MinNotional: 5,
	}
	carrySnap := baseSnap()
	carrySnap.SpotBalance["BTC"] = 0.02
	carrySnap.LinearSignedQty["BTCUSDT"] = -0.02
	spotSell := OrderIntent{
		Category: bybit.CategorySpot, Symbol: "BTCUSDT", Side: bybit.SideSell,
		OrderType: bybit.OrderTypeLimit, Qty: 0.02, Price: 50000, RefPrice: 50000,
	}
	if _, err := eng.CheckOrder(spotSell, spotInst, carrySnap); !errors.Is(err, ErrShortForbidden) {
		t.Errorf("must forbid unwinding spot hedge while linear short open and AllowShorts=false, got %v", err)
	}
	cfg.AllowShorts = true
}

func TestDrawdownCircuitBreakerAllowsReduceOnly(t *testing.T) {
	eng, _, _, _ := testEnv(t)
	inst := btcLinear()

	// Seed HWM = $10,000
	eng.Equity().Observe("2026-12-06", 10000)

	// Now equity dropped to $8,700 (-13% DD >= 12% MaxDrawdownPct)
	ddSnap := baseSnap()
	ddSnap.TotalEquityUSDT = 8700
	ddSnap.AvailableMarginUSDT = 7000
	ddSnap.LinearSignedQty["BTCUSDT"] = 0.02
	ddSnap.LinearValueUSDT["BTCUSDT"] = 1000

	// New risk-increasing BUY must be BLOCKED
	buy := OrderIntent{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideBuy,
		OrderType: bybit.OrderTypeLimit, TimeInForce: bybit.TIFGTC,
		Qty: 0.01, Price: 50000, RefPrice: 50000,
	}
	if _, err := eng.CheckOrder(buy, inst, ddSnap); !errors.Is(err, ErrDrawdownCircuit) {
		t.Fatalf("want ErrDrawdownCircuit on new entry, got %v", err)
	}

	// Reduce-only SELL closing the existing 0.02 BTC long MUST BE ALLOWED!
	exit := OrderIntent{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideSell,
		OrderType: bybit.OrderTypeLimit, TimeInForce: bybit.TIFIOC,
		Qty: 0.02, Price: 49900, RefPrice: 50000, ReduceOnly: true,
	}
	res, err := eng.CheckOrder(exit, inst, ddSnap)
	if err != nil {
		t.Fatalf("reduce-only exit MUST pass during drawdown circuit breaker, got %v", err)
	}
	_ = res.Release()

	// Kill switch blocks even reduce-only (hard emergency stop)
	_ = os.WriteFile(eng.cfg.KillSwitchFile, nil, 0o600)
	if _, err := eng.CheckOrder(exit, inst, ddSnap); !errors.Is(err, ErrTradingDisabled) {
		t.Errorf("kill switch must block everything, got %v", err)
	}
}

func TestAuditFailClosed(t *testing.T) {
	eng, _, audit, _ := testEnv(t)
	_ = audit.Close() // simulate audit unavailable

	_, err := eng.CheckOrder(OrderIntent{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideBuy,
		OrderType: bybit.OrderTypeLimit, Qty: 0.01, Price: 50000, RefPrice: 50000,
	}, btcLinear(), baseSnap())
	if !errors.Is(err, risk.ErrAuditUnavailable) {
		t.Fatalf("want ErrAuditUnavailable, got %v", err)
	}
	// Counter reservation must have been rolled back!
	orders, _ := eng.Counters().Get("2026-12-07")
	if orders != 0 {
		t.Errorf("reservation leaked after audit failure: orders=%d", orders)
	}
}

func TestPaperBrokerLifecycleAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paper.json")
	pb, err := NewPaperBroker(path, 10000)
	if err != nil {
		t.Fatal(err)
	}
	pb.SetLeverage("BTCUSDT", 2.0)

	// Open 0.1 BTC linear short @ 50000 with SL @ 52000 (marketable sell crosses bid 50000)
	ord, err := pb.PlaceOrder(OrderIntent{
		Category: bybit.CategoryLinear, Symbol: "BTCUSDT", Side: bybit.SideSell,
		OrderType: bybit.OrderTypeLimit, TimeInForce: bybit.TIFGTC,
		Qty: 0.1, Price: 50000, RefPrice: 50000, StopLoss: 52000, OrderLinkID: "p1",
	}, 50000, 50001)
	if err != nil || ord.OrderStatus != "Filled" {
		t.Fatalf("paper short fill failed: %+v err=%v", ord, err)
	}

	// Price drops to 48000 -> +$200 UPL minus $2.75 fee -> equity ~ $10,197.25
	pb.MarkToMarket(map[string]float64{"BTCUSDT": 48000})
	wb := pb.WalletBalance(map[string]float64{"BTCUSDT": 48000})
	if math.Abs(wb.TotalPerpUPL-200) > 0.01 {
		t.Errorf("UPL=%.2f want 200.00", wb.TotalPerpUPL)
	}
	if wb.TotalEquity < 10190 || wb.TotalEquity > 10200 {
		t.Errorf("equity=%.2f want ~10197.25", wb.TotalEquity)
	}

	// Reload from disk and verify persistence
	pb2, err := NewPaperBroker(path, 10000)
	if err != nil {
		t.Fatal(err)
	}
	pos := pb2.Positions(map[string]float64{"BTCUSDT": 48000})
	if len(pos) != 1 || pos[0].Side != bybit.SideSell || pos[0].Size != 0.1 {
		t.Fatalf("persisted positions mismatch: %+v", pos)
	}

	// Trigger StopLoss @ 52000 -> closes position automatically!
	pb2.MarkToMarket(map[string]float64{"BTCUSDT": 52100})
	if len(pb2.Positions(map[string]float64{"BTCUSDT": 52100})) != 0 {
		t.Fatal("StopLoss should have closed the paper position")
	}
	if len(pb2.ClosedPnLs()) != 1 {
		t.Fatalf("want 1 closed PnL record, got %d", len(pb2.ClosedPnLs()))
	}
}
