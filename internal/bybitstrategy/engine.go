package bybitstrategy

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/config"
)

const (
	RegimeBull     = "BULL"
	RegimeRotation = "ROTATION"
	RegimeBear     = "BEAR"

	ActionStopLossSync         = "STOP_LOSS_SYNC"
	ActionCancelStaleOrder     = "CANCEL_STALE_ORDER"
	ActionCarryDeltaRepair     = "CARRY_DELTA_REPAIR"
	ActionCloseDirectional     = "CLOSE_DIRECTIONAL"
	ActionExitCarry            = "EXIT_CARRY"
	ActionRebalanceDirectional = "REBALANCE_DIRECTIONAL"
	ActionOpenDirectional      = "OPEN_DIRECTIONAL"
	ActionEnterCarry           = "ENTER_CARRY"
)

// AssetMarketInput — рыночный срез одного символа для оценки стратегии.
type AssetMarketInput struct {
	Symbol       string
	Metrics      AssetMetrics
	LinearInst   bybit.Instrument
	HasLinear    bool
	SpotInst     bybit.Instrument
	HasSpot      bool
	LinearBook   bybit.Orderbook
	SpotBook     bybit.Orderbook
}

// CurrentHolding — текущая фактическая позиция на счёте (spot + linear) и открытые заявки.
type CurrentHolding struct {
	Symbol          string
	LinearSignedQty float64 // >0 long, <0 short
	LinearAvgPrice  float64
	LinearStopLoss  float64
	SpotQty         float64 // свободный + заблокированный спот базовой монеты
	OpenOrders      []bybit.Order
}

// EvalInput — чистый детерминированный вход движка стратегии (без сетевого I/O).
type EvalInput struct {
	Now          time.Time
	EquityUSDT   float64
	DrawdownFrac float64 // текущая просадка от HWM [0..1]
	DailyRetFrac float64 // дневной PnL от старта суток UTC
	Assets       map[string]AssetMarketInput
	Holdings     map[string]CurrentHolding
}

// AssetDecision — подробная оценка каждого инструмента в отчёте сканера.
type AssetDecision struct {
	Symbol            string       `json:"symbol"`
	Metrics           AssetMetrics `json:"metrics"`
	Eligibility       string       `json:"eligibility"` // LONG | SHORT | CARRY | FLAT
	CurrentDirWeight  float64      `json:"current_dir_weight"`
	TargetDirWeight   float64      `json:"target_dir_weight"`
	CurrentCarryWeight float64     `json:"current_carry_weight"`
	TargetCarryWeight float64      `json:"target_carry_weight"`
	SuggestedStopLoss float64      `json:"suggested_stop_loss,omitempty"`
}

// TradeAction — конкретный квантованный шаг исполнения (с приоритетом и order_link_id).
type TradeAction struct {
	Priority      int     `json:"priority"` // 1=CRITICAL, 2=HIGH, 3=NORMAL, 4=LOW
	Urgency       string  `json:"urgency"`  // critical | high | normal | low
	Type          string  `json:"type"`
	Category      string  `json:"category"` // linear | spot
	Symbol        string  `json:"symbol"`
	Side          string  `json:"side,omitempty"` // Buy | Sell
	OrderType     string  `json:"order_type,omitempty"`
	TimeInForce   string  `json:"time_in_force,omitempty"`
	Qty           float64 `json:"qty,omitempty"`
	QtyStr        string  `json:"qty_str,omitempty"`
	Price         float64 `json:"price,omitempty"`
	PriceStr      string  `json:"price_str,omitempty"`
	RefPrice      float64 `json:"ref_price,omitempty"`
	NotionalUSDT  float64 `json:"notional_usdt,omitempty"`
	ReduceOnly    bool    `json:"reduce_only,omitempty"`
	StopLoss     float64 `json:"stop_loss,omitempty"`
	StopLossStr  string  `json:"stop_loss_str,omitempty"`
	OrderID      string  `json:"order_id,omitempty"`
	OrderLinkID  string  `json:"order_link_id,omitempty"`
	Reason       string  `json:"reason"`
}

