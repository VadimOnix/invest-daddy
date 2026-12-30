// Package autopilot реализует встроенный 24/7 автономный цикл исполнения
// стратегий внутри процесса tinvest-mcp (на NAS, без зависимости от Mac/Orca).
//
// Все заявки проходят строго через mcptools.Handlers.PostLimitOrder / CancelOrder
// (единый tradeSem, risk.Engine, guardAccount, fail-closed аудит и killswitch).
package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/VadimOnix/invest-daddy/internal/bybitapp"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/dfa"
	"github.com/VadimOnix/invest-daddy/internal/dividend"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
	"github.com/VadimOnix/invest-daddy/internal/signals"
)

const (
	defaultFillPollInterval = 1500 * time.Millisecond
	defaultFillWaitTimeout  = 12 * time.Second
	defaultOrderStaleAge    = 180 * time.Second
	defaultCancelCooldown   = 60 * time.Second
	maxRecentEvents         = 30
	maxAlerts               = 20
)

// Event — одна запись действия/события автопилота (пишется в Status и autopilot.jsonl).
type Event struct {
	Timestamp string `json:"timestamp"`
	MSKTime   string `json:"msk_time"`
	Contour   string `json:"contour"` // dividend | dfa | bybit | system
	Action    string `json:"action"`
	Status    string `json:"status"` // ok | dry_run | skipped | pending | error | alert
	Detail    string `json:"detail"`
	OrderID   string `json:"order_id,omitempty"`
}

// StatusSnapshot — публичный снимок состояния автопилота для GET /autopilot/status.
type StatusSnapshot struct {
	OK                     bool    `json:"ok"`
	DryRun                 bool    `json:"dry_run"`
	DividendEnabled        bool    `json:"dividend_enabled"`
	DividendIntervalSec    int     `json:"dividend_interval_sec"`
	DFAEnabled             bool    `json:"dfa_enabled"`
	DFAIntervalSec         int     `json:"dfa_interval_sec"`
	BybitEnabled           bool    `json:"bybit_enabled"`
	BybitIntervalSec       int     `json:"bybit_interval_sec"`
	StartedAt              string  `json:"started_at"`
	LastDividendTickAt     string  `json:"last_dividend_tick_at,omitempty"`
	LastDividendSyncAt     string  `json:"last_dividend_sync_at,omitempty"`
	LastDividendPaperAt    string  `json:"last_dividend_paper_at,omitempty"`
	LastDividendSummary    string  `json:"last_dividend_summary,omitempty"`
	LastDividendError      string  `json:"last_dividend_error,omitempty"`
	LastDFATickAt          string  `json:"last_dfa_tick_at,omitempty"`
	LastDFASummary         string  `json:"last_dfa_summary,omitempty"`
	LastDFAError           string  `json:"last_dfa_error,omitempty"`
	LastBybitTickAt        string  `json:"last_bybit_tick_at,omitempty"`
	LastBybitSummary       string  `json:"last_bybit_summary,omitempty"`
	LastBybitError         string  `json:"last_bybit_error,omitempty"`
	Alerts                 []Event `json:"alerts"`
	RecentEvents           []Event `json:"recent_events"`
}

// Runner управляет автономными циклами C4 Post, ЦФА и (опционально) Bybit.
type Runner struct {
	cfg     *config.Config
	h       *mcptools.Handlers
	bybitRT *bybitapp.Runtime

	// Переопределяемые параметры для детерминированных юнит-тестов.
	Now             func() time.Time
	FillPollStep    time.Duration
	FillWaitTimeout time.Duration
	OrderStaleAge   time.Duration

	mu             sync.RWMutex
	logMu          sync.Mutex
	startedAt      time.Time
	lastDivTick    time.Time
	lastDivSync    time.Time
	lastDivPaper   time.Time
	lastDivSummary string
	lastDivErr     string
	lastDFATick    time.Time
	lastDFASummary string
	lastDFAErr     string
	lastBybitTick  time.Time
	lastBybitSum   string
	lastBybitErr   string

	lastSyncSlot   string
	lastPaperDate  string
	orderFirstSeen map[string]time.Time
	recentCancels  map[string]time.Time
	alerts         []Event
	recentEvents   []Event
}

