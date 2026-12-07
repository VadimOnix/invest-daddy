// Package signals реализует детерминированные технические индикаторы, метрики
// биржевого стакана, расписание сессий Мосбиржи (Europe/Moscow) и интрадей-сканер.
package signals

import (
	"math"
	"sort"
	"time"
)

// Candle — нормализованная историческая свеча в рублях.
type Candle struct {
	Time       time.Time `json:"time"`
	Open       float64   `json:"open"`
	High       float64   `json:"high"`
	Low        float64   `json:"low"`
	Close      float64   `json:"close"`
	Volume     int64     `json:"volume"`
	IsComplete bool      `json:"is_complete"`
}

// Indicators — набор детерминированных индикаторов по серии свечей.
type Indicators struct {
	VWAPSession float64 `json:"vwap_session"`
	EMA9        float64 `json:"ema9"`
	EMA21       float64 `json:"ema21"`
	EMA50       float64 `json:"ema50"`
	RSI14       float64 `json:"rsi14"`
	PrevRSI14   float64 `json:"prev_rsi14,omitempty"`
	ATR14       float64 `json:"atr14"`
	ATRPct      float64 `json:"atr_pct"`
	VolumeRatio float64 `json:"volume_ratio"`
}

func isValidPositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func sanitizeFiniteNonNeg(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func validCandle(c Candle) bool {
	return isValidPositive(c.Open) &&
		isValidPositive(c.High) &&
		isValidPositive(c.Low) &&
		isValidPositive(c.Close) &&
		c.High >= c.Low &&
		c.Volume >= 0
}

func sortedValidCandles(candles []Candle) []Candle {
	out := make([]Candle, 0, len(candles))
	for _, c := range candles {
		if validCandle(c) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Time.Before(out[j].Time)
	})
	return out
}

func closedSubset(sorted []Candle) []Candle {
	closed := make([]Candle, 0, len(sorted))
	for _, c := range sorted {
		if c.IsComplete {
			closed = append(closed, c)
		}
	}
	return closed
}

// ComputeIndicators считает индикаторы на момент последней свечи серии.
func ComputeIndicators(candles []Candle) Indicators {
	var ref time.Time
	for _, c := range candles {
		if c.Time.After(ref) {
			ref = c.Time
		}
	}
	return ComputeIndicatorsAt(candles, ref)
}

// ComputeIndicatorsAt считает все индикаторы, привязывая сессионный VWAP к
// текущим торговым суткам refTime в часовом поясе Europe/Moscow.
func ComputeIndicatorsAt(candles []Candle, refTime time.Time) Indicators {
	clean := sortedValidCandles(candles)
	if len(clean) == 0 {
		return Indicators{}
	}
	if refTime.IsZero() {
		refTime = clean[len(clean)-1].Time
	}

	closed := closedSubset(clean)
	vwap := SessionVWAP(closed, refTime)
	if vwap == 0 {
		vwap = SessionVWAP(clean, refTime)
	}
	if len(closed) == 0 {
		return Indicators{VWAPSession: vwap}
	}

	closes := make([]float64, len(closed))
	for i, c := range closed {
		closes[i] = c.Close
	}
	lastClose := closes[len(closes)-1]

	rsi14, _ := RSI(closes, 14)
	var prevRSI14 float64
	if len(closes) >= 16 {
		prevRSI14, _ = RSI(closes[:len(closes)-1], 14)
	}
	atr14, atrOK := ATR(closed, 14)
	var atrPct float64
	if atrOK && isValidPositive(lastClose) {
		atrPct = sanitizeFiniteNonNeg((atr14 / lastClose) * 100.0)
	}

	return Indicators{
		VWAPSession: vwap,
		EMA9:        EMA(closes, 9),
		EMA21:       EMA(closes, 21),
		EMA50:       EMA(closes, 50),
		RSI14:       rsi14,
		PrevRSI14:   prevRSI14,
		ATR14:       atr14,
		ATRPct:      atrPct,
		VolumeRatio: VolumeRatio(closed, 20),
	}
}

// LastClosedCandle возвращает последнюю завершённую (IsComplete == true) свечу серии.
func LastClosedCandle(candles []Candle) (Candle, bool) {
	closed := closedSubset(sortedValidCandles(candles))
	if len(closed) == 0 {
		return Candle{}, false
	}
	return closed[len(closed)-1], true
}

// SessionVWAP вычисляет сессионный VWAP = sum(typical_price * volume) / sum(volume)
// строго за календарные сутки refTime по часовому поясу Europe/Moscow (сброс на
// границе 00:00:00 МСК). При отсутствии свечей за эти сутки МСК или нулевом
// суммарном объёме возвращает 0 без NaN/Inf.
func SessionVWAP(candles []Candle, refTime time.Time) float64 {
	if len(candles) == 0 {
		return 0
	}
	msk := MoscowLocation()
	if refTime.IsZero() {
		for _, c := range candles {
			if c.Time.After(refTime) {
				refTime = c.Time
			}
		}
	}
	targetY, targetM, targetD := refTime.In(msk).Date()

	var sumPV float64
	var sumVol int64
	for _, c := range candles {
		if !validCandle(c) || c.Volume <= 0 {
			continue
		}
		y, m, d := c.Time.In(msk).Date()
		if y != targetY || m != targetM || d != targetD {
			continue
		}
		tp := (c.High + c.Low + c.Close) / 3.0
		if !isValidPositive(tp) {
			continue
		}
		pv := tp * float64(c.Volume)
		if math.IsNaN(pv) || math.IsInf(pv, 0) {
			continue
		}
		sumPV += pv
		sumVol += c.Volume
	}
	if sumVol <= 0 {
		return 0
	}
	return sanitizeFiniteNonNeg(sumPV / float64(sumVol))
}

