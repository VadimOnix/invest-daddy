package dividend

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/instruments"
)

// EvalOptions задаёт параметры отбора и сайзинга дивидендных пар (C4 Post / C4 Pre / P5 Post).
type EvalOptions struct {
	MinYield         float64 // 0.05 (5%)
	MaxYield         float64 // 0.15 (15%)
	MinADVRUB        float64 // 50_000_000 ₽
	MaxSlots         int     // 5
	MarginReserve    float64 // 0.30 (30% номинала шорта в рублях)
	CashCushion      float64 // 0.05 (5% портфеля в свободных рублях)
	MaxHedgeRatio    float64 // 1.10 (допуск округления спота вверх до целого лота)
	StockSideCost    float64 // 0.0008 (0.04% Премиум + 0.04% спред)
	FutSideCost      float64 // 0.0005 (0.025% Премиум FORTS + 0.025% спред)
	RollDays         int     // 5 календарных дней до экспирации
	MinExpiryDays    int     // 12 календарных дней для нового контракта
	MaxStaleAnnDays  int     // максимум календарных дней после объявления для первого входа (по умолчанию 5)
	RequireBrokerOK  bool    // блокировать вход при наличии BrokerMismatch
	RequireNormalTrd bool    // проверять, что TradingNormal == true
}

// DefaultEvalOptions возвращает рекомендуемые консервативные настройки по итогам OOS-аудита.
func DefaultEvalOptions() EvalOptions {
	return EvalOptions{
		MinYield:         0.05,
		MaxYield:         0.15,
		MinADVRUB:        50_000_000,
		MaxSlots:         5,
		MarginReserve:    0.30,
		CashCushion:      0.05,
		MaxHedgeRatio:    1.10,
		StockSideCost:    0.0008,
		FutSideCost:      0.0005,
		RollDays:         5,
		MinExpiryDays:    12,
		MaxStaleAnnDays:  5,
		RequireBrokerOK:  true,
		RequireNormalTrd: true,
	}
}

// MarketQuote хранит проверенный срез рыночных данных по акции на дату оценки.
// Все показатели (PriorClose, ADV20RUB) относятся строго к закрытию предыдущих сессий!
type MarketQuote struct {
	Ticker        string
	UID           string
	PriorClose    float64 // цена закрытия на дату сигнала (t-1)
	ExecPrice     float64 // текущая/оценочная цена исполнения на сессию t
	ADV20RUB      float64 // медиана дневного оборота за 20 предшествующих торг. дней
	Lot           int32
	TradingNormal bool
}

// PairSizing описывает дискретный расчёт целых лотов акций и целых контрактов MXI.
type PairSizing struct {
	StockLots     int64   `json:"stock_lots"`
	StockQty      int64   `json:"stock_qty"`
	StockNotional float64 `json:"stock_notional_rub"`
	FutContracts  int64   `json:"fut_contracts"`
	FutNotional   float64 `json:"fut_notional_rub"`
	GOReserveRUB  float64 `json:"go_reserve_rub"`
	TotalNeedRUB  float64 `json:"total_need_rub"`
	Reason        string  `json:"reason,omitempty"`
}

// SizeSpot рассчитывает целое число лотов акций в пределах бюджета слота (для P5 Post).
func SizeSpot(slotBudget, stockPrice float64, lot int32, stockSideCost float64) PairSizing {
	if !(slotBudget > 0) || !(stockPrice > 0) || lot <= 0 {
		return PairSizing{Reason: "invalid budget, price or lot"}
	}
	unit := stockPrice * float64(lot)
	lots := int64(math.Floor(slotBudget / (unit * (1 + stockSideCost))))
	if lots <= 0 {
		return PairSizing{Reason: fmt.Sprintf("slot budget %.2f < 1 lot %.2f", slotBudget, unit*(1+stockSideCost))}
	}
	qty := lots * int64(lot)
	notional := float64(qty) * stockPrice
	return PairSizing{
		StockLots:     lots,
		StockQty:      qty,
		StockNotional: notional,
		TotalNeedRUB:  notional * (1 + stockSideCost),
	}
}