// New создаёт Runner. Если все контуры отключены, Enabled() вернёт false.
func New(cfg *config.Config, h *mcptools.Handlers, bybitRT *bybitapp.Runtime) *Runner {
	now := time.Now().UTC()
	return &Runner{
		cfg:             cfg,
		h:               h,
		bybitRT:         bybitRT,
		FillPollStep:    defaultFillPollInterval,
		FillWaitTimeout: defaultFillWaitTimeout,
		OrderStaleAge:   defaultOrderStaleAge,
		startedAt:       now,
		orderFirstSeen:  map[string]time.Time{},
		recentCancels:   map[string]time.Time{},
		alerts:          []Event{},
		recentEvents:    []Event{},
	}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Enabled возвращает true, если включён хотя бы один автономный контур.
func (r *Runner) Enabled() bool {
	if r == nil || r.cfg == nil {
		return false
	}
	return (r.cfg.DividendAutopilotEnabled && r.cfg.TInvestEnabled) ||
		(r.cfg.DFAAutopilotEnabled && r.cfg.TInvestEnabled) ||
		(r.cfg.BybitAutopilotEnabled && r.cfg.Bybit.Enabled && r.bybitRT != nil)
}

// Status возвращает потокобезопасный снимок состояния автопилота.
func (r *Runner) Status() StatusSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	snap := StatusSnapshot{
		OK:                  true,
		DryRun:              r.cfg.AutopilotDryRun,
		DividendEnabled:     r.cfg.DividendAutopilotEnabled && r.cfg.TInvestEnabled,
		DividendIntervalSec: r.cfg.DividendAutopilotIntervalSec,
		DFAEnabled:          r.cfg.DFAAutopilotEnabled && r.cfg.TInvestEnabled,
		DFAIntervalSec:      r.cfg.DFAAutopilotIntervalSec,
		BybitEnabled:        r.cfg.BybitAutopilotEnabled && r.cfg.Bybit.Enabled && r.bybitRT != nil,
		BybitIntervalSec:    r.cfg.BybitAutopilotIntervalSec,
		StartedAt:           r.startedAt.UTC().Format(time.RFC3339),
		LastDividendSummary: r.lastDivSummary,
		LastDividendError:   r.lastDivErr,
		LastDFASummary:      r.lastDFASummary,
		LastDFAError:        r.lastDFAErr,
		LastBybitSummary:    r.lastBybitSum,
		LastBybitError:      r.lastBybitErr,
		Alerts:              append([]Event{}, r.alerts...),
		RecentEvents:        append([]Event{}, r.recentEvents...),
	}
	if !r.lastDivTick.IsZero() {
		snap.LastDividendTickAt = r.lastDivTick.UTC().Format(time.RFC3339)
	}
	if !r.lastDivSync.IsZero() {
		snap.LastDividendSyncAt = r.lastDivSync.UTC().Format(time.RFC3339)
	}
	if !r.lastDivPaper.IsZero() {
		snap.LastDividendPaperAt = r.lastDivPaper.UTC().Format(time.RFC3339)
	}
	if !r.lastDFATick.IsZero() {
		snap.LastDFATickAt = r.lastDFATick.UTC().Format(time.RFC3339)
	}
	if !r.lastBybitTick.IsZero() {
		snap.LastBybitTickAt = r.lastBybitTick.UTC().Format(time.RFC3339)
	}
	return snap
}

// Run запускает основной цикл планировщика до отмены ctx.
func (r *Runner) Run(ctx context.Context) {
	if !r.Enabled() {
		return
	}
	log.Printf("autopilot started (dividend=%v/%ds dfa=%v/%ds bybit=%v/%ds dry_run=%v)",
		r.cfg.DividendAutopilotEnabled, r.cfg.DividendAutopilotIntervalSec,
		r.cfg.DFAAutopilotEnabled, r.cfg.DFAAutopilotIntervalSec,
		r.cfg.BybitAutopilotEnabled, r.cfg.BybitAutopilotIntervalSec,
		r.cfg.AutopilotDryRun)
	r.recordEvent(Event{
		Contour: "system",
		Action:  "START",
		Status:  "ok",
		Detail: fmt.Sprintf("autopilot started (dividend=%v dfa=%v bybit=%v dry_run=%v)",
			r.cfg.DividendAutopilotEnabled, r.cfg.DFAAutopilotEnabled, r.cfg.BybitAutopilotEnabled, r.cfg.AutopilotDryRun),
	})

	// Даём 8 секунд прогреться instruments.Cache после старта контейнера.
	select {
	case <-ctx.Done():
		return
	case <-time.After(8 * time.Second):
	}

	r.stepScheduler(ctx)

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("autopilot shutting down cleanly")
			return
		case <-ticker.C:
			r.stepScheduler(ctx)
		}
	}
}

func (r *Runner) stepScheduler(ctx context.Context) {
	now := r.now()
	msk := now.In(signals.MoscowLocation())
	isWeekday := msk.Weekday() >= time.Monday && msk.Weekday() <= time.Friday
	hhmm := msk.Hour()*60 + msk.Minute()
	dayKey := msk.Format(time.DateOnly)

	// 1. Контур А: C4 Post (синхронизация календаря + торговый цикл + вечерний paper step).
	if r.cfg.DividendAutopilotEnabled && r.cfg.TInvestEnabled && r.h != nil && r.h.CL != nil {
		if isWeekday {
			// Автоматическая синхронизация официальных дивидендов брокера 3 раза в день: 09:35, 12:05, 16:05 МСК.
			var syncSlot string
			switch {
			case hhmm >= 16*60+5:
				syncSlot = dayKey + ":1605"
			case hhmm >= 12*60+5:
				syncSlot = dayKey + ":1205"
			case hhmm >= 9*60+35:
				syncSlot = dayKey + ":0935"
			}
			if syncSlot != "" && r.getLastSyncSlot() != syncSlot {
				r.runDividendSync(ctx, syncSlot)
			}

			// Торговый цикл C4 Post в окне 09:55..18:55 МСК.
			if hhmm >= 9*60+55 && hhmm <= 18*60+55 {
				interval := time.Duration(r.cfg.DividendAutopilotIntervalSec) * time.Second
				if r.dueSince(r.getLastDivTick(), now, interval) {
					r.RunDividendTick(ctx)
				}
			}

			// Дневной шаг бумажных бенчмарков один раз после 18:45 МСК.
			if hhmm >= 18*60+45 && r.getLastPaperDate() != dayKey {
				r.runDividendPaperStep(ctx, dayKey)
			}
		}
	}

	// 2. Контур Б: ЦФА Атомайз (активное окно 09:55..21:00 МСК; в окне ночной отмены 20:20..20:55 чаще — раз в 2 мин).
	if r.cfg.DFAAutopilotEnabled && r.cfg.TInvestEnabled && r.h != nil && r.h.CL != nil {
		if isWeekday && hhmm >= 9*60+55 && hhmm <= 21*60 {
			interval := time.Duration(r.cfg.DFAAutopilotIntervalSec) * time.Second
			if hhmm >= 20*60+20 && hhmm <= 20*60+55 && interval > 2*time.Minute {
				interval = 2 * time.Minute
			}
			if r.dueSince(r.getLastDFATick(), now, interval) {
				r.RunDFATick(ctx)
			}
		}
	}

	// 3. Контур В: Bybit 24/7 (если включён).
	if r.cfg.BybitAutopilotEnabled && r.cfg.Bybit.Enabled && r.bybitRT != nil {
		interval := time.Duration(r.cfg.BybitAutopilotIntervalSec) * time.Second
		if r.dueSince(r.getLastBybitTick(), now, interval) {
			r.RunBybitTick(ctx)
		}
	}
}

