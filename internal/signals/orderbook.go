package signals

import (
	"math"
	"sort"
)

// BookLevel — один ценовой уровень биржевого стакана (цена за 1 бумагу в ₽ и объём в лотах).
type BookLevel struct {
	Price float64 `json:"price"`
	Lots  int64   `json:"lots"`
}

// OrderBookMetrics — микроструктурные метрики стакана.
type OrderBookMetrics struct {
	Valid                   bool    `json:"valid"`
	BestBid                 float64 `json:"best_bid"`
	BestAsk                 float64 `json:"best_ask"`
	MidPrice                float64 `json:"mid_price"`
	SpreadBps               float64 `json:"spread_bps"`
	BidVolTop5              int64   `json:"bid_vol_top5"`
	AskVolTop5              int64   `json:"ask_vol_top5"`
	AskNotionalPerShareTop5 float64 `json:"-"`
	Imbalance               float64 `json:"imbalance"`
}

// ComputeOrderBookMetrics рассчитывает best_bid, best_ask, spread_bps, объём
// топ-5 уровней и дисбаланс (bid-ask)/(bid+ask) с защитой от пустого или
// перекрещённого стакана (best_bid <= 0, best_ask <= 0, best_ask < best_bid).
func ComputeOrderBookMetrics(bids, asks []BookLevel) OrderBookMetrics {
	cleanBids := make([]BookLevel, 0, len(bids))
	for _, b := range bids {
		if isValidPositive(b.Price) && b.Lots > 0 {
			cleanBids = append(cleanBids, b)
		}
	}
	sort.Slice(cleanBids, func(i, j int) bool {
		return cleanBids[i].Price > cleanBids[j].Price
	})

	cleanAsks := make([]BookLevel, 0, len(asks))
	for _, a := range asks {
		if isValidPositive(a.Price) && a.Lots > 0 {
			cleanAsks = append(cleanAsks, a)
		}
	}
	sort.Slice(cleanAsks, func(i, j int) bool {
		return cleanAsks[i].Price < cleanAsks[j].Price
	})

	var m OrderBookMetrics
	for i := 0; i < len(cleanBids) && i < 5; i++ {
		m.BidVolTop5 += cleanBids[i].Lots
	}
	for i := 0; i < len(cleanAsks) && i < 5; i++ {
		m.AskVolTop5 += cleanAsks[i].Lots
		m.AskNotionalPerShareTop5 += cleanAsks[i].Price * float64(cleanAsks[i].Lots)
	}
	if totalVol := m.BidVolTop5 + m.AskVolTop5; totalVol > 0 {
		imb := float64(m.BidVolTop5-m.AskVolTop5) / float64(totalVol)
		if !math.IsNaN(imb) && !math.IsInf(imb, 0) {
			m.Imbalance = imb
		}
	}

	if len(cleanBids) == 0 || len(cleanAsks) == 0 {
		return m
	}
	bestBid := cleanBids[0].Price
	bestAsk := cleanAsks[0].Price
	if bestAsk < bestBid {
		return m
	}

	mid := (bestBid + bestAsk) / 2.0
	if !isValidPositive(mid) {
		return m
	}
	spreadBps := ((bestAsk - bestBid) / mid) * 10_000.0
	if math.IsNaN(spreadBps) || math.IsInf(spreadBps, 0) || spreadBps < 0 {
		return m
	}

	m.Valid = true
	m.BestBid = bestBid
	m.BestAsk = bestAsk
	m.MidPrice = mid
	m.SpreadBps = spreadBps
	return m
}