// EMA считает экспоненциальную скользящую среднюю с инициализацией через SMA первых period точек.
func EMA(closes []float64, period int) float64 {
	if period <= 0 || len(closes) < period {
		return 0
	}
	var sum float64
	for i := 0; i < period; i++ {
		if !isValidPositive(closes[i]) {
			return 0
		}
		sum += closes[i]
	}
	ema := sum / float64(period)
	k := 2.0 / float64(period+1)
	for i := period; i < len(closes); i++ {
		if !isValidPositive(closes[i]) {
			return 0
		}
		ema = closes[i]*k + ema*(1.0-k)
	}
	return sanitizeFiniteNonNeg(ema)
}

// RSI считает классический RSI со сглаживанием Уайлдера (Wilder RMA).
// При avgLoss == 0 возвращает (100, true) без деления на ноль.
func RSI(closes []float64, period int) (float64, bool) {
	if period <= 0 || len(closes) < period+1 {
		return 0, false
	}
	for _, v := range closes {
		if !isValidPositive(v) {
			return 0, false
		}
	}

	var gainSum, lossSum float64
	for i := 1; i <= period; i++ {
		diff := closes[i] - closes[i-1]
		if diff > 0 {
			gainSum += diff
		} else if diff < 0 {
			lossSum -= diff
		}
	}
	avgGain := gainSum / float64(period)
	avgLoss := lossSum / float64(period)

	pMinus1 := float64(period - 1)
	p := float64(period)
	for i := period + 1; i < len(closes); i++ {
		diff := closes[i] - closes[i-1]
		var gain, loss float64
		if diff > 0 {
			gain = diff
		} else if diff < 0 {
			loss = -diff
		}
		avgGain = (avgGain*pMinus1 + gain) / p
		avgLoss = (avgLoss*pMinus1 + loss) / p
	}

	if math.IsNaN(avgGain) || math.IsInf(avgGain, 0) || math.IsNaN(avgLoss) || math.IsInf(avgLoss, 0) {
		return 0, false
	}
	if avgLoss <= 0 && avgGain <= 0 {
		return 50.0, true
	}
	if avgLoss <= 0 {
		return 100.0, true
	}
	rs := avgGain / avgLoss
	if math.IsNaN(rs) || math.IsInf(rs, 0) {
		return 100.0, true
	}
	rsi := 100.0 - (100.0 / (1.0 + rs))
	if math.IsNaN(rsi) || math.IsInf(rsi, 0) {
		return 0, false
	}
	if rsi < 0 {
		rsi = 0
	} else if rsi > 100 {
		rsi = 100
	}
	return rsi, true
}

// ATR считает классический Average True Range со сглаживанием Уайлдера:
// инициализация — SMA(TR[0..period-1]), далее ATR_i = (ATR_{i-1}*(period-1) + TR_i) / period.
func ATR(candles []Candle, period int) (float64, bool) {
	if period <= 0 || len(candles) < period {
		return 0, false
	}
	for _, c := range candles {
		if !validCandle(c) {
			return 0, false
		}
	}

	trueRange := func(i int) float64 {
		hl := candles[i].High - candles[i].Low
		if i == 0 {
			return hl
		}
		prevClose := candles[i-1].Close
		hc := math.Abs(candles[i].High - prevClose)
		lc := math.Abs(candles[i].Low - prevClose)
		return math.Max(hl, math.Max(hc, lc))
	}

	var sumTR float64
	for i := 0; i < period; i++ {
		sumTR += trueRange(i)
	}
	atr := sumTR / float64(period)

	pMinus1 := float64(period - 1)
	p := float64(period)
	for i := period; i < len(candles); i++ {
		atr = (atr*pMinus1 + trueRange(i)) / p
	}
	if math.IsNaN(atr) || math.IsInf(atr, 0) || atr < 0 {
		return 0, false
	}
	return atr, true
}

// VolumeRatio возвращает отношение объёма последней закрытой свечи V_t к SMA(period)
// объёма по period ПРЕДШЕСТВУЮЩИМ закрытым свечам V_{t-period..t-1}.
func VolumeRatio(closedCandles []Candle, period int) float64 {
	if period <= 0 || len(closedCandles) < period+1 {
		return 0
	}
	lastVol := closedCandles[len(closedCandles)-1].Volume
	if lastVol <= 0 {
		return 0
	}
	prior := closedCandles[len(closedCandles)-period-1 : len(closedCandles)-1]
	var sumVol int64
	for _, c := range prior {
		if c.Volume > 0 {
			sumVol += c.Volume
		}
	}
	if sumVol <= 0 {
		return 0
	}
	sma := float64(sumVol) / float64(period)
	if !(sma > 0) {
		return 0
	}
	return sanitizeFiniteNonNeg(float64(lastVol) / sma)
}
