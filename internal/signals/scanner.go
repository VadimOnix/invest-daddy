package signals

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

const (
	SignalStopLoss     = "STOP_LOSS"
	SignalTakeProfit   = "TAKE_PROFIT"
	SignalTimeStopEOD  = "TIME_STOP_EOD"
	SignalTimeStop     = "TIME_STOP"
	SignalStaleOrder   = "STALE_ORDER"
	SignalBuyCandidate = "BUY_CANDIDATE"
	SignalCashPark     = "CASH_PARK"

	maxScanConcurrency = 4
	hardEODOffsetMin   = 7 // за 7 минут до закрытия основной сессии (18:48 при закрытии в 18:55) — жёсткий лимит -15 bps
)

// Signal — структурированный торговый сигнал (выход, отмена или кандидат на вход).
type Signal struct {
	Type                string  `json:"type"`
	Direction           string  `json:"direction"` // buy | sell | cancel
	Urgency             string  `json:"urgency"`   // critical | high | normal
	UID                 string  `json:"uid"`
	Ticker              string  `json:"ticker"`
	Lot                 int32   `json:"lot"`
	Price               float64 `json:"price"`
	SuggestedLimitPrice float64 `json:"suggested_limit_price"`
	SuggestedLots       int64   `json:"suggested_lots"`
	StopPrice           float64 `json:"stop_price,omitempty"`
	TakeProfitPrice     float64 `json:"take_profit_price,omitempty"`
	AvgEntryPrice       float64 `json:"avg_entry_price,omitempty"`
	UnrealizedPnLPct    float64 `json:"unrealized_pnl_pct,omitempty"`
	PositionLots        int64   `json:"position_lots,omitempty"`
	OrderID             string  `json:"order_id,omitempty"`
	OrderAgeSec         int64   `json:"order_age_sec,omitempty"`
	SpreadBps           float64 `json:"spread_bps"`
	Imbalance           float64 `json:"imbalance"`
	VWAPSession         float64 `json:"vwap_session"`
	EMA9                float64 `json:"ema9"`
	EMA21               float64 `json:"ema21"`
	EMA50               float64 `json:"ema50"`
	RSI14               float64 `json:"rsi14"`
	ATR14               float64 `json:"atr14"`
	ATRPct              float64 `json:"atr_pct"`
	ATR1415mPct         float64 `json:"atr14_15m_pct"`
	ATR145mPct          float64 `json:"atr14_5m_pct"`
	VolumeRatio         float64 `json:"volume_ratio"`
	RequiredCashRUB     float64 `json:"required_cash_rub,omitempty"`
	UnparkUID           string  `json:"unpark_uid,omitempty"`
	UnparkTicker        string  `json:"unpark_ticker,omitempty"`
	UnparkLots          int64   `json:"unpark_lots,omitempty"`
	UnparkLimitPrice    float64 `json:"unpark_limit_price,omitempty"`
	Reason              string  `json:"reason"`
}

// TickerSnapshot — полный аналитический срез по одному инструменту для scan_intraday_signals.
type TickerSnapshot struct {
	UID              string           `json:"uid"`
	Ticker           string           `json:"ticker"`
	Name             string           `json:"name,omitempty"`
	Lot              int32            `json:"lot"`
	MinPriceStep     float64          `json:"min_price_increment"`
	LastPrice        float64          `json:"last_price"`
	Status           InstrumentStatus `json:"status"`
	OrderBook        OrderBookMetrics `json:"order_book"`
	Indicators5m     Indicators       `json:"indicators_5m"`
	Indicators15m    Indicators       `json:"indicators_15m"`
	PositionLots     int64            `json:"position_lots"`
	AvgEntryPrice    float64          `json:"avg_entry_price,omitempty"`
	ActiveBuyOrders  int              `json:"active_buy_orders"`
	ActiveSellOrders int              `json:"active_sell_orders"`
	EntryEligible    bool             `json:"entry_eligible"`
	FilterNotes      []string         `json:"filter_notes"`
}

// CheckResponse — компактный JSON-ответ для GET /signals/check (zero-token precheck).
type CheckResponse struct {
	OK                        bool     `json:"ok"`
	Timestamp                 string   `json:"timestamp"`
	MSKTime                   string   `json:"msk_time"`
	MarketOpen                bool     `json:"market_open"`
	SessionPhase              string   `json:"session_phase"`
	EntryWindowOpen           bool     `json:"entry_window_open"`
	EODFlattenWindow          bool     `json:"eod_flatten_window"`
	MinutesToMainClose        int      `json:"minutes_to_main_close"`
	MinutesToEveningClose     int      `json:"minutes_to_evening_close"`
	TradingAllowed            bool     `json:"trading_allowed"`
	TradingBlockReason        string   `json:"trading_block_reason,omitempty"`
	DailyLossHalted           bool     `json:"daily_loss_halted"`
	DailyPnLRUB               float64  `json:"daily_pnl_rub"`
	FreeRUB                   float64  `json:"free_rub"`
	ParkedCashRUB             float64  `json:"parked_cash_rub,omitempty"`
	ParkedCashLots            int64    `json:"parked_cash_lots,omitempty"`
	EffectiveFreeRUB          float64  `json:"effective_free_rub,omitempty"`
	Actionable                bool     `json:"actionable"`
	Reasons                   []string `json:"reasons"`
	OpenPositions             int      `json:"open_positions"`
	OpenOrders                int      `json:"open_orders"`
	OrdersRemainingToday      int      `json:"orders_remaining_today"`
	TurnoverRemainingTodayRUB float64  `json:"turnover_remaining_today_rub"`
	Signals                   []Signal `json:"signals"`
}

// ScanResult — расширенный результат полного скана (все поля CheckResponse + срез Tickers).
type ScanResult struct {
	CheckResponse
	AccountID             string           `json:"account_id,omitempty"`
	TotalRUB              float64          `json:"total_rub,omitempty"`
	ConsecutiveLosses     int              `json:"consecutive_losses_today"`
	OpenPositionsValueRUB float64          `json:"open_positions_value_rub"`
	Tickers               []TickerSnapshot `json:"tickers"`
}

// ExtraOrder — дополнительная активная заявка (используется в режиме PAPER_TRADING).
type ExtraOrder struct {
	OrderID       string
	UID           string
	Direction     string // buy | sell
	LotsRemaining int64
	Price         float64
	CreatedAt     time.Time
}

// Scanner оценивает рыночные данные, открытые позиции и активные заявки по whitelist.
type Scanner struct {
	Cfg         *config.Config
	CL          *tinvest.Clients
	Cache       *instruments.Cache
	Risk        *risk.Engine
	ExtraOrders func() []ExtraOrder
}

func NewScanner(cfg *config.Config, cl *tinvest.Clients, cache *instruments.Cache, riskEng *risk.Engine) *Scanner {
	return &Scanner{Cfg: cfg, CL: cl, Cache: cache, Risk: riskEng}
}

type heldPosition struct {
	uid          string
	qtyShares    float64
	totalLots    int64
	availLots    int64
	avgEntry     float64
	currentPrice float64
	valueRUB     float64
	openedAt     time.Time
}

type activeOrd struct {
	orderID   string
	uid       string
	direction string // buy | sell
	remLots   int64
	price     float64
	orderDate time.Time
}

type accountState struct {
	totalRUB            float64
	freeRUB             float64
	openPositionsVal    float64
	positions           map[string]heldPosition
	parkedValueRUB      float64
	parkedAvailLots     int64
	parkedTotalLots     int64
	parkedLotSize       int64
	parkedPrice         float64
	orders              []activeOrd
	buyExposureByUID    map[string]float64
	activeBuysCount     int
	activeParkingBuys   int
	activeParkingSells  int
	activeBuysByUID     map[string]int
	activeSellsByUID    map[string]int
	firstSellOrdByUID   map[string]string
	lastSellAtByUID     map[string]time.Time
	realizedPnLRUB      float64
	unrealizedPnLRUB    float64
	dailyPnLRUB         float64
	consecutiveLosses   int
	equityTradesToday   int
	dailyLossHalted     bool
	opsStatsUnavailable bool
}

type cashParkingQuote struct {
	Inst        instruments.Instrument
	Status      InstrumentStatus
	OrderBook   OrderBookMetrics
	Step        float64
	Valid       bool
	TradableNow bool
}

func sanitizeFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// Scan запускает полный скан на текущий момент времени.
func (s *Scanner) Scan(ctx context.Context, ids []string) (ScanResult, error) {
	return s.ScanAt(ctx, ids, time.Now())
}

