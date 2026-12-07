// Package bybitstrategy — всепогодная количественная стратегия среднего риска для Bybit UTA:
// Breadth-Adaptive Volatility-Targeted Dual-Momentum (Long/Short + XAUT Gold)
// + Idle-Margin Delta-Neutral Funding Carry Overlay.
package bybitstrategy

import (
	"math"
	"sort"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
)

const (
	SafeHavenSymbol = "XAUTUSDT"
	minAnnualVol    = 0.06
)

// AssetMetrics — полный набор каузальных индикаторов и фандинга по одному активу.
type AssetMetrics struct {
	Symbol             string  `json:"symbol"`
	Valid              bool    `json:"valid"`
	Close              float64 `json:"close"`
	LivePrice          float64 `json:"live_price"`
	SpotPrice          float64 `json:"spot_price,omitempty"`
	BasisBps           float64 `json:"basis_bps,omitempty"`
	EMA20              float64 `json:"ema20"`
	EMA50              float64 `json:"ema50"`
	RV20               float64 `json:"rv20"`  // годовая реализованная волатильность 20д
	ATR14Pct           float64 `json:"atr14_pct"` // ATR14 в долях от цены (0.04 = 4%)
	Mom14              float64 `json:"mom14"`
	Mom30              float64 `json:"mom30"`
	Mom60              float64 `json:"mom60"`
	CompositeScore     float64 `json:"composite_score"`
	FundingAPR3d       float64 `json:"funding_apr_3d"`
	FundingAPR7d       float64 `json:"funding_apr_7d"`
	FundingPosRatio7d  float64 `json:"funding_pos_ratio_7d"`
	CurrentFundingAPR  float64 `json:"current_funding_apr"`
	FundingIntervalMin int     `json:"funding_interval_min"`
}

