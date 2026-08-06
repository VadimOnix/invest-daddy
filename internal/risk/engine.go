// Package risk — серверные риск-лимиты. Модель может обойти промпт,
// но не эти проверки: каждая выполняется до обращения к API брокера.
package risk

import (
	"errors"
	"fmt"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
)

var (
	ErrAccountForbidden    = errors.New("account is not the allowed trade account")
	ErrTradingDisabled     = errors.New("trading is disabled")
	ErrNotWhitelisted      = errors.New("instrument is not in whitelist")
	ErrUnsupportedCurrency = errors.New("only RUB instruments are tradable")
	ErrInvalidOrder        = errors.New("lots and price must be positive")
	ErrOrderTooBig         = errors.New("order exceeds MAX_ORDER_RUB")
	ErrTooManyOrders       = errors.New("MAX_ORDERS_PER_DAY reached")
	ErrTurnoverLimit       = errors.New("MAX_TURNOVER_PER_DAY exceeded")
	ErrShortForbidden      = errors.New("sell exceeds current position (shorts forbidden)")
	ErrInsufficientCash    = errors.New("not enough free RUB (margin forbidden)")
	ErrPositionShare       = errors.New("position would exceed MAX_POSITION_SHARE")
)

type OrderIntent struct {
	AccountID    string  `json:"account_id"`
	InstrumentID string  `json:"instrument_id"`
	Lots         int64   `json:"lots"`
	Price        float64 `json:"price"`
	Direction    string  `json:"direction"` // buy|sell
}

// Snapshot — состояние счёта на момент проверки (в рублях).
type Snapshot struct {
	TotalRUB         float64
	FreeRUB          float64
	PositionValueRUB map[string]float64 // uid → текущая стоимость позиции
	PositionLots     map[string]int64   // uid → лоты в наличии
}

type Engine struct {
	cfg      *config.Config
	counters *CounterStore
	audit    *Audit
	today    func() string
}

func NewEngine(cfg *config.Config, counters *CounterStore, audit *Audit) *Engine {
	return &Engine{cfg: cfg, counters: counters, audit: audit,
		today: func() string { return time.Now().UTC().Format("2006-01-02") }}
}

// Audit возвращает аудит-лог для событий вне CheckOrder (тела заявок и ответов).
func (e *Engine) Audit() *Audit { return e.audit }

// CheckOrder прогоняет заявку через все лимиты. Порядок фиксирован:
// счёт → вкл/kill switch → whitelist → валюта → корректность направления →
// шорт (sell, раньше размера — шорт запрещён категорически, независимо от
// того, уложилась бы заявка в MAX_ORDER_RUB) → размер → счётчики →
// нехватка средств/доля (buy).
func (e *Engine) CheckOrder(in OrderIntent, inst instruments.Instrument, snap Snapshot) error {
	err := e.check(in, inst, snap)
	verdict := "allowed"
	if err != nil {
		verdict = err.Error()
	}
	e.audit.Log("order_check", map[string]any{"intent": in, "verdict": verdict})
	return err
}

func (e *Engine) check(in OrderIntent, inst instruments.Instrument, snap Snapshot) error {
	if in.AccountID != e.cfg.AllowedTradeAccountID {
		return fmt.Errorf("%w: %q", ErrAccountForbidden, in.AccountID)
	}
	if ok, reason := e.cfg.TradingAllowed(); !ok {
		return fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
	}
	if !e.cfg.InWhitelist(inst.UID) && !e.cfg.InWhitelist(inst.Ticker) {
		return fmt.Errorf("%w: %s (%s)", ErrNotWhitelisted, inst.Ticker, inst.UID)
	}
	if inst.Currency != "rub" {
		return fmt.Errorf("%w: %s is %s", ErrUnsupportedCurrency, inst.Ticker, inst.Currency)
	}
	if in.Lots <= 0 || in.Price <= 0 {
		return ErrInvalidOrder
	}
	if in.Direction != "buy" && in.Direction != "sell" {
		return fmt.Errorf("%w: direction %q", ErrInvalidOrder, in.Direction)
	}

	// Шорты запрещены категорически — проверяется раньше размера заявки,
	// иначе крупная шорт-заявка ошибочно отклонялась бы как ErrOrderTooBig
	// вместо ErrShortForbidden.
	if in.Direction == "sell" && snap.PositionLots[inst.UID] < in.Lots {
		return fmt.Errorf("%w: have %d lots, selling %d", ErrShortForbidden, snap.PositionLots[inst.UID], in.Lots)
	}

	sum := float64(in.Lots) * float64(inst.Lot) * in.Price
	if sum > e.cfg.MaxOrderRUB {
		return fmt.Errorf("%w: %.2f > %.2f", ErrOrderTooBig, sum, e.cfg.MaxOrderRUB)
	}
	orders, turnover := e.counters.Get(e.today())
	if orders+1 > e.cfg.MaxOrdersPerDay {
		return fmt.Errorf("%w: %d today", ErrTooManyOrders, orders)
	}
	if turnover+sum > e.cfg.MaxTurnoverPerDay {
		return fmt.Errorf("%w: %.2f + %.2f > %.2f", ErrTurnoverLimit, turnover, sum, e.cfg.MaxTurnoverPerDay)
	}

	if in.Direction == "buy" {
		if snap.FreeRUB < sum {
			return fmt.Errorf("%w: free %.2f < %.2f", ErrInsufficientCash, snap.FreeRUB, sum)
		}
		// Доля считается к пост-трейд объёму портфеля.
		newPos := snap.PositionValueRUB[inst.UID] + sum
		if total := snap.TotalRUB + sum; total > 0 && newPos/total > e.cfg.MaxPositionShare {
			return fmt.Errorf("%w: %.4f > %.4f", ErrPositionShare, newPos/total, e.cfg.MaxPositionShare)
		}
	}
	return nil
}

// RegisterPosted фиксирует успешно выставленную заявку в дневных счётчиках.
func (e *Engine) RegisterPosted(in OrderIntent, sumRUB float64) {
	if err := e.counters.Add(e.today(), 1, sumRUB); err != nil {
		e.audit.Log("counter_error", map[string]any{"error": err.Error()})
	}
	e.audit.Log("order_posted_counter", map[string]any{"intent": in, "sum": sumRUB})
}