// ScanAt запускает детерминированный скан на момент now (удобно для тестов расписания МСК).
func (s *Scanner) ScanAt(ctx context.Context, ids []string, now time.Time) (ScanResult, error) {
	if now.IsZero() {
		now = time.Now()
	}
	if err := s.Cache.Ensure(ctx); err != nil {
		return ScanResult{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}

	roCtx := tinvest.WithToken(ctx, s.Cfg.ReadToken())
	sess := EvaluateSession(now, s.Cfg.SignalEntryStartMin, s.Cfg.SignalEntryEndMin, s.Cfg.SignalEODFlattenStartMin, s.Cfg.SignalMainCloseMin)

	acc, err := s.loadAccountState(roCtx, now)
	if err != nil {
		return ScanResult{}, err
	}

	insts, err := s.resolveTargets(ids, acc)
	if err != nil {
		return ScanResult{}, err
	}

	statuses, err := FetchTradingStatuses(roCtx, s.CL.MarketData, insts)
	if err != nil {
		return ScanResult{}, fmt.Errorf("fetch trading statuses: %w", err)
	}
	sess = ReconcileSessionWithBroker(sess, statuses)
	statusByUID := make(map[string]InstrumentStatus, len(statuses))
	for _, st := range statuses {
		statusByUID[st.UID] = st
	}

	tradingAllowed, blockReason := s.Cfg.TradingAllowed()
	var ordersUsed int
	var turnoverUsed float64
	if s.Risk != nil {
		ordersUsed, turnoverUsed = s.Risk.TodayUsage()
	}
	ordersRem := s.Cfg.MaxOrdersPerDay - ordersUsed
	if ordersRem < 0 {
		ordersRem = 0
	}
	turnoverRem := s.Cfg.MaxTurnoverPerDay - turnoverUsed
	if turnoverRem < 0 {
		turnoverRem = 0
	}

	entryWindowEffective := sess.EntryWindowOpen && !acc.dailyLossHalted && !acc.opsStatsUnavailable
	approxParkedLiquid := float64(acc.parkedAvailLots) * float64(acc.parkedLotSize) * acc.parkedPrice

	out := ScanResult{
		CheckResponse: CheckResponse{
			OK:                        true,
			Timestamp:                 sess.Timestamp,
			MSKTime:                   sess.MSKTime,
			MarketOpen:                sess.MarketOpen,
			SessionPhase:              sess.SessionPhase,
			EntryWindowOpen:           entryWindowEffective,
			EODFlattenWindow:          sess.EODFlattenWindow,
			MinutesToMainClose:        sess.MinutesToMainClose,
			MinutesToEveningClose:     sess.MinutesToEveningClose,
			TradingAllowed:            tradingAllowed,
			TradingBlockReason:        blockReason,
			DailyLossHalted:           acc.dailyLossHalted,
			DailyPnLRUB:               sanitizeFloat(math.Round(acc.dailyPnLRUB*100) / 100),
			FreeRUB:                   sanitizeFloat(math.Round(acc.freeRUB*100) / 100),
			ParkedCashRUB:             sanitizeFloat(math.Round(acc.parkedValueRUB*100) / 100),
			ParkedCashLots:            acc.parkedAvailLots,
			EffectiveFreeRUB:          sanitizeFloat(math.Round((acc.freeRUB+approxParkedLiquid)*100) / 100),
			Reasons:                   []string{},
			OpenPositions:             len(acc.positions),
			OpenOrders:                len(acc.orders),
			OrdersRemainingToday:      ordersRem,
			TurnoverRemainingTodayRUB: sanitizeFloat(math.Round(turnoverRem*100) / 100),
			Signals:                   []Signal{},
		},
		AccountID:             s.Cfg.AllowedTradeAccountID,
		TotalRUB:              sanitizeFloat(math.Round(acc.totalRUB*100) / 100),
		ConsecutiveLosses:     acc.consecutiveLosses,
		OpenPositionsValueRUB: sanitizeFloat(math.Round(acc.openPositionsVal*100) / 100),
		Tickers:               make([]TickerSnapshot, len(insts)),
	}

	// Если биржа полностью закрыта (ночь/выходной/праздник) и нет ни открытых позиций,
	// ни зависших заявок — не тратим лишние RPC на свечи/стаканы.
	if !sess.MarketOpen && len(acc.positions) == 0 && len(acc.orders) == 0 && len(ids) == 0 {
		for i, inst := range insts {
			out.Tickers[i] = TickerSnapshot{
				UID:          inst.UID,
				Ticker:       inst.Ticker,
				Name:         inst.Name,
				Lot:          inst.Lot,
				MinPriceStep: instStepRUB(inst),
				Status:       statusByUID[inst.UID],
				FilterNotes:  []string{"market_closed"},
			}
		}
		out.Reasons = []string{"market_closed:" + sess.SessionPhase}
		return out, nil
	}

	parkQuote := s.loadCashParkingQuote(roCtx)
	var unparkableRUB, unparkUnitBid float64
	if parkQuote.Valid && parkQuote.TradableNow && parkQuote.OrderBook.BestBid > 0 && acc.parkedAvailLots > 0 && parkQuote.Inst.Lot > 0 {
		unparkUnitBid = QuantizePriceFloor(parkQuote.OrderBook.BestBid, parkQuote.Step)
		parkFeeRate := math.Max(0, s.Cfg.CashParkingFeeBps) / 10_000.0
		if unparkUnitBid > 0 && parkFeeRate < 1.0 {
			unparkableRUB = float64(acc.parkedAvailLots) * float64(parkQuote.Inst.Lot) * unparkUnitBid * (1.0 - parkFeeRate) * 0.999
		}
	}
	if parkQuote.Valid {
		out.EffectiveFreeRUB = sanitizeFloat(math.Round((acc.freeRUB+unparkableRUB)*100) / 100)
	}

	// Параллельная загрузка 5m/15m свечей и стакана с ограничением параллелизма.
	type perInstResult struct {
		snap    TickerSnapshot
		signals []Signal
		err     error
	}
	results := make([]perInstResult, len(insts))
	sem := make(chan struct{}, maxScanConcurrency)
	var wg sync.WaitGroup
	for idx, inst := range insts {
		wg.Add(1)
		go func(i int, in instruments.Instrument) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i].err = ctx.Err()
				return
			}
			snap, sigs, e := s.evaluateInstrument(roCtx, in, statusByUID[in.UID], sess, acc, parkQuote, unparkableRUB, unparkUnitBid, ordersRem, turnoverRem, now)
			results[i] = perInstResult{snap: snap, signals: sigs, err: e}
		}(idx, inst)
	}
	wg.Wait()

	allSignals := make([]Signal, 0)
	bookByUID := make(map[string]OrderBookMetrics, len(insts))
	ind5ByUID := make(map[string]Indicators, len(insts))
	instByUID := make(map[string]instruments.Instrument, len(insts))
	for i, r := range results {
		if r.err != nil {
			return ScanResult{}, r.err
		}
		out.Tickers[i] = r.snap
		bookByUID[insts[i].UID] = r.snap.OrderBook
		ind5ByUID[insts[i].UID] = r.snap.Indicators5m
		instByUID[insts[i].UID] = insts[i]
		allSignals = append(allSignals, r.signals...)
	}
	if parkQuote.Inst.UID != "" {
		instByUID[parkQuote.Inst.UID] = parkQuote.Inst
		if parkQuote.Valid {
			bookByUID[parkQuote.Inst.UID] = parkQuote.OrderBook
		}
	}

	// Проверка зависших/недопустимых активных заявок (STALE_ORDER: BUY >= 180s, дрейф > 15 bps, EOD/evening или halt; SELL >= 60s).
	for _, ord := range acc.orders {
		inst, ok := instByUID[ord.uid]
		if !ok {
			inst, _ = s.Cache.Resolve(ord.uid)
		}
		if len(ids) > 0 && !matchesRequestedIDs(inst, ord.uid, ids) {
			continue
		}
		ob := bookByUID[ord.uid]
		ind5 := ind5ByUID[ord.uid]
		if sig, stale := s.checkStaleOrder(ord, inst, ob, ind5, sess, acc.dailyLossHalted, now); stale {
			allSignals = append(allSignals, sig)
		}
	}

	// Автопарковка свободного кэша в фонд денежного рынка (CASH_PARK), если на этом тике
	// нет ни сигналов выхода/отмены, ни кандидатов BUY_CANDIDATE.
	if len(allSignals) == 0 && s.Cfg.CashParkingUID != "" &&
		(len(ids) == 0 || matchesRequestedIDs(parkQuote.Inst, s.Cfg.CashParkingUID, ids)) {
		if parkSig, ok := s.evaluateCashParking(sess, acc, parkQuote, tradingAllowed, ordersRem, turnoverRem); ok {
			allSignals = append(allSignals, parkSig)
		}
	}

	sortSignals(allSignals)
	out.Signals = allSignals
	out.Actionable = len(allSignals) > 0
	if out.Actionable {
		reasons := make([]string, 0, len(allSignals))
		for _, sig := range allSignals {
			label := sig.Ticker
			if label == "" {
				label = sig.UID
			}
			reasons = append(reasons, sig.Type+":"+label)
		}
		out.Reasons = reasons
	} else {
		switch {
		case !sess.MarketOpen:
			out.Reasons = []string{"market_closed:" + sess.SessionPhase}
		case acc.dailyLossHalted:
			out.Reasons = []string{"daily_loss_circuit_breaker"}
		case acc.opsStatsUnavailable:
			out.Reasons = []string{"operations_history_unavailable_fail_closed"}
		case !sess.EntryWindowOpen:
			out.Reasons = []string{"outside_entry_window"}
		default:
			out.Reasons = []string{"no_matching_setups"}
		}
	}
	return out, nil
}

