package bybitrisk

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/risk"
)

var (
	ErrTradingDisabled     = errors.New("bybit trading is disabled")
	ErrUIDMismatch         = errors.New("bybit account UID does not match BYBIT_ALLOWED_UID")
	ErrNotWhitelisted      = errors.New("bybit symbol is not in whitelist")
	ErrInstrumentInactive  = errors.New("bybit instrument is not in Trading status")
	ErrInvalidOrder        = errors.New("invalid bybit order parameters")
	ErrPriceCollar         = errors.New("order price deviates too far from reference market price")
	ErrOrderTooBig         = errors.New("order exceeds BYBIT_MAX_ORDER_USDT")
	ErrPositionShare       = errors.New("position exceeds BYBIT_MAX_POSITION_SHARE")
	ErrGrossLeverage       = errors.New("portfolio exposure exceeds BYBIT_MAX_GROSS_LEVERAGE")
	ErrLeverageTooHigh     = errors.New("leverage exceeds BYBIT_MAX_LEVERAGE")
	ErrShortForbidden      = errors.New("shorting is disabled (BYBIT_ALLOW_SHORTS=false)")
	ErrInsufficientMargin  = errors.New("insufficient free USDT / available margin")
	ErrDrawdownCircuit     = errors.New("drawdown circuit breaker active (only reduce-only exits allowed)")
	ErrDailyLossCircuit    = errors.New("daily loss circuit breaker active (only reduce-only exits allowed)")
	ErrReduceOnlyMismatch  = errors.New("reduce-only order exceeds or does not match open position")
)

// OrderIntent — намерение выставить ордер на Bybit.
type OrderIntent struct {
	Category    string  `json:"category"` // linear | spot
	Symbol      string  `json:"symbol"`
	Side        string  `json:"side"`       // Buy | Sell
	OrderType   string  `json:"order_type"` // Limit (only)
	TimeInForce string  `json:"time_in_force"`
	Qty         float64 `json:"qty"`
	Price       float64 `json:"price"`
	RefPrice    float64 `json:"ref_price"` // текущая рыночная (mark/last) цена для fat-finger проверки
	ReduceOnly  bool    `json:"reduce_only"`
	StopLoss    float64 `json:"stop_loss,omitempty"`
	TakeProfit  float64 `json:"take_profit,omitempty"`
	OrderLinkID string  `json:"order_link_id,omitempty"`
}

// AccountSnapshot — состояние UTA-счёта на момент риск-проверки.
type AccountSnapshot struct {
	AccountUID          string
	TotalEquityUSDT     float64
	AvailableMarginUSDT float64
	FreeUSDT            float64
	// LinearSignedQty: symbol -> знаковое количество (+long, -short)
	LinearSignedQty map[string]float64
	// LinearValueUSDT: symbol -> текущая стоимость позиции по модулю
	LinearValueUSDT map[string]float64
	// SpotBalance: baseCoin (напр. "BTC") -> свободный баланс монеты на споте
	SpotBalance map[string]float64
	// SpotValueUSDT: symbol (напр. "BTCUSDT") -> рыночная стоимость спот-позиции
	SpotValueUSDT map[string]float64
	// OpenOrderNotionalUSDT — суммарный нотионал открытых риск-увеличивающих заявок (по модулю)
	OpenOrderNotionalUSDT float64
}

// Reservation — атомарная бронь слота дневных лимитов Bybit.
type Reservation struct {
	NotionalUSDT float64
	once         sync.Once
	err          error
	store        *risk.CounterStore
	date         string
}

func (r *Reservation) Release() error {
	if r == nil {
		return nil
	}
	r.once.Do(func() {
		r.err = r.store.Release(r.date, r.NotionalUSDT)
	})
	return r.err
}

// Engine — серверный риск-движок Bybit. Все проверки выполняются строго ДО отправки ордера.
type Engine struct {
	cfg      *config.BybitConfig
	counters *risk.CounterStore
	audit    *risk.Audit
	equity   *EquityTracker
	today    func() string
}

func NewEngine(cfg *config.BybitConfig, counters *risk.CounterStore, audit *risk.Audit, eq *EquityTracker) *Engine {
	if cfg == nil {
		panic("bybitrisk: nil config")
	}
	if counters == nil {
		panic("bybitrisk: nil counters")
	}
	if audit == nil {
		panic("bybitrisk: nil audit")
	}
	if eq == nil {
		panic("bybitrisk: nil equity tracker")
	}
	return &Engine{
		cfg:      cfg,
		counters: counters,
		audit:    audit,
		equity:   eq,
		today:    func() string { return time.Now().UTC().Format("2006-01-02") },
	}
}

