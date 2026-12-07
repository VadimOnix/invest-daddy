package dfa

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

var (
	mskOnce sync.Once
	mskLoc  *time.Location
)

func moscowLocation() *time.Location {
	mskOnce.Do(func() {
		loc, err := time.LoadLocation("Europe/Moscow")
		if err != nil {
			loc = time.FixedZone("MSK", 3*3600)
		}
		mskLoc = loc
	})
	return mskLoc
}

const (
	SignalDFASnipeBuy      = "DFA_SNIPE_BUY"
	SignalDFAPassiveBuy    = "DFA_PASSIVE_BUY"
	SignalDFAStaleOrder    = "DFA_STALE_ORDER"
	SignalDFADistressAlert = "DFA_DISTRESS_ALERT"

	// Окно активной работы со стаканом ЦФА по МСК (Пн-Пт 10:00..20:20 МСК):
	// после 20:20 МСК неисполненные пассивные BUY снимаются, чтобы никогда не попасть
	// на ночную/утреннюю купонную отсечку по вчерашней «грязной» цене.
	dfaEntryStartMinMSK  = 10 * 60
	dfaEntryEndMinMSK    = 20 * 60
	dfaNightCancelMinMSK = 20*60 + 20
	dfaMaxPassiveAgeSec  = 4 * 3600 // пересмотр пассивной заявки раз в 4 часа
)

// UsageFunc возвращает использованные сегодня заявки и оборот по контуру ЦФА.
type UsageFunc func() (orders int, turnover float64)

// Signal — действие или алерт по смарт-контракту ЦФА на «Цифровом счёте».
type Signal struct {
	Type                string  `json:"type"`
	Direction           string  `json:"direction"` // buy | cancel | hold_alert
	Urgency             string  `json:"urgency"`   // critical | high | normal
	UID                 string  `json:"uid"`
	Ticker              string  `json:"ticker"`
	Name                string  `json:"name"`
	IssuerKey           string  `json:"issuer_key"`
	Tier                string  `json:"tier"`
	Rating              string  `json:"rating"`
	MaturityDate        string  `json:"maturity_date,omitempty"`
	DaysToMaturity      int     `json:"days_to_maturity,omitempty"`
	CouponRatePct       float64 `json:"coupon_rate_pct,omitempty"`
	FairDirtyPriceRUB   float64 `json:"fair_dirty_price_rub,omitempty"`
	BestBid             float64 `json:"best_bid,omitempty"`
	BestAsk             float64 `json:"best_ask,omitempty"`
	SpreadBps           float64 `json:"spread_bps,omitempty"`
	SuggestedLimitPrice float64 `json:"suggested_limit_price,omitempty"`
	SuggestedLots       int64   `json:"suggested_lots,omitempty"`
	ExpectedNetYTMPct   float64 `json:"expected_net_ytm_pct,omitempty"`
	ExpectedEffYTMPct   float64 `json:"expected_effective_ytm_pct,omitempty"`
	RequiredCashRUB     float64 `json:"required_cash_rub,omitempty"`
	OrderID             string  `json:"order_id,omitempty"`
	OrderAgeSec         int64   `json:"order_age_sec,omitempty"`
	Reason              string  `json:"reason"`
}

// HeldDFA — текущая позиция на «Цифровом счёте».
type HeldDFA struct {
	UID            string  `json:"uid"`
	Ticker         string  `json:"ticker"`
	Name           string  `json:"name"`
	IssuerKey      string  `json:"issuer_key"`
	Tier           string  `json:"tier"`
	Rating         string  `json:"rating,omitempty"`
	Lots           int64   `json:"lots"`
	AvgEntryRUB    float64 `json:"avg_entry_rub"`
	CurrentRUB     float64 `json:"current_price_rub"`
	BestBidRUB     float64 `json:"best_bid_rub,omitempty"`
	ValueRUB       float64 `json:"value_rub"`
	Share          float64 `json:"share_of_account"`
	MaturityDate   string  `json:"maturity_date,omitempty"`
	DaysToMaturity int     `json:"days_to_maturity,omitempty"`
}