func matchesRequestedIDs(inst instruments.Instrument, uid string, ids []string) bool {
	for _, raw := range ids {
		if strings.EqualFold(raw, uid) || (inst.Ticker != "" && strings.EqualFold(raw, inst.Ticker)) {
			return true
		}
	}
	return false
}

func (s *Scanner) resolveTargets(ids []string, acc accountState) ([]instruments.Instrument, error) {
	seen := map[string]struct{}{}
	var out []instruments.Instrument
	addInst := func(inst instruments.Instrument) {
		if inst.UID == "" {
			return
		}
		if _, dup := seen[inst.UID]; dup {
			return
		}
		seen[inst.UID] = struct{}{}
		out = append(out, inst)
	}

	if len(ids) > 0 {
		for _, raw := range ids {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			inst, ok := s.Cache.Resolve(raw)
			if !ok {
				if s.Cache.IsAmbiguousTicker(raw) {
					return nil, fmt.Errorf("ticker %q is ambiguous (multiple instruments share it), specify exact uid", raw)
				}
				return nil, fmt.Errorf("instrument %q not found in cache", raw)
			}
			addInst(inst)
		}
	} else {
		for item := range s.Cfg.Whitelist {
			if inst, ok := s.Cache.Resolve(item); ok && !s.Cfg.IsCashParkingUID(inst.UID) {
				addInst(inst)
			}
		}
		// Обязательно включаем любые уже открытые интрадей-позиции и активные заявки счёта
		// (кроме фонда парковки кэша, который обрабатывается отдельно), чтобы сигнал выхода/отмены никогда не потерялся.
		for uid := range acc.positions {
			if inst, ok := s.Cache.Resolve(uid); ok && !s.Cfg.IsCashParkingUID(inst.UID) {
				addInst(inst)
			}
		}
		for _, ord := range acc.orders {
			if s.Cfg.IsCashParkingUID(ord.uid) {
				continue
			}
			if inst, ok := s.Cache.Resolve(ord.uid); ok {
				addInst(inst)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Ticker != out[j].Ticker {
			return out[i].Ticker < out[j].Ticker
		}
		return out[i].UID < out[j].UID
	})
	return out, nil
}

func (s *Scanner) loadAccountState(roCtx context.Context, now time.Time) (accountState, error) {
	st := accountState{
		positions:         map[string]heldPosition{},
		buyExposureByUID:  map[string]float64{},
		activeBuysByUID:   map[string]int{},
		activeSellsByUID:  map[string]int{},
		firstSellOrdByUID: map[string]string{},
		lastSellAtByUID:   map[string]time.Time{},
	}
	accID := strings.TrimSpace(s.Cfg.AllowedTradeAccountID)
	if accID == "" {
		return st, nil
	}

	pf, err := s.CL.Operations.GetPortfolio(roCtx, &investapi.PortfolioRequest{
		AccountId: accID,
		Currency:  investapi.PortfolioRequest_RUB.Enum(),
	})
	if err != nil {
		return accountState{}, fmt.Errorf("get portfolio (%s): %w", accID, err)
	}

	posResp, err := s.CL.Operations.GetPositions(roCtx, &investapi.PositionsRequest{AccountId: accID})
	if err != nil {
		return accountState{}, fmt.Errorf("get positions (%s): %w", accID, err)
	}

	var blockedRUB float64
	for _, m := range posResp.GetMoney() {
		if strings.EqualFold(m.GetCurrency(), "rub") {
			st.freeRUB += tinvest.MoneyToFloat(m)
		}
	}
	for _, m := range posResp.GetBlocked() {
		if strings.EqualFold(m.GetCurrency(), "rub") {
			blockedRUB += tinvest.MoneyToFloat(m)
		}
	}
	st.freeRUB -= blockedRUB
	if st.freeRUB < 0 {
		st.freeRUB = 0
	}

	secByUID := map[string]*investapi.PositionsSecurities{}
	for _, sec := range posResp.GetSecurities() {
		secByUID[sec.GetInstrumentUid()] = sec
	}

	var positionsSum float64
	for _, p := range pf.GetPositions() {
		uid := p.GetInstrumentUid()
		cur := tinvest.MoneyToFloat(p.GetCurrentPrice())
		curCurrency := p.GetCurrentPrice().GetCurrency()
		inst, resolved := s.Cache.Resolve(uid)
		if curCurrency == "" && resolved {
			curCurrency = inst.Currency
		}
		if curCurrency != "" && !strings.EqualFold(curCurrency, "rub") {
			continue
		}
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		if strings.EqualFold(p.GetInstrumentType(), "currency") || qty <= 0 {
			continue
		}
		nkd := tinvest.MoneyToFloat(p.GetCurrentNkd())
		val := qty*cur + qty*nkd
		if val > 0 {
			positionsSum += val
		}
		lot := int64(1)
		if resolved && inst.Lot > 0 {
			lot = int64(inst.Lot)
		}
		totalLots := int64(math.Round(qty)) / lot
		availLots := totalLots
		if sec, ok := secByUID[uid]; ok {
			availLots = sec.GetBalance() / lot
			if totFromSec := (sec.GetBalance() + sec.GetBlocked()) / lot; totFromSec > 0 {
				totalLots = totFromSec
			}
		}
		if totalLots <= 0 {
			continue
		}
		if s.Cfg.IsCashParkingUID(uid) {
			st.parkedValueRUB += val
			st.parkedAvailLots += availLots
			st.parkedTotalLots += totalLots
			st.parkedLotSize = lot
			st.parkedPrice = cur
			continue
		}
		avg := tinvest.MoneyToFloat(p.GetAveragePositionPrice())
		hp := heldPosition{
			uid:          uid,
			qtyShares:    qty,
			totalLots:    totalLots,
			availLots:    availLots,
			avgEntry:     avg,
			currentPrice: cur,
			valueRUB:     val,
		}
		st.positions[uid] = hp
		st.buyExposureByUID[uid] += val
		st.openPositionsVal += val
		if avg > 0 && cur > 0 {
			st.unrealizedPnLRUB += (cur - avg) * qty
		}
	}

	st.totalRUB = tinvest.MoneyToFloat(pf.GetTotalAmountPortfolio())
	if st.totalRUB == 0 {
		for _, m := range []*investapi.MoneyValue{
			pf.GetTotalAmountShares(), pf.GetTotalAmountBonds(), pf.GetTotalAmountEtf(),
			pf.GetTotalAmountCurrencies(), pf.GetTotalAmountFutures(), pf.GetTotalAmountOptions(), pf.GetTotalAmountSp(),
		} {
			st.totalRUB += tinvest.MoneyToFloat(m)
		}
	}
	if st.totalRUB == 0 {
		st.totalRUB = positionsSum + st.freeRUB
	}

	ordResp, err := s.CL.Orders.GetOrders(roCtx, &investapi.GetOrdersRequest{AccountId: accID})
	if err != nil {
		return accountState{}, fmt.Errorf("get active orders (%s): %w", accID, err)
	}
	for _, o := range ordResp.GetOrders() {
		switch o.GetExecutionReportStatus() {
		case investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_FILL,
			investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_REJECTED,
			investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_CANCELLED:
			continue
		}
		rem := o.GetLotsRequested() - o.GetLotsExecuted()
		if rem <= 0 {
			continue
		}
		dir := "buy"
		if o.GetDirection() == investapi.OrderDirection_ORDER_DIRECTION_SELL {
			dir = "sell"
		}
		var oTime time.Time
		if o.GetOrderDate() != nil {
			oTime = o.GetOrderDate().AsTime()
		}
		secPrice := tinvest.MoneyToFloat(o.GetInitialSecurityPrice())
		if secPrice <= 0 && o.GetLotsRequested() > 0 {
			lot := int64(1)
			if inst, ok := s.Cache.Resolve(o.GetInstrumentUid()); ok && inst.Lot > 0 {
				lot = int64(inst.Lot)
			}
			if initTot := tinvest.MoneyToFloat(o.GetInitialOrderPrice()); initTot > 0 {
				secPrice = initTot / float64(o.GetLotsRequested()*lot)
			}
		}
		ao := activeOrd{
			orderID:   o.GetOrderId(),
			uid:       o.GetInstrumentUid(),
			direction: dir,
			remLots:   rem,
			price:     secPrice,
			orderDate: oTime,
		}
		st.orders = append(st.orders, ao)
		if s.Cfg.IsCashParkingUID(ao.uid) {
			if dir == "buy" {
				st.activeParkingBuys++
				st.activeBuysByUID[ao.uid]++
			} else {
				st.activeParkingSells++
				st.activeSellsByUID[ao.uid]++
			}
			continue
		}
		if dir == "buy" {
			st.activeBuysCount++
			st.activeBuysByUID[ao.uid]++
			lot := int64(1)
			if inst, ok := s.Cache.Resolve(ao.uid); ok && inst.Lot > 0 {
				lot = int64(inst.Lot)
			}
			if initTot := tinvest.MoneyToFloat(o.GetInitialOrderPrice()); initTot > 0 && o.GetLotsRequested() > 0 {
				st.buyExposureByUID[ao.uid] += initTot * (float64(rem) / float64(o.GetLotsRequested()))
			} else if secPrice > 0 {
				st.buyExposureByUID[ao.uid] += float64(rem*lot) * secPrice
			}
		} else {
			st.activeSellsByUID[ao.uid]++
			if st.firstSellOrdByUID[ao.uid] == "" {
				st.firstSellOrdByUID[ao.uid] = ao.orderID
			}
		}
	}

	if s.ExtraOrders != nil {
		for _, eo := range s.ExtraOrders() {
			if eo.LotsRemaining <= 0 {
				continue
			}
			st.orders = append(st.orders, activeOrd{
				orderID:   eo.OrderID,
				uid:       eo.UID,
				direction: eo.Direction,
				remLots:   eo.LotsRemaining,
				price:     eo.Price,
				orderDate: eo.CreatedAt,
			})
			if eo.Direction == "buy" {
				if s.Cfg.IsCashParkingUID(eo.UID) {
					st.activeParkingBuys++
				} else {
					st.activeBuysCount++
				}
				st.activeBuysByUID[eo.UID]++
			} else {
				if s.Cfg.IsCashParkingUID(eo.UID) {
					st.activeParkingSells++
				}
				st.activeSellsByUID[eo.UID]++
			}
		}
	}

	// Дневной реализованный PnL, серия убыточных сделок и время открытия интрадей-позиций с 00:00 МСК.
	s.populateIntradayOperationsStats(roCtx, accID, now, &st)

	st.dailyPnLRUB = st.realizedPnLRUB + st.unrealizedPnLRUB
	if s.Cfg.SignalMaxDailyLossRUB > 0 && st.dailyPnLRUB <= -s.Cfg.SignalMaxDailyLossRUB {
		st.dailyLossHalted = true
	}
	if s.Cfg.SignalMaxConsecutiveLosses > 0 && st.consecutiveLosses >= s.Cfg.SignalMaxConsecutiveLosses {
		st.dailyLossHalted = true
	}
	return st, nil
}

func (s *Scanner) populateIntradayOperationsStats(roCtx context.Context, accID string, now time.Time, st *accountState) {
	mskNow := now.In(MoscowLocation())
	startOfDayMSK := time.Date(mskNow.Year(), mskNow.Month(), mskNow.Day(), 0, 0, 0, 0, MoscowLocation())

	var rawItems []*investapi.OperationItem
	var cursor string
	for page := 0; page < 5; page++ {
		req := &investapi.GetOperationsByCursorRequest{
			AccountId: accID,
			From:      timestamppb.New(startOfDayMSK.UTC()),
			To:        timestamppb.New(now.UTC().Add(time.Minute)),
			Limit:     proto.Int32(1000),
		}
		if cursor != "" {
			req.Cursor = proto.String(cursor)
		}
		resp, err := s.CL.Operations.GetOperationsByCursor(roCtx, req)
		if err != nil {
			if status.Code(err) == codes.Unimplemented {
				return
			}
			// Fail-closed для новых BUY_CANDIDATE: без истории операций за день нельзя
			// гарантировать дневной circuit-breaker и 15-минутный кулдаун, при этом
			// выходные сигналы (STOP_LOSS / TAKE_PROFIT / TIME_STOP_EOD / STALE_ORDER) продолжают работать.
			st.opsStatsUnavailable = true
			return
		}
		rawItems = append(rawItems, resp.GetItems()...)
		if !resp.GetHasNext() || resp.GetNextCursor() == "" {
			break
		}
		cursor = resp.GetNextCursor()
	}

	items := make([]*investapi.OperationItem, 0, len(rawItems))
	for _, it := range rawItems {
		if st := it.GetState(); st != investapi.OperationState_OPERATION_STATE_EXECUTED &&
			st != investapi.OperationState_OPERATION_STATE_UNSPECIFIED {
			continue
		}
		cur := it.GetPayment().GetCurrency()
		if cur != "" && !strings.EqualFold(cur, "rub") {
			continue
		}
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool {
		var ti, tj time.Time
		if items[i].GetDate() != nil {
			ti = items[i].GetDate().AsTime()
		}
		if items[j].GetDate() != nil {
			tj = items[j].GetDate().AsTime()
		}
		return ti.Before(tj)
	})

	type openLotTracker struct {
		qty      int64
		cost     float64
		openedAt time.Time
	}
	track := map[string]*openLotTracker{}

	for _, op := range items {
		uid := op.GetInstrumentUid()
		if uid != "" && s.Cfg.IsCashParkingUID(uid) {
			continue
		}
		pay := tinvest.MoneyToFloat(op.GetPayment())
		var opTime time.Time
		if op.GetDate() != nil {
			opTime = op.GetDate().AsTime()
		}
		switch op.GetType() {
		case investapi.OperationType_OPERATION_TYPE_BROKER_FEE:
			st.realizedPnLRUB += pay
		case investapi.OperationType_OPERATION_TYPE_BUY, investapi.OperationType_OPERATION_TYPE_BUY_CARD:
			q := op.GetQuantity()
			if q <= 0 {
				continue
			}
			gross := math.Abs(pay)
			if gross == 0 {
				gross = float64(q) * tinvest.MoneyToFloat(op.GetPrice())
			}
			tr := track[uid]
			if tr == nil {
				tr = &openLotTracker{}
				track[uid] = tr
			}
			if tr.qty == 0 {
				tr.openedAt = opTime
			}
			tr.qty += q
			tr.cost += gross
		case investapi.OperationType_OPERATION_TYPE_SELL:
			q := op.GetQuantity()
			if q <= 0 || pay <= 0 {
				continue
			}
			st.equityTradesToday++
			if !opTime.IsZero() && opTime.After(st.lastSellAtByUID[uid]) {
				st.lastSellAtByUID[uid] = opTime
			}
			tr := track[uid]
			if tr == nil || tr.qty <= 0 {
				continue
			}
			matched := q
			if matched > tr.qty {
				matched = tr.qty
			}
			costBasis := (tr.cost / float64(tr.qty)) * float64(matched)
			proceeds := pay * (float64(matched) / float64(q))
			tradePnL := proceeds - costBasis
			st.realizedPnLRUB += tradePnL
			if tradePnL < -0.01 {
				st.consecutiveLosses++
			} else if tradePnL > 0.01 {
				st.consecutiveLosses = 0
			}
			tr.cost -= costBasis
			tr.qty -= matched
			if tr.qty <= 0 {
				tr.qty = 0
				tr.cost = 0
				tr.openedAt = time.Time{}
			}
		}
	}

	for uid, hp := range st.positions {
		if tr := track[uid]; tr != nil && tr.qty > 0 && !tr.openedAt.IsZero() {
			hp.openedAt = tr.openedAt
			st.positions[uid] = hp
		}
	}
}

func (s *Scanner) evaluateInstrument(
	roCtx context.Context,
	inst instruments.Instrument,
	st InstrumentStatus,
	sess SessionInfo,
	acc accountState,
	parkQuote cashParkingQuote,
	unparkableRUB float64,
	unparkUnitBid float64,
	ordersRem int,
	turnoverRem float64,
	now time.Time,
) (TickerSnapshot, []Signal, error) {
	step := instStepRUB(inst)
	snap := TickerSnapshot{
		UID:              inst.UID,
		Ticker:           inst.Ticker,
		Name:             inst.Name,
		Lot:              inst.Lot,
		MinPriceStep:     step,
		Status:           st,
		ActiveBuyOrders:  acc.activeBuysByUID[inst.UID],
		ActiveSellOrders: acc.activeSellsByUID[inst.UID],
		FilterNotes:      []string{},
	}
	if s.Cfg.IsCashParkingUID(inst.UID) {
		snap.PositionLots = acc.parkedTotalLots
		if parkQuote.Valid {
			snap.OrderBook = parkQuote.OrderBook
			snap.LastPrice = sanitizeFloat(parkQuote.OrderBook.MidPrice)
		} else if acc.parkedPrice > 0 {
			snap.LastPrice = sanitizeFloat(acc.parkedPrice)
		}
		snap.FilterNotes = []string{"cash_parking_instrument"}
		return snap, nil, nil
	}

	candles5m, ind5m, err := FetchCandles(roCtx, s.CL.MarketData, inst, "5m", 60, now)
	if err != nil {
		return snap, nil, err
	}
	_, ind15m, err := FetchCandles(roCtx, s.CL.MarketData, inst, "15m", 60, now)
	if err != nil {
		return snap, nil, err
	}
	obResp, err := s.CL.MarketData.GetOrderBook(roCtx, &investapi.GetOrderBookRequest{
		InstrumentId: proto.String(inst.UID),
		Depth:        10,
	})
	if err != nil {
		return snap, nil, fmt.Errorf("get orderbook (%s): %w", inst.Ticker, err)
	}

	bids := make([]BookLevel, 0, len(obResp.GetBids()))
	for _, b := range obResp.GetBids() {
		bids = append(bids, BookLevel{
			Price: instPriceRUB(tinvest.QuotationToFloat(b.GetPrice()), inst),
			Lots:  b.GetQuantity(),
		})
	}
	asks := make([]BookLevel, 0, len(obResp.GetAsks()))
	for _, a := range obResp.GetAsks() {
		asks = append(asks, BookLevel{
			Price: instPriceRUB(tinvest.QuotationToFloat(a.GetPrice()), inst),
			Lots:  a.GetQuantity(),
		})
	}
	ob := ComputeOrderBookMetrics(bids, asks)

	lastPrice := instPriceRUB(tinvest.QuotationToFloat(obResp.GetLastPrice()), inst)
	if lastClosed5, ok := LastClosedCandle(candles5m); ok && lastPrice <= 0 {
		lastPrice = lastClosed5.Close
	}
	if ob.Valid && lastPrice <= 0 {
		lastPrice = ob.MidPrice
	}

	snap.LastPrice = sanitizeFloat(lastPrice)
	snap.OrderBook = ob
	snap.Indicators5m = ind5m
	snap.Indicators15m = ind15m

	var signals []Signal
	atr15Bps := ind15m.ATRPct * 100.0
	if atr15Bps <= 0 {
		atr15Bps = ind5m.ATRPct * 100.0
	}
	slBps := clampFloat(s.Cfg.SignalStopATRMult*atr15Bps, s.Cfg.SignalMinStopPct*100.0, s.Cfg.SignalMaxStopPct*100.0)
	costRTBps := 2.0*s.Cfg.SignalBrokerFeeBps + 1.5*ob.SpreadBps
	tpBps := clampFloat(
		math.Max(
			math.Max(s.Cfg.SignalTPATRMult*atr15Bps, s.Cfg.SignalMinTPPct*100.0),
			math.Max(s.Cfg.SignalMinEdgeMult*costRTBps, 1.6*slBps),
		),
		s.Cfg.SignalMinTPPct*100.0,
		s.Cfg.SignalMaxTPPct*100.0,
	)

	// 1. Управление уже открытой позицией (STOP_LOSS, TIME_STOP_EOD, TAKE_PROFIT, TIME_STOP).
	if hp, hasPos := acc.positions[inst.UID]; hasPos && hp.totalLots > 0 {
		snap.PositionLots = hp.totalLots
		snap.AvgEntryPrice = hp.avgEntry

		exitRef := snap.LastPrice
		if ob.Valid {
			exitRef = ob.BestBid
		} else if exitRef <= 0 {
			exitRef = hp.currentPrice
		}

		var pnlPct float64
		var stopPrice, tpPrice float64
		if hp.avgEntry > 0 && exitRef > 0 {
			pnlPct = ((exitRef - hp.avgEntry) / hp.avgEntry) * 100.0
			stopPrice = QuantizePriceFloor(hp.avgEntry*(1.0-slBps/10_000.0), step)
			tpPrice = QuantizePriceCeil(hp.avgEntry*(1.0+tpBps/10_000.0), step)
		}

		mkExitSig := func(sigType, urgency string, limitPrice float64, lots int64, ordID, reason string) Signal {
			return Signal{
				Type:                sigType,
				Direction:           "sell",
				Urgency:             urgency,
				UID:                 inst.UID,
				Ticker:              inst.Ticker,
				Lot:                 inst.Lot,
				Price:               sanitizeFloat(exitRef),
				SuggestedLimitPrice: sanitizeFloat(limitPrice),
				SuggestedLots:       lots,
				StopPrice:           sanitizeFloat(stopPrice),
				TakeProfitPrice:     sanitizeFloat(tpPrice),
				AvgEntryPrice:       sanitizeFloat(hp.avgEntry),
				UnrealizedPnLPct:    sanitizeFloat(math.Round(pnlPct*1000) / 1000),
				PositionLots:        hp.totalLots,
				OrderID:             ordID,
				SpreadBps:           sanitizeFloat(math.Round(ob.SpreadBps*100) / 100),
				Imbalance:           sanitizeFloat(math.Round(ob.Imbalance*1000) / 1000),
				VWAPSession:         sanitizeFloat(ind5m.VWAPSession),
				EMA9:                sanitizeFloat(ind5m.EMA9),
				EMA21:               sanitizeFloat(ind5m.EMA21),
				EMA50:               sanitizeFloat(ind5m.EMA50),
				RSI14:               sanitizeFloat(ind5m.RSI14),
				ATR14:               sanitizeFloat(ind15m.ATR14),
				ATRPct:              sanitizeFloat(ind15m.ATRPct),
				ATR1415mPct:         sanitizeFloat(ind15m.ATRPct),
				ATR145mPct:          sanitizeFloat(ind5m.ATRPct),
				VolumeRatio:         sanitizeFloat(ind5m.VolumeRatio),
				Reason:              reason,
			}
		}

		sellLots := hp.availLots
		var lockedOrdID string
		if sellLots <= 0 {
			sellLots = hp.totalLots
			lockedOrdID = acc.firstSellOrdByUID[inst.UID]
		}

		switch {
		case stopPrice > 0 && exitRef > 0 && exitRef <= stopPrice:
			lim := QuantizePriceFloor(exitRef*0.9990, step)
			reason := fmt.Sprintf("stop-loss hit: bid %.4f <= stop %.4f (avg %.4f, pnl %.2f%%)", exitRef, stopPrice, hp.avgEntry, pnlPct)
			if lockedOrdID != "" {
				reason += fmt.Sprintf("; cancel resting sell order %s first", lockedOrdID)
			}
			signals = append(signals, mkExitSig(SignalStopLoss, "critical", lim, sellLots, lockedOrdID, reason))

		case sess.MarketOpen && sess.EODFlattenWindow:
			hardEOD := sess.SessionPhase != PhaseMain || sess.MinutesToMainClose <= hardEODOffsetMin
			lim := QuantizePriceFloor(exitRef, step)
			mode := "soft"
			if hardEOD {
				lim = QuantizePriceFloor(exitRef*0.9985, step)
				mode = "hard"
			}
			reason := fmt.Sprintf("EOD flatten (%s, phase=%s, %dm to main close): close intraday position of %d lots", mode, sess.SessionPhase, sess.MinutesToMainClose, hp.totalLots)
			if lockedOrdID != "" {
				reason += fmt.Sprintf("; cancel resting sell order %s first", lockedOrdID)
			}
			signals = append(signals, mkExitSig(SignalTimeStopEOD, "critical", lim, sellLots, lockedOrdID, reason))

		case tpPrice > 0 && exitRef > 0 && exitRef >= tpPrice && hp.availLots > 0:
			lim := QuantizePriceFloor(exitRef, step)
			reason := fmt.Sprintf("take-profit reached: bid %.4f >= target %.4f (avg %.4f, pnl +%.2f%%)", exitRef, tpPrice, hp.avgEntry, pnlPct)
			signals = append(signals, mkExitSig(SignalTakeProfit, "high", lim, hp.availLots, "", reason))

		case s.Cfg.SignalTimeStopMin > 0 && !hp.openedAt.IsZero() &&
			now.Sub(hp.openedAt) >= time.Duration(s.Cfg.SignalTimeStopMin)*time.Minute &&
			pnlPct < s.Cfg.SignalTimeStopMaxPnLPct && hp.availLots > 0:
			lim := QuantizePriceFloor(exitRef, step)
			heldMin := int(now.Sub(hp.openedAt).Minutes())
			reason := fmt.Sprintf("intraday time-stop: held %dm >= %dm with pnl %.2f%% < %.2f%%", heldMin, s.Cfg.SignalTimeStopMin, pnlPct, s.Cfg.SignalTimeStopMaxPnLPct)
			signals = append(signals, mkExitSig(SignalTimeStop, "normal", lim, hp.availLots, "", reason))
		}

		snap.FilterNotes = append(snap.FilterNotes, "position_already_open")
		return snap, signals, nil
	}

	// 2. Оценка кандидата на новый вход (BUY_CANDIDATE).
	notes := make([]string, 0, 8)
	if !s.isTradableWhitelisted(inst) {
		notes = append(notes, "not_whitelisted")
	}
	if !strings.EqualFold(inst.Currency, "rub") || (inst.Type != "share" && inst.Type != "etf") {
		notes = append(notes, "unsupported_instrument_type_or_currency")
	}
	if !st.TradableNow {
		notes = append(notes, "not_normal_trading:"+st.TradingStatus)
	}
	if !sess.MarketOpen || !sess.EntryWindowOpen || sess.EODFlattenWindow {
		notes = append(notes, "outside_entry_window")
	}
	if acc.dailyLossHalted {
		notes = append(notes, "daily_loss_halted")
	}
	if acc.opsStatsUnavailable {
		notes = append(notes, "operations_history_unavailable_fail_closed")
	}
	if s.Cfg.SignalCooldownAfterExitMin > 0 {
		if lastSell, ok := acc.lastSellAtByUID[inst.UID]; ok && !lastSell.IsZero() {
			elapsed := now.Sub(lastSell)
			cd := time.Duration(s.Cfg.SignalCooldownAfterExitMin) * time.Minute
			if elapsed >= 0 && elapsed < cd {
				notes = append(notes, fmt.Sprintf("post_exit_cooldown:%ds_remaining", int((cd-elapsed).Seconds())))
			}
		}
	}
	if ok, reason := s.Cfg.TradingAllowed(); !ok && strings.Contains(reason, "kill switch") {
		notes = append(notes, "kill_switch_active")
	}
	if acc.activeBuysByUID[inst.UID] > 0 {
		notes = append(notes, "active_buy_order_exists")
	}
	if len(acc.positions)+acc.activeBuysCount >= s.Cfg.SignalMaxOpenPositions {
		notes = append(notes, "max_open_positions_reached")
	}
	if ordersRem <= 2*len(acc.positions)+2 {
		notes = append(notes, "orders_reserved_for_exits")
	}

	if !ob.Valid {
		notes = append(notes, "invalid_or_empty_orderbook")
	} else {
		if ob.SpreadBps > s.Cfg.SignalMaxSpreadBps {
			notes = append(notes, fmt.Sprintf("spread_too_wide:%.2fbps", ob.SpreadBps))
		}
		if ob.Imbalance < s.Cfg.SignalMinImbalance {
			notes = append(notes, fmt.Sprintf("imbalance_too_low:%.2f", ob.Imbalance))
		}
	}

	last5, ok5 := LastClosedCandle(candles5m)
	if !ok5 || ind5m.VWAPSession <= 0 || ind5m.EMA21 <= 0 || ind5m.EMA50 <= 0 || ind15m.EMA21 <= 0 {
		notes = append(notes, "indicators_not_warmed_up")
	} else {
		if !(ind15m.EMA9 > ind15m.EMA21 && last5.Close > ind15m.EMA21) {
			notes = append(notes, "15m_trend_not_bullish")
		}
		if !(last5.Close > ind5m.VWAPSession && ind5m.EMA21 > ind5m.EMA50) {
			notes = append(notes, "5m_regime_below_vwap_or_ema50")
		}
		touchedEMA21 := last5.Low <= ind5m.EMA21*(1.0+s.Cfg.SignalPullbackEMA21Tol)
		touchedVWAP := last5.Low <= ind5m.VWAPSession*(1.0+s.Cfg.SignalPullbackVWAPTol)
		if !touchedEMA21 && !touchedVWAP {
			notes = append(notes, "no_pullback_to_ema21_or_vwap")
		}
		if !(ind5m.RSI14 >= s.Cfg.SignalRSIMin && ind5m.RSI14 <= s.Cfg.SignalRSIMax) {
			notes = append(notes, fmt.Sprintf("rsi14_out_of_range:%.1f", ind5m.RSI14))
		}
		if !(ind5m.PrevRSI14 > 0 && ind5m.RSI14 > ind5m.PrevRSI14) {
			notes = append(notes, "rsi14_not_turning_up")
		}
		if !(last5.Close > last5.Open) {
			notes = append(notes, "last_5m_candle_not_bullish")
		}
		if ind5m.VolumeRatio < s.Cfg.SignalMinVolumeRatio {
			notes = append(notes, fmt.Sprintf("volume_ratio_low:%.2f", ind5m.VolumeRatio))
		}
		if !(ind15m.ATRPct >= s.Cfg.SignalMinATRPct && ind15m.ATRPct <= s.Cfg.SignalMaxATRPct) {
			notes = append(notes, fmt.Sprintf("atr15m_pct_out_of_range:%.3f", ind15m.ATRPct))
		}
	}

	requiredTPBps := math.Max(s.Cfg.SignalMinTPPct*100.0, s.Cfg.SignalMinEdgeMult*costRTBps)
	if tpBps < requiredTPBps || tpBps >= s.Cfg.SignalMaxTPPct*100.0 && requiredTPBps > s.Cfg.SignalMaxTPPct*100.0 {
		notes = append(notes, "insufficient_edge_over_fees_and_spread")
	}

	// Расчёт безопасного сайзинга (с запасом до MAX_POSITION_SHARE, MAX_ORDER_RUB на выходе по TP и резервом дневного оборота).
	var suggestedLots, unparkLots int64
	var entryPrice, stopPrice, tpPrice, requiredCashRUB float64
	if len(notes) == 0 && ob.Valid && inst.Lot > 0 {
		askCeil := QuantizePriceCeil(ob.BestAsk, step)
		entryPrice = askCeil
		if !(ob.SpreadBps <= 2.0 || ob.Imbalance >= 0.25) && step > 0 {
			passive := QuantizePriceCeil(ob.BestBid+step, step)
			if passive > 0 && passive < askCeil {
				entryPrice = passive
			}
		}
		lotCost := entryPrice * float64(inst.Lot)
		if lotCost <= 0 {
			notes = append(notes, "invalid_lot_cost")
		} else {
			maxOrderForTPExit := s.Cfg.MaxOrderRUB / (1.0 + tpBps/10_000.0 + 0.02)
			budgetCap := maxOrderForTPExit
			feeRate := s.Cfg.CommissionBps / 10_000.0
			if s.Cfg.AllowedTradeAccountID != "" {
				liquidCash := acc.freeRUB + unparkableRUB
				cashCap := liquidCash / (1.0 + feeRate)
				if cashCap < budgetCap {
					budgetCap = cashCap
				}
				if acc.totalRUB > 0 {
					targetShare := s.Cfg.SignalTargetPositionShare
					if targetShare <= 0 || targetShare > s.Cfg.MaxPositionShare {
						targetShare = s.Cfg.MaxPositionShare
					}
					shareCap := targetShare*acc.totalRUB - acc.buyExposureByUID[inst.UID]
					if shareCap < budgetCap {
						budgetCap = shareCap
					}
					if slBps > 0 && s.Cfg.SignalRiskPerTradeShare > 0 {
						riskCap := (s.Cfg.SignalRiskPerTradeShare * acc.totalRUB) / (slBps / 10_000.0)
						if riskCap < budgetCap {
							budgetCap = riskCap
						}
					}
				}
			}
			// Резерв дневного оборота: после покупки должно хватить на её продажу + перестановку,
			// закрытие уже открытых позиций и (при нехватке FreeRUB) предварительную продажу TMON@.
			remAfterOpen := turnoverRem - 1.5*acc.openPositionsVal
			availForNew := remAfterOpen / 2.5
			if s.Cfg.AllowedTradeAccountID != "" && budgetCap*(1.0+feeRate) > acc.freeRUB {
				if availWithUnpark := (remAfterOpen + acc.freeRUB) / (3.5 + feeRate); availWithUnpark < availForNew {
					availForNew = availWithUnpark
				}
			}
			if availForNew < budgetCap {
				budgetCap = availForNew
			}

			suggestedLots = int64(math.Floor(budgetCap / lotCost))
			if suggestedLots < 1 {
				notes = append(notes, "lot_cost_exceeds_safe_budget_or_turnover_reserve")
			} else {
				targetNotional := float64(suggestedLots) * lotCost
				requiredCashRUB = targetNotional * (1.0 + feeRate)
				if s.Cfg.SignalMinOrderRUB > 0 && targetNotional < s.Cfg.SignalMinOrderRUB {
					notes = append(notes, fmt.Sprintf("order_below_min_notional:%.0f<%.0f", targetNotional, s.Cfg.SignalMinOrderRUB))
				} else {
					askDepthRUB := ob.AskNotionalPerShareTop5 * float64(inst.Lot)
					if askDepthRUB <= 0 {
						askDepthRUB = float64(ob.AskVolTop5) * float64(inst.Lot) * ob.BestAsk
					}
					if s.Cfg.SignalMinDepthMult > 0 && askDepthRUB < s.Cfg.SignalMinDepthMult*targetNotional {
						notes = append(notes, fmt.Sprintf("insufficient_ask_depth:%.0f<%.0f", askDepthRUB, s.Cfg.SignalMinDepthMult*targetNotional))
					} else if s.Cfg.AllowedTradeAccountID != "" && requiredCashRUB > acc.freeRUB {
						if ordersRem <= 2*len(acc.positions)+3 {
							notes = append(notes, "orders_reserved_for_exits")
						} else if !(parkQuote.Valid && parkQuote.TradableNow && unparkUnitBid > 0 && acc.parkedAvailLots > 0 && parkQuote.Inst.Lot > 0) {
							notes = append(notes, "insufficient_unparkable_cash")
						} else {
							parkFeeRate := math.Max(0, s.Cfg.CashParkingFeeBps) / 10_000.0
							lotProceeds := float64(parkQuote.Inst.Lot) * unparkUnitBid * (1.0 - parkFeeRate)
							if lotProceeds <= 0 {
								notes = append(notes, "insufficient_unparkable_cash")
							} else {
								uLots := int64(math.Ceil(((requiredCashRUB + 25.0) - acc.freeRUB) / lotProceeds))
								if uLots < 1 {
									uLots = 1
								}
								if uLots > acc.parkedAvailLots {
									minLots := int64(math.Ceil((requiredCashRUB - acc.freeRUB) / lotProceeds))
									if minLots <= acc.parkedAvailLots {
										uLots = acc.parkedAvailLots
									} else {
										notes = append(notes, "insufficient_unparkable_cash")
									}
								}
								if len(notes) == 0 {
									unparkLots = uLots
								}
							}
						}
					}
				}
			}
		}
	}

	snap.FilterNotes = notes
	if len(notes) > 0 {
		return snap, signals, nil
	}

	snap.EntryEligible = true
	stopPrice = QuantizePriceFloor(entryPrice*(1.0-slBps/10_000.0), step)
	tpPrice = QuantizePriceCeil(entryPrice*(1.0+tpBps/10_000.0), step)

	sig := Signal{
		Type:                SignalBuyCandidate,
		Direction:           "buy",
		Urgency:             "normal",
		UID:                 inst.UID,
		Ticker:              inst.Ticker,
		Lot:                 inst.Lot,
		Price:               sanitizeFloat(entryPrice),
		SuggestedLimitPrice: sanitizeFloat(entryPrice),
		SuggestedLots:       suggestedLots,
		StopPrice:           sanitizeFloat(stopPrice),
		TakeProfitPrice:     sanitizeFloat(tpPrice),
		SpreadBps:           sanitizeFloat(math.Round(ob.SpreadBps*100) / 100),
		Imbalance:           sanitizeFloat(math.Round(ob.Imbalance*1000) / 1000),
		VWAPSession:         sanitizeFloat(ind5m.VWAPSession),
		EMA9:                sanitizeFloat(ind5m.EMA9),
		EMA21:               sanitizeFloat(ind5m.EMA21),
		EMA50:               sanitizeFloat(ind5m.EMA50),
		RSI14:               sanitizeFloat(ind5m.RSI14),
		ATR14:               sanitizeFloat(ind15m.ATR14),
		ATRPct:              sanitizeFloat(ind15m.ATRPct),
		ATR1415mPct:         sanitizeFloat(ind15m.ATRPct),
		ATR145mPct:          sanitizeFloat(ind5m.ATRPct),
		VolumeRatio:         sanitizeFloat(ind5m.VolumeRatio),
		RequiredCashRUB:     sanitizeFloat(math.Round(requiredCashRUB*100) / 100),
		Reason: fmt.Sprintf(
			"MTF pullback buy: close5m=%.4f > vwap=%.4f & ema21_15m=%.4f, rsi14=%.1f (prev %.1f), vol_ratio=%.2f, spread=%.2fbps, imb=%.2f, sl=-%.0fbps, tp=+%.0fbps",
			last5.Close, ind5m.VWAPSession, ind15m.EMA21, ind5m.RSI14, ind5m.PrevRSI14, ind5m.VolumeRatio, ob.SpreadBps, ob.Imbalance, slBps, tpBps,
		),
	}
	if unparkLots > 0 {
		sig.UnparkUID = parkQuote.Inst.UID
		sig.UnparkTicker = parkQuote.Inst.Ticker
		sig.UnparkLots = unparkLots
		sig.UnparkLimitPrice = sanitizeFloat(unparkUnitBid)
		sig.Reason += fmt.Sprintf("; unpark %d lots of %s @ %.2f first", unparkLots, parkQuote.Inst.Ticker, unparkUnitBid)
	}
	signals = append(signals, sig)
	return snap, signals, nil
}

func (s *Scanner) checkStaleOrder(
	ord activeOrd,
	inst instruments.Instrument,
	ob OrderBookMetrics,
	ind5 Indicators,
	sess SessionInfo,
	dailyLossHalted bool,
	now time.Time,
) (Signal, bool) {
	var ageSec int64
	if !ord.orderDate.IsZero() && now.After(ord.orderDate) {
		ageSec = int64(now.Sub(ord.orderDate).Seconds())
	}

	stale := false
	var reason string
	isCashParking := s.Cfg.IsCashParkingUID(ord.uid)
	if ord.direction == "sell" {
		if ageSec >= int64(s.Cfg.SignalStaleSellOrderSec) {
			stale = true
			reason = fmt.Sprintf("unfilled SELL order %s aged %ds >= %ds", ord.orderID, ageSec, s.Cfg.SignalStaleSellOrderSec)
		}
	} else if isCashParking {
		switch {
		case sess.SessionPhase == PhaseClosingAuction:
			stale = true
			reason = fmt.Sprintf("active cash-parking BUY order %s not allowed during closing auction, cancel immediately", ord.orderID)
		case ageSec >= int64(s.Cfg.SignalStaleSellOrderSec):
			stale = true
			reason = fmt.Sprintf("unfilled cash-parking BUY order %s aged %ds >= %ds", ord.orderID, ageSec, s.Cfg.SignalStaleSellOrderSec)
		}
	} else {
		switch {
		case sess.EODFlattenWindow || sess.SessionPhase == PhaseEvening || sess.SessionPhase == PhaseClosingAuction:
			stale = true
			reason = fmt.Sprintf("active BUY order %s not allowed during EOD/evening (%s), cancel immediately", ord.orderID, sess.SessionPhase)
		case dailyLossHalted:
			stale = true
			reason = fmt.Sprintf("active BUY order %s must be cancelled: daily loss circuit-breaker active", ord.orderID)
		case ageSec >= int64(s.Cfg.SignalStaleOrderSec):
			stale = true
			reason = fmt.Sprintf("unfilled BUY order %s aged %ds >= %ds", ord.orderID, ageSec, s.Cfg.SignalStaleOrderSec)
		case ob.Valid && ord.price > 0 && s.Cfg.SignalStaleBuyDriftBps > 0:
			driftBps := ((ob.BestAsk - ord.price) / ob.BestAsk) * 10_000.0
			if driftBps > s.Cfg.SignalStaleBuyDriftBps {
				stale = true
				reason = fmt.Sprintf("BUY order %s drifted %.1fbps below best_ask %.4f (limit %.4f)", ord.orderID, driftBps, ob.BestAsk, ord.price)
			}
		}
	}
	if !stale {
		return Signal{}, false
	}

	return Signal{
		Type:                SignalStaleOrder,
		Direction:           "cancel",
		Urgency:             "high",
		UID:                 ord.uid,
		Ticker:              inst.Ticker,
		Lot:                 inst.Lot,
		Price:               sanitizeFloat(ord.price),
		SuggestedLimitPrice: sanitizeFloat(ord.price),
		SuggestedLots:       ord.remLots,
		OrderID:             ord.orderID,
		OrderAgeSec:         ageSec,
		SpreadBps:           sanitizeFloat(math.Round(ob.SpreadBps*100) / 100),
		Imbalance:           sanitizeFloat(math.Round(ob.Imbalance*1000) / 1000),
		VWAPSession:         sanitizeFloat(ind5.VWAPSession),
		RSI14:               sanitizeFloat(ind5.RSI14),
		Reason:              reason,
	}, true
}

func (s *Scanner) isTradableWhitelisted(inst instruments.Instrument) bool {
	if s.Cfg.InWhitelist(inst.UID) {
		return true
	}
	return s.Cfg.InWhitelist(inst.Ticker) && !s.Cache.IsAmbiguousTicker(inst.Ticker)
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (s *Scanner) loadCashParkingQuote(roCtx context.Context) cashParkingQuote {
	if s.Cfg == nil || strings.TrimSpace(s.Cfg.CashParkingUID) == "" {
		return cashParkingQuote{}
	}
	inst, ok := s.Cache.Resolve(strings.TrimSpace(s.Cfg.CashParkingUID))
	if !ok || inst.UID == "" || inst.Lot <= 0 {
		return cashParkingQuote{}
	}
	q := cashParkingQuote{
		Inst: inst,
		Step: instStepRUB(inst),
	}
	statuses, err := FetchTradingStatuses(roCtx, s.CL.MarketData, []instruments.Instrument{inst})
	if err != nil || len(statuses) == 0 {
		return q
	}
	q.Status = statuses[0]
	q.TradableNow = q.Status.TradableNow

	obResp, err := s.CL.MarketData.GetOrderBook(roCtx, &investapi.GetOrderBookRequest{
		InstrumentId: proto.String(inst.UID),
		Depth:        10,
	})
	if err != nil {
		return q
	}
	bids := make([]BookLevel, 0, len(obResp.GetBids()))
	for _, b := range obResp.GetBids() {
		bids = append(bids, BookLevel{
			Price: instPriceRUB(tinvest.QuotationToFloat(b.GetPrice()), inst),
			Lots:  b.GetQuantity(),
		})
	}
	asks := make([]BookLevel, 0, len(obResp.GetAsks()))
	for _, a := range obResp.GetAsks() {
		asks = append(asks, BookLevel{
			Price: instPriceRUB(tinvest.QuotationToFloat(a.GetPrice()), inst),
			Lots:  a.GetQuantity(),
		})
	}
	ob := ComputeOrderBookMetrics(bids, asks)
	q.OrderBook = ob
	q.Valid = ob.Valid
	return q
}

func (s *Scanner) evaluateCashParking(
	sess SessionInfo,
	acc accountState,
	parkQuote cashParkingQuote,
	tradingAllowed bool,
	ordersRem int,
	turnoverRem float64,
) (Signal, bool) {
	if !tradingAllowed || s.Cfg.AllowedTradeAccountID == "" {
		return Signal{}, false
	}
	if !sess.MarketOpen || sess.SessionPhase != PhaseMain {
		return Signal{}, false
	}
	inSweepHours := sess.EntryWindowOpen || sess.EODFlattenWindow ||
		(s.Cfg.SignalMainCloseMin > s.Cfg.SignalEntryStartMin && sess.MinutesToMainClose <= (s.Cfg.SignalMainCloseMin-s.Cfg.SignalEntryStartMin))
	if !inSweepHours {
		return Signal{}, false
	}
	if !parkQuote.TradableNow || !parkQuote.Valid || parkQuote.OrderBook.BestAsk <= 0 || parkQuote.Inst.Lot <= 0 {
		return Signal{}, false
	}
	maxSpread := s.Cfg.CashParkingMaxSpreadBps
	if maxSpread <= 0 {
		maxSpread = 3.0
	}
	if parkQuote.OrderBook.SpreadBps > maxSpread {
		return Signal{}, false
	}
	if acc.activeParkingBuys > 0 || acc.activeParkingSells > 0 || acc.activeBuysCount > 0 {
		return Signal{}, false
	}
	// В EOD-окне ждём полного закрытия всех интрадей-акций, чтобы запарковать весь кэш одним ордером.
	if sess.EODFlattenWindow && len(acc.positions) > 0 {
		return Signal{}, false
	}

	minSweep := s.Cfg.CashParkingMinSweepRUB
	if minSweep <= 0 {
		minSweep = 1000.0
	}
	bufRUB := s.Cfg.CashParkingBufferRUB
	if bufRUB < 0 {
		bufRUB = 0
	}

	reserveRUB := bufRUB
	if sess.EntryWindowOpen && !acc.dailyLossHalted && !acc.opsStatsUnavailable {
		targetShare := s.Cfg.SignalTargetPositionShare
		if targetShare <= 0 {
			targetShare = 0.24
		}
		slotRUB := targetShare * acc.totalRUB
		if slotRUB <= 0 {
			slotRUB = 12_000.0
		}
		intradayTrigger := math.Max(1.12*slotRUB, bufRUB+minSweep)
		if acc.freeRUB < intradayTrigger {
			// Внутри окна входов (10:00-18:00 МСК) <=1 освободившегося слота оставляем в RUB без лишнего туда-обратно в TMON@.
			return Signal{}, false
		}
		if acc.equityTradesToday > 0 {
			reserveRUB = math.Max(1.03*slotRUB, bufRUB)
		}
	}

	availToPark := acc.freeRUB - reserveRUB
	if availToPark < minSweep {
		return Signal{}, false
	}

	askPrice := QuantizePriceCeil(parkQuote.OrderBook.BestAsk, parkQuote.Step)
	parkFeeRate := math.Max(0, s.Cfg.CashParkingFeeBps) / 10_000.0
	lotCostWithFee := float64(parkQuote.Inst.Lot) * askPrice * (1.0 + parkFeeRate)
	if lotCostWithFee <= 0 {
		return Signal{}, false
	}
	parkLots := int64(math.Floor(availToPark / lotCostWithFee))
	if parkLots < 1 {
		return Signal{}, false
	}
	parkNotional := float64(parkLots) * float64(parkQuote.Inst.Lot) * askPrice
	if parkNotional < minSweep {
		return Signal{}, false
	}

	askDepthRUB := parkQuote.OrderBook.AskNotionalPerShareTop5 * float64(parkQuote.Inst.Lot)
	if askDepthRUB <= 0 {
		askDepthRUB = float64(parkQuote.OrderBook.AskVolTop5) * float64(parkQuote.Inst.Lot) * parkQuote.OrderBook.BestAsk
	}
	if askDepthRUB < 2.0*parkNotional {
		return Signal{}, false
	}
	if ordersRem <= 2*len(acc.positions)+3 {
		return Signal{}, false
	}
	if turnoverRem < parkNotional+1.5*acc.openPositionsVal {
		return Signal{}, false
	}

	return Signal{
		Type:                SignalCashPark,
		Direction:           "buy",
		Urgency:             "normal",
		UID:                 parkQuote.Inst.UID,
		Ticker:              parkQuote.Inst.Ticker,
		Lot:                 parkQuote.Inst.Lot,
		Price:               sanitizeFloat(askPrice),
		SuggestedLimitPrice: sanitizeFloat(askPrice),
		SuggestedLots:       parkLots,
		SpreadBps:           sanitizeFloat(math.Round(parkQuote.OrderBook.SpreadBps*100) / 100),
		Imbalance:           sanitizeFloat(math.Round(parkQuote.OrderBook.Imbalance*1000) / 1000),
		RequiredCashRUB:     sanitizeFloat(math.Round(parkNotional*(1.0+parkFeeRate)*100) / 100),
		Reason: fmt.Sprintf(
			"park idle cash %.0f RUB into %s (%d lots @ %.2f, spread %.2fbps, keeping %.0f RUB free)",
			parkNotional, parkQuote.Inst.Ticker, parkLots, askPrice, parkQuote.OrderBook.SpreadBps, acc.freeRUB-parkNotional*(1.0+parkFeeRate),
		),
	}, true
}

func signalPriority(sigType string) int {
	switch sigType {
	case SignalStopLoss:
		return 0
	case SignalTimeStopEOD:
		return 1
	case SignalTakeProfit:
		return 2
	case SignalStaleOrder:
		return 3
	case SignalTimeStop:
		return 4
	case SignalBuyCandidate:
		return 5
	case SignalCashPark:
		return 6
	default:
		return 9
	}
}

func sortSignals(sigs []Signal) {
	sort.Slice(sigs, func(i, j int) bool {
		pi, pj := signalPriority(sigs[i].Type), signalPriority(sigs[j].Type)
		if pi != pj {
			return pi < pj
		}
		if sigs[i].Type == SignalBuyCandidate {
			if sigs[i].VolumeRatio != sigs[j].VolumeRatio {
				return sigs[i].VolumeRatio > sigs[j].VolumeRatio
			}
			if sigs[i].Imbalance != sigs[j].Imbalance {
				return sigs[i].Imbalance > sigs[j].Imbalance
			}
		}
		if sigs[i].Ticker != sigs[j].Ticker {
			return sigs[i].Ticker < sigs[j].Ticker
		}
		return sigs[i].UID < sigs[j].UID
	})
}
