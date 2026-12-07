package signals

import (
	"math"
	"testing"
)

func TestOrderBookMetricsNormalAndTop5(t *testing.T) {
	bids := []BookLevel{
		{Price: 280.00, Lots: 100},
		{Price: 279.99, Lots: 150},
		{Price: 279.98, Lots: 200},
		{Price: 279.97, Lots: 50},
		{Price: 279.96, Lots: 100}, // top-5 sum = 600
		{Price: 279.95, Lots: 9999}, // 6-й уровень не входит в top-5
	}
	asks := []BookLevel{
		{Price: 280.14, Lots: 80},
		{Price: 280.15, Lots: 120},
		{Price: 280.16, Lots: 100},
		{Price: 280.17, Lots: 50},
		{Price: 280.18, Lots: 50}, // top-5 sum = 400
		{Price: 280.19, Lots: 8888},
	}

	m := ComputeOrderBookMetrics(bids, asks)
	if !m.Valid {
		t.Fatal("expected Valid=true")
	}
	if m.BestBid != 280.00 || m.BestAsk != 280.14 {
		t.Errorf("best bid/ask = %v/%v, want 280.00/280.14", m.BestBid, m.BestAsk)
	}
	if m.BidVolTop5 != 600 || m.AskVolTop5 != 400 {
		t.Errorf("top5 vols = %d/%d, want 600/400", m.BidVolTop5, m.AskVolTop5)
	}
	// imbalance = (600 - 400) / (600 + 400) = 200 / 1000 = 0.2
	if math.Abs(m.Imbalance-0.2) > 1e-9 {
		t.Errorf("imbalance = %.6f, want 0.2", m.Imbalance)
	}
	wantMid := (280.00 + 280.14) / 2.0
	wantSpreadBps := ((280.14 - 280.00) / wantMid) * 10_000.0
	if math.Abs(m.SpreadBps-wantSpreadBps) > 1e-6 {
		t.Errorf("spread_bps = %.6f, want %.6f", m.SpreadBps, wantSpreadBps)
	}
}

func TestOrderBookMetricsEmptyZeroAndCrossed(t *testing.T) {
	cases := []struct {
		name string
		bids []BookLevel
		asks []BookLevel
	}{
		{name: "both_empty"},
		{name: "empty_asks", bids: []BookLevel{{Price: 100, Lots: 10}}},
		{name: "empty_bids", asks: []BookLevel{{Price: 100, Lots: 10}}},
		{name: "zero_bid", bids: []BookLevel{{Price: 0, Lots: 10}}, asks: []BookLevel{{Price: 100, Lots: 10}}},
		{name: "crossed_book", bids: []BookLevel{{Price: 101, Lots: 10}}, asks: []BookLevel{{Price: 100, Lots: 10}}},
		{name: "nan_price", bids: []BookLevel{{Price: math.NaN(), Lots: 10}}, asks: []BookLevel{{Price: 100, Lots: 10}}},
	}
	for _, tc := range cases {
		m := ComputeOrderBookMetrics(tc.bids, tc.asks)
		if m.Valid {
			t.Errorf("%s: expected Valid=false, got %+v", tc.name, m)
		}
		if m.SpreadBps != 0 || math.IsNaN(m.SpreadBps) || math.IsInf(m.SpreadBps, 0) {
			t.Errorf("%s: expected SpreadBps=0, got %v", tc.name, m.SpreadBps)
		}
		if math.IsNaN(m.Imbalance) || math.IsInf(m.Imbalance, 0) {
			t.Errorf("%s: non-finite Imbalance %v", tc.name, m.Imbalance)
		}
	}
}