// Plan — итоговый результат оценки всепогодной стратегии.
type Plan struct {
	Timestamp          string          `json:"timestamp"`
	Regime             string          `json:"regime"`
	Breadth            float64         `json:"breadth"`
	BreadthAboveEMA50  int             `json:"breadth_above_ema50"`
	BreadthTotal       int             `json:"breadth_total"`
	EquityUSDT         float64         `json:"equity_usdt"`
	DrawdownPct        float64         `json:"drawdown_pct"`
	DailyReturnPct     float64         `json:"daily_return_pct"`
	RiskThrottleScale  float64         `json:"risk_throttle_scale"`
	CircuitBreakerHit  bool            `json:"circuit_breaker_hit"`
	TargetGrossDir     float64         `json:"target_gross_directional"`
	TargetNetDir       float64         `json:"target_net_directional"`
	TargetCarryAlloc   float64         `json:"target_carry_alloc"`
	Actionable         bool            `json:"actionable"`
	Assets             []AssetDecision `json:"assets"`
	Actions            []TradeAction   `json:"actions"`
	Notes              []string        `json:"notes,omitempty"`
}

type scoredSym struct {
	score float64
	sym   string
}

// Evaluate рассчитывает режим рынка, целевые доли Directional Dual-Momentum и
// Delta-Neutral Funding Carry, а также конкретный список квантованных заявок.
func Evaluate(cfg config.BybitConfig, in EvalInput) Plan {
	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	st := cfg.Strategy

	plan := Plan{
		Timestamp:      now.Format(time.RFC3339),
		EquityUSDT:     in.EquityUSDT,
		DrawdownPct:    in.DrawdownFrac * 100.0,
		DailyReturnPct: in.DailyRetFrac * 100.0,
	}

	if in.EquityUSDT <= 0 {
		plan.Regime = RegimeRotation
		plan.Notes = append(plan.Notes, "equity <= 0: unable to compute portfolio target weights")
		return plan
	}

	// 1. Широта крипторынка (% крипто-активов с Close > EMA50, исключая золото XAUTUSDT)
	above50, totalCrypto := 0, 0
	for _, sym := range st.Universe {
		if sym == SafeHavenSymbol {
			continue
		}
		a, ok := in.Assets[sym]
		if !ok || !a.Metrics.Valid {
			continue
		}
		totalCrypto++
		if a.Metrics.Close > a.Metrics.EMA50 {
			above50++
		}
	}
	breadth := 0.5
	if totalCrypto > 0 {
		breadth = float64(above50) / float64(totalCrypto)
	}
	plan.Breadth = breadth
	plan.BreadthAboveEMA50 = above50
	plan.BreadthTotal = totalCrypto

	effTopL, effTopS := st.TopLong, st.TopShort
	lMult, sMult := 1.0, 0.80
	switch {
	case breadth >= 0.65:
		plan.Regime = RegimeBull
		if st.BreadthRegime {
			effTopS = 0
			lMult, sMult = 1.15, 0.0
		}
	case breadth <= 0.35:
		plan.Regime = RegimeBear
		if st.BreadthRegime {
			effTopL = maxInt(1, st.TopLong-2)
			lMult, sMult = 0.90, 0.90
		}
	default:
		plan.Regime = RegimeRotation
		if st.BreadthRegime {
			effTopS = maxInt(2, st.TopShort-1)
			lMult, sMult = 0.95, 0.70
		}
	}
	if !cfg.AllowShorts {
		effTopS = 0
		sMult = 0
	}

	// 2. Разделение текущих позиций на Carry (Spot Long + сопоставимый Linear Short) и Directional
	curDirW := map[string]float64{}
	curCarryW := map[string]float64{}
	curCarryQty := map[string]float64{}
	curDirQty := map[string]float64{}

	for _, sym := range st.Universe {
		h := in.Holdings[sym]
		a := in.Assets[sym]
		px := a.Metrics.LivePrice
		if px <= 0 {
			px = a.Metrics.Close
		}
		if px <= 0 {
			continue
		}
		// Если на счёте есть и спот > 0, и linear short < 0 — хеджированная часть относится к Carry!
		hedgedQty := 0.0
		if h.SpotQty > 0 && h.LinearSignedQty < 0 {
			hedgedQty = math.Min(h.SpotQty, -h.LinearSignedQty)
		}
		remLinear := h.LinearSignedQty + hedgedQty // остаточная направленная linear позиция
		curCarryQty[sym] = hedgedQty
		curDirQty[sym] = remLinear
		curCarryW[sym] = (hedgedQty * px) / in.EquityUSDT
		curDirW[sym] = (remLinear * px) / in.EquityUSDT
	}

	// 3. Плавный drawdown throttle и circuit breaker
	ddScale := SmoothDrawdownScale(in.DrawdownFrac, st.DDThrottleFrom, st.DDThrottleFull, st.DDMinScale)
	plan.RiskThrottleScale = ddScale
	circuitHit := (in.DrawdownFrac*100.0 >= cfg.MaxDrawdownPct) || (-in.DailyRetFrac*100.0 >= cfg.MaxDailyLossPct)
	plan.CircuitBreakerHit = circuitHit

	// 4. Отбор кандидатов Dual-Momentum (Long / Short)
	var longCands, shortCands []scoredSym
	eligLabel := map[string]string{}

	for _, sym := range st.Universe {
		eligLabel[sym] = "FLAT"
		a, ok := in.Assets[sym]
		if !ok || !a.Metrics.Valid || !a.HasLinear {
			continue
		}
		if len(cfg.Whitelist) > 0 && !cfg.InWhitelist(sym) {
			continue
		}
		m := a.Metrics
		if m.Close > m.EMA50 && m.EMA20 > m.EMA50 && m.Mom30 > 0 && m.CompositeScore > 0 {
			adj := m.CompositeScore
			if m.FundingAPR7d > 0.35 {
				adj *= 0.75 // штраф за перегретый дорогой фандинг в лонге
			}
			longCands = append(longCands, scoredSym{score: adj, sym: sym})
			eligLabel[sym] = "LONG"
		} else if effTopS > 0 && sym != SafeHavenSymbol && m.Close < m.EMA50 && m.EMA20 < m.EMA50 && m.Mom30 < 0 && m.CompositeScore < 0 {
			if m.FundingAPR7d < -0.25 {
				continue // избегаем шортить перепроданный актив с экстремально дорогим отрицательным фандингом
			}
			adj := math.Abs(m.CompositeScore)
			if m.FundingAPR7d > 0 {
				adj *= 1.10 // бонус: шорт получает положительный фандинг!
			}
			shortCands = append(shortCands, scoredSym{score: adj, sym: sym})
			eligLabel[sym] = "SHORT"
		}
	}

	sort.Slice(longCands, func(i, j int) bool {
		if longCands[i].score != longCands[j].score {
			return longCands[i].score > longCands[j].score
		}
		return longCands[i].sym < longCands[j].sym
	})
	sort.Slice(shortCands, func(i, j int) bool {
		if shortCands[i].score != shortCands[j].score {
			return shortCands[i].score > shortCands[j].score
		}
		return shortCands[i].sym < shortCands[j].sym
	})

	pickWithHysteresis := func(cands []scoredSym, k int, curSign float64) []string {
		if k <= 0 || len(cands) == 0 {
			return nil
		}
		keepLimit := k + st.HoldBuffer
		if keepLimit > len(cands) {
			keepLimit = len(cands)
		}
		keepSet := map[string]bool{}
		for i := 0; i < keepLimit; i++ {
			keepSet[cands[i].sym] = true
		}
		var chosen []string
		chosenSet := map[string]bool{}
		// Сначала сохраняем уже открытые позиции в зоне гистерезиса
		for _, c := range cands {
			if len(chosen) >= k {
				break
			}
			if curDirW[c.sym]*curSign > 0.01 && keepSet[c.sym] {
				chosen = append(chosen, c.sym)
				chosenSet[c.sym] = true
			}
		}
		// Добираем оставшиеся слоты лучшими по рейтингу
		for _, c := range cands {
			if len(chosen) >= k {
				break
			}
			if !chosenSet[c.sym] {
				chosen = append(chosen, c.sym)
				chosenSet[c.sym] = true
			}
		}
		return chosen
	}

	chosenL := pickWithHysteresis(longCands, effTopL, +1)
	chosenS := pickWithHysteresis(shortCands, effTopS, -1)

	type activeLeg struct {
		sym   string
		scale float64
	}
	var active []activeLeg
	for _, s := range chosenL {
		active = append(active, activeLeg{sym: s, scale: +lMult})
	}
	for _, s := range chosenS {
		active = append(active, activeLeg{sym: s, scale: -sMult})
	}

	// 5. Корреляционно-осведомлённое Volatility Targeting взвешивание
	targetDirW := map[string]float64{}
	if len(active) > 0 && !circuitHit {
		sumVar := 0.0
		for i := range active {
			for j := range active {
				corr := 1.0
				if i != j {
					if active[i].sym == SafeHavenSymbol || active[j].sym == SafeHavenSymbol {
						corr = 0.05
					} else if active[i].scale*active[j].scale > 0 {
						corr = 0.55
					} else {
						corr = -0.35
					}
				}
				sumVar += math.Abs(active[i].scale) * math.Abs(active[j].scale) * corr
			}
		}
		unitVol := st.TargetVol / math.Sqrt(math.Max(1.0, sumVar))
		for _, leg := range active {
			rv := in.Assets[leg.sym].Metrics.RV20
			if rv < minAnnualVol {
				rv = minAnnualVol
			}
			w := (unitVol / rv) * leg.scale
			if w > cfg.MaxPositionShare {
				w = cfg.MaxPositionShare
			}
			if w < -cfg.MaxPositionShare {
				w = -cfg.MaxPositionShare
			}
			targetDirW[leg.sym] = w
		}

		// Ограничение общего плеча + плавный drawdown throttle
		gross := 0.0
		for _, w := range targetDirW {
			gross += math.Abs(w)
		}
		if gross > cfg.MaxGrossLeverage {
			sc := cfg.MaxGrossLeverage / gross
			for s := range targetDirW {
				targetDirW[s] *= sc
			}
		}
		if ddScale < 1.0 {
			for s := range targetDirW {
				targetDirW[s] *= ddScale
			}
		}
	}

	// Применяем deadband (не перебалансируем существующие позиции при дрейфе < RebalDeadband)
	for _, sym := range st.Universe {
		oldW := curDirW[sym]
		newW := targetDirW[sym]
		if oldW != 0 && newW != 0 && oldW*newW > 0 && math.Abs(newW-oldW) < st.RebalDeadband {
			targetDirW[sym] = oldW
		}
	}

	// 6. Оверлей Delta-Neutral Funding Carry на свободную маржу UTA
	targetCarryW := map[string]float64{}
	grossDir := 0.0
	netDir := 0.0
	for _, w := range targetDirW {
		grossDir += math.Abs(w)
		netDir += w
	}
	plan.TargetGrossDir = grossDir
	plan.TargetNetDir = netDir

	if st.CarryEnabled && !circuitHit {
		carryBudget := math.Min(st.CarryMaxAlloc, math.Max(0, 0.85-0.45*grossDir))
		carryBudget = math.Min(carryBudget, math.Max(0, cfg.MaxGrossLeverage-grossDir))
		if carryBudget >= 0.08 {
			keepCarry := map[string]bool{}
			for _, sym := range st.Universe {
				if curCarryW[sym] > 0.01 && targetDirW[sym] == 0 {
					m := in.Assets[sym].Metrics
					if m.Valid && m.FundingAPR3d >= st.CarryExitAPR && m.FundingAPR7d >= st.CarryExitAPR {
						keepCarry[sym] = true
					}
				}
			}
			var carryCands []scoredSym
			for _, sym := range st.Universe {
				if keepCarry[sym] || targetDirW[sym] != 0 {
					continue
				}
				if len(cfg.Whitelist) > 0 && !cfg.InWhitelist(sym) {
					continue
				}
				a, ok := in.Assets[sym]
				if !ok || !a.Metrics.Valid || !a.HasLinear || !a.HasSpot {
					continue
				}
				m := a.Metrics
				if m.FundingAPR7d >= st.CarryEntryAPR && m.FundingAPR3d >= st.CarryEntryAPR && m.FundingPosRatio7d >= 0.85 {
					sc := 0.6*m.FundingAPR7d + 0.4*m.FundingAPR3d
					carryCands = append(carryCands, scoredSym{score: sc, sym: sym})
				}
			}
			sort.Slice(carryCands, func(i, j int) bool { return carryCands[i].score > carryCands[j].score })
			chosenCarry := make([]string, 0, 4)
			for _, sym := range st.Universe {
				if keepCarry[sym] {
					chosenCarry = append(chosenCarry, sym)
				}
			}
			for _, c := range carryCands {
				if len(chosenCarry) >= 4 {
					break
				}
				chosenCarry = append(chosenCarry, c.sym)
			}
			if len(chosenCarry) > 0 {
				perSlot := math.Min(0.22, carryBudget/float64(len(chosenCarry)))
				for _, s := range chosenCarry {
					if curCarryW[s] > 0 && math.Abs(perSlot-curCarryW[s]) < 0.06 {
						targetCarryW[s] = curCarryW[s]
					} else {
						targetCarryW[s] = perSlot
					}
					if eligLabel[s] == "FLAT" {
						eligLabel[s] = "CARRY"
					}
				}
			}
		}
	}

	for _, cw := range targetCarryW {
		plan.TargetCarryAlloc += cw
	}

	// 7. Формирование конкретных квантованных торговых действий (приоритеты 1 -> 4)
	dateTag := now.Format("060102")
	for _, sym := range st.Universe {
		a, ok := in.Assets[sym]
		if !ok || !a.Metrics.Valid {
			continue
		}
		h := in.Holdings[sym]
		m := a.Metrics
		refPx := m.LivePrice
		if refPx <= 0 {
			refPx = m.Close
		}

		// Расчёт катастрофического стопа (4x daily ATR) для целевой направленной позиции
		var suggestedSL float64
		tw := targetDirW[sym]
		if tw != 0 && st.ATRStopMult > 0 && m.ATR14Pct > 0 {
			if tw > 0 {
				suggestedSL = refPx * (1.0 - st.ATRStopMult*m.ATR14Pct)
			} else {
				suggestedSL = refPx * (1.0 + st.ATRStopMult*m.ATR14Pct)
			}
			if suggestedSL > 0 && a.HasLinear {
				suggestedSL, _, _ = bybit.QuantizePrice(suggestedSL, a.LinearInst)
			}
		}

		plan.Assets = append(plan.Assets, AssetDecision{
			Symbol:             sym,
			Metrics:            m,
			Eligibility:        eligLabel[sym],
			CurrentDirWeight:   curDirW[sym],
			TargetDirWeight:    tw,
			CurrentCarryWeight: curCarryW[sym],
			TargetCarryWeight:  targetCarryW[sym],
			SuggestedStopLoss:  suggestedSL,
		})

		// 7.0 Проверка открытых заявок по символу: отменяем устаревшие (>2ч) или противоречащие сигналу,
		// а свежие согласованные заявки учитываем, чтобы не дублировать лимитку на каждом тике!
		hasActiveLinOrder := false
		hasActiveSpotOrder := false
		for _, oo := range h.OpenOrders {
			age := time.Duration(0)
			if oo.CreatedTime > 0 {
				age = now.Sub(time.UnixMilli(oo.CreatedTime))
			}
			stale := age > 2*time.Hour
			// Противоречие сигналу: открытая заявка на вход при circuit-breaker или при нулевой/противоположной цели
			conflict := false
			if oo.Category == bybit.CategoryLinear && !oo.ReduceOnly {
				if circuitHit || (tw == 0 && targetCarryW[sym] == 0) {
					conflict = true
				} else if tw > 0 && oo.Side == bybit.SideSell {
					conflict = true
				} else if tw < 0 && oo.Side == bybit.SideBuy {
					conflict = true
				}
			}
			if stale || conflict {
				why := "stale open order (>2h)"
				if conflict {
					why = "open order conflicts with current strategy target/regime"
				}
				plan.Actions = append(plan.Actions, TradeAction{
					Priority:    1,
					Urgency:     "critical",
					Type:        ActionCancelStaleOrder,
					Category:    oo.Category,
					Symbol:      sym,
					OrderID:     oo.OrderID,
					OrderLinkID: oo.OrderLinkID,
					Reason:      fmt.Sprintf("%s: cancel %s %s qty=%.6g @ %.6g", why, oo.Category, oo.Side, oo.Qty, oo.Price),
				})
				continue
			}
			if oo.Category == bybit.CategoryLinear {
				hasActiveLinOrder = true
			} else if oo.Category == bybit.CategorySpot {
				hasActiveSpotOrder = true
			}
		}

		// 7a. Проверка катастрофического биржевого SL на уже открытой направленной позиции (Priority 1)
		if curDirQty[sym] != 0 && tw != 0 && curDirQty[sym]*tw > 0 && suggestedSL > 0 && a.HasLinear {
			needSync := false
			if h.LinearStopLoss <= 0 {
				needSync = true
			} else if curDirQty[sym] > 0 && suggestedSL > h.LinearStopLoss*1.015 {
				// Подтягиваем трейлинг-стоп только вверх для лонга!
				needSync = true
			} else if curDirQty[sym] < 0 && suggestedSL < h.LinearStopLoss*0.985 {
				// Подтягиваем трейлинг-стоп только вниз для шорта!
				needSync = true
			}
			if needSync {
				slF, slStr, err := bybit.QuantizePrice(suggestedSL, a.LinearInst)
				if err == nil && slF > 0 {
					plan.Actions = append(plan.Actions, TradeAction{
						Priority:    1,
						Urgency:     "critical",
						Type:        ActionStopLossSync,
						Category:    bybit.CategoryLinear,
						Symbol:      sym,
						RefPrice:    refPx,
						StopLoss:    slF,
						StopLossStr: slStr,
						Reason:      fmt.Sprintf("sync exchange catastrophe stop (%.1fx ATR14=%.2f%%) -> %s", st.ATRStopMult, m.ATR14Pct*100, slStr),
					})
				}
			}
		}

		// 7b. Проверка рассинхронизации ног Carry (если держим спот без полного хеджа и не в directional)
		if h.SpotQty > 0 && targetCarryW[sym] > 0 && a.HasLinear && a.HasSpot {
			mismatch := h.SpotQty - (-h.LinearSignedQty)
			if math.Abs(mismatch)*refPx >= math.Max(15.0, a.LinearInst.MinNotional) {
				side := bybit.SideSell
				if mismatch < 0 {
					side = bybit.SideBuy
				}
				if act, ok := buildLinearOrder(
					1, "critical", ActionCarryDeltaRepair, sym, side, math.Abs(mismatch),
					refPx, a.LinearBook, a.LinearInst, mismatch < 0, 0, dateTag,
					fmt.Sprintf("repair carry delta mismatch: spot=%.6g vs linear=%.6g", h.SpotQty, h.LinearSignedQty),
				); ok {
					plan.Actions = append(plan.Actions, act)
				}
			}
		}

		// 7c. Выход из Carry (если держали Carry, а целевой Carry == 0) — Priority 2
		if curCarryQty[sym] > 0 && targetCarryW[sym] == 0 && a.HasLinear && a.HasSpot {
			if act, ok := buildLinearOrder(
				2, "high", ActionExitCarry, sym, bybit.SideBuy, curCarryQty[sym],
				refPx, a.LinearBook, a.LinearInst, true, 0, dateTag,
				fmt.Sprintf("exit carry short leg: 3dAPR=%.1f%% 7dAPR=%.1f%% < exit %.1f%%", m.FundingAPR3d*100, m.FundingAPR7d*100, st.CarryExitAPR*100),
			); ok {
				plan.Actions = append(plan.Actions, act)
			}
			spotRef := m.SpotPrice
			if spotRef <= 0 {
				spotRef = refPx
			}
			if act, ok := buildSpotOrder(
				2, "high", ActionExitCarry, sym, bybit.SideSell, curCarryQty[sym],
				spotRef, a.SpotBook, a.SpotInst, dateTag,
				fmt.Sprintf("exit carry spot leg: 3dAPR=%.1f%% 7dAPR=%.1f%%", m.FundingAPR3d*100, m.FundingAPR7d*100),
			); ok {
				plan.Actions = append(plan.Actions, act)
			}
		}

		// 7d. Закрытие или ребалансировка Directional Linear позиции
		if a.HasLinear {
			targetQty := (tw * in.EquityUSDT) / refPx
			deltaQty := targetQty - curDirQty[sym]
			deltaNotional := math.Abs(deltaQty) * refPx

			if curDirQty[sym] != 0 && (tw == 0 || curDirQty[sym]*tw < 0) {
				// Сначала полное закрытие старой стороны (ReduceOnly, Priority 2!)
				closeSide := bybit.SideSell
				if curDirQty[sym] < 0 {
					closeSide = bybit.SideBuy
				}
				if act, ok := buildLinearOrder(
					2, "high", ActionCloseDirectional, sym, closeSide, math.Abs(curDirQty[sym]),
					refPx, a.LinearBook, a.LinearInst, true, 0, dateTag,
					fmt.Sprintf("close directional %s (regime=%s, score=%+.3f, target=%.1f%%)", sym, plan.Regime, m.CompositeScore, tw*100),
				); ok {
					plan.Actions = append(plan.Actions, act)
				}
			} else if deltaNotional >= math.Max(15.0, a.LinearInst.MinNotional) && !hasActiveLinOrder {
				side := bybit.SideBuy
				if deltaQty < 0 {
					side = bybit.SideSell
				}
				reducing := curDirQty[sym] != 0 && (curDirQty[sym]*deltaQty < 0) && (math.Abs(deltaQty) <= math.Abs(curDirQty[sym])+1e-9)
				actType := ActionOpenDirectional
				prio, urg := 3, "normal"
				if curDirQty[sym] != 0 {
					actType = ActionRebalanceDirectional
					if reducing {
						prio, urg = 2, "high"
					}
				}
				// Ограничиваем разовый ордер лимитом BYBIT_MAX_ORDER_USDT (ступенчатый набор крупной позиции)
				qtyToPlace := math.Abs(deltaQty)
				if cfg.MaxOrderUSDT > 0 && qtyToPlace*refPx > cfg.MaxOrderUSDT*0.98 && !reducing {
					qtyToPlace = (cfg.MaxOrderUSDT * 0.98) / refPx
				}
				slForEntry := suggestedSL
				if reducing {
					slForEntry = 0
				}
				if act, ok := buildLinearOrder(
					prio, urg, actType, sym, side, qtyToPlace,
					refPx, a.LinearBook, a.LinearInst, reducing, slForEntry, dateTag,
					fmt.Sprintf("%s %s target=%.1f%% cur=%.1f%% (score=%+.3f, rv20=%.0f%%, regime=%s)",
						actType, sym, tw*100, curDirW[sym]*100, m.CompositeScore, m.RV20*100, plan.Regime),
				); ok {
					plan.Actions = append(plan.Actions, act)
				}
			}
		}

		// 7e. Вход в Delta-Neutral Funding Carry (парные Spot Buy + Linear Short с одинаковым qty) — Priority 4
		if targetCarryW[sym] > curCarryW[sym]+0.02 && a.HasLinear && a.HasSpot && !hasActiveLinOrder && !hasActiveSpotOrder {
			spotRef := m.SpotPrice
			if spotRef <= 0 {
				spotRef = refPx
			}
			addNotional := (targetCarryW[sym] - curCarryW[sym]) * in.EquityUSDT
			if cfg.MaxOrderUSDT > 0 && addNotional > cfg.MaxOrderUSDT*0.98 {
				addNotional = cfg.MaxOrderUSDT * 0.98
			}
			// Используем более грубый шаг количества (max(spot.QtyStep, linear.QtyStep)),
			// чтобы обе ноги имели строго идентичный объём в базовой монете (дельта = 0!).
			commonStep := math.Max(a.LinearInst.QtyStep, a.SpotInst.QtyStep)
			pairQty := bybit.FloorToStep(addNotional/refPx, commonStep)
			if pairQty >= math.Max(a.LinearInst.MinOrderQty, a.SpotInst.MinOrderQty) &&
				pairQty*refPx >= math.Max(15.0, math.Max(a.LinearInst.MinNotional, a.SpotInst.MinNotional)) {
				reason := fmt.Sprintf("enter delta-neutral carry: 7dAPR=%.1f%% 3dAPR=%.1f%% pos=%.0f%% basis=%+.1fbps",
					m.FundingAPR7d*100, m.FundingAPR3d*100, m.FundingPosRatio7d*100, m.BasisBps)
				spotAct, okS := buildSpotOrder(4, "low", ActionEnterCarry, sym, bybit.SideBuy, pairQty, spotRef, a.SpotBook, a.SpotInst, dateTag, reason+" [spot long leg]")
				linAct, okL := buildLinearOrder(4, "low", ActionEnterCarry, sym, bybit.SideSell, pairQty, refPx, a.LinearBook, a.LinearInst, false, 0, dateTag, reason+" [perp short hedge]")
				if okS && okL {
					plan.Actions = append(plan.Actions, spotAct, linAct)
				}
			}
		}
	}

	sort.SliceStable(plan.Actions, func(i, j int) bool {
		if plan.Actions[i].Priority != plan.Actions[j].Priority {
			return plan.Actions[i].Priority < plan.Actions[j].Priority
		}
		return plan.Actions[i].Symbol < plan.Actions[j].Symbol
	})
	plan.Actionable = len(plan.Actions) > 0
	return plan
}