func (r *Runner) runDividendSync(ctx context.Context, slot string) {
	tctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, out, err := r.h.SyncBrokerDividends(tctx, nil, mcptools.SyncBrokerDividendsIn{})
	now := r.now()
	if err != nil {
		r.recordEvent(Event{Contour: "dividend", Action: "SYNC_DIVIDENDS", Status: "error", Detail: err.Error()})
		return
	}
	r.mu.Lock()
	r.lastSyncSlot = slot
	r.lastDivSync = now
	r.mu.Unlock()
	r.recordEvent(Event{
		Contour: "dividend",
		Action:  "SYNC_DIVIDENDS",
		Status:  "ok",
		Detail:  fmt.Sprintf("slot=%s checked=%d added=%d updated=%d mismatches=%d", slot, out.CheckedShares, out.Added, out.Updated, out.Mismatches),
	})
}

func (r *Runner) runDividendPaperStep(ctx context.Context, dayKey string) {
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, out, err := r.h.DividendPaperStep(tctx, nil, mcptools.DividendPaperStepIn{Step: true})
	now := r.now()
	if err != nil {
		r.recordEvent(Event{Contour: "dividend", Action: "PAPER_STEP", Status: "error", Detail: err.Error()})
		return
	}
	r.mu.Lock()
	r.lastPaperDate = dayKey
	r.lastDivPaper = now
	r.mu.Unlock()
	r.recordEvent(Event{
		Contour: "dividend",
		Action:  "PAPER_STEP",
		Status:  "ok",
		Detail:  fmt.Sprintf("day=%s portfolios=%d", dayKey, len(out.Portfolios)),
	})
}

// RunDividendTick выполняет один детерминированный цикл стратегии C4 Post на счёте 2306508045.
func (r *Runner) RunDividendTick(ctx context.Context) {
	tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	now := r.now()
	res, err := r.h.CheckDividendSignals(tctx)
	if err != nil {
		r.setDivState(now, "", err.Error())
		r.recordEvent(Event{Contour: "dividend", Action: "CHECK", Status: "error", Detail: err.Error()})
		return
	}

	if !res.MarketOpen {
		r.setDivState(now, "market_closed:"+res.SessionPhase, "")
		return
	}
	if !res.TradingAllowed {
		r.setDivState(now, "trading_blocked:"+res.TradingBlockedReason, "")
		return
	}

	// Сначала проверяем активные ордера: даём 3 минуты на исполнение, зависшие снимаем.
	r.pruneSeenOrders(res.ActiveOrders)
	if len(res.ActiveOrders) > 0 {
		cancelledAny := false
		for _, o := range res.ActiveOrders {
			firstSeen := r.markOrderSeen(o.OrderID, now)
			age := now.Sub(firstSeen)
			if age < r.OrderStaleAge {
				r.setDivState(now, fmt.Sprintf("waiting_active_order:%s(%.0fs)", o.OrderID, age.Seconds()), "")
				continue
			}
			if r.wasRecentlyCancelled(o.OrderID, now) {
				continue
			}
			if r.cfg.AutopilotDryRun {
				r.recordEvent(Event{Contour: "dividend", Action: "DIV_CANCEL_STALE", Status: "dry_run", OrderID: o.OrderID, Detail: fmt.Sprintf("would cancel stale order %s (%s)", o.OrderID, o.Ticker)})
				cancelledAny = true
				continue
			}
			if _, _, cerr := r.h.CancelOrder(tctx, nil, mcptools.CancelOrderIn{
				AccountID: r.cfg.AllowedTradeAccountID,
				OrderID:   o.OrderID,
			}); cerr != nil {
				r.setDivState(now, "cancel_failed:"+o.OrderID, cerr.Error())
				r.recordEvent(Event{Contour: "dividend", Action: "DIV_CANCEL_STALE", Status: "error", OrderID: o.OrderID, Detail: cerr.Error()})
			} else {
				r.markCancelled(o.OrderID, now)
				r.recordEvent(Event{Contour: "dividend", Action: "DIV_CANCEL_STALE", Status: "ok", OrderID: o.OrderID, Detail: fmt.Sprintf("cancelled stale order %s (%s) after %.0fs", o.OrderID, o.Ticker, age.Seconds())})
				cancelledAny = true
			}
		}
		if cancelledAny {
			r.setDivState(now, "cancelled_stale_orders", "")
		}
		return
	}

	if !res.Actionable || len(res.Actions) == 0 {
		r.setDivState(now, fmt.Sprintf("idle(total=%.0f parked=%.0f shares=%d futs=%d)", res.TotalRUB, res.ParkedValueRUB, res.OpenShareSlots, res.OpenFutures), "")
		return
	}

	// Берём первое (наиболее приоритетное) действие: ROLL -> EXIT -> HEDGE_REPAIR -> ENTRY -> CASH_PARK.
	act := res.Actions[0]
	r.executeDividendAction(tctx, act, now)
}

