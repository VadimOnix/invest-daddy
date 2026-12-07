package signals

import (
	"math"
	"testing"
	"time"
)

func TestSessionVWAPResetsAtMoscowMidnight(t *testing.T) {
	// КРИТИЧЕСКИЙ ТЕСТ: обе свечи A и B имеют ОДИНАКОВУЮ дату по UTC (2026-12-07),
	// но разную дату по Europe/Moscow (UTC+3):
	//   A: 2026-12-07 20:45 UTC = 2026-12-07 23:45 MSK (вечерняя сессия дня 1, огромная цена 500 и объём 100000)
	//   B: 2026-12-07 21:05 UTC = 2026-12-08 00:05 MSK (новые сутки МСК дня 2)
	//   C: 2026-12-08 07:05 UTC = 2026-12-08 10:05 MSK (основная сессия дня 2)
	// Если бы сброс шёл по UTC, свеча B слилась бы со свечой A или потерялась.
	candles := []Candle{
		{
			Time:       time.Date(2026, 12, 7, 20, 45, 0, 0, time.UTC),
			Open:       500,
			High:       510,
			Low:        490,
			Close:      500,
			Volume:     100_000,
			IsComplete: true,
		},
		{
			Time:       time.Date(2026, 12, 8, 4, 0, 0, 0, time.UTC), // 07:00 MSK (утро)
			Open:       280,
			High:       282,
			Low:        278,
			Close:      280, // typical = (282+278+280)/3 = 280
			Volume:     100,
			IsComplete: true,
		},
		{
			Time:       time.Date(2026, 12, 8, 7, 5, 0, 0, time.UTC), // 10:05 MSK (основная)
			Open:       283,
			High:       288,
			Low:        282,
			Close:      285, // typical = (288+282+285)/3 = 285
			Volume:     300,
			IsComplete: true,
		},
	}

	refTime := time.Date(2026, 12, 8, 7, 10, 0, 0, time.UTC) // 10:10 MSK 2026-12-08
	got := SessionVWAP(candles, refTime)
	// want = (280*100 + 285*300) / (100 + 300) = (28000 + 85500) / 400 = 283.75
	want := 283.75
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("SessionVWAP = %.6f, want %.6f (must reset strictly at 00:00 Europe/Moscow)", got, want)
	}

	// Дополнительная проверка границы внутри одних UTC-суток (20:50Z vs 21:10Z).
	sameUTCDay := []Candle{
		{
			Time:       time.Date(2026, 12, 7, 20, 50, 0, 0, time.UTC), // 23:50 MSK Dec 7
			Open:       999,
			High:       999,
			Low:        999,
			Close:      999,
			Volume:     50_000,
			IsComplete: true,
		},
		{
			Time:       time.Date(2026, 12, 7, 21, 10, 0, 0, time.UTC), // 00:10 MSK Dec 8
			Open:       100,
			High:       103,
			Low:        97,
			Close:      100, // typical = 100
			Volume:     25,
			IsComplete: true,
		},
	}
	gotBoundary := SessionVWAP(sameUTCDay, time.Date(2026, 12, 7, 21, 15, 0, 0, time.UTC))
	if math.Abs(gotBoundary-100.0) > 1e-9 {
		t.Fatalf("SessionVWAP across 21:00 UTC (00:00 MSK) = %.6f, want 100.0", gotBoundary)
	}
}

func TestSessionVWAPZeroVolumeAndNoCandlesToday(t *testing.T) {
	ref := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	if got := SessionVWAP(nil, ref); got != 0 {
		t.Errorf("empty slice VWAP = %v, want 0", got)
	}

	zeroVol := []Candle{
		{Time: ref.Add(-10 * time.Minute), Open: 100, High: 102, Low: 98, Close: 101, Volume: 0, IsComplete: true},
		{Time: ref.Add(-5 * time.Minute), Open: 101, High: 103, Low: 99, Close: 102, Volume: 0, IsComplete: true},
	}
	got := SessionVWAP(zeroVol, ref)
	if got != 0 || math.IsNaN(got) || math.IsInf(got, 0) {
		t.Errorf("zero volume VWAP = %v, want 0 (no NaN/Inf)", got)
	}

	// Если за текущие сутки МСК сделок ещё не было (есть только вчерашние свечи),
	// сессионный VWAP обязан вернуть 0, а не вчерашнее значение.
	onlyYesterday := []Candle{
		{Time: ref.Add(-24 * time.Hour), Open: 250, High: 252, Low: 248, Close: 250, Volume: 500, IsComplete: true},
	}
	if got := SessionVWAP(onlyYesterday, ref); got != 0 {
		t.Errorf("yesterday-only candles must give today VWAP = 0, got %v", got)
	}
}