func buildLinearOrder(
	prio int, urg, actType, sym, side string, qty, refPx float64,
	ob bybit.Orderbook, inst bybit.Instrument, reduceOnly bool, sl float64, dateTag, reason string,
) (TradeAction, bool) {
	qf, qstr, err := bybit.QuantizeQty(qty, inst)
	if err != nil || qf <= 0 || (inst.MinOrderQty > 0 && qf+1e-12 < inst.MinOrderQty) {
		return TradeAction{}, false
	}

	// Выбор лимитной цены и TIF:
	// - Для срочных выходов (reduceOnly): агрессивная лимитка IOC (+0.15% буфер), чтобы гарантировать выход.
	// - Для спокойных входов/ребаланса: пассивная лимитка PostOnly на лучшем bid/ask (комиссия 2 bps!).
	var rawPx float64
	tif := bybit.TIFPostOnly
	if reduceOnly {
		tif = bybit.TIFIOC
		if side == bybit.SideBuy {
			base := ob.BestAsk
			if base <= 0 {
				base = refPx
			}
			rawPx = base * 1.0015
		} else {
			base := ob.BestBid
			if base <= 0 {
				base = refPx
			}
			rawPx = base * 0.9985
		}
	} else {
		if side == bybit.SideBuy {
			rawPx = ob.BestBid
			if rawPx <= 0 {
				rawPx = refPx * 0.9998
			}
			if ob.BestAsk > 0 && rawPx >= ob.BestAsk && inst.TickSize > 0 {
				rawPx = ob.BestAsk - inst.TickSize
			}
		} else {
			rawPx = ob.BestAsk
			if rawPx <= 0 {
				rawPx = refPx * 1.0002
			}
			if ob.BestBid > 0 && rawPx <= ob.BestBid && inst.TickSize > 0 {
				rawPx = ob.BestBid + inst.TickSize
			}
		}
	}

	pf, pstr, err := bybit.QuantizePrice(rawPx, inst)
	if err != nil || pf <= 0 {
		return TradeAction{}, false
	}
	notional := qf * pf
	if !reduceOnly && inst.MinNotional > 0 && notional < inst.MinNotional {
		return TradeAction{}, false
	}

	var slF float64
	var slStr string
	if sl > 0 {
		slF, slStr, _ = bybit.QuantizePrice(sl, inst)
	}

	return TradeAction{
		Priority:     prio,
		Urgency:      urg,
		Type:         actType,
		Category:     bybit.CategoryLinear,
		Symbol:       sym,
		Side:         side,
		OrderType:    bybit.OrderTypeLimit,
		TimeInForce:  tif,
		Qty:          qf,
		QtyStr:       qstr,
		Price:        pf,
		PriceStr:     pstr,
		RefPrice:     refPx,
		NotionalUSDT: notional,
		ReduceOnly:   reduceOnly,
		StopLoss:     slF,
		StopLossStr:  slStr,
		OrderLinkID:  makeLinkID(dateTag, "lin", actType, sym, side, qstr),
		Reason:       reason,
	}, true
}