// ComputeAssetMetrics рассчитывает индикаторы по дневным свечам (от старых к новым)
// и истории фандинга (от старых к новым). Не допускает lookahead: при наличии >= 61 свечи
// вычисляет EMA20/EMA50, RV20, ATR14, Mom14/30/60 и точный аннуализированный фандинг
// с учётом индивидуального fundingIntervalMin инструмента (480 мин = 8ч, 240 мин = 4ч).
func ComputeAssetMetrics(
	symbol string,
	klines []bybit.Kline,
	funding []bybit.FundingRatePoint,
	fundingIntervalMin int,
	liveLinearPrice float64,
	liveSpotPrice float64,
	currentFundingRate float64,
) AssetMetrics {
	m := AssetMetrics{
		Symbol:             symbol,
		LivePrice:          liveLinearPrice,
		SpotPrice:          liveSpotPrice,
		FundingIntervalMin: fundingIntervalMin,
	}
	if fundingIntervalMin <= 0 {
		fundingIntervalMin = 480
		m.FundingIntervalMin = 480
	}
	periodsPerDay := 1440.0 / float64(fundingIntervalMin)
	m.CurrentFundingAPR = currentFundingRate * periodsPerDay * 365.0

	if liveLinearPrice > 0 && liveSpotPrice > 0 {
		m.BasisBps = (liveLinearPrice - liveSpotPrice) / liveSpotPrice * 10000.0
	}

	// Сортируем копии на случай несортированного входа
	ks := append([]bybit.Kline(nil), klines...)
	sort.Slice(ks, func(i, j int) bool { return ks[i].StartTimeMS < ks[j].StartTimeMS })

	// Расчёт rolling funding 3d / 7d (включая процент положительных интервалов)
	if len(funding) > 0 {
		fs := append([]bybit.FundingRatePoint(nil), funding...)
		sort.Slice(fs, func(i, j int) bool { return fs[i].TimestampMS < fs[j].TimestampMS })
		n3 := int(math.Round(3.0 * periodsPerDay))
		n7 := int(math.Round(7.0 * periodsPerDay))
		if n3 < 1 {
			n3 = 1
		}
		if n7 < 1 {
			n7 = 1
		}
		w3 := tailFunding(fs, n3)
		w7 := tailFunding(fs, n7)
		m.FundingAPR3d = meanFunding(w3) * periodsPerDay * 365.0
		m.FundingAPR7d = meanFunding(w7) * periodsPerDay * 365.0
		pos := 0
		for _, pt := range w7 {
			if pt.Rate > 0 {
				pos++
			}
		}
		if len(w7) > 0 {
			m.FundingPosRatio7d = float64(pos) / float64(len(w7))
		}
	}

	if len(ks) < 61 {
		return m
	}

	n := len(ks)
	k20 := 2.0 / 21.0
	k50 := 2.0 / 51.0
	ema20 := ks[0].Close
	ema50 := ks[0].Close

	rets := make([]float64, 0, n)
	trs := make([]float64, 0, n)

	for i := 0; i < n; i++ {
		c := ks[i].Close
		if c <= 0 {
			return m
		}
		if i > 0 {
			prevC := ks[i-1].Close
			r := c/prevC - 1.0
			rets = append(rets, r)
			tr := math.Max(ks[i].High-ks[i].Low, math.Max(math.Abs(ks[i].High-prevC), math.Abs(ks[i].Low-prevC))) / c
			trs = append(trs, tr)
			ema20 = c*k20 + ema20*(1.0-k20)
			ema50 = c*k50 + ema50*(1.0-k50)
		} else {
			trs = append(trs, (ks[i].High-ks[i].Low)/c)
		}
	}

	lastC := ks[n-1].Close
	if m.LivePrice <= 0 {
		m.LivePrice = lastC
	}
	m.Close = lastC
	m.EMA20 = ema20
	m.EMA50 = ema50

	// 20-дневная аннуализированная реализованная волатильность
	if len(rets) >= 20 {
		w := rets[len(rets)-20:]
		mean := 0.0
		for _, r := range w {
			mean += r
		}
		mean /= float64(len(w))
		varSum := 0.0
		for _, r := range w {
			d := r - mean
			varSum += d * d
		}
		rv := math.Sqrt(varSum/float64(len(w)-1)) * math.Sqrt(365.0)
		if rv < minAnnualVol {
			rv = minAnnualVol
		}
		m.RV20 = rv
	} else {
		return m
	}

	// 14-дневный ATR в долях от цены
	if len(trs) >= 14 {
		w := trs[len(trs)-14:]
		sum := 0.0
		for _, tr := range w {
			sum += tr
		}
		m.ATR14Pct = sum / float64(len(w))
	}

	m.Mom14 = lastC/ks[n-1-14].Close - 1.0
	m.Mom30 = lastC/ks[n-1-30].Close - 1.0
	m.Mom60 = lastC/ks[n-1-60].Close - 1.0
	m.CompositeScore = (0.35*m.Mom14 + 0.40*m.Mom30 + 0.25*m.Mom60) / m.RV20
	m.Valid = true
	return m
}

func tailFunding(fs []bybit.FundingRatePoint, k int) []bybit.FundingRatePoint {
	if len(fs) <= k {
		return fs
	}
	return fs[len(fs)-k:]
}

func meanFunding(fs []bybit.FundingRatePoint) float64 {
	if len(fs) == 0 {
		return 0
	}
	s := 0.0
	for _, p := range fs {
		s += p.Rate
	}
	return s / float64(len(fs))
}

// SmoothDrawdownScale вычисляет плавный линейный множитель риска по текущей просадке:
// dd <= start -> 1.0; dd >= full -> minScale; между ними линейная интерполяция (без ступеньки!).
func SmoothDrawdownScale(ddFrac, start, full, minScale float64) float64 {
	if ddFrac <= start || full <= start {
		return 1.0
	}
	if ddFrac >= full {
		return minScale
	}
	t := (ddFrac - start) / (full - start)
	return 1.0 - (1.0-minScale)*t
}
