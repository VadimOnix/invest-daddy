package dividend

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/instruments"
)

// LiveSharePosition описывает текущую открытую спотовую акцию на счёте C4 Post.
type LiveSharePosition struct {
	UID            string      `json:"uid"`
	Ticker         string      `json:"ticker"`
	Issuer         string      `json:"issuer"`
	Lot            int32       `json:"lot"`
	AvailableLots  int64       `json:"available_lots"`
	Quantity       float64     `json:"quantity"`
	AvgPrice       float64     `json:"avg_price,omitempty"`
	CurrentPrice   float64     `json:"current_price"`
	ValueRUB       float64     `json:"value_rub"`
	EventID        string      `json:"event_id,omitempty"`
	RecordDate     string      `json:"record_date,omitempty"`
	ExDate         string      `json:"ex_date,omitempty"`
	EventStatus    EventStatus `json:"event_status,omitempty"`
	BrokerMismatch string      `json:"broker_mismatch,omitempty"`
}

// LiveFuturePosition описывает текущую позицию по фьючерсу FORTS (MXI).
type LiveFuturePosition struct {
	UID            string  `json:"uid"`
	Ticker         string  `json:"ticker"`
	ExpirationDate string  `json:"expiration_date,omitempty"`
	SignedLots     int64   `json:"signed_lots"`
	CurrentPrice   float64 `json:"current_price"`
	PointValueRUB  float64 `json:"point_value_rub"`
	NotionalRUB    float64 `json:"notional_rub"`
	NeedsRoll      bool    `json:"needs_roll"`
}

// LiveOrder описывает активную лимитную заявку на счёте C4 Post.
type LiveOrder struct {
	OrderID       string  `json:"order_id"`
	InstrumentUID string  `json:"instrument_uid"`
	Ticker        string  `json:"ticker,omitempty"`
	Direction     string  `json:"direction"`
	Status        string  `json:"status"`
	LotsRemaining int64   `json:"lots_remaining"`
	InitialPrice  float64 `json:"initial_price"`
}

// LiveFrontMXI описывает текущий рабочий квартальный контракт MXI для хеджа.
type LiveFrontMXI struct {
	UID                 string  `json:"uid"`
	Ticker              string  `json:"ticker"`
	ExpirationDate      string  `json:"expiration_date"`
	LastPrice           float64 `json:"last_price"`
	PointValueRUB       float64 `json:"point_value_rub"`
	ContractNotionalRUB float64 `json:"contract_notional_rub"`
	InitialMarginSell   float64 `json:"initial_margin_sell_rub"`
	NeedsRoll           bool    `json:"needs_roll"`
}

// LiveAction — конкретное структурированное действие для бота C4 Post.
type LiveAction struct {
	Type                    string   `json:"type"` // DIV_ROLL_HEDGE | DIV_EXIT_PAIR | DIV_HEDGE_REPAIR | DIV_ENTRY_PAIR | DIV_CASH_PARK | DIV_ACTIVE_ORDER
	Urgency                 string   `json:"urgency"` // high | normal
	Ticker                  string   `json:"ticker,omitempty"`
	InstrumentUID           string   `json:"instrument_uid,omitempty"`
	EventID                 string   `json:"event_id,omitempty"`
	ShareLots               int64    `json:"share_lots,omitempty"`
	SharePrice              float64  `json:"share_price,omitempty"`
	FutureUID               string   `json:"future_uid,omitempty"`
	FutureTicker            string   `json:"future_ticker,omitempty"`
	FutureDirection         string   `json:"future_direction,omitempty"` // buy (reduce-only) | sell (hedge)
	FutureContracts         int64    `json:"future_contracts,omitempty"`
	FuturePrice             float64  `json:"future_price,omitempty"`
	RollToFutureUID         string   `json:"roll_to_future_uid,omitempty"`
	RollToFutureTicker      string   `json:"roll_to_future_ticker,omitempty"`
	RollToFuturePrice       float64  `json:"roll_to_future_price,omitempty"`
	ParkingUID              string   `json:"parking_uid,omitempty"`
	ParkingTicker           string   `json:"parking_ticker,omitempty"`
	UnparkLots              int64    `json:"unpark_lots,omitempty"`
	ParkLots                int64    `json:"park_lots,omitempty"`
	ParkingPrice            float64  `json:"parking_price,omitempty"`
	RequiredFreeRUBAfter    float64  `json:"required_free_rub_after,omitempty"`
	ExecutionOrder          []string `json:"execution_order,omitempty"`
	Reason                  string   `json:"reason"`
}