// SizeHedgedPair рассчитывает целое число контрактов MXI и целых лотов акций
// без превышения бюджета слота и без форсирования непокрытого шорта.
// Точно воспроизводит проверку final_oos_audit.py::size (включая резерв max(ГО брокера, marginReserve)).
func SizeHedgedPair(
	slotBudget, stockPrice float64,
	lot int32,
	futPrice, pointValue, liveSellGO, marginReserve, stockSideCost, futSideCost, maxRatio float64,
) PairSizing {
	if !(slotBudget > 0) || !(stockPrice > 0) || lot <= 0 {
		return PairSizing{Reason: "invalid stock budget/price/lot"}
	}
	if !(futPrice > 0) || !(pointValue > 0) {
		return PairSizing{Reason: "missing valid future price or point value"}
	}
	if marginReserve <= 0 {
		marginReserve = 0.30
	}
	if maxRatio <= 0 {
		maxRatio = 1.10
	}
	futNominal := futPrice * pointValue
	perContractReserve := math.Max(liveSellGO, futNominal*marginReserve)
	unit := stockPrice * float64(lot)

	maxN := int64(math.Floor(slotBudget / (futNominal + perContractReserve)))
	for n := maxN; n >= 1; n-- {
		targetStock := float64(n) * futNominal
		lots := int64(math.Ceil(targetStock / unit))
		if lots <= 0 {
			continue
		}
		stockNotional := float64(lots) * unit
		if stockNotional > targetStock*maxRatio+1e-6 {
			continue
		}
		goReserve := float64(n) * perContractReserve
		totalNeed := stockNotional*(1+stockSideCost) + goReserve + targetStock*futSideCost
		if totalNeed <= slotBudget+1e-6 {
			return PairSizing{
				StockLots:     lots,
				StockQty:      lots * int64(lot),
				StockNotional: stockNotional,
				FutContracts:  n,
				FutNotional:   targetStock,
				GOReserveRUB:  goReserve,
				TotalNeedRUB:  totalNeed,
			}
		}
	}
	return PairSizing{
		Reason: fmt.Sprintf("slot budget %.0f RUB cannot fit >=1 MXI pair (1 contract %.0f + reserve %.0f)",
			slotBudget, futNominal, perContractReserve),
	}
}

// IsMXIContract проверяет, является ли инструмент квартальным мини-фьючерсом MXI
// на Индекс МосБиржи (тикеры MMH*/MMM*/MMU*/MMZ*, базовый актив IMOEX/MIX или
// «Индекс московской биржи» в живом справочнике T-Invest API).
func IsMXIContract(in instruments.Instrument) bool {
	if in.Type != "future" || !strings.EqualFold(in.Currency, "rub") {
		return false
	}
	t := strings.ToUpper(strings.TrimSpace(in.Ticker))
	if len(t) != 4 || !strings.HasPrefix(t, "MM") {
		return false
	}
	switch t[2] {
	case 'H', 'M', 'U', 'Z':
	default:
		return false
	}
	if t[3] < '0' || t[3] > '9' {
		return false
	}
	ba := strings.ToUpper(strings.TrimSpace(in.BasicAsset))
	return ba == "" ||
		strings.Contains(ba, "IMOEX") ||
		strings.Contains(ba, "MIX") ||
		strings.Contains(ba, "MXI") ||
		strings.Contains(ba, "МОСКОВСКОЙ БИРЖИ") ||
		strings.Contains(ba, "МОСБИРЖ")
}

// PickFrontMXI динамически выбирает ближайший ликвидный квартальный мини-фьючерс MXI,
// до экспирации которого осталось не менее minExpiryDays календарных дней.
// Никогда не зашивает конкретную серию (например MMH7).
func PickFrontMXI(asOf time.Time, all []instruments.Instrument, minExpiryDays int) (instruments.Instrument, bool) {
	if minExpiryDays <= 0 {
		minExpiryDays = 12
	}
	asOfDay := time.Date(asOf.Year(), asOf.Month(), asOf.Day(), 0, 0, 0, 0, time.UTC)
	var cands []instruments.Instrument
	for _, in := range all {
		if !IsMXIContract(in) || in.ExpirationDate == "" {
			continue
		}
		if in.PointValueRUB() <= 0 {
			continue
		}
		exp, err := time.Parse(time.DateOnly, in.ExpirationDate)
		if err != nil {
			continue
		}
		days := int(exp.Sub(asOfDay).Hours() / 24)
		if days >= minExpiryDays {
			cands = append(cands, in)
		}
	}
	if len(cands) == 0 {
		return instruments.Instrument{}, false
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].ExpirationDate != cands[j].ExpirationDate {
			return cands[i].ExpirationDate < cands[j].ExpirationDate
		}
		return cands[i].Ticker < cands[j].Ticker
	})
	return cands[0], true
}