// CandidateSnapshot — аналитический срез по одному выпуску из DFA_WHITELIST.
type CandidateSnapshot struct {
	UID                string   `json:"uid"`
	Ticker             string   `json:"ticker"`
	Name               string   `json:"name"`
	IssuerKey          string   `json:"issuer_key"`
	Tier               string   `json:"tier"`
	Rating             string   `json:"rating"`
	CouponRatePct      float64  `json:"coupon_rate_pct"`
	PayoutKind         string   `json:"payout_kind"`
	MaturityDate       string   `json:"maturity_date"`
	DaysToMaturity     int      `json:"days_to_maturity"`
	DaysAccrued        int      `json:"days_accrued"`
	AccruedCouponRUB   float64  `json:"accrued_coupon_rub"`
	FairDirtyPriceRUB  float64  `json:"fair_dirty_price_rub"`
	MaxPassiveBuyPrice float64  `json:"max_passive_buy_price"`
	MaxSnipeBuyPrice   float64  `json:"max_snipe_buy_price"`
	BestBid            float64  `json:"best_bid"`
	BidLotsTop5        int64    `json:"bid_lots_top5"`
	BestAsk            float64  `json:"best_ask"`
	AskLotsTop1        int64    `json:"ask_lots_top1"`
	AskLotsTop5        int64    `json:"ask_lots_top5"`
	SpreadBps          float64  `json:"spread_bps"`
	AskNetYTMPct       float64  `json:"ask_net_ytm_pct,omitempty"`
	PassiveBidPrice    float64  `json:"passive_bid_price,omitempty"`
	PassiveNetYTMPct   float64  `json:"passive_net_ytm_pct,omitempty"`
	IssuerRemainingRUB float64  `json:"issuer_remaining_rub"`
	Eligible           bool     `json:"eligible"`
	Notes              []string `json:"notes"`
}

// CheckResponse — компактный ответ GET /dfa/check для zero-token пречека бота dfa-yield-sniper.
type CheckResponse struct {
	OK                        bool     `json:"ok"`
	AccountID                 string   `json:"account_id"`
	Timestamp                 string   `json:"timestamp"`
	MSKTime                   string   `json:"msk_time"`
	ActiveWindow              bool     `json:"active_window"`
	NightCancelWindow         bool     `json:"night_cancel_window"`
	TradingAllowed            bool     `json:"trading_allowed"`
	TradingBlockReason        string   `json:"trading_block_reason,omitempty"`
	TotalRUB                  float64  `json:"total_rub"`
	GrossFreeRUB              float64  `json:"gross_free_rub"`
	ReservedOrdersRUB         float64  `json:"reserved_orders_rub"`
	UnallocatedFreeRUB        float64  `json:"unallocated_free_rub"`
	BBBShare                  float64  `json:"bbb_share"`
	BBBRemainingRUB           float64  `json:"bbb_remaining_rub"`
	HeldCount                 int      `json:"held_count"`
	OpenOrders                int      `json:"open_orders"`
	OrdersRemainingToday      int      `json:"orders_remaining_today"`
	TurnoverRemainingTodayRUB float64  `json:"turnover_remaining_today_rub"`
	UpcomingRedemptions       []string `json:"upcoming_redemptions,omitempty"`
	Actionable                bool     `json:"actionable"`
	Reasons                   []string `json:"reasons"`
	Signals                   []Signal `json:"signals"`
}

// ScanResult — полный результат MCP-тула scan_dfa_signals.
type ScanResult struct {
	CheckResponse
	Held       []HeldDFA           `json:"held_positions"`
	Candidates []CandidateSnapshot `json:"candidates"`
}

// Scanner оценивает «Цифровой счёт» (2303902779) и вторичные стаканы ЦФА из DFA_WHITELIST.
type Scanner struct {
	Cfg   *config.Config
	CL    *tinvest.Clients
	Cache *instruments.Cache
	Usage UsageFunc
}

type openDFAOrder struct {
	OrderID   string
	UID       string
	Direction string
	RemLots   int64
	Price     float64
	OrderDate time.Time
}