func TestEMAExactMath(t *testing.T) {
	// Первые 9 значений: 10..18 -> SMA9 = 14.0.
	// 10-е значение: 24 -> k = 2/(9+1) = 0.2 -> EMA = 24*0.2 + 14*0.8 = 4.8 + 11.2 = 16.0.
	closes := []float64{10, 11, 12, 13, 14, 15, 16, 17, 18, 24}
	got := EMA(closes, 9)
	if math.Abs(got-16.0) > 1e-9 {
		t.Errorf("EMA9 = %.6f, want 16.0", got)
	}
	if insufficient := EMA(closes[:5], 9); insufficient != 0 {
		t.Errorf("EMA9 on 5 points = %v, want 0", insufficient)
	}
}

func TestRSI14WilderAndEdgeCases(t *testing.T) {
	// 1. Чистый рост без потерь (avgLoss == 0) -> строго 100, без NaN/Inf.
	up := make([]float64, 20)
	for i := range up {
		up[i] = 100 + float64(i)
	}
	rsiUp, ok := RSI(up, 14)
	if !ok || rsiUp != 100 || math.IsNaN(rsiUp) {
		t.Fatalf("all-gains RSI14 = (%v, %v), want (100, true)", rsiUp, ok)
	}

	// 2. Плоский ряд (avgGain == 0, avgLoss == 0) -> нейтральный RSI = 50.0, без NaN.
	flat := make([]float64, 20)
	for i := range flat {
		flat[i] = 250
	}
	rsiFlat, ok := RSI(flat, 14)
	if !ok || rsiFlat != 50.0 || math.IsNaN(rsiFlat) {
		t.Fatalf("flat RSI14 = (%v, %v), want (50.0, true)", rsiFlat, ok)
	}

	// 3. Чистое падение (avgGain == 0, avgLoss > 0) -> 0.
	down := make([]float64, 20)
	for i := range down {
		down[i] = 200 - float64(i)
	}
	rsiDown, ok := RSI(down, 14)
	if !ok || math.Abs(rsiDown-0) > 1e-9 {
		t.Fatalf("all-losses RSI14 = (%v, %v), want (0, true)", rsiDown, ok)
	}

	// 4. Ручная проверка классического сглаживания Уайлдера (16 точек = 15 приращений):
	// Первые 14 изменений: 7 раз +2 и 7 раз -1 -> sumGain=14 (avgGain=1.0), sumLoss=7 (avgLoss=0.5).
	// 15-е изменение: -2 -> avgGain' = (1.0*13 + 0)/14 = 13/14; avgLoss' = (0.5*13 + 2)/14 = 8.5/14.
	// RS = 13 / 8.5 => RSI = 100 - 100/(1 + 13/8.5) = 100 * 13 / 21.5 = 60.465116279...
	seq := []float64{100}
	cur := 100.0
	for i := 0; i < 7; i++ {
		cur += 2
		seq = append(seq, cur)
		cur -= 1
		seq = append(seq, cur)
	}
	seq = append(seq, cur-2) // 16-я точка
	got, ok := RSI(seq, 14)
	want := 100.0 * 13.0 / 21.5
	if !ok || math.Abs(got-want) > 1e-6 {
		t.Fatalf("Wilder RSI14 = (%v, %v), want (%.6f, true)", got, ok, want)
	}

	// 5. Недостаточно данных (< 15 закрытий для 14 приращений).
	if v, ok := RSI(seq[:14], 14); ok || v != 0 {
		t.Errorf("RSI14 with 14 closes must be (0, false), got (%v, %v)", v, ok)
	}
}