// LiveCheckInput агрегирует текущее состояние счёта, рынка и журнала для чистой оценки.
type LiveCheckInput struct {
	Now                     time.Time
	MSKHour                 int
	MSKMinute               int
	MarketOpen              bool
	SessionPhase            string
	EntryWindowOpen         bool
	TradingAllowed          bool
	TradingBlockedReason    string
	AllowHedgedFutures      bool
	AccountID               string
	TotalRUB                float64
	FreeRUB                 float64
	ParkedUID               string
	ParkedTicker            string
	ParkedLot               int32
	ParkedAvailableLots     int64
	ParkedPrice             float64
	ParkedValueRUB          float64
	ParkingBufferRUB        float64
	ParkingMinSweepRUB      float64
	ParkingFeeBps           float64
	OrdersRemainingToday    int
	TurnoverRemainingToday  float64
	SharePositions          []LiveSharePosition
	FuturePositions         []LiveFuturePosition
	OpenOrders              []LiveOrder
	FrontMXI                *instruments.Instrument
	FrontMXIPrice           float64
	FrontMXISellGO          float64
	Events                  []Event
	Quotes                  map[string]MarketQuote
	EvalOpts                EvalOptions
}

// LiveCheckResult — компактный JSON-ответ GET /dividend/check для zero-token пречека и бота.
type LiveCheckResult struct {
	OK                       bool                 `json:"ok"`
	Strategy                 string               `json:"strategy"`
	AccountID                string               `json:"account_id"`
	Timestamp                string               `json:"timestamp"`
	MSKTime                  string               `json:"msk_time"`
	MarketOpen               bool                 `json:"market_open"`
	SessionPhase             string               `json:"session_phase"`
	EntryWindowOpen          bool                 `json:"entry_window_open"`
	TradingAllowed           bool                 `json:"trading_allowed"`
	TradingBlockedReason     string               `json:"trading_blocked_reason,omitempty"`
	AllowHedgedFutures       bool                 `json:"allow_hedged_futures"`
	Actionable               bool                 `json:"actionable"`
	Reasons                  []string             `json:"reasons"`
	TotalRUB                 float64              `json:"total_rub"`
	FreeRUB                  float64              `json:"free_rub"`
	ParkedUID                string               `json:"parked_uid,omitempty"`
	ParkedTicker             string               `json:"parked_ticker,omitempty"`
	ParkedLots               int64                `json:"parked_lots"`
	ParkedValueRUB           float64              `json:"parked_value_rub"`
	SpotSharesValueRUB       float64              `json:"spot_shares_value_rub"`
	FutureShortNotionalRUB   float64              `json:"future_short_notional_rub"`
	RequiredMarginReserveRUB float64              `json:"required_margin_reserve_rub"`
	OpenShareSlots           int                  `json:"open_share_slots"`
	MaxSlots                 int                  `json:"max_slots"`
	OpenFutures              int                  `json:"open_futures"`
	OpenOrders               int                  `json:"open_orders"`
	OrdersRemainingToday     int                  `json:"orders_remaining_today"`
	TurnoverRemainingToday   float64              `json:"turnover_remaining_today_rub"`
	JournalEventsCount       int                  `json:"journal_events_count"`
	FrontMXI                 *LiveFrontMXI        `json:"front_mxi,omitempty"`
	Shares                   []LiveSharePosition  `json:"shares"`
	Futures                  []LiveFuturePosition `json:"futures"`
	ActiveOrders             []LiveOrder          `json:"active_orders"`
	Actions                  []LiveAction         `json:"actions"`
	Evaluation               EvaluationResult     `json:"evaluation"`
}