func (r *Runner) executeDividendAction(ctx context.Context, act dividend.LiveAction, now time.Time) {
	acctID := r.cfg.AllowedTradeAccountID
	maxSpread := r.cfg.DividendAutopilotMaxSpreadBps
	if maxSpread <= 0 {
		maxSpread = 15.0
	}
	parkSpread := r.cfg.CashParkingMaxSpreadBps
	if parkSpread <= 0 {
		parkSpread = 10.0
	}

	switch act.Type {
	case "DIV_ROLL_HEDGE":
		// 1) buy старый MXI (reduce-only) -> 2) sell новый front MXI.
		oldAsk, oldAskLots, oldSpread, err := r.bestBookAsk(ctx, act.FutureUID)
		if err != nil || oldAsk <= 0 || oldAskLots < act.FutureContracts {
			r.skipDiv(now, act.Type, fmt.Sprintf("old MXI %s book unavailable (ask=%.4f lots=%d need=%d err=%v)", act.FutureTicker, oldAsk, oldAskLots, act.FutureContracts, err))
			return
		}
		if oldSpread > maxSpread*2 {
			r.skipDiv(now, act.Type, fmt.Sprintf("old MXI %s spread %.1f bps > %.1f", act.FutureTicker, oldSpread, maxSpread*2))
			return
		}
		if act.RollToFutureUID == "" {
			r.alertEvent(Event{Contour: "dividend", Action: act.Type, Status: "alert", Detail: "missing roll target front MXI contract"})
			r.setDivState(now, "roll_missing_target", "missing roll target front MXI")
			return
		}
		newBid, newBidLots, _, err := r.bestBookBid(ctx, act.RollToFutureUID)
		if err != nil || newBid <= 0 || newBidLots < act.FutureContracts {
			r.skipDiv(now, act.Type, fmt.Sprintf("new MXI %s bid unavailable (bid=%.4f lots=%d err=%v)", act.RollToFutureTicker, newBid, newBidLots, err))
			return
		}
		filled, ordID := r.placeAndWait(ctx, "dividend", act.Type+"_CLOSE_OLD", acctID, act.FutureUID, "buy", act.FutureContracts, oldAsk)
		if !filled {
			r.setDivState(now, "roll_leg1_pending:"+ordID, "")
			return
		}
		filled2, ordID2 := r.placeAndWait(ctx, "dividend", act.Type+"_OPEN_NEW", acctID, act.RollToFutureUID, "sell", act.FutureContracts, newBid)
		r.setDivState(now, fmt.Sprintf("roll:%s->%s(leg1=%s leg2=%s filled=%v)", act.FutureTicker, act.RollToFutureTicker, ordID, ordID2, filled2), "")

	case "DIV_EXIT_PAIR":
		// Строгий порядок: 1) buy MXI (reduce-only), 2) sell share.
		if act.FutureContracts > 0 && act.FutureUID != "" {
			futAsk, futAskLots, _, err := r.bestBookAsk(ctx, act.FutureUID)
			if err != nil || futAsk <= 0 || futAskLots < act.FutureContracts {
				r.skipDiv(now, act.Type, fmt.Sprintf("MXI %s ask unavailable for exit (ask=%.4f lots=%d err=%v)", act.FutureTicker, futAsk, futAskLots, err))
				return
			}
			filledFut, ordFut := r.placeAndWait(ctx, "dividend", act.Type+"_CLOSE_MXI", acctID, act.FutureUID, "buy", act.FutureContracts, futAsk)
			if !filledFut {
				r.setDivState(now, "exit_mxi_pending:"+ordFut, "")
				return
			}
		}
		if act.ShareLots > 0 && act.InstrumentUID != "" {
			shBid, shBidLots, _, err := r.bestBookBid(ctx, act.InstrumentUID)
			if err != nil || shBid <= 0 || shBidLots <= 0 {
				r.skipDiv(now, act.Type, fmt.Sprintf("share %s bid unavailable for exit (bid=%.4f lots=%d err=%v)", act.Ticker, shBid, shBidLots, err))
				return
			}
			sellLots := minInt64(act.ShareLots, shBidLots)
			filledSh, ordSh := r.placeAndWait(ctx, "dividend", act.Type+"_SELL_SHARE", acctID, act.InstrumentUID, "sell", sellLots, shBid)
			r.setDivState(now, fmt.Sprintf("exit:%s(ord=%s filled=%v)", act.Ticker, ordSh, filledSh), "")
		}

	case "DIV_HEDGE_REPAIR":
		if act.FutureDirection == "buy" {
			futAsk, futAskLots, _, err := r.bestBookAsk(ctx, act.FutureUID)
			if err != nil || futAsk <= 0 || futAskLots < act.FutureContracts {
				r.skipDiv(now, act.Type, fmt.Sprintf("MXI %s ask unavailable (ask=%.4f lots=%d err=%v)", act.FutureTicker, futAsk, futAskLots, err))
				return
			}
			filled, ordID := r.placeAndWait(ctx, "dividend", act.Type+"_BUY_MXI", acctID, act.FutureUID, "buy", act.FutureContracts, futAsk)
			r.setDivState(now, fmt.Sprintf("hedge_repair_reduce:%s(ord=%s filled=%v)", act.FutureTicker, ordID, filled), "")
			return
		}
		// Добор недостающего шорта: при необходимости сначала разпарковать SBFR.
		if act.UnparkLots > 0 && act.ParkingUID != "" {
			pBid, pBidLots, pSpread, err := r.bestBookBid(ctx, act.ParkingUID)
			if err != nil || pBid <= 0 || pBidLots < act.UnparkLots || pSpread > parkSpread*2 {
				r.skipDiv(now, act.Type, fmt.Sprintf("SBFR bid unavailable for hedge repair (bid=%.4f lots=%d spread=%.1f err=%v)", pBid, pBidLots, pSpread, err))
				return
			}
			filledP, ordP := r.placeAndWait(ctx, "dividend", act.Type+"_UNPARK", acctID, act.ParkingUID, "sell", act.UnparkLots, pBid)
			if !filledP {
				r.setDivState(now, "hedge_repair_unpark_pending:"+ordP, "")
				return
			}
		}
		futBid, futBidLots, _, err := r.bestBookBid(ctx, act.FutureUID)
		if err != nil || futBid <= 0 || futBidLots < act.FutureContracts {
			r.skipDiv(now, act.Type, fmt.Sprintf("MXI %s bid unavailable (bid=%.4f lots=%d err=%v)", act.FutureTicker, futBid, futBidLots, err))
			return
		}
		filled, ordID := r.placeAndWait(ctx, "dividend", act.Type+"_SELL_MXI", acctID, act.FutureUID, "sell", act.FutureContracts, futBid)
		r.setDivState(now, fmt.Sprintf("hedge_repair_add:%s(ord=%s filled=%v)", act.FutureTicker, ordID, filled), "")

	case "DIV_ENTRY_PAIR":
		// Предпроверка ВСЕХ ног до первой заявки, чтобы не продавать SBFR зря!
		var parkBid float64
		if act.UnparkLots > 0 {
			var pLots int64
			var pSpread float64
			var err error
			parkBid, pLots, pSpread, err = r.bestBookBid(ctx, act.ParkingUID)
			if err != nil || parkBid <= 0 || pLots < act.UnparkLots || pSpread > parkSpread {
				r.skipDiv(now, act.Type, fmt.Sprintf("precheck SBFR failed (bid=%.4f lots=%d/%d spread=%.1f/%.1f err=%v)", parkBid, pLots, act.UnparkLots, pSpread, parkSpread, err))
				return
			}
		}
		shAsk, shAskLots, shSpread, err := r.bestBookAsk(ctx, act.InstrumentUID)
		if err != nil || shAsk <= 0 || shAskLots < act.ShareLots || shSpread > maxSpread {
			r.skipDiv(now, act.Type, fmt.Sprintf("precheck share %s failed (ask=%.4f lots=%d/%d spread=%.1f/%.1f err=%v)", act.Ticker, shAsk, shAskLots, act.ShareLots, shSpread, maxSpread, err))
			return
		}
		futBid, futBidLots, futSpread, err := r.bestBookBid(ctx, act.FutureUID)
		if err != nil || futBid <= 0 || futBidLots < act.FutureContracts || futSpread > maxSpread {
			r.skipDiv(now, act.Type, fmt.Sprintf("precheck MXI %s failed (bid=%.4f lots=%d/%d spread=%.1f/%.1f err=%v)", act.FutureTicker, futBid, futBidLots, act.FutureContracts, futSpread, maxSpread, err))
			return
		}

		// Нога 1: разпарковка SBFR (если требуется).
		if act.UnparkLots > 0 {
			filledP, ordP := r.placeAndWait(ctx, "dividend", act.Type+"_UNPARK_SBFR", acctID, act.ParkingUID, "sell", act.UnparkLots, parkBid)
			if !filledP {
				r.setDivState(now, "entry_unpark_pending:"+ordP, "")
				return
			}
		}
		// Нога 2: покупка акции.
		filledSh, ordSh := r.placeAndWait(ctx, "dividend", act.Type+"_BUY_SHARE", acctID, act.InstrumentUID, "buy", act.ShareLots, shAsk)
		if !filledSh {
			r.setDivState(now, "entry_share_pending:"+ordSh, "")
			return
		}
		// Нога 3: немедленный хеджирующий шорт MXI (в пунктах).
		filledFut, ordFut := r.placeAndWait(ctx, "dividend", act.Type+"_SELL_MXI", acctID, act.FutureUID, "sell", act.FutureContracts, futBid)
		r.setDivState(now, fmt.Sprintf("entry:%s+%s(share=%s fut=%s filled=%v)", act.Ticker, act.FutureTicker, ordSh, ordFut, filledFut), "")

	case "DIV_CASH_PARK":
		pAsk, pAskLots, pSpread, err := r.bestBookAsk(ctx, act.ParkingUID)
		if err != nil || pAsk <= 0 || pAskLots <= 0 || pSpread > parkSpread {
			r.skipDiv(now, act.Type, fmt.Sprintf("SBFR ask check failed (ask=%.4f lots=%d spread=%.1f/%.1f err=%v)", pAsk, pAskLots, pSpread, parkSpread, err))
			return
		}
		lots := minInt64(act.ParkLots, pAskLots)
		filled, ordID := r.placeAndWait(ctx, "dividend", act.Type, acctID, act.ParkingUID, "buy", lots, pAsk)
		r.setDivState(now, fmt.Sprintf("cash_park:%s(%d lots ord=%s filled=%v)", act.ParkingTicker, lots, ordID, filled), "")
	}
}

