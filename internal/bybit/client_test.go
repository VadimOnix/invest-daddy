package bybit_test

import (
	"context"
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybit/bybittest"
)

func TestDecimalQuantization(t *testing.T) {
	if dec := bybit.StepDecimals("0.0100"); dec != 2 {
		t.Errorf("StepDecimals(0.0100)=%d want 2", dec)
	}
	if dec := bybit.StepDecimals("1e-5"); dec != 5 {
		t.Errorf("StepDecimals(1e-5)=%d want 5", dec)
	}
	if !bybit.IsMultipleOfStep(0.3, 0.1) {
		t.Error("0.3 must be multiple of 0.1 (IEEE-754 drift)")
	}
	if bybit.IsMultipleOfStep(0.35, 0.1) {
		t.Error("0.35 must NOT be multiple of 0.1")
	}

	inst := bybit.Instrument{TickSize: 0.1, TickSizeStr: "0.1", QtyStep: 0.001, QtyStepStr: "0.001"}
	pf, ps, err := bybit.QuantizePrice(47751.26, inst)
	if err != nil || ps != "47751.3" || math.Abs(pf-47751.3) > 1e-9 {
		t.Errorf("QuantizePrice got %v %q %v", pf, ps, err)
	}
	qf, qs, err := bybit.QuantizeQty(0.1239, inst)
	if err != nil || qs != "0.123" || math.Abs(qf-0.123) > 1e-9 {
		t.Errorf("QuantizeQty got %v %q %v", qf, qs, err)
	}
}

func TestClientAuthReadTradeAndRetry(t *testing.T) {
	f := bybittest.NewDefaultFake()
	f.RateLimitOnce = true
	_, cl := f.Start(t)
	ctx := context.Background()

	// SyncTime + GET retry on 10006
	if _, err := cl.SyncTime(ctx); err != nil {
		t.Fatalf("SyncTime: %v", err)
	}

	wb, err := cl.GetWalletBalance(ctx)
	if err != nil {
		t.Fatalf("GetWalletBalance: %v", err)
	}
	if wb.TotalEquity != 10000 || wb.TotalAvailableBalance != 9500 {
		t.Errorf("wallet mismatch: %+v", wb)
	}

	info, err := cl.GetAPIKeyInfo(ctx, false)
	if err != nil {
		t.Fatalf("GetAPIKeyInfo RO: %v", err)
	}
	if info.UserID != "12345678" || info.ReadOnly != 1 {
		t.Errorf("ro key info: %+v", info)
	}

	infoTr, err := cl.GetAPIKeyInfo(ctx, true)
	if err != nil {
		t.Fatalf("GetAPIKeyInfo Trade: %v", err)
	}
	if infoTr.ReadOnly != 0 {
		t.Errorf("trade key info should have ReadOnly=0, got %+v", infoTr)
	}

	// PlaceOrder uses TRADE key and exact JSON signing
	resp, err := cl.PlaceOrder(ctx, bybit.PlaceOrderReq{
		Category:    bybit.CategoryLinear,
		Symbol:      "BTCUSDT",
		Side:        bybit.SideBuy,
		OrderType:   bybit.OrderTypeLimit,
		Qty:         "0.010",
		Price:       "49000.0",
		TimeInForce: bybit.TIFPostOnly,
		OrderLinkID: "test-link-1",
	})
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if resp.OrderID == "" || resp.OrderLinkID != "test-link-1" {
		t.Errorf("PlaceOrder resp: %+v", resp)
	}
	if len(f.PlacedOrders) != 1 {
		t.Fatalf("placed orders=%d want 1", len(f.PlacedOrders))
	}
}

func TestClientDefinitiveVsAmbiguousErrors(t *testing.T) {
	f := bybittest.NewDefaultFake()
	_, cl := f.Start(t)
	ctx := context.Background()

	// Definitive: insufficient balance (110007)
	f.PlaceOrderErrCode = 110007
	f.PlaceOrderErrMsg = "ab not enough"
	_, err := cl.PlaceOrder(ctx, bybit.PlaceOrderReq{Category: bybit.CategoryLinear, Symbol: "BTCUSDT"})
	if err == nil || !bybit.IsDefinitiveRejection(err) {
		t.Fatalf("110007 must be definitive rejection, got %v", err)
	}

	// Ambiguous: HTTP 502 (server error — order may have reached matching engine!)
	f.PlaceOrderErrCode = 0
	f.PlaceOrderHTTP = 502
	_, err = cl.PlaceOrder(ctx, bybit.PlaceOrderReq{Category: bybit.CategoryLinear, Symbol: "BTCUSDT"})
	if err == nil || bybit.IsDefinitiveRejection(err) {
		t.Fatalf("HTTP 502 must be ambiguous (NOT definitive), got %v", err)
	}
	if len(f.PlacedOrders) != 0 {
		t.Errorf("must never retry POST PlaceOrder, got %d", len(f.PlacedOrders))
	}
}

func TestInstrumentCachePersistenceAndSafety(t *testing.T) {
	f := bybittest.NewDefaultFake()
	_, cl := f.Start(t)
	ctx := context.Background()

	dir := t.TempDir()
	path := filepath.Join(dir, "bybit_inst.json")

	var calls atomic.Int32
	c := bybit.NewInstrumentCache(path, time.Hour, func(ctx context.Context) ([]bybit.Instrument, error) {
		calls.Add(1)
		return bybit.FetchAllInstruments(cl)(ctx)
	})
	if err := c.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d want 1", calls.Load())
	}
	lin, ok := c.Resolve(bybit.CategoryLinear, "btcusdt")
	if !ok || lin.TickSize != 0.1 || lin.QtyStep != 0.001 || lin.FundingIntervalMin != 480 {
		t.Fatalf("resolved linear BTCUSDT: ok=%v %+v", ok, lin)
	}
	sp, ok := c.Resolve(bybit.CategorySpot, "XAUTUSDT")
	if !ok || sp.MinNotional != 5 {
		t.Fatalf("resolved spot XAUTUSDT: ok=%v %+v", ok, sp)
	}

	// New cache instance loads directly from disk without network call!
	c2 := bybit.NewInstrumentCache(path, time.Hour, func(ctx context.Context) ([]bybit.Instrument, error) {
		t.Fatal("should have loaded fresh cache from disk")
		return nil, nil
	})
	if err := c2.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := c2.Resolve(bybit.CategoryLinear, "ETHUSDT"); !ok {
		t.Fatal("disk cache missing ETHUSDT")
	}
}