func (s *Scanner) ScanAt(ctx context.Context, now time.Time) (ScanResult, error) {
	if now.IsZero() {
		now = time.Now()
	}
	msk := moscowLocation()
	mskNow := now.In(msk)
	wd := mskNow.Weekday()
	isWeekday := wd >= time.Monday && wd <= time.Friday
	minOfDay := mskNow.Hour()*60 + mskNow.Minute()
	activeWin := isWeekday && minOfDay >= dfaEntryStartMinMSK && minOfDay < dfaEntryEndMinMSK
	nightCancelWin := !isWeekday || minOfDay >= dfaNightCancelMinMSK || minOfDay < 9*60

	tradingAllowed, blockReason := s.Cfg.DFATradingAllowed()
	var ordersUsed int
	var turnoverUsed float64
	if s.Usage != nil {
		ordersUsed, turnoverUsed = s.Usage()
	}
	ordersRem := s.Cfg.DFAMaxOrdersPerDay - ordersUsed
	if ordersRem < 0 {
		ordersRem = 0
	}
	turnoverRem := s.Cfg.DFAMaxTurnoverPerDay - turnoverUsed
	if turnoverRem < 0 {
		turnoverRem = 0
	}

	out := ScanResult{
		CheckResponse: CheckResponse{
			OK:                        true,
			AccountID:                 s.Cfg.AllowedDFAAccountID,
			Timestamp:                 now.UTC().Format(time.RFC3339),
			MSKTime:                   mskNow.Format(time.RFC3339),
			ActiveWindow:              activeWin,
			NightCancelWindow:         nightCancelWin,
			TradingAllowed:            tradingAllowed,
			TradingBlockReason:        blockReason,
			OrdersRemainingToday:      ordersRem,
			TurnoverRemainingTodayRUB: round2(turnoverRem),
			Reasons:                   []string{},
			Signals:                   []Signal{},
		},
		Held:       []HeldDFA{},
		Candidates: []CandidateSnapshot{},
	}

	accID := strings.TrimSpace(s.Cfg.AllowedDFAAccountID)
	if accID == "" {
		out.Reasons = []string{"dfa_account_not_configured"}
		return out, nil
	}

	roCtx := tinvest.WithToken(ctx, s.Cfg.ReadToken())
	pf, err := s.CL.Operations.GetPortfolio(roCtx, &investapi.PortfolioRequest{
		AccountId: accID,
		Currency:  investapi.PortfolioRequest_RUB.Enum(),
	})
	if err != nil {
		return ScanResult{}, fmt.Errorf("get DFA portfolio (%s): %w", accID, err)
	}

	ordResp, err := s.CL.Orders.GetOrders(roCtx, &investapi.GetOrdersRequest{AccountId: accID})
	if err != nil {
		return ScanResult{}, fmt.Errorf("get DFA orders (%s): %w", accID, err)
	}

	feeRate := math.Max(0, s.Cfg.DFACommissionBps) / 10_000.0
	issuerExposure := map[string]float64{}
	var bbbExposure float64
	var grossFreeRUB, positionsSum float64

	for _, p := range pf.GetPositions() {
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		if qty <= 0 {
			continue
		}
		tp := strings.ToLower(strings.TrimSpace(p.GetInstrumentType()))
		uid := p.GetInstrumentUid()
		tkr := p.GetTicker()
		if tp == "currency" {
			if strings.EqualFold(p.GetCurrentPrice().GetCurrency(), "rub") ||
				strings.EqualFold(tkr, "RUB000UTSTOM") ||
				strings.EqualFold(p.GetFigi(), "RUB000UTSTOM") ||
				uid == "a92e2e25-a698-45cc-a781-167cf465257c" {
				grossFreeRUB += qty
				positionsSum += qty
			}
			continue
		}
		cur := tinvest.MoneyToFloat(p.GetCurrentPrice())
		avg := tinvest.MoneyToFloat(p.GetAveragePositionPrice())
		val := qty * cur
		positionsSum += val

		sp, hasSpec := Lookup(uid)
		name := sp.Name
		if name == "" {
			name = tkr
		}
		if tkr == "" {
			tkr = sp.Ticker
		}
		issKey := IssuerKeyFor(uid, tkr)
		tier := TierFor(uid)
		issuerExposure[issKey] += val
		if tier == TierBBB {
			bbbExposure += val
		}

		var matDate string
		var daysToMat int
		if hasSpec {
			matDate = sp.MaturityDate
			if v, ok := EvaluateAccrual(sp, now, time.Time{}); ok {
				daysToMat = v.DaysToMaturity
			}
		}
		hItem := HeldDFA{
			UID:            uid,
			Ticker:         tkr,
			Name:           name,
			IssuerKey:      issKey,
			Tier:           tier,
			Rating:         sp.Rating,
			Lots:           int64(math.Round(qty)),
			AvgEntryRUB:    round2(avg),
			CurrentRUB:     round2(cur),
			ValueRUB:       round2(val),
			MaturityDate:   matDate,
			DaysToMaturity: daysToMat,
		}
		out.Held = append(out.Held, hItem)
		if daysToMat > 0 && daysToMat <= 25 {
			out.UpcomingRedemptions = append(out.UpcomingRedemptions,
				fmt.Sprintf("%s (%s): %.0f RUB matures in %dd (%s)", name, tkr, float64(hItem.Lots)*1000, daysToMat, matDate))
		}
	}

	totalRUB := tinvest.MoneyToFloat(pf.GetTotalAmountPortfolio())
	if totalRUB < positionsSum {
		totalRUB = positionsSum
	}
	for i := range out.Held {
		if totalRUB > 0 {
			out.Held[i].Share = round2((out.Held[i].ValueRUB/totalRUB)*10000) / 10000
		}
	}

	openOrders := make([]openDFAOrder, 0)
	activeBuyByUID := map[string]openDFAOrder{}
	var reservedRUB float64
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
		secP := tinvest.MoneyToFloat(o.GetInitialSecurityPrice())
		if secP <= 0 && o.GetLotsRequested() > 0 {
			secP = tinvest.MoneyToFloat(o.GetInitialOrderPrice()) / float64(o.GetLotsRequested())
		}
		var oDate time.Time
		if o.GetOrderDate() != nil {
			oDate = o.GetOrderDate().AsTime()
		}
		ord := openDFAOrder{
			OrderID:   o.GetOrderId(),
			UID:       o.GetInstrumentUid(),
			Direction: dir,
			RemLots:   rem,
			Price:     secP,
			OrderDate: oDate,
		}
		openOrders = append(openOrders, ord)
		if dir == "buy" && secP > 0 {
			exp := float64(rem) * secP
			reservedRUB += exp * (1.0 + feeRate)
			issKey := IssuerKeyFor(ord.UID, "")
			issuerExposure[issKey] += exp
			if TierFor(ord.UID) == TierBBB {
				bbbExposure += exp
			}
			activeBuyByUID[ord.UID] = ord
		}
	}

	unallocFree := grossFreeRUB - reservedRUB
	if unallocFree < 0 {
		unallocFree = 0
	}
	bbbMaxRUB := s.Cfg.DFAMaxBBBShare * totalRUB
	bbbRemRUB := bbbMaxRUB - bbbExposure
	if bbbRemRUB < 0 {
		bbbRemRUB = 0
	}

	out.TotalRUB = round2(totalRUB)
	out.GrossFreeRUB = round2(grossFreeRUB)
	out.ReservedOrdersRUB = round2(reservedRUB)
	out.UnallocatedFreeRUB = round2(unallocFree)
	if totalRUB > 0 {
		out.BBBShare = round2((bbbExposure/totalRUB)*10000) / 10000
	}
	out.BBBRemainingRUB = round2(bbbRemRUB)
	out.HeldCount = len(out.Held)
	out.OpenOrders = len(openOrders)

	allSigs := make([]Signal, 0)

	// В нерабочее время (ночь/выходные): если нет висящих заявок (которые нужно снять перед
	// возможной ночной/утренней купонной отсечкой), сразу завершаем без лишних RPC к стаканам.
	if !activeWin && len(openOrders) == 0 {
		out.Reasons = []string{"outside_dfa_window"}
		return out, nil
	}

	// 1. Проверяем стаканы удерживаемых позиций на кредитный стресс (BestBid < 96% номинала).
	distressPct := s.Cfg.DFADistressBidPct
	if distressPct <= 0 {
		distressPct = 96.0
	}
	for i := range out.Held {
		hPos := &out.Held[i]
		ob, oerr := s.CL.MarketData.GetOrderBook(roCtx, &investapi.GetOrderBookRequest{
			InstrumentId: proto.String(hPos.UID),
			Depth:        5,
		})
		if oerr != nil || ob == nil || len(ob.GetBids()) == 0 {
			continue
		}
		bid := tinvest.QuotationToFloat(ob.GetBids()[0].GetPrice())
		hPos.BestBidRUB = round2(bid)
		nom := 1000.0
		if sp, ok := Lookup(hPos.UID); ok && sp.NominalRUB > 0 {
			nom = sp.NominalRUB
		}
		thresh := nom * (distressPct / 100.0)
		if bid > 0 && bid < thresh {
			allSigs = append(allSigs, Signal{
				Type:      SignalDFADistressAlert,
				Direction: "hold_alert",
				Urgency:   "critical",
				UID:       hPos.UID,
				Ticker:    hPos.Ticker,
				Name:      hPos.Name,
				IssuerKey: hPos.IssuerKey,
				Tier:      hPos.Tier,
				Rating:    hPos.Rating,
				BestBid:   round2(bid),
				Reason:    fmt.Sprintf("CREDIT DISTRESS ALERT: %s best_bid %.2f < %.2f (%.1f%% of nominal)", hPos.Name, bid, thresh, distressPct),
			})
		}
	}

	// 2. Собираем список целевых UID из DFA_WHITELIST (и любых открытых ордеров).
	targetUIDs := make([]string, 0, len(s.Cfg.DFAWhitelist))
	seenUID := map[string]struct{}{}
	for raw := range s.Cfg.DFAWhitelist {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		low := strings.ToLower(u)
		if _, dup := seenUID[low]; !dup {
			seenUID[low] = struct{}{}
			targetUIDs = append(targetUIDs, u)
		}
	}
	for _, ord := range openOrders {
		low := strings.ToLower(ord.UID)
		if _, dup := seenUID[low]; !dup {
			seenUID[low] = struct{}{}
			targetUIDs = append(targetUIDs, ord.UID)
		}
	}
	sort.Strings(targetUIDs)

	statusMap := map[string]bool{}
	if len(targetUIDs) > 0 {
		if stResp, serr := s.CL.MarketData.GetTradingStatuses(roCtx, &investapi.GetTradingStatusesRequest{InstrumentId: targetUIDs}); serr == nil && stResp != nil {
			for _, st := range stResp.GetTradingStatuses() {
				okTrade := st.GetTradingStatus() == investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING &&
					st.GetApiTradeAvailableFlag() && st.GetLimitOrderAvailableFlag()
				statusMap[strings.ToLower(st.GetInstrumentUid())] = okTrade
			}
		}
	}

	type scoredCandidate struct {
		snap      CandidateSnapshot
		spec      Spec
		val       Valuation
		snipeMode bool
		buyPrice  float64
		netYTM    float64
		effYTM    float64
		score     float64 // превышение Net YTM над минимальным порогом корзины
	}
	var ranked []scoredCandidate
	maxPriceByUID := map[string]float64{}
	bestBidByUID := map[string]float64{}

	for _, uid := range targetUIDs {
		sp, hasSpec := Lookup(uid)
		if !hasSpec {
			continue
		}
		resetDate := s.detectRecentExCouponDate(roCtx, uid, sp, now)
		val, okVal := EvaluateAccrual(sp, now, resetDate)
		if !okVal {
			continue
		}
		maxPass := MaxBuyPriceForNetYTM(val, sp.MinTargetNetYTM, s.Cfg.DFACommissionBps, 0.01)
		maxSnipe := MaxBuyPriceForNetYTM(val, sp.SnipeTargetYTM, s.Cfg.DFACommissionBps, 0.01)
		maxPriceByUID[strings.ToLower(uid)] = maxPass

		var bestBid, bestAsk, spreadBps float64
		var bidTop5, askTop1, askTop5 int64
		if ob, oerr := s.CL.MarketData.GetOrderBook(roCtx, &investapi.GetOrderBookRequest{
			InstrumentId: proto.String(uid),
			Depth:        5,
		}); oerr == nil && ob != nil {
			for idx, b := range ob.GetBids() {
				if idx == 0 {
					bestBid = tinvest.QuotationToFloat(b.GetPrice())
				}
				bidTop5 += b.GetQuantity()
			}
			for idx, a := range ob.GetAsks() {
				if idx == 0 {
					bestAsk = tinvest.QuotationToFloat(a.GetPrice())
					askTop1 = a.GetQuantity()
				}
				askTop5 += a.GetQuantity()
			}
			if bestBid > 0 && bestAsk > bestBid {
				spreadBps = (bestAsk - bestBid) / ((bestAsk + bestBid) / 2.0) * 10_000.0
			}
		}
		bestBidByUID[strings.ToLower(uid)] = bestBid

		issRem := s.Cfg.DFAMaxIssuerShare*totalRUB - issuerExposure[sp.IssuerKey]
		if issRem < 0 {
			issRem = 0
		}

		cSnap := CandidateSnapshot{
			UID:                sp.UID,
			Ticker:             sp.Ticker,
			Name:               sp.Name,
			IssuerKey:          sp.IssuerKey,
			Tier:               sp.Tier,
			Rating:             sp.Rating,
			CouponRatePct:      sp.CouponRatePct,
			PayoutKind:         sp.PayoutKind,
			MaturityDate:       sp.MaturityDate,
			DaysToMaturity:     val.DaysToMaturity,
			DaysAccrued:        val.DaysAccrued,
			AccruedCouponRUB:   val.AccruedCouponRUB,
			FairDirtyPriceRUB:  val.FairDirtyPriceRUB,
			MaxPassiveBuyPrice: round2(maxPass),
			MaxSnipeBuyPrice:   round2(maxSnipe),
			BestBid:            round2(bestBid),
			BidLotsTop5:        bidTop5,
			BestAsk:            round2(bestAsk),
			AskLotsTop1:        askTop1,
			AskLotsTop5:        askTop5,
			SpreadBps:          round2(spreadBps),
			IssuerRemainingRUB: round2(issRem),
			Notes:              []string{},
		}
		if bestAsk > 0 {
			cSnap.AskNetYTMPct, _ = NetYTMPct(sp, val, bestAsk, s.Cfg.DFACommissionBps)
		}

		if !s.Cfg.InDFAWhitelist(sp.UID) || !sp.AllowNewPurchase {
			cSnap.Notes = append(cSnap.Notes, "not_open_for_new_purchase")
		}
		if !statusMap[strings.ToLower(sp.UID)] {
			cSnap.Notes = append(cSnap.Notes, "not_normal_trading")
		}
		if val.DaysToMaturity < 14 {
			cSnap.Notes = append(cSnap.Notes, "too_close_to_maturity_for_20bps_fee")
		}
		if _, hasOrd := activeBuyByUID[sp.UID]; hasOrd {
			cSnap.Notes = append(cSnap.Notes, "active_buy_order_already_resting")
		}
		if issRem < 1050 {
			cSnap.Notes = append(cSnap.Notes, "issuer_cap_reached")
		}
		if sp.Tier == TierBBB && bbbRemRUB < 1050 {
			cSnap.Notes = append(cSnap.Notes, "bbb_bucket_cap_reached")
		}
		if bestBid > 0 && bestBid < sp.NominalRUB*(distressPct/100.0) {
			cSnap.Notes = append(cSnap.Notes, "distressed_bid_blocked")
		}

		// Определяем лучшую допустимую цену входа:
		// 1) SNIPE_BUY по BestAsk, если BestAsk <= MaxSnipeBuyPrice;
		// 2) иначе PASSIVE_BUY на min(BestBid + 0.01, MaxPassiveBuyPrice) (но не выше BestAsk).
		var snipe bool
		var chosenPrice float64
		if bestAsk > 0 && askTop1 >= 1 && bestAsk <= maxSnipe {
			snipe = true
			chosenPrice = round2(bestAsk)
		} else {
			candBid := maxPass
			if bestBid > 0 {
				stepUp := round2(bestBid + 0.01)
				if stepUp <= maxPass {
					candBid = stepUp
				} else {
					// Текущий BestBid в стакане перегрет выше нашей справедливой цены MaxPassiveBuyPrice;
					// не гонимся за перегретым стаканом, встаём строго не выше MaxPassiveBuyPrice.
					candBid = round2(maxPass)
				}
			}
			if bestAsk > 0 && candBid >= bestAsk && bestAsk <= maxPass {
				candBid = round2(bestAsk)
				snipe = askTop1 >= 1
			}
			chosenPrice = candBid
		}

		if chosenPrice <= 0 {
			cSnap.Notes = append(cSnap.Notes, "invalid_target_price")
		} else {
			pSimple, pEff := NetYTMPct(sp, val, chosenPrice, s.Cfg.DFACommissionBps)
			cSnap.PassiveBidPrice = chosenPrice
			cSnap.PassiveNetYTMPct = pSimple
			if len(cSnap.Notes) == 0 && activeWin && tradingAllowed {
				cSnap.Eligible = true
				bonus := 0.0
				if snipe {
					bonus = 5.0 // немедленный снайп дисконтного Ask всегда приоритетнее пассивной очереди
				}
				ranked = append(ranked, scoredCandidate{
					snap:      cSnap,
					spec:      sp,
					val:       val,
					snipeMode: snipe,
					buyPrice:  chosenPrice,
					netYTM:    pSimple,
					effYTM:    pEff,
					score:     (pSimple - sp.MinTargetNetYTM) + bonus,
				})
			}
		}
		out.Candidates = append(out.Candidates, cSnap)
	}

	// 3. Проверка активных заявок ЦФА (снятие на ночь >= 20:20 МСК перед отсечками купонов,
	// снятие перегретых выше MaxPassiveBuyPrice заявок или устаревших > 4ч / перебитых в стакане).
	for _, ord := range openOrders {
		var ageSec int64
		if !ord.OrderDate.IsZero() && now.After(ord.OrderDate) {
			ageSec = int64(now.Sub(ord.OrderDate).Seconds())
		}
		lowUID := strings.ToLower(ord.UID)
		sp, _ := Lookup(ord.UID)
		maxP := maxPriceByUID[lowUID]
		curBid := bestBidByUID[lowUID]

		var cancelReason string
		switch {
		case ord.Direction == "buy" && nightCancelWin:
			cancelReason = fmt.Sprintf("cancel resting DFA BUY %s before overnight/ex-coupon cutoff", ord.OrderID)
		case ord.Direction == "buy" && maxP > 0 && ord.Price > maxP+0.50:
			cancelReason = fmt.Sprintf("resting BUY %.2f exceeds current fair max price %.2f (ex-coupon or YTM shift)", ord.Price, maxP)
		case ord.Direction == "buy" && curBid > ord.Price+1.00 && curBid+0.01 <= maxP && ageSec >= 900:
			cancelReason = fmt.Sprintf("resting BUY %.2f outbid by best_bid %.2f (still within max %.2f), cancel to reprice", ord.Price, curBid, maxP)
		case ageSec >= dfaMaxPassiveAgeSec:
			cancelReason = fmt.Sprintf("resting DFA order %s aged %ds >= %ds, cancel for refresh", ord.OrderID, ageSec, dfaMaxPassiveAgeSec)
		}
		if cancelReason != "" {
			allSigs = append(allSigs, Signal{
				Type:                SignalDFAStaleOrder,
				Direction:           "cancel",
				Urgency:             "high",
				UID:                 ord.UID,
				Ticker:              sp.Ticker,
				Name:                sp.Name,
				IssuerKey:           sp.IssuerKey,
				Tier:                sp.Tier,
				Rating:              sp.Rating,
				SuggestedLimitPrice: round2(ord.Price),
				SuggestedLots:       ord.RemLots,
				OrderID:             ord.OrderID,
				OrderAgeSec:         ageSec,
				Reason:              cancelReason,
			})
		}
	}

	// 4. Распределение свободного кэша (UnallocatedFreeRUB >= DFAMinSweepRUB) по лучшим кандидатам
	// с соблюдением лимита эмитента (<=25%), корзины BBB+ (<=20%) и диверсификации (~15-18 тыс. ₽ на шаг).
	minSweep := s.Cfg.DFAMinSweepRUB
	if minSweep <= 0 {
		minSweep = 2000
	}
	if activeWin && tradingAllowed && unallocFree >= minSweep && len(ranked) > 0 {
		sort.Slice(ranked, func(i, j int) bool {
			if math.Abs(ranked[i].score-ranked[j].score) > 1e-6 {
				return ranked[i].score > ranked[j].score
			}
			return ranked[i].spec.UID < ranked[j].spec.UID
		})

		availCash := unallocFree
		remBBB := bbbRemRUB
		remOrd := ordersRem
		remTurn := turnoverRem
		localIssuerExp := map[string]float64{}
		for k, v := range issuerExposure {
			localIssuerExp[k] = v
		}

		// Целевой шаг одной заявки для равномерной лесенки по 3+ эмитентам: ~12% от NAV (но >= 5 000 ₽ и <= DFAMaxOrderRUB).
		slotCap := math.Min(s.Cfg.DFAMaxOrderRUB, math.Max(5000.0, 0.11*totalRUB))

		for _, cand := range ranked {
			if availCash < minSweep || remOrd <= 0 || remTurn < 1050 {
				break
			}
			budget := math.Min(s.Cfg.DFAMaxOrderRUB, slotCap)
			if cand.snipeMode && cand.snap.AskLotsTop1 > 0 {
				// На редком дисконтном проливе Ask можно забрать весь доступный на Ask объём в пределах лимита эмитента и DFAMaxOrderRUB.
				askAvailRUB := float64(cand.snap.AskLotsTop1) * cand.buyPrice
				budget = math.Min(s.Cfg.DFAMaxOrderRUB, math.Max(slotCap, askAvailRUB))
			}
			if cashMax := availCash / (1.0 + feeRate); cashMax < budget {
				budget = cashMax
			}
			issCap := s.Cfg.DFAMaxIssuerShare*totalRUB - localIssuerExp[cand.spec.IssuerKey]
			if issCap < budget {
				budget = issCap
			}
			if cand.spec.Tier == TierBBB && remBBB < budget {
				budget = remBBB
			}
			if remTurn < budget {
				budget = remTurn
			}
			if cand.snipeMode && cand.snap.AskLotsTop1 > 0 {
				if maxFromAsk := float64(cand.snap.AskLotsTop1) * cand.buyPrice; maxFromAsk < budget {
					budget = maxFromAsk
				}
			}

			lots := int64(math.Floor(budget / cand.buyPrice))
			if lots < 1 {
				continue
			}
			notional := float64(lots) * cand.buyPrice
			reqCash := notional * (1.0 + feeRate)
			if notional < 1000 || reqCash > availCash {
				continue
			}

			sigType := SignalDFAPassiveBuy
			urg := "normal"
			modeNote := "passive top-bid collector"
			if cand.snipeMode {
				sigType = SignalDFASnipeBuy
				urg = "high"
				modeNote = "immediate discount Ask snipe"
			}

			allSigs = append(allSigs, Signal{
				Type:                sigType,
				Direction:           "buy",
				Urgency:             urg,
				UID:                 cand.spec.UID,
				Ticker:              cand.spec.Ticker,
				Name:                cand.spec.Name,
				IssuerKey:           cand.spec.IssuerKey,
				Tier:                cand.spec.Tier,
				Rating:              cand.spec.Rating,
				MaturityDate:        cand.spec.MaturityDate,
				DaysToMaturity:      cand.val.DaysToMaturity,
				CouponRatePct:       cand.spec.CouponRatePct,
				FairDirtyPriceRUB:   cand.val.FairDirtyPriceRUB,
				BestBid:             cand.snap.BestBid,
				BestAsk:             cand.snap.BestAsk,
				SpreadBps:           cand.snap.SpreadBps,
				SuggestedLimitPrice: round2(cand.buyPrice),
				SuggestedLots:       lots,
				ExpectedNetYTMPct:   cand.netYTM,
				ExpectedEffYTMPct:   cand.effYTM,
				RequiredCashRUB:     round2(reqCash),
				Reason: fmt.Sprintf(
					"%s: %s (%s, coupon %.2f%%, %dd to %s), %d lots @ %.2f RUB (fair dirty %.2f, net YTM %.2f%% / eff %.2f%% after 0.20%% fee)",
					modeNote, cand.spec.Name, cand.spec.Rating, cand.spec.CouponRatePct, cand.val.DaysToMaturity,
					cand.spec.MaturityDate, lots, cand.buyPrice, cand.val.FairDirtyPriceRUB, cand.netYTM, cand.effYTM,
				),
			})

			availCash -= reqCash
			localIssuerExp[cand.spec.IssuerKey] += notional
			if cand.spec.Tier == TierBBB {
				remBBB -= notional
			}
			remOrd--
			remTurn -= notional
		}
	}

	sortDFASignals(allSigs)
	out.Signals = allSigs
	out.Actionable = len(allSigs) > 0
	if out.Actionable {
		reasons := make([]string, 0, len(allSigs))
		for _, sg := range allSigs {
			reasons = append(reasons, sg.Type+":"+sg.Name)
		}
		out.Reasons = reasons
	} else {
		switch {
		case !activeWin:
			out.Reasons = []string{"outside_dfa_window"}
		case !tradingAllowed:
			out.Reasons = []string{"dfa_trading_disabled:" + blockReason}
		case unallocFree < minSweep:
			out.Reasons = []string{"cash_fully_allocated_or_reserved"}
		default:
			out.Reasons = []string{"no_eligible_dfa_setups"}
		}
	}
	return out, nil
}