// NeedsRoll возвращает true, если до экспирации фьючерса осталось <= rollDays календарных дней.
func NeedsRoll(asOf time.Time, expDate string, rollDays int) bool {
	if expDate == "" {
		return false
	}
	if rollDays <= 0 {
		rollDays = 5
	}
	exp, err := time.Parse(time.DateOnly, expDate)
	if err != nil {
		return false
	}
	asOfDay := time.Date(asOf.Year(), asOf.Month(), asOf.Day(), 0, 0, 0, 0, time.UTC)
	days := int(exp.Sub(asOfDay).Hours() / 24)
	return days <= rollDays
}

// SignalCandidate — прошедший все фильтры кандидат на вход в дивидендную сделку.
type SignalCandidate struct {
	Event       Event      `json:"event"`
	Yield       float64    `json:"yield"`
	ADV20RUB    float64    `json:"adv20_rub"`
	PriorClose  float64    `json:"prior_close"`
	ExecPrice   float64    `json:"exec_price"`
	Lot         int32      `json:"lot"`
	SpotSizing  PairSizing `json:"spot_sizing"`
	HedgeSizing PairSizing `json:"hedge_sizing"`
}

// EvaluationResult содержит отобранные кандидаты и все отклонённые события с причинами.
type EvaluationResult struct {
	AsOfDate       string            `json:"as_of_date"`
	FrontMXITicker string            `json:"front_mxi_ticker,omitempty"`
	FrontMXIUID    string            `json:"front_mxi_uid,omitempty"`
	FrontMXIExpiry string            `json:"front_mxi_expiry,omitempty"`
	Candidates     []SignalCandidate `json:"candidates"`
	Rejections     []RejectedSignal  `json:"rejections"`
}