func TestATR14WilderAndATRPct(t *testing.T) {
	base := time.Date(2026, 12, 8, 7, 0, 0, 0, time.UTC)
	// Первые 14 свечей имеют True Range = 2.0 (High=101, Low=99, Close=100).
	candles := make([]Candle, 0, 15)
	for i := 0; i < 14; i++ {
		candles = append(candles, Candle{
			Time:       base.Add(time.Duration(i) * 5 * time.Minute),
			Open:       100,
			High:       101,
			Low:        99,
			Close:      100,
			Volume:     50,
			IsComplete: true,
		})
	}
	// 15-я свеча с гэпом вверх от prevClose=100: Open=104, High=109, Low=103, Close=108.
	// H-L = 6, |H-prevClose| = |109-100| = 9, |L-prevClose| = 3 => TR = 9.0.
	// Wilder ATR14 = (2.0*13 + 9.0) / 14 = 35.0 / 14.0 = 2.5.
	candles = append(candles, Candle{
		Time:       base.Add(14 * 5 * time.Minute),
		Open:       104,
		High:       109,
		Low:        103,
		Close:      108,
		Volume:     80,
		IsComplete: true,
	})

	atr, ok := ATR(candles, 14)
	if !ok || math.Abs(atr-2.5) > 1e-9 {
		t.Fatalf("Wilder ATR14 = (%v, %v), want (2.5, true)", atr, ok)
	}

	ind := ComputeIndicatorsAt(candles, base.Add(15*5*time.Minute))
	wantPct := (2.5 / 108.0) * 100.0
	if math.Abs(ind.ATR14-2.5) > 1e-9 || math.Abs(ind.ATRPct-wantPct) > 1e-9 {
		t.Errorf("Indicators ATR14=%.6f ATRPct=%.6f, want 2.5 / %.6f", ind.ATR14, ind.ATRPct, wantPct)
	}
}

func TestVolumeRatioUsesLastClosedCandleNotFormingBar(t *testing.T) {
	base := time.Date(2026, 12, 8, 7, 0, 0, 0, time.UTC)
	candles := make([]Candle, 0, 22)
	// 20 предшествующих закрытых свечей с объёмом 100 (SMA20_prior = 100) +
	// 21-я закрытая свеча с объёмом 300 -> VolumeRatio = 300 / 100 = 3.0.
	for i := 0; i < 20; i++ {
		candles = append(candles, Candle{
			Time: base.Add(time.Duration(i) * 5 * time.Minute),
			Open: 100, High: 101, Low: 99, Close: 100, Volume: 100, IsComplete: true,
		})
	}
	candles = append(candles, Candle{
		Time: base.Add(20 * 5 * time.Minute),
		Open: 100, High: 102, Low: 99, Close: 101, Volume: 300, IsComplete: true,
	})
	// Незавершённая текущая 5m-свеча (только началась, объём 2 лота, огромная цена 999):
	// НЕ должна обрушить ни VolumeRatio, ни сессионный VWAP закрытых свечей!
	candles = append(candles, Candle{
		Time: base.Add(21 * 5 * time.Minute),
		Open: 999, High: 999, Low: 999, Close: 999, Volume: 50000, IsComplete: false,
	})

	ind := ComputeIndicatorsAt(candles, base.Add(21*5*time.Minute+10*time.Second))
	if math.Abs(ind.VolumeRatio-3.0) > 1e-6 {
		t.Fatalf("VolumeRatio = %.6f, want 3.0 (must use 20 preceding closed bars and ignore incomplete bar)", ind.VolumeRatio)
	}
	if ind.VWAPSession > 105 {
		t.Fatalf("VWAPSession = %.4f, must ignore incomplete forming bar when closed bars exist today", ind.VWAPSession)
	}
}

func TestIndicatorsNeverEmitNaNOrInf(t *testing.T) {
	ref := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	corrupt := []Candle{
		{Time: ref.Add(-15 * time.Minute), Open: math.NaN(), High: 100, Low: 99, Close: 100, Volume: 10, IsComplete: true},
		{Time: ref.Add(-10 * time.Minute), Open: 100, High: math.Inf(1), Low: 99, Close: 100, Volume: 10, IsComplete: true},
		{Time: ref.Add(-5 * time.Minute), Open: 100, High: 95, Low: 99, Close: -1, Volume: -5, IsComplete: true},
	}
	ind := ComputeIndicatorsAt(corrupt, ref)
	for name, v := range map[string]float64{
		"vwap": ind.VWAPSession, "ema9": ind.EMA9, "ema21": ind.EMA21, "ema50": ind.EMA50,
		"rsi14": ind.RSI14, "atr14": ind.ATR14, "atr_pct": ind.ATRPct, "vol_ratio": ind.VolumeRatio,
	} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Errorf("%s produced non-finite value %v", name, v)
		}
	}
}