// RunDFATick выполняет один детерминированный цикл стратегии ЦФА (Buy-to-Maturity + Net YTM Sniper + ночная отмена >= 20:20).
func (r *Runner) RunDFATick(ctx context.Context) {
	tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	now := r.now()
	res, err := r.h.CheckDFASignals(tctx)
	if err != nil {
		r.setDFAState(now, "", err.Error())
		r.recordEvent(Event{Contour: "dfa", Action: "CHECK", Status: "error", Detail: err.Error()})
		return
	}

	// 1. Алерты дистресса фиксируем всегда (никогда не продаём ЦФА!).
	for _, sig := range res.Signals {
		if sig.Type == dfa.SignalDFADistressAlert {
			r.alertEvent(Event{
				Contour: "dfa",
				Action:  sig.Type,
				Status:  "alert",
				Detail:  fmt.Sprintf("%s (%s): best_bid=%.2f RUB — %s", sig.Name, sig.Ticker, sig.BestBid, sig.Reason),
			})
		}
	}

	if !res.TradingAllowed {
		r.setDFAState(now, "trading_blocked:"+res.TradingBlockReason, "")
		return
	}

	acctID := r.cfg.AllowedDFAAccountID

	// 2. Отмена устаревших и ночных (>= 20:20 МСК) заявок BUY.
	var staleCancelled int
	for _, sig := range res.Signals {
		if sig.Type != dfa.SignalDFAStaleOrder || sig.OrderID == "" {
			continue
		}
		if r.wasRecentlyCancelled(sig.OrderID, now) {
			continue
		}
		if r.cfg.AutopilotDryRun {
			r.recordEvent(Event{Contour: "dfa", Action: sig.Type, Status: "dry_run", OrderID: sig.OrderID, Detail: fmt.Sprintf("would cancel DFA order %s (%s): %s", sig.OrderID, sig.Name, sig.Reason)})
			staleCancelled++
			continue
		}
		if _, _, cerr := r.h.CancelOrder(tctx, nil, mcptools.CancelOrderIn{
			AccountID: acctID,
			OrderID:   sig.OrderID,
		}); cerr != nil {
			r.recordEvent(Event{Contour: "dfa", Action: sig.Type, Status: "error", OrderID: sig.OrderID, Detail: cerr.Error()})
		} else {
			r.markCancelled(sig.OrderID, now)
			r.recordEvent(Event{Contour: "dfa", Action: sig.Type, Status: "ok", OrderID: sig.OrderID, Detail: fmt.Sprintf("cancelled DFA order %s (%s): %s", sig.OrderID, sig.Name, sig.Reason)})
			staleCancelled++
		}
	}
	if staleCancelled > 0 {
		r.setDFAState(now, fmt.Sprintf("cancelled_stale:%d(night=%v)", staleCancelled, res.NightCancelWindow), "")
		return
	}

	// В ночном окне (>= 20:20 МСК) и вне активного окна новые BUY строго запрещены.
	if res.NightCancelWindow || !res.ActiveWindow {
		r.setDFAState(now, fmt.Sprintf("idle(active=%v night=%v open_orders=%d)", res.ActiveWindow, res.NightCancelWindow, res.OpenOrders), "")
		return
	}
	if !res.Actionable || len(res.Signals) == 0 {
		r.setDFAState(now, fmt.Sprintf("idle(free=%.0f open_orders=%d)", res.UnallocatedFreeRUB, res.OpenOrders), "")
		return
	}

	// Проверяем активные ордера, чтобы никогда не дублировать BUY по тому же UID.
	activeUIDs := map[string]bool{}
	if _, ords, oerr := r.h.GetOrders(tctx, nil, mcptools.GetOrdersIn{AccountID: acctID}); oerr == nil {
		for _, o := range ords.Orders {
			if o.LotsRequested > o.LotsExecuted {
				activeUIDs[o.InstrumentUID] = true
			}
		}
	}

	// 3. Приоритет №3: DFA_SNIPE_BUY (выкуп дисконтного Ask).
	for _, sig := range res.Signals {
		if sig.Type != dfa.SignalDFASnipeBuy || sig.SuggestedLots <= 0 || sig.SuggestedLimitPrice <= 0 {
			continue
		}
		askPx, top1Lots, _, err := r.bestBookAskTop1(tctx, sig.UID)
		if err != nil || askPx <= 0 || top1Lots <= 0 || askPx > sig.SuggestedLimitPrice+1e-6 {
			r.recordEvent(Event{Contour: "dfa", Action: sig.Type, Status: "skipped", Detail: fmt.Sprintf("%s ask moved (ask=%.2f > max=%.2f lots=%d err=%v)", sig.Name, askPx, sig.SuggestedLimitPrice, top1Lots, err)})
			continue
		}
		lots := minInt64(sig.SuggestedLots, top1Lots)
		_, ordID := r.placeOnce(tctx, "dfa", sig.Type, acctID, sig.UID, "buy", lots, askPx)
		r.setDFAState(now, fmt.Sprintf("snipe:%s(%d @ %.2f ord=%s)", sig.Name, lots, askPx, ordID), "")
		return
	}

	// 4. Приоритет №4: DFA_PASSIVE_BUY (пассивный сбор сверху Bid, максимум 1 за тик).
	for _, sig := range res.Signals {
		if sig.Type != dfa.SignalDFAPassiveBuy || sig.SuggestedLots <= 0 || sig.SuggestedLimitPrice <= 0 {
			continue
		}
		if activeUIDs[sig.UID] {
			continue
		}
		askPx, _, _, _ := r.bestBookAskTop1(tctx, sig.UID)
		if askPx > 0 && sig.SuggestedLimitPrice >= askPx {
			r.recordEvent(Event{Contour: "dfa", Action: sig.Type, Status: "skipped", Detail: fmt.Sprintf("%s passive %.2f >= ask %.2f", sig.Name, sig.SuggestedLimitPrice, askPx)})
			continue
		}
		_, ordID := r.placeOnce(tctx, "dfa", sig.Type, acctID, sig.UID, "buy", sig.SuggestedLots, sig.SuggestedLimitPrice)
		r.setDFAState(now, fmt.Sprintf("passive_buy:%s(%d @ %.2f ord=%s)", sig.Name, sig.SuggestedLots, sig.SuggestedLimitPrice, ordID), "")
		return
	}

	r.setDFAState(now, "idle_after_filters", "")
}

