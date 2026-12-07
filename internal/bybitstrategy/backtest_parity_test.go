package bybitstrategy

import (
	"math"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
)

// TestGoEngineMultiRegimeBacktestParity прогоняет чистый Go-движок Evaluate()
// последовательно день за днём через полный цикл Bull -> Sideways/HighFunding -> BearCrash
// с учётом комиссий, проскальзывания и фандинга — регрессионный тест качества и стабильности стратегии.
func TestGoEngineMultiRegimeBacktestParity(t *testing.T) {
	cfg := testBybitCfg(t.TempDir())
	cfg.Strategy.Universe = []string{"BTCUSDT", "ETHUSDT", "SOLUSDT", "XAUTUSDT"}
	cfg.MaxOrderUSDT = 5000

	// Строим 270-дневный детерминированный сценарий:
	// Дни 0..90:   BULL (крипта +0.55%/день, высокий фандинг)
	// Дни 90..180: CHOP + High Funding (крипта боковик, золото XAUT +0.25%/день)
	// Дни 180..270: BEAR CRASH (крипта -0.65%/день, золото XAUT +0.20%/день)
	totalDays := 270
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	type barSeries struct {
		ks []bybit.Kline
		fs []bybit.FundingRatePoint
	}
	series := map[string]*barSeries{}
	initPx := map[string]float64{"BTCUSDT": 50000, "ETHUSDT": 2000, "SOLUSDT": 100, "XAUTUSDT": 2800}

	for sym, px := range initPx {
		bs := &barSeries{}
		for d := 0; d < totalDays; d++ {
			var drift, fr float64
			if sym == SafeHavenSymbol {
				switch {
				case d < 90:
					drift, fr = 0.0005, 0.00003
				case d < 180:
					drift, fr = 0.0020, 0.00004
				default:
					drift, fr = 0.0018, 0.00004
				}
			} else {
				phase := 0.008 * math.Sin(float64(d)*0.9+float64(len(sym)))
				switch {
				case d < 90:
					drift, fr = 0.0055+phase, 0.00022 // bull + ~24% APR funding
				case d < 180:
					drift, fr = 0.0000+phase*1.2, 0.00020 // sideways + high funding
				default:
					drift, fr = -0.0065+phase, 0.00003 // crash + flat funding
				}
			}
			o := px
			c := o * (1.0 + drift)
			h := math.Max(o, c) * 1.012
			l := math.Min(o, c) * 0.988
			dayT := start.AddDate(0, 0, d)
			bs.ks = append(bs.ks, bybit.Kline{
				StartTimeMS: dayT.UnixMilli(), Open: o, High: h, Low: l, Close: c, Volume: 1000, Turnover: 1000 * c,
			})
			for k := 0; k < 3; k++ {
				bs.fs = append(bs.fs, bybit.FundingRatePoint{
					Symbol: sym, TimestampMS: dayT.Add(time.Duration(k*8) * time.Hour).UnixMilli(), Rate: fr,
				})
			}
			px = c
		}
		series[sym] = bs
	}

	mkInst := func(cat, sym string) bybit.Instrument {
		return bybit.Instrument{Category: cat, Symbol: sym, BaseCoin: sym[:len(sym)-4], QuoteCoin: "USDT",
			Status: "Trading", TickSize: 0.01, TickSizeStr: "0.01", QtyStep: 0.001, QtyStepStr: "0.001",
			MinOrderQty: 0.001, MinNotional: 5, FundingIntervalMin: 480}
	}

	equity := 10000.0
	peak := equity
	maxDD := 0.0
	dirQty := map[string]float64{}
	carryQty := map[string]float64{}
	seenRegimes := map[string]int{}

	const feeLinear = 0.00055
	const feeCarry = 0.0014

	for d := 65; d < totalDays-1; d++ {
		now := start.AddDate(0, 0, d).Add(time.Hour)
		assets := map[string]AssetMarketInput{}
		holdings := map[string]CurrentHolding{}

		for _, sym := range cfg.Strategy.Universe {
			bs := series[sym]
			ks := bs.ks[:d+1]
			fs := bs.fs[:(d+1)*3]
			last := ks[len(ks)-1].Close
			met := ComputeAssetMetrics(sym, ks, fs, 480, last, last, fs[len(fs)-1].Rate)
			assets[sym] = AssetMarketInput{
				Symbol:     sym,
				Metrics:    met,
				LinearInst: mkInst(bybit.CategoryLinear, sym),
				HasLinear:  true,
				SpotInst:   mkInst(bybit.CategorySpot, sym),
				HasSpot:    true,
				LinearBook: bybit.Orderbook{BestBid: last * 0.9999, BestAsk: last * 1.0001},
				SpotBook:   bybit.Orderbook{BestBid: last * 0.9999, BestAsk: last * 1.0001},
			}
			holdings[sym] = CurrentHolding{
				Symbol:          sym,
				LinearSignedQty: dirQty[sym] - carryQty[sym],
				SpotQty:         carryQty[sym],
			}
		}

		dd := 0.0
		if peak > 0 && equity < peak {
			dd = (peak - equity) / peak
		}
		plan := Evaluate(cfg, EvalInput{
			Now:          now,
			EquityUSDT:   equity,
			DrawdownFrac: dd,
			Assets:       assets,
			Holdings:     holdings,
		})
		seenRegimes[plan.Regime]++

		// Применяем целевые веса плана на закрытии дня d и реализуем PnL дня d+1 (строго каузально!)
		for _, ad := range plan.Assets {
			sym := ad.Symbol
			px := series[sym].ks[d].Close
			nextPx := series[sym].ks[d+1].Close
			dayFunding := series[sym].fs[(d+1)*3].Rate + series[sym].fs[(d+1)*3+1].Rate + series[sym].fs[(d+1)*3+2].Rate

			newDir := (ad.TargetDirWeight * equity) / px
			newCarry := (ad.TargetCarryWeight * equity) / px
			equity -= math.Abs(newDir-dirQty[sym]) * px * feeLinear
			equity -= math.Abs(newCarry-carryQty[sym]) * px * feeCarry
			dirQty[sym] = newDir
			carryQty[sym] = newCarry

			// Дневной PnL (d -> d+1) + реальный фандинг
			equity += dirQty[sym] * (nextPx - px)
			equity -= dirQty[sym] * px * dayFunding
			equity += carryQty[sym] * px * dayFunding
		}

		if equity > peak {
			peak = equity
		}
		if curDD := (peak - equity) / peak; curDD > maxDD {
			maxDD = curDD
		}
	}

	btcReturn := series["BTCUSDT"].ks[totalDays-1].Close/series["BTCUSDT"].ks[65].Close - 1.0
	stratReturn := equity/10000.0 - 1.0
	t.Logf("Multi-regime Go Engine Result: Strategy=%+.1f%% (MaxDD=%.1f%%) vs BTC=%+.1f%% | Regimes=%v",
		stratReturn*100, maxDD*100, btcReturn*100, seenRegimes)

	if seenRegimes[RegimeBull] == 0 || seenRegimes[RegimeBear] == 0 {
		t.Errorf("expected both BULL and BEAR regimes detected, got %v", seenRegimes)
	}
	if stratReturn <= 0.05 {
		t.Errorf("expected solid positive return across full Bull->Chop->Bear cycle, got %+.2f%%", stratReturn*100)
	}
	if maxDD > 0.12 {
		t.Errorf("expected medium-risk bounded drawdown <= 12%%, got %.2f%%", maxDD*100)
	}
}