func buildSpotOrder(
	prio int, urg, actType, sym, side string, qty, refPx float64,
	ob bybit.Orderbook, inst bybit.Instrument, dateTag, reason string,
) (TradeAction, bool) {
	qf, qstr, err := bybit.QuantizeQty(qty, inst)
	if err != nil || qf <= 0 || (inst.MinOrderQty > 0 && qf+1e-12 < inst.MinOrderQty) {
		return TradeAction{}, false
	}
	tif := bybit.TIFPostOnly
	var rawPx float64
	if actType == ActionExitCarry {
		tif = bybit.TIFIOC
		base := ob.BestBid
		if base <= 0 {
			base = refPx
		}
		rawPx = base * 0.9985
	} else {
		if side == bybit.SideBuy {
			rawPx = ob.BestBid
			if rawPx <= 0 {
				rawPx = refPx * 0.9998
			}
			if ob.BestAsk > 0 && rawPx >= ob.BestAsk && inst.TickSize > 0 {
				rawPx = ob.BestAsk - inst.TickSize
			}
		} else {
			rawPx = ob.BestAsk
			if rawPx <= 0 {
				rawPx = refPx * 1.0002
			}
			if ob.BestBid > 0 && rawPx <= ob.BestBid && inst.TickSize > 0 {
				rawPx = ob.BestBid + inst.TickSize
			}
		}
	}
	pf, pstr, err := bybit.QuantizePrice(rawPx, inst)
	if err != nil || pf <= 0 {
		return TradeAction{}, false
	}
	notional := qf * pf
	if inst.MinNotional > 0 && notional < inst.MinNotional {
		return TradeAction{}, false
	}
	return TradeAction{
		Priority:     prio,
		Urgency:      urg,
		Type:         actType,
		Category:     bybit.CategorySpot,
		Symbol:       sym,
		Side:         side,
		OrderType:    bybit.OrderTypeLimit,
		TimeInForce:  tif,
		Qty:          qf,
		QtyStr:       qstr,
		Price:        pf,
		PriceStr:     pstr,
		RefPrice:     refPx,
		NotionalUSDT: notional,
		OrderLinkID:  makeLinkID(dateTag, "spt", actType, sym, side, qstr),
		Reason:       reason,
	}, true
}

func makeLinkID(dateTag, cat, actType, sym, side, qtyStr string) string {
	h := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%s|%s|%s|%s", dateTag, cat, actType, sym, side, qtyStr)))
	shortSym := strings.TrimSuffix(strings.ToUpper(sym), "USDT")
	if len(shortSym) > 6 {
		shortSym = shortSym[:6]
	}
	sideCh := "b"
	if side == bybit.SideSell {
		sideCh = "s"
	}
	id := fmt.Sprintf("aw-%s-%s-%s-%s-%s", dateTag, cat, shortSym, sideCh, hex.EncodeToString(h[:])[:8])
	if len(id) > 36 {
		id = id[:36]
	}
	return id
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