// RunBybitTick выполняет один автономный цикл встроенного Bybit All-Weather (если включён).
func (r *Runner) RunBybitTick(ctx context.Context) {
	if r.bybitRT == nil || r.bybitRT.Executor == nil {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	now := r.now()
	scan, reports, err := r.bybitRT.Executor.Execute(tctx, r.cfg.AutopilotDryRun)
	if err != nil {
		r.mu.Lock()
		r.lastBybitTick = now
		r.lastBybitErr = err.Error()
		r.mu.Unlock()
		r.recordEvent(Event{Contour: "bybit", Action: "CYCLE", Status: "error", Detail: err.Error()})
		return
	}
	sum := fmt.Sprintf("regime=%s equity=%.2f actions=%d", scan.Plan.Regime, scan.Plan.EquityUSDT, len(reports))
	r.mu.Lock()
	r.lastBybitTick = now
	r.lastBybitSum = sum
	r.lastBybitErr = ""
	r.mu.Unlock()
	if len(reports) > 0 {
		r.recordEvent(Event{Contour: "bybit", Action: "CYCLE", Status: "ok", Detail: sum})
	}
}

func (r *Runner) placeOnce(ctx context.Context, contour, action, accountID, uid, dir string, lots int64, price float64) (string, string) {
	if r.cfg.AutopilotDryRun {
		r.recordEvent(Event{
			Contour: contour,
			Action:  action,
			Status:  "dry_run",
			Detail:  fmt.Sprintf("would %s %s lots=%d @ %.4f", dir, uid, lots, price),
		})
		return "DRY_RUN", "dry-run"
	}
	key := "ap-" + uuid.NewString()[:28]
	res, out, err := r.h.PostLimitOrder(ctx, nil, mcptools.PostLimitOrderIn{
		AccountID:      accountID,
		InstrumentID:   uid,
		Lots:           lots,
		Price:          price,
		Direction:      dir,
		IdempotencyKey: key,
	})
	if err != nil {
		r.recordEvent(Event{Contour: contour, Action: action, Status: "error", Detail: fmt.Sprintf("%s %s lots=%d @ %.4f failed: %v", dir, uid, lots, price, err)})
		return "ERROR", ""
	}
	if res != nil && res.IsError {
		// UNKNOWN outcome: alert and never blindly retry.
		r.alertEvent(Event{Contour: contour, Action: action, Status: "alert", Detail: fmt.Sprintf("UNKNOWN order outcome key=%s: %s", out.IdempotencyKey, out.Message)})
		return "UNKNOWN", out.OrderID
	}
	r.recordEvent(Event{
		Contour: contour,
		Action:  action,
		Status:  "ok",
		OrderID: out.OrderID,
		Detail:  fmt.Sprintf("%s %s lots=%d @ %.4f -> %s (exec=%d/%d)", dir, uid, lots, price, out.Status, out.LotsExecuted, out.LotsRequested),
	})
	return out.Status, out.OrderID
}

// placeAndWait отправляет лимитную заявку и ждёт её полного исполнения (FILL) до FillWaitTimeout.
// Возвращает true ТОЛЬКО при подтверждённом FILL (или в dry_run для симуляции цепочки).
func (r *Runner) placeAndWait(ctx context.Context, contour, action, accountID, uid, dir string, lots int64, price float64) (bool, string) {
	statusStr, ordID := r.placeOnce(ctx, contour, action, accountID, uid, dir, lots, price)
	if r.cfg.AutopilotDryRun {
		return true, ordID
	}
	if statusStr == "EXECUTION_REPORT_STATUS_FILL" || statusStr == "PAPER_SIMULATED" {
		return true, ordID
	}
	if statusStr == "ERROR" || statusStr == "UNKNOWN" || ordID == "" {
		return false, ordID
	}

	deadline := time.Now().Add(r.FillWaitTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, ordID
		case <-time.After(r.FillPollStep):
		}
		_, st, err := r.h.GetOrderState(ctx, nil, mcptools.GetOrderStateIn{
			AccountID: accountID,
			OrderID:   ordID,
		})
		if err != nil {
			continue
		}
		if st.Status == "EXECUTION_REPORT_STATUS_FILL" || (st.LotsRequested > 0 && st.LotsExecuted >= st.LotsRequested) {
			r.recordEvent(Event{Contour: contour, Action: action + "_FILLED", Status: "ok", OrderID: ordID, Detail: fmt.Sprintf("filled %d/%d", st.LotsExecuted, st.LotsRequested)})
			return true, ordID
		}
		if st.Status == "EXECUTION_REPORT_STATUS_REJECTED" || st.Status == "EXECUTION_REPORT_STATUS_CANCELLED" {
			r.recordEvent(Event{Contour: contour, Action: action + "_ENDED", Status: "error", OrderID: ordID, Detail: st.Status})
			return false, ordID
		}
	}
	r.recordEvent(Event{Contour: contour, Action: action + "_PENDING", Status: "pending", OrderID: ordID, Detail: "not filled within wait window; pausing next leg"})
	return false, ordID
}