// EvaluateCandidates выполняет строгий zero-lookahead отбор входов на дату asOf:
//   - только статусы recommended / approved / modified (отменённые и истёкшие отклоняются);
//   - вход строго ПОСЛЕ даты объявления (asOf > AnnouncementDate) и ДО выхода (asOf < PreExitDate / ExDate);
//   - дедупликация классов акций (ao/ap) одного эмитента по максимальному ADV20;
//   - fail-closed при расхождении с брокером, отсутствии цены/лота/оборота, ненормальном статусе торгов.
func EvaluateCandidates(
	asOf time.Time,
	events []Event,
	quotes map[string]MarketQuote,
	frontMXI *instruments.Instrument,
	mxiPrice float64,
	mxiSellGO float64,
	slotBudgetRUB float64,
	opts EvalOptions,
) EvaluationResult {
	asOfDate := asOf.UTC().Format(time.DateOnly)
	ts := asOf.UTC().Format(time.RFC3339)
	res := EvaluationResult{
		AsOfDate:   asOfDate,
		Candidates: []SignalCandidate{},
		Rejections: []RejectedSignal{},
	}
	if frontMXI != nil && frontMXI.UID != "" {
		res.FrontMXITicker = frontMXI.Ticker
		res.FrontMXIUID = frontMXI.UID
		res.FrontMXIExpiry = frontMXI.ExpirationDate
	}

	reject := func(ev Event, reason string) {
		res.Rejections = append(res.Rejections, RejectedSignal{
			Timestamp: ts,
			Date:      asOfDate,
			EventID:   ev.ID,
			Ticker:    ev.Ticker,
			Rule:      "C4_P5_FILTER",
			Reason:    reason,
		})
	}

	// Сначала дедуплицируем классы акций (ao/ap) одного эмитента с одной датой реестра по ADV20.
	type bestKey struct {
		issuer string
		record string
	}
	bestByIssuer := map[bestKey]Event{}
	bestADV := map[bestKey]float64{}
	for _, ev := range events {
		if ev.Status == StatusCancelled || ev.Status == StatusExpired {
			reject(ev, fmt.Sprintf("status=%s", ev.Status))
			continue
		}
		if opts.RequireBrokerOK && ev.BrokerMismatch != "" {
			reject(ev, "broker mismatch: "+ev.BrokerMismatch)
			continue
		}
		if ev.AnnouncementDate >= asOfDate {
			reject(ev, fmt.Sprintf("signal not yet tradable (announcement=%s, as_of=%s)", ev.AnnouncementDate, asOfDate))
			continue
		}
		if asOfDate >= ev.ExDate {
			reject(ev, fmt.Sprintf("past ex_date (%s)", ev.ExDate))
			continue
		}
		if opts.MaxStaleAnnDays > 0 {
			if ad, err := time.Parse(time.DateOnly, ev.AnnouncementDate); err == nil {
				curD, _ := time.Parse(time.DateOnly, asOfDate)
				if int(curD.Sub(ad).Hours()/24) > opts.MaxStaleAnnDays {
					reject(ev, fmt.Sprintf("stale announcement (%s > %dd ago)", ev.AnnouncementDate, opts.MaxStaleAnnDays))
					continue
				}
			}
		}
		q, ok := quotes[strings.ToUpper(ev.Ticker)]
		if !ok || !(q.PriorClose > 0) || !(q.ExecPrice > 0) || q.Lot <= 0 {
			reject(ev, "missing market quote or lot size")
			continue
		}
		if opts.RequireNormalTrd && !q.TradingNormal {
			reject(ev, "instrument trading status not NORMAL_TRADING")
			continue
		}
		k := bestKey{issuer: CanonicalIssuer(ev.Ticker), record: ev.RecordDate}
		if prev, exists := bestByIssuer[k]; exists {
			if q.ADV20RUB > bestADV[k] {
				reject(prev, fmt.Sprintf("deduplicated issuer share class in favor of %s", ev.Ticker))
				bestByIssuer[k] = ev
				bestADV[k] = q.ADV20RUB
			} else {
				reject(ev, fmt.Sprintf("deduplicated issuer share class in favor of %s", prev.Ticker))
			}
		} else {
			bestByIssuer[k] = ev
			bestADV[k] = q.ADV20RUB
		}
	}

	for _, ev := range bestByIssuer {
		q := quotes[strings.ToUpper(ev.Ticker)]
		if q.ADV20RUB < opts.MinADVRUB {
			reject(ev, fmt.Sprintf("ADV20 %.1fM < %.1fM RUB", q.ADV20RUB/1e6, opts.MinADVRUB/1e6))
			continue
		}
		yield := ev.DividendRUB / q.PriorClose
		if yield < opts.MinYield || yield > opts.MaxYield {
			reject(ev, fmt.Sprintf("yield %.2f%% outside [%.1f%%, %.1f%%]", yield*100, opts.MinYield*100, opts.MaxYield*100))
			continue
		}
		spotSz := SizeSpot(slotBudgetRUB, q.ExecPrice, q.Lot, opts.StockSideCost)
		var hedgeSz PairSizing
		if frontMXI == nil || !(mxiPrice > 0) {
			hedgeSz = PairSizing{Reason: "no live front MXI contract or price"}
		} else {
			goSell := mxiSellGO
			if goSell <= 0 {
				goSell = frontMXI.InitialMarginOnSell
			}
			hedgeSz = SizeHedgedPair(
				slotBudgetRUB, q.ExecPrice, q.Lot,
				mxiPrice, frontMXI.PointValueRUB(), goSell,
				opts.MarginReserve, opts.StockSideCost, opts.FutSideCost, opts.MaxHedgeRatio,
			)
		}
		res.Candidates = append(res.Candidates, SignalCandidate{
			Event:       ev,
			Yield:       yield,
			ADV20RUB:    q.ADV20RUB,
			PriorClose:  q.PriorClose,
			ExecPrice:   q.ExecPrice,
			Lot:         q.Lot,
			SpotSizing:  spotSz,
			HedgeSizing: hedgeSz,
		})
	}

	// Сортировка приоритета: выше дивидендная доходность, затем тикер.
	sort.Slice(res.Candidates, func(i, j int) bool {
		if res.Candidates[i].Yield != res.Candidates[j].Yield {
			return res.Candidates[i].Yield > res.Candidates[j].Yield
		}
		return res.Candidates[i].Event.Ticker < res.Candidates[j].Event.Ticker
	})
	return res
}