// detectRecentExCouponDate ищет на последних 45 дневных свечах фактическую дату купонной отсечки
// (ступенчатое снижение цены закрытия >= 55% месячного купона в зону около номинала [992..1008]).
func (s *Scanner) detectRecentExCouponDate(roCtx context.Context, uid string, sp Spec, now time.Time) time.Time {
	if sp.PayoutKind != PayoutMonthly || s.CL == nil || s.CL.MarketData == nil {
		return time.Time{}
	}
	resp, err := s.CL.MarketData.GetCandles(roCtx, &investapi.GetCandlesRequest{
		InstrumentId: proto.String(uid),
		From:         timestamppb.New(now.UTC().Add(-45 * 24 * time.Hour)),
		To:           timestamppb.New(now.UTC()),
		Interval:     investapi.CandleInterval_CANDLE_INTERVAL_DAY,
	})
	if err != nil || resp == nil || len(resp.GetCandles()) < 2 {
		return time.Time{}
	}
	monthlyCoupon := sp.NominalRUB * (sp.CouponRatePct / 100.0) * 30.0 / 365.0
	minDrop := math.Max(6.5, 0.55*monthlyCoupon)
	cs := resp.GetCandles()
	var latest time.Time
	for i := 1; i < len(cs); i++ {
		prev := tinvest.QuotationToFloat(cs[i-1].GetClose())
		cur := tinvest.QuotationToFloat(cs[i].GetClose())
		if prev-cur >= minDrop && cur >= 0.990*sp.NominalRUB && cur <= 1.008*sp.NominalRUB {
			if cs[i].GetTime() != nil {
				latest = cs[i].GetTime().AsTime()
			}
		}
	}
	return latest
}

func dfaPriority(t string) int {
	switch t {
	case SignalDFADistressAlert:
		return 0
	case SignalDFAStaleOrder:
		return 1
	case SignalDFASnipeBuy:
		return 2
	case SignalDFAPassiveBuy:
		return 3
	default:
		return 9
	}
}

func sortDFASignals(sigs []Signal) {
	sort.Slice(sigs, func(i, j int) bool {
		pi, pj := dfaPriority(sigs[i].Type), dfaPriority(sigs[j].Type)
		if pi != pj {
			return pi < pj
		}
		if sigs[i].ExpectedNetYTMPct != sigs[j].ExpectedNetYTMPct {
			return sigs[i].ExpectedNetYTMPct > sigs[j].ExpectedNetYTMPct
		}
		return sigs[i].UID < sigs[j].UID
	})
}