func (r *Runner) bestBookAsk(ctx context.Context, uid string) (price float64, top5Lots int64, spreadBps float64, err error) {
	_, ob, err := r.h.GetOrderBook(ctx, nil, mcptools.GetOrderBookIn{InstrumentID: uid, Depth: 10})
	if err != nil {
		return 0, 0, 0, err
	}
	if len(ob.Asks) == 0 {
		return 0, 0, 0, fmt.Errorf("empty asks")
	}
	bestAsk := ob.Asks[0].Price
	for i := 0; i < len(ob.Asks) && i < 5; i++ {
		top5Lots += ob.Asks[i].Lots
	}
	spreadBps = calcSpreadBps(ob)
	return bestAsk, top5Lots, spreadBps, nil
}

func (r *Runner) bestBookAskTop1(ctx context.Context, uid string) (price float64, top1Lots int64, spreadBps float64, err error) {
	_, ob, err := r.h.GetOrderBook(ctx, nil, mcptools.GetOrderBookIn{InstrumentID: uid, Depth: 10})
	if err != nil {
		return 0, 0, 0, err
	}
	if len(ob.Asks) == 0 {
		return 0, 0, 0, fmt.Errorf("empty asks")
	}
	return ob.Asks[0].Price, ob.Asks[0].Lots, calcSpreadBps(ob), nil
}