func (e *Engine) Audit() *risk.Audit            { return e.audit }
func (e *Engine) Counters() *risk.CounterStore  { return e.counters }
func (e *Engine) Equity() *EquityTracker        { return e.equity }
func (e *Engine) Today() string                 { return e.today() }

// CheckOrder выполняет полный конвейер проверок, атомарно резервирует дневной лимит
// и пишет fail-closed запись в аудит-лог.
func (e *Engine) CheckOrder(in OrderIntent, inst bybit.Instrument, snap AccountSnapshot) (*Reservation, error) {
	date := e.today()
	ddFrac, dailyRetFrac, _ := e.equity.Observe(date, snap.TotalEquityUSDT)

	notional, isRiskReducing, err := e.check(in, inst, snap, ddFrac, dailyRetFrac)

	var res *Reservation
	if err == nil {
		if rerr := e.counters.Reserve(date, notional, e.cfg.MaxOrdersPerDay, e.cfg.MaxTurnoverPerDayUSDT); rerr != nil {
			err = rerr
		} else {
			res = &Reservation{NotionalUSDT: notional, store: e.counters, date: date}
		}
	}

	verdict := "allowed"
	if err != nil {
		verdict = err.Error()
	}
	if logErr := e.audit.Log("bybit_order_check", map[string]any{
		"intent":        in,
		"notional_usdt": notional,
		"risk_reducing": isRiskReducing,
		"drawdown_pct":  ddFrac * 100,
		"daily_ret_pct": dailyRetFrac * 100,
		"verdict":       verdict,
	}); errors.Is(logErr, risk.ErrAuditUnavailable) {
		if res != nil {
			_ = res.Release()
		}
		return nil, fmt.Errorf("bybitrisk: audit unavailable, order refused: %w", logErr)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (e *Engine) check(in OrderIntent, inst bybit.Instrument, snap AccountSnapshot, ddFrac, dailyRetFrac float64) (float64, bool, error) {
	if ok, reason := e.cfg.TradingAllowed(); !ok {
		return 0, false, fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
	}
	if e.cfg.AllowedUID != "" && !e.cfg.PaperTrading {
		if snap.AccountUID == "" || snap.AccountUID != e.cfg.AllowedUID {
			return 0, false, fmt.Errorf("%w: got %q want %q", ErrUIDMismatch, snap.AccountUID, e.cfg.AllowedUID)
		}
	}
	if in.Category != bybit.CategoryLinear && in.Category != bybit.CategorySpot {
		return 0, false, fmt.Errorf("%w: unsupported category %q", ErrInvalidOrder, in.Category)
	}
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	if sym == "" || sym != strings.ToUpper(inst.Symbol) || in.Category != inst.Category {
		return 0, false, fmt.Errorf("%w: instrument mismatch intent=%s:%s resolved=%s:%s", ErrInvalidOrder, in.Category, sym, inst.Category, inst.Symbol)
	}
	if !e.cfg.InWhitelist(sym) {
		return 0, false, fmt.Errorf("%w: %s", ErrNotWhitelisted, sym)
	}
	if inst.Status != "" && !strings.EqualFold(inst.Status, "Trading") {
		return 0, false, fmt.Errorf("%w: %s status=%q", ErrInstrumentInactive, sym, inst.Status)
	}
	if in.Side != bybit.SideBuy && in.Side != bybit.SideSell {
		return 0, false, fmt.Errorf("%w: side must be Buy or Sell, got %q", ErrInvalidOrder, in.Side)
	}
	if in.OrderType != bybit.OrderTypeLimit {
		return 0, false, fmt.Errorf("%w: only Limit orders are permitted, got %q", ErrInvalidOrder, in.OrderType)
	}
	switch in.TimeInForce {
	case "", bybit.TIFGTC, bybit.TIFPostOnly, bybit.TIFIOC:
	default:
		return 0, false, fmt.Errorf("%w: unsupported timeInForce %q", ErrInvalidOrder, in.TimeInForce)
	}
	if !(in.Qty > 0) || math.IsInf(in.Qty, 0) {
		return 0, false, fmt.Errorf("%w: qty must be positive finite, got %v", ErrInvalidOrder, in.Qty)
	}
	if !(in.Price > 0) || math.IsInf(in.Price, 0) {
		return 0, false, fmt.Errorf("%w: price must be positive finite, got %v", ErrInvalidOrder, in.Price)
	}
	if !(in.RefPrice > 0) || math.IsInf(in.RefPrice, 0) {
		return 0, false, fmt.Errorf("%w: ref_price must be positive finite, got %v", ErrInvalidOrder, in.RefPrice)
	}
	if in.StopLoss != 0 {
		if !(in.StopLoss > 0) || math.IsInf(in.StopLoss, 0) {
			return 0, false, fmt.Errorf("%w: stop_loss must be positive finite, got %v", ErrInvalidOrder, in.StopLoss)
		}
		if in.Side == bybit.SideBuy && in.StopLoss >= in.Price {
			return 0, false, fmt.Errorf("%w: buy stop_loss %.6g must be < price %.6g", ErrInvalidOrder, in.StopLoss, in.Price)
		}
		if in.Side == bybit.SideSell && in.StopLoss <= in.Price {
			return 0, false, fmt.Errorf("%w: sell stop_loss %.6g must be > price %.6g", ErrInvalidOrder, in.StopLoss, in.Price)
		}
	}
	if in.TakeProfit != 0 {
		if !(in.TakeProfit > 0) || math.IsInf(in.TakeProfit, 0) {
			return 0, false, fmt.Errorf("%w: take_profit must be positive finite, got %v", ErrInvalidOrder, in.TakeProfit)
		}
		if in.Side == bybit.SideBuy && in.TakeProfit <= in.Price {
			return 0, false, fmt.Errorf("%w: buy take_profit %.6g must be > price %.6g", ErrInvalidOrder, in.TakeProfit, in.Price)
		}
		if in.Side == bybit.SideSell && in.TakeProfit >= in.Price {
			return 0, false, fmt.Errorf("%w: sell take_profit %.6g must be < price %.6g", ErrInvalidOrder, in.TakeProfit, in.Price)
		}
	}
	if inst.QtyStep > 0 && !bybit.IsMultipleOfStep(in.Qty, inst.QtyStep) {
		return 0, false, fmt.Errorf("%w: qty %v not multiple of qtyStep %v", ErrInvalidOrder, in.Qty, inst.QtyStep)
	}
	if inst.TickSize > 0 && !bybit.IsMultipleOfStep(in.Price, inst.TickSize) {
		return 0, false, fmt.Errorf("%w: price %v not multiple of tickSize %v", ErrInvalidOrder, in.Price, inst.TickSize)
	}
	if inst.MinOrderQty > 0 && in.Qty+1e-12 < inst.MinOrderQty {
		return 0, false, fmt.Errorf("%w: qty %v < minOrderQty %v", ErrInvalidOrder, in.Qty, inst.MinOrderQty)
	}
	if inst.MaxOrderQty > 0 && in.Qty > inst.MaxOrderQty+1e-12 {
		return 0, false, fmt.Errorf("%w: qty %v > maxOrderQty %v", ErrInvalidOrder, in.Qty, inst.MaxOrderQty)
	}

	notional := in.Qty * in.Price
	if inst.MinNotional > 0 && notional+1e-9 < inst.MinNotional {
		return 0, false, fmt.Errorf("%w: notional %.4f < minNotional %.4f", ErrInvalidOrder, notional, inst.MinNotional)
	}

	// Fat-finger price collar: блокируем ошибочные цены далеко от рынка.
	devPct := math.Abs(in.Price-in.RefPrice) / in.RefPrice * 100.0
	if devPct > e.cfg.MaxPriceDeviationPct {
		return 0, false, fmt.Errorf("%w: %.2f%% > %.2f%% (price=%.6g ref=%.6g)", ErrPriceCollar, devPct, e.cfg.MaxPriceDeviationPct, in.Price, in.RefPrice)
	}

	// Проверка: уменьшает ли заявка существующий риск?
	curLinear := snap.LinearSignedQty[sym]
	spotBal := snap.SpotBalance[inst.BaseCoin]
	isRiskReducing := false

	if in.Category == bybit.CategorySpot && in.Side == bybit.SideSell {
		if in.Qty > spotBal+1e-9 {
			return 0, false, fmt.Errorf("%w: spot sell %.8g exceeds balance %.8g %s", ErrShortForbidden, in.Qty, spotBal, inst.BaseCoin)
		}
		// Если шорты запрещены, нельзя продать спот-хедж раньше закрытия линейного шорта carry!
		if !e.cfg.AllowShorts && curLinear < -1e-9 && (spotBal-in.Qty)+1e-9 < -curLinear {
			return 0, false, fmt.Errorf("%w: cannot sell spot hedge before closing linear short (remaining spot %.8g < short %.8g)", ErrShortForbidden, spotBal-in.Qty, -curLinear)
		}
		isRiskReducing = true
	} else if in.Category == bybit.CategoryLinear && in.ReduceOnly {
		if in.Side == bybit.SideSell && curLinear > 0 && in.Qty <= curLinear+1e-9 {
			isRiskReducing = true
		} else if in.Side == bybit.SideBuy && curLinear < 0 && in.Qty <= -curLinear+1e-9 {
			isRiskReducing = true
		} else {
			return 0, false, fmt.Errorf("%w: side=%s qty=%v current_linear=%v", ErrReduceOnlyMismatch, in.Side, in.Qty, curLinear)
		}
	} else if in.Category == bybit.CategoryLinear {
		// Даже без флага reduceOnly частичное закрытие противоположной позиции не увеличивает риск,
		// если не переворачивает позицию.
		if in.Side == bybit.SideSell && curLinear > 0 && in.Qty <= curLinear+1e-9 {
			isRiskReducing = true
		} else if in.Side == bybit.SideBuy && curLinear < 0 && in.Qty <= -curLinear+1e-9 {
			isRiskReducing = true
		}
	}

	// Reduce-only выходы ВСЕГДА разрешены при активном circuit-breaker'е (никогда не запираем убыточную позицию!).
	if isRiskReducing {
		if notional > e.cfg.MaxOrderUSDT*1.5 {
			// Для закрытия позиции допускаем запас 1.5x (на случай роста позиции в профите),
			// чтобы выход по TP не блокировался ErrOrderTooBig.
			return 0, true, fmt.Errorf("%w: exit %.2f > %.2f (1.5x cap)", ErrOrderTooBig, notional, e.cfg.MaxOrderUSDT*1.5)
		}
		return notional, true, nil
	}

	// --- Ниже: только риск-увеличивающие заявки ---
	if ddFrac*100.0 >= e.cfg.MaxDrawdownPct {
		return 0, false, fmt.Errorf("%w: drawdown %.2f%% >= %.2f%%", ErrDrawdownCircuit, ddFrac*100.0, e.cfg.MaxDrawdownPct)
	}
	if -dailyRetFrac*100.0 >= e.cfg.MaxDailyLossPct {
		return 0, false, fmt.Errorf("%w: daily loss %.2f%% >= %.2f%%", ErrDailyLossCircuit, -dailyRetFrac*100.0, e.cfg.MaxDailyLossPct)
	}

	if notional > e.cfg.MaxOrderUSDT {
		return 0, false, fmt.Errorf("%w: %.2f > %.2f", ErrOrderTooBig, notional, e.cfg.MaxOrderUSDT)
	}

	// Запрет голого шорта при BYBIT_ALLOW_SHORTS=false (кроме 1:1 захеджированного спотом carry-шорта!).
	if in.Category == bybit.CategoryLinear && in.Side == bybit.SideSell {
		newSigned := curLinear - in.Qty
		if newSigned < -1e-9 && !e.cfg.AllowShorts {
			// Проверяем, покрыт ли шорт реальным спот-остатком базовой монеты (delta-neutral funding carry).
			if -newSigned > spotBal+1e-9 {
				return 0, false, fmt.Errorf("%w: resulting linear short %.8g exceeds spot hedge %.8g %s", ErrShortForbidden, -newSigned, spotBal, inst.BaseCoin)
			}
		}
	}

	eq := snap.TotalEquityUSDT
	if !(eq > 0) || math.IsInf(eq, 0) {
		return 0, false, fmt.Errorf("%w: account equity unknown (%v)", ErrPositionShare, eq)
	}

	// Проверка свободных средств / доступной маржи
	if in.Category == bybit.CategorySpot && in.Side == bybit.SideBuy {
		need := notional * 1.0015 // буфер 15 bps на комиссию спота
		if snap.FreeUSDT < need {
			return 0, false, fmt.Errorf("%w: free USDT %.2f < %.2f", ErrInsufficientMargin, snap.FreeUSDT, need)
		}
	} else if in.Category == bybit.CategoryLinear {
		// Консервативная проверка маржи (при 1x..MaxLeverage, с запасом 5%)
		lev := e.cfg.MaxLeverage
		if lev < 1 {
			lev = 1
		}
		needMargin := (notional / lev) * 1.05
		if snap.AvailableMarginUSDT < needMargin {
			return 0, false, fmt.Errorf("%w: available margin %.2f < %.2f", ErrInsufficientMargin, snap.AvailableMarginUSDT, needMargin)
		}
	}

	// Проверка доли одного инструмента и общего gross leverage портфеля.
	// Дельта-нейтральная пара (Spot Long + Linear Short на один актив) взаимно снижает
	// чистый направленный риск: для Single-Symbol Share оцениваем направленную позицию,
	// а для Gross Leverage — сумму всех линейных + спот позиций (с учётом carry-бюджета).
	postLinearSigned := curLinear
	postSpotQty := spotBal
	if in.Category == bybit.CategoryLinear {
		if in.Side == bybit.SideBuy {
			postLinearSigned += in.Qty
		} else {
			postLinearSigned -= in.Qty
		}
	} else if in.Category == bybit.CategorySpot && in.Side == bybit.SideBuy {
		postSpotQty += in.Qty
	}

	postNetSymVal := math.Abs(postLinearSigned+postSpotQty) * in.RefPrice
	postSymShare := postNetSymVal / eq
	if postSymShare > e.cfg.MaxPositionShare+1e-6 {
		return 0, false, fmt.Errorf("%w: net %s share %.4f > %.4f", ErrPositionShare, sym, postSymShare, e.cfg.MaxPositionShare)
	}
	// Также ограничиваем размер одной ноги (чтобы carry-нога не съела весь портфель на одном альте)
	singleLegVal := math.Max(math.Abs(postLinearSigned), postSpotQty) * in.RefPrice
	legCap := math.Max(e.cfg.MaxPositionShare, 0.30)
	if singleLegVal/eq > legCap+1e-6 {
		return 0, false, fmt.Errorf("%w: single-leg %s share %.4f > %.4f", ErrPositionShare, sym, singleLegVal/eq, legCap)
	}

	// Суммарная брутто-экспозиция всех активов:
	// для хеджированной carry-пары считаем 1x (а не 2x за обе компенсирующие ноги),
	// плюс открытые заявки, плюс добавляемый нотионал.
	grossVal := snap.OpenOrderNotionalUSDT
	seen := map[string]bool{}
	for s, lv := range snap.LinearValueUSDT {
		sv := snap.SpotValueUSDT[s]
		// Для хеджированного carry (spot long + perp short) берём max(spot, linear), а не сумму,
		// т.к. дельта = 0; для односторонней позиции это просто |pos|.
		if s == sym {
			seen[s] = true
			continue
		}
		grossVal += math.Max(lv, sv)
	}
	for s, sv := range snap.SpotValueUSDT {
		if seen[s] || s == sym {
			continue
		}
		if _, hasLin := snap.LinearValueUSDT[s]; !hasLin {
			grossVal += sv
		}
	}
	grossVal += singleLegVal

	grossLev := grossVal / eq
	if grossLev > e.cfg.MaxGrossLeverage+1e-6 {
		return 0, false, fmt.Errorf("%w: gross exposure %.3fx > %.3fx", ErrGrossLeverage, grossLev, e.cfg.MaxGrossLeverage)
	}

	return notional, false, nil
}

// CheckLeverage проверяет лимит кредитного плеча ДО вызова /v5/position/set-leverage.
func (e *Engine) CheckLeverage(symbol string, leverage float64, accountUID string) error {
	var err error
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	switch {
	case func() bool { ok, _ := e.cfg.TradingAllowed(); return !ok }():
		_, reason := e.cfg.TradingAllowed()
		err = fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
	case e.cfg.AllowedUID != "" && !e.cfg.PaperTrading && accountUID != e.cfg.AllowedUID:
		err = fmt.Errorf("%w: got %q want %q", ErrUIDMismatch, accountUID, e.cfg.AllowedUID)
	case !e.cfg.InWhitelist(sym):
		err = fmt.Errorf("%w: %s", ErrNotWhitelisted, sym)
	case !(leverage >= 1.0) || math.IsInf(leverage, 0) || leverage > e.cfg.MaxLeverage:
		err = fmt.Errorf("%w: requested %.2fx, max allowed %.2fx", ErrLeverageTooHigh, leverage, e.cfg.MaxLeverage)
	}
	verdict := "allowed"
	if err != nil {
		verdict = err.Error()
	}
	if logErr := e.audit.Log("bybit_leverage_check", map[string]any{
		"symbol": sym, "leverage": leverage, "verdict": verdict,
	}); errors.Is(logErr, risk.ErrAuditUnavailable) {
		return fmt.Errorf("bybitrisk: audit unavailable: %w", logErr)
	}
	return err
}

func (e *Engine) AuditPosted(in OrderIntent, orderID string, notional float64, paper bool) {
	_ = e.audit.Log("bybit_order_posted", map[string]any{
		"intent":        in,
		"order_id":      orderID,
		"notional_usdt": notional,
		"paper":         paper,
	})
}