// EvaluateLivePortfolio выполняет детерминированную оценку текущего реального портфеля C4 Post
// без сетевых вызовов и побочных эффектов.
//
// Приоритеты:
//  1. DIV_ROLL_HEDGE — ролл открытого короткого MXI за <= RollDays до экспирации (сначала buy old, потом sell new).
//  2. DIV_EXIT_PAIR — закрытие пары при отмене ГОСА / BrokerMismatch (немедленно) или на ExDate (с 17:00 МСК в день ExDate, либо немедленно если ExDate уже в прошлом).
//  3. DIV_HEDGE_REPAIR — выравнивание непокрытого/избыточного шорта MXI относительно открытых спотовых акций.
//  4. DIV_ACTIVE_ORDER — наличие незакрытой биржевой заявки (требует контроля исполнения/перестановки).
//  5. DIV_ENTRY_PAIR — вход в новую пару C4 Post в окне основной сессии (10:00–18:00 МСК) с расчётом разпарковки SBFR и сохранением 30% ГО + 5% RUB подушки.
//  6. DIV_CASH_PARK — парковка избыточных свободных рублей сверх (резерв FORTS + буфер) в SBFR.
func EvaluateLivePortfolio(in LiveCheckInput, mskTimeStr string) LiveCheckResult {
	opts := in.EvalOpts
	if opts.MaxSlots <= 0 {
		opts = DefaultEvalOptions()
	}
	if opts.MarginReserve <= 0 {
		opts.MarginReserve = 0.30
	}
	if opts.CashCushion < 0 {
		opts.CashCushion = 0
	}
	if opts.MaxHedgeRatio <= 0 {
		opts.MaxHedgeRatio = 1.10
	}

	var spotVal, shortNotional float64
	for _, s := range in.SharePositions {
		if s.ValueRUB > 0 {
			spotVal += s.ValueRUB
		}
	}
	for _, f := range in.FuturePositions {
		if f.SignedLots < 0 && f.NotionalRUB > 0 {
			shortNotional += f.NotionalRUB
		}
	}

	var reqMarginReserve float64
	if shortNotional > 0 {
		reqMarginReserve = shortNotional*opts.MarginReserve + in.TotalRUB*opts.CashCushion
	}

	slotBudget := 0.0
	if in.TotalRUB > 0 && opts.MaxSlots > 0 {
		slotBudget = in.TotalRUB / float64(opts.MaxSlots)
	}
	eval := EvaluateCandidates(in.Now, in.Events, in.Quotes, in.FrontMXI, in.FrontMXIPrice, in.FrontMXISellGO, slotBudget, opts)

	var frontInfo *LiveFrontMXI
	var frontContractNotional float64
	if in.FrontMXI != nil && in.FrontMXI.UID != "" {
		ptVal := in.FrontMXI.PointValueRUB()
		frontContractNotional = in.FrontMXIPrice * ptVal
		goSell := in.FrontMXISellGO
		if goSell <= 0 {
			goSell = in.FrontMXI.InitialMarginOnSell
		}
		frontInfo = &LiveFrontMXI{
			UID:                 in.FrontMXI.UID,
			Ticker:              in.FrontMXI.Ticker,
			ExpirationDate:      in.FrontMXI.ExpirationDate,
			LastPrice:           in.FrontMXIPrice,
			PointValueRUB:       ptVal,
			ContractNotionalRUB: round2(frontContractNotional),
			InitialMarginSell:   round2(goSell),
			NeedsRoll:           NeedsRoll(in.Now, in.FrontMXI.ExpirationDate, opts.RollDays),
		}
	}

	shares := in.SharePositions
	if shares == nil {
		shares = []LiveSharePosition{}
	}
	futs := in.FuturePositions
	if futs == nil {
		futs = []LiveFuturePosition{}
	}
	orders := in.OpenOrders
	if orders == nil {
		orders = []LiveOrder{}
	}

	res := LiveCheckResult{
		OK:                       true,
		Strategy:                 "C4_POST_DIVIDEND_HEDGE",
		AccountID:                in.AccountID,
		Timestamp:                in.Now.UTC().Format(time.RFC3339),
		MSKTime:                  mskTimeStr,
		MarketOpen:               in.MarketOpen,
		SessionPhase:             in.SessionPhase,
		EntryWindowOpen:          in.EntryWindowOpen,
		TradingAllowed:           in.TradingAllowed,
		TradingBlockedReason:     in.TradingBlockedReason,
		AllowHedgedFutures:       in.AllowHedgedFutures,
		Reasons:                  []string{},
		TotalRUB:                 round2(in.TotalRUB),
		FreeRUB:                  round2(in.FreeRUB),
		ParkedUID:                in.ParkedUID,
		ParkedTicker:             in.ParkedTicker,
		ParkedLots:               in.ParkedAvailableLots,
		ParkedValueRUB:           round2(in.ParkedValueRUB),
		SpotSharesValueRUB:       round2(spotVal),
		FutureShortNotionalRUB:   round2(shortNotional),
		RequiredMarginReserveRUB: round2(reqMarginReserve),
		OpenShareSlots:           len(shares),
		MaxSlots:                 opts.MaxSlots,
		OpenFutures:              len(futs),
		OpenOrders:               len(orders),
		OrdersRemainingToday:     in.OrdersRemainingToday,
		TurnoverRemainingToday:   round2(in.TurnoverRemainingToday),
		JournalEventsCount:       len(in.Events),
		FrontMXI:                 frontInfo,
		Shares:                   shares,
		Futures:                  futs,
		ActiveOrders:             orders,
		Actions:                  []LiveAction{},
		Evaluation:               eval,
	}

	if !in.MarketOpen {
		return res
	}

	// Индексируем события журнала по тикеру/эмитенту (наиболее свежее активное или отменённое).
	asOfDate := in.Now.UTC().Format(time.DateOnly)
	mskMinutes := in.MSKHour*60 + in.MSKMinute
	hasUrgent := false

	// 1. Приоритет №1: Ролл короткого MXI за <= RollDays до экспирации.
	for _, fp := range futs {
		if fp.SignedLots < 0 && fp.NeedsRoll {
			absLots := -fp.SignedLots
			act := LiveAction{
				Type:            "DIV_ROLL_HEDGE",
				Urgency:         "high",
				FutureUID:       fp.UID,
				FutureTicker:    fp.Ticker,
				FutureDirection: "buy",
				FutureContracts: absLots,
				FuturePrice:     fp.CurrentPrice,
				Reason:          fmt.Sprintf("short %s (%d contracts) expires %s (<= %dd): roll into front MXI", fp.Ticker, absLots, fp.ExpirationDate, opts.RollDays),
			}
			if frontInfo != nil && frontInfo.UID != fp.UID {
				act.RollToFutureUID = frontInfo.UID
				act.RollToFutureTicker = frontInfo.Ticker
				act.RollToFuturePrice = frontInfo.LastPrice
				act.ExecutionOrder = []string{
					fmt.Sprintf("1. buy %s (%d contracts, reduce-only) to release hedge & GO", fp.Ticker, absLots),
					fmt.Sprintf("2. sell %s (%d contracts) to restore C4 Post hedge", frontInfo.Ticker, absLots),
				}
			} else {
				act.ExecutionOrder = []string{
					fmt.Sprintf("1. buy %s (%d contracts, reduce-only) — verify next quarterly MXI contract first", fp.Ticker, absLots),
				}
			}
			res.Actions = append(res.Actions, act)
			res.Reasons = append(res.Reasons, "DIV_ROLL_HEDGE:"+fp.Ticker)
			hasUrgent = true
		}
	}

	// 2. Приоритет №2: Выход из пары (отмена ГОСА, BrokerMismatch, либо ExDate C4 Post).
	// В день ExDate выходим в окне ex_close (>= 17:00 МСК), при просроченном ExDate или отмене — немедленно.
	exitingSpotVal := 0.0
	for _, sp := range shares {
		var exitReason string
		urgency := "high"
		switch {
		case sp.EventStatus == StatusCancelled:
			exitReason = fmt.Sprintf("event %s CANCELLED by GOSA — exit immediately", sp.EventID)
		case sp.BrokerMismatch != "":
			exitReason = fmt.Sprintf("event %s broker mismatch (%s) — exit immediately", sp.EventID, sp.BrokerMismatch)
		case sp.ExDate != "" && asOfDate > sp.ExDate:
			exitReason = fmt.Sprintf("overdue C4 Post exit (ex_date=%s < today=%s) — exit immediately", sp.ExDate, asOfDate)
		case sp.ExDate != "" && asOfDate == sp.ExDate && mskMinutes >= 17*60:
			exitReason = fmt.Sprintf("C4 Post ex_close exit window (ex_date=%s, MSK >= 17:00)", sp.ExDate)
			urgency = "normal"
		}
		if exitReason == "" {
			continue
		}
		exitingSpotVal += sp.ValueRUB
		act := LiveAction{
			Type:          "DIV_EXIT_PAIR",
			Urgency:       urgency,
			Ticker:        sp.Ticker,
			InstrumentUID: sp.UID,
			EventID:       sp.EventID,
			ShareLots:     sp.AvailableLots,
			SharePrice:    sp.CurrentPrice,
			Reason:        exitReason,
		}
		// Если открыт короткий фьючерс — строго сначала сокращаем/закрываем шорт MXI!
		if shortNotional > 0 && len(futs) > 0 {
			remainingSpotAfterExit := math.Max(0, spotVal-exitingSpotVal)
			// Ищем первый открытый шорт.
			for _, fp := range futs {
				if fp.SignedLots >= 0 {
					continue
				}
				absShort := -fp.SignedLots
				contractNotional := fp.CurrentPrice * fp.PointValueRUB
				if contractNotional <= 0 && frontContractNotional > 0 {
					contractNotional = frontContractNotional
				}
				contractsToClose := absShort
				if remainingSpotAfterExit > 0 && contractNotional > 0 {
					targetRemaining := int64(math.Floor(remainingSpotAfterExit / contractNotional))
					if targetRemaining < absShort {
						contractsToClose = absShort - targetRemaining
					} else {
						contractsToClose = 0
					}
				}
				if contractsToClose > 0 {
					act.FutureUID = fp.UID
					act.FutureTicker = fp.Ticker
					act.FutureDirection = "buy"
					act.FutureContracts = contractsToClose
					act.FuturePrice = fp.CurrentPrice
					act.ExecutionOrder = []string{
						fmt.Sprintf("1. buy %s (%d contracts, reduce-only) FIRST (risk.Engine blocks spot sell while short exceeds hedge)", fp.Ticker, contractsToClose),
						fmt.Sprintf("2. sell %s (%d lots)", sp.Ticker, sp.AvailableLots),
					}
				}
				break
			}
		}
		if len(act.ExecutionOrder) == 0 {
			act.ExecutionOrder = []string{fmt.Sprintf("1. sell %s (%d lots)", sp.Ticker, sp.AvailableLots)}
		}
		res.Actions = append(res.Actions, act)
		res.Reasons = append(res.Reasons, "DIV_EXIT_PAIR:"+sp.Ticker)
		hasUrgent = true
	}

	// 3. Приоритет №3: Проверка дисбаланса хеджа (непокрытый шорт или незахеджированный спот >= 1 контракта MXI).
	if !hasUrgent {
		// 3a. Непокрытый избыток шорта (например, спот уже продан или упал ниже short/maxRatio).
		if shortNotional > spotVal*opts.MaxHedgeRatio+1e-6 && len(futs) > 0 {
			for _, fp := range futs {
				if fp.SignedLots >= 0 {
					continue
				}
				contractNotional := fp.CurrentPrice * fp.PointValueRUB
				if contractNotional <= 0 {
					continue
				}
				excessRUB := shortNotional - spotVal
				closeN := int64(math.Ceil(excessRUB / contractNotional))
				if closeN > -fp.SignedLots {
					closeN = -fp.SignedLots
				}
				if closeN > 0 {
					res.Actions = append(res.Actions, LiveAction{
						Type:            "DIV_HEDGE_REPAIR",
						Urgency:         "high",
						FutureUID:       fp.UID,
						FutureTicker:    fp.Ticker,
						FutureDirection: "buy",
						FutureContracts: closeN,
						FuturePrice:     fp.CurrentPrice,
						ExecutionOrder: []string{
							fmt.Sprintf("1. buy %s (%d contracts, reduce-only) to remove excess short over spot", fp.Ticker, closeN),
						},
						Reason: fmt.Sprintf("short notional %.0f RUB exceeds spot %.0f * %.2f", shortNotional, spotVal, opts.MaxHedgeRatio),
					})
					res.Reasons = append(res.Reasons, "DIV_HEDGE_REPAIR:REDUCE_SHORT")
					hasUrgent = true
				}
				break
			}
		} else if spotVal > 0 && frontContractNotional > 0 && in.AllowHedgedFutures && in.TradingAllowed {
			// 3b. Недохеджированный спот (например, спот купили, а шорт MXI не успели выставить):
			// если нехватка хеджа >= 1 целого контракта MXI и спот не превышает maxRatio после добора.
			missingRUB := spotVal - shortNotional
			if missingRUB >= frontContractNotional {
				addN := int64(math.Floor(missingRUB / frontContractNotional))
				if addN > 0 && shortNotional+float64(addN)*frontContractNotional <= spotVal*opts.MaxHedgeRatio+1e-6 {
					perContractRes := math.Max(frontInfo.InitialMarginSell, frontContractNotional*opts.MarginReserve)
					needFree := reqMarginReserve + float64(addN)*perContractRes + float64(addN)*frontContractNotional*opts.FutSideCost
					if shortNotional == 0 {
						needFree += in.TotalRUB * opts.CashCushion
					}
					unparkLots := calcUnparkLots(needFree-in.FreeRUB, in.ParkedPrice, in.ParkedLot, in.ParkingFeeBps, in.ParkedAvailableLots)
					orderSteps := []string{}
					if unparkLots > 0 {
						orderSteps = append(orderSteps, fmt.Sprintf("1. sell %s (%d lots) to restore free RUB margin reserve", in.ParkedTicker, unparkLots))
						orderSteps = append(orderSteps, fmt.Sprintf("2. sell %s (%d contracts) to complete C4 Post hedge", frontInfo.Ticker, addN))
					} else {
						orderSteps = append(orderSteps, fmt.Sprintf("1. sell %s (%d contracts) to complete C4 Post hedge", frontInfo.Ticker, addN))
					}
					res.Actions = append(res.Actions, LiveAction{
						Type:                 "DIV_HEDGE_REPAIR",
						Urgency:              "high",
						FutureUID:            frontInfo.UID,
						FutureTicker:         frontInfo.Ticker,
						FutureDirection:      "sell",
						FutureContracts:      addN,
						FuturePrice:          frontInfo.LastPrice,
						ParkingUID:           in.ParkedUID,
						ParkingTicker:        in.ParkedTicker,
						UnparkLots:           unparkLots,
						ParkingPrice:         in.ParkedPrice,
						RequiredFreeRUBAfter: round2(needFree),
						ExecutionOrder:       orderSteps,
						Reason:               fmt.Sprintf("open spot shares %.0f RUB under-hedged by %.0f RUB (add %d %s)", spotVal, missingRUB, addN, frontInfo.Ticker),
					})
					res.Reasons = append(res.Reasons, "DIV_HEDGE_REPAIR:ADD_SHORT")
					hasUrgent = true
				}
			}
		}
	}

	// 4. Приоритет №4: Активные незакрытые заявки требуют проверки статуса / перестановки.
	if len(orders) > 0 {
		for _, o := range orders {
			res.Actions = append(res.Actions, LiveAction{
				Type:          "DIV_ACTIVE_ORDER",
				Urgency:       "normal",
				Ticker:        o.Ticker,
				InstrumentUID: o.InstrumentUID,
				Reason:        fmt.Sprintf("active order %s (%s %d lots @ %.4f, status=%s)", o.OrderID, o.Direction, o.LotsRemaining, o.InitialPrice, o.Status),
			})
		}
		res.Reasons = append(res.Reasons, fmt.Sprintf("DIV_ACTIVE_ORDER:%d", len(orders)))
	}

	// 5. Приоритет №5: Новые входы C4 Post (только основная сессия 10:00-18:00 МСК, нет срочных действий/ордеров).
	hasEntry := false
	if !hasUrgent && len(orders) == 0 && in.EntryWindowOpen && in.TradingAllowed && in.AllowHedgedFutures && frontInfo != nil && frontContractNotional > 0 {
		heldIssuers := make(map[string]bool, len(shares))
		for _, sp := range shares {
			heldIssuers[CanonicalIssuer(sp.Ticker)] = true
		}
		freeSlots := opts.MaxSlots - len(shares)
		if freeSlots > 0 && in.OrdersRemainingToday >= 3 {
			// Работаем от свободной ликвидности (FreeRUB + доступный к разпарковке SBFR).
			availCash := in.FreeRUB
			if in.ParkedAvailableLots > 0 && in.ParkedPrice > 0 && in.ParkedLot > 0 {
				availCash += float64(in.ParkedAvailableLots) * float64(in.ParkedLot) * in.ParkedPrice * (1 - in.ParkingFeeBps/10_000.0)
			}
			// Наличность, уже зарезервированная под существующие шорты + подушка портфеля.
			existingMargin := shortNotional * opts.MarginReserve
			cushionRUB := in.TotalRUB * opts.CashCushion

			for _, cand := range eval.Candidates {
				if freeSlots <= 0 {
					break
				}
				if heldIssuers[CanonicalIssuer(cand.Event.Ticker)] {
					continue
				}
				if cand.HedgeSizing.FutContracts < 1 || cand.HedgeSizing.StockLots < 1 {
					continue
				}
				// Проверяем, что с учётом подушки портфеля 5% и текущего резерва ГО хватает средств.
				needFreeForPair := cand.HedgeSizing.StockNotional*(1+opts.StockSideCost) +
					existingMargin + cand.HedgeSizing.GOReserveRUB + cushionRUB +
					cand.HedgeSizing.FutNotional*opts.FutSideCost
				if needFreeForPair > availCash+1e-6 {
					continue
				}
				unparkLots := calcUnparkLots(needFreeForPair-in.FreeRUB, in.ParkedPrice, in.ParkedLot, in.ParkingFeeBps, in.ParkedAvailableLots)
				// Убеждаемся, что после разпарковки действительно хватит FreeRUB.
				estFreeAfterUnpark := in.FreeRUB + float64(unparkLots)*float64(maxInt32(in.ParkedLot, 1))*in.ParkedPrice*(1-in.ParkingFeeBps/10_000.0)
				if estFreeAfterUnpark+1e-6 < needFreeForPair {
					continue
				}
				steps := []string{}
				stepNum := 1
				if unparkLots > 0 {
					steps = append(steps, fmt.Sprintf("%d. sell %s (%d lots @ best_bid) to free RUB for spot + 30%% GO + 5%% cushion", stepNum, in.ParkedTicker, unparkLots))
					stepNum++
				}
				steps = append(steps, fmt.Sprintf("%d. buy %s (%d lots, ~%.0f RUB @ best_ask/limit)", stepNum, cand.Event.Ticker, cand.HedgeSizing.StockLots, cand.HedgeSizing.StockNotional))
				stepNum++
				steps = append(steps, fmt.Sprintf("%d. sell %s (%d contracts @ best_bid in points, ~%.0f RUB notional) IMMEDIATELY after spot fill", stepNum, frontInfo.Ticker, cand.HedgeSizing.FutContracts, cand.HedgeSizing.FutNotional))

				res.Actions = append(res.Actions, LiveAction{
					Type:                 "DIV_ENTRY_PAIR",
					Urgency:              "normal",
					Ticker:               cand.Event.Ticker,
					InstrumentUID:        cand.Event.UID,
					EventID:              cand.Event.ID,
					ShareLots:            cand.HedgeSizing.StockLots,
					SharePrice:           cand.ExecPrice,
					FutureUID:            frontInfo.UID,
					FutureTicker:         frontInfo.Ticker,
					FutureDirection:      "sell",
					FutureContracts:      cand.HedgeSizing.FutContracts,
					FuturePrice:          frontInfo.LastPrice,
					ParkingUID:           in.ParkedUID,
					ParkingTicker:        in.ParkedTicker,
					UnparkLots:           unparkLots,
					ParkingPrice:         in.ParkedPrice,
					RequiredFreeRUBAfter: round2(existingMargin + cand.HedgeSizing.GOReserveRUB + cushionRUB),
					ExecutionOrder:       steps,
					Reason:               fmt.Sprintf("C4 Post entry: %s div=%.2f RUB (yield=%.2f%%, ADV20=%.0fM, ex=%s), %d lots + short %d %s", cand.Event.Ticker, cand.Event.DividendRUB, cand.Yield*100, cand.ADV20RUB/1e6, cand.Event.ExDate, cand.HedgeSizing.StockLots, cand.HedgeSizing.FutContracts, frontInfo.Ticker),
				})
				res.Reasons = append(res.Reasons, "DIV_ENTRY_PAIR:"+cand.Event.Ticker)
				heldIssuers[CanonicalIssuer(cand.Event.Ticker)] = true
				freeSlots--
				hasEntry = true
				// За один тик предлагаем максимум 1 новую пару, чтобы после исполнения пересчитать реальный портфель и ГО.
				break
			}
		}
	}

	// 6. Приоритет №6: Автопарковка избыточного свободного кэша в SBFR (никогда не трогая резерв FORTS!).
	if !hasUrgent && !hasEntry && len(orders) == 0 && in.TradingAllowed && in.SessionPhase == "main" &&
		in.ParkedUID != "" && in.ParkedPrice > 0 && in.ParkedLot > 0 && in.OrdersRemainingToday >= 1 {
		minFreeToKeep := reqMarginReserve + in.ParkingBufferRUB
		surplus := in.FreeRUB - minFreeToKeep
		if surplus >= in.ParkingMinSweepRUB && surplus > 0 {
			unitCost := float64(in.ParkedLot) * in.ParkedPrice * (1 + in.ParkingFeeBps/10_000.0)
			if unitCost > 0 {
				parkLots := int64(math.Floor(surplus / unitCost))
				if parkLots > 0 {
					res.Actions = append(res.Actions, LiveAction{
						Type:                 "DIV_CASH_PARK",
						Urgency:              "normal",
						ParkingUID:           in.ParkedUID,
						ParkingTicker:        in.ParkedTicker,
						ParkLots:             parkLots,
						ParkingPrice:         in.ParkedPrice,
						RequiredFreeRUBAfter: round2(minFreeToKeep),
						ExecutionOrder: []string{
							fmt.Sprintf("1. buy %s (%d lots @ best_ask, keeping >= %.0f RUB free for FORTS reserve + buffer)", in.ParkedTicker, parkLots, minFreeToKeep),
						},
						Reason: fmt.Sprintf("idle free RUB %.0f exceeds required reserve+buffer %.0f by %.0f RUB (>= %.0f)", in.FreeRUB, minFreeToKeep, surplus, in.ParkingMinSweepRUB),
					})
					res.Reasons = append(res.Reasons, "DIV_CASH_PARK:"+in.ParkedTicker)
				}
			}
		}
	}

	if len(res.Actions) > 0 {
		res.Actionable = true
	}
	sort.Strings(res.Reasons)
	return res
}

func calcUnparkLots(shortfallRUB, parkedPrice float64, parkedLot int32, feeBps float64, maxAvailLots int64) int64 {
	if shortfallRUB <= 0 || parkedPrice <= 0 || parkedLot <= 0 || maxAvailLots <= 0 {
		return 0
	}
	netPerLot := float64(parkedLot) * parkedPrice * (1 - feeBps/10_000.0)
	if netPerLot <= 0 {
		return 0
	}
	// +0.5% запас на шаг стакана/спред при продаже SBFR, чтобы не не хватило 50 ₽ на комиссию.
	lots := int64(math.Ceil((shortfallRUB * 1.005) / netPerLot))
	if lots > maxAvailLots {
		lots = maxAvailLots
	}
	return lots
}

func maxInt32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