func (r *Runner) bestBookBid(ctx context.Context, uid string) (price float64, top5Lots int64, spreadBps float64, err error) {
	_, ob, err := r.h.GetOrderBook(ctx, nil, mcptools.GetOrderBookIn{InstrumentID: uid, Depth: 10})
	if err != nil {
		return 0, 0, 0, err
	}
	if len(ob.Bids) == 0 {
		return 0, 0, 0, fmt.Errorf("empty bids")
	}
	bestBid := ob.Bids[0].Price
	for i := 0; i < len(ob.Bids) && i < 5; i++ {
		top5Lots += ob.Bids[i].Lots
	}
	spreadBps = calcSpreadBps(ob)
	return bestBid, top5Lots, spreadBps, nil
}

func calcSpreadBps(ob mcptools.GetOrderBookOut) float64 {
	if len(ob.Bids) == 0 || len(ob.Asks) == 0 {
		return 9999
	}
	bid, ask := ob.Bids[0].Price, ob.Asks[0].Price
	mid := (bid + ask) / 2
	if mid <= 0 || ask < bid {
		return 9999
	}
	return math.Round(((ask-bid)/mid)*10_000*100) / 100
}

func (r *Runner) skipDiv(now time.Time, action, reason string) {
	r.setDivState(now, "skipped:"+action, "")
	r.recordEvent(Event{Contour: "dividend", Action: action, Status: "skipped", Detail: reason})
}

func (r *Runner) setDivState(now time.Time, summary, errStr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastDivTick = now
	if summary != "" {
		r.lastDivSummary = summary
	}
	r.lastDivErr = errStr
}

func (r *Runner) setDFAState(now time.Time, summary, errStr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastDFATick = now
	if summary != "" {
		r.lastDFASummary = summary
	}
	r.lastDFAErr = errStr
}

func (r *Runner) getLastSyncSlot() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastSyncSlot
}

func (r *Runner) getLastPaperDate() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastPaperDate
}

func (r *Runner) getLastDivTick() time.Time {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastDivTick
}

func (r *Runner) getLastDFATick() time.Time {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastDFATick
}

func (r *Runner) getLastBybitTick() time.Time {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastBybitTick
}

func (r *Runner) dueSince(last, now time.Time, interval time.Duration) bool {
	if last.IsZero() {
		return true
	}
	return now.Sub(last) >= interval
}

func (r *Runner) markOrderSeen(orderID string, now time.Time) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.orderFirstSeen[orderID]; ok {
		return t
	}
	r.orderFirstSeen[orderID] = now
	return now
}

func (r *Runner) pruneSeenOrders(active []dividend.LiveOrder) {
	alive := make(map[string]bool, len(active))
	for _, o := range active {
		alive[o.OrderID] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range r.orderFirstSeen {
		if !alive[id] {
			delete(r.orderFirstSeen, id)
		}
	}
}

func (r *Runner) markCancelled(orderID string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recentCancels[orderID] = now
	for id, ts := range r.recentCancels {
		if now.Sub(ts) > 5*time.Minute {
			delete(r.recentCancels, id)
		}
	}
}

func (r *Runner) wasRecentlyCancelled(orderID string, now time.Time) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ts, ok := r.recentCancels[orderID]
	return ok && now.Sub(ts) < defaultCancelCooldown
}

func (r *Runner) alertEvent(ev Event) {
	ev = r.stampEvent(ev)
	r.mu.Lock()
	r.alerts = append(r.alerts, ev)
	if len(r.alerts) > maxAlerts {
		r.alerts = r.alerts[len(r.alerts)-maxAlerts:]
	}
	r.mu.Unlock()
	r.recordEvent(ev)
}

func (r *Runner) stampEvent(ev Event) Event {
	now := r.now()
	if ev.Timestamp == "" {
		ev.Timestamp = now.UTC().Format(time.RFC3339)
	}
	if ev.MSKTime == "" {
		ev.MSKTime = now.In(signals.MoscowLocation()).Format(time.RFC3339)
	}
	return ev
}

func (r *Runner) recordEvent(ev Event) {
	ev = r.stampEvent(ev)
	r.mu.Lock()
	r.recentEvents = append(r.recentEvents, ev)
	if len(r.recentEvents) > maxRecentEvents {
		r.recentEvents = r.recentEvents[len(r.recentEvents)-maxRecentEvents:]
	}
	r.mu.Unlock()

	log.Printf("autopilot [%s] %s (%s): %s", ev.Contour, ev.Action, ev.Status, ev.Detail)

	path := strings.TrimSpace(r.cfg.AutopilotLogFile)
	if path == "" {
		return
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
