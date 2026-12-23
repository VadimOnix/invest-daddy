package dividend

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/instruments"
)

// PortfolioKind определяет стратегию виртуального бумажного портфеля.
type PortfolioKind string

const (
	KindHold   PortfolioKind = "hold" // пассивный бенчмарк (SBFR / LQDT / TMON@)
	KindP5Post PortfolioKind = "p5_post"
	KindC4Post PortfolioKind = "c4_post"
	KindC4Pre  PortfolioKind = "c4_pre"
)

// FIFOLot — партия паёв защитного фонда для точного FIFO-учёта НДФЛ.
type FIFOLot struct {
	Units    int64   `json:"units"`
	UnitCost float64 `json:"unit_cost"` // цена покупки за пай с учётом комиссии
}

// PaperPair — открытая (или закрытая) бумажная позиция (спот-акция + опциональный шорт MXI).
type PaperPair struct {
	EventID      string  `json:"event_id"`
	Ticker       string  `json:"ticker"`
	Issuer       string  `json:"issuer"`
	UID          string  `json:"uid,omitempty"`
	EntryDate    string  `json:"entry_date"`
	ExitDate     string  `json:"exit_date,omitempty"`
	TargetExit   string  `json:"target_exit"` // ex_date для Post, pre_exit_date для Pre
	RecordDate   string  `json:"record_date"`
	DividendRUB  float64 `json:"dividend_rub"`
	StockQty     int64   `json:"stock_qty"`
	StockLot     int32   `json:"stock_lot"`
	StockEntryPx float64 `json:"stock_entry_px"`
	StockLastPx  float64 `json:"stock_last_px"`
	StockBasis   float64 `json:"stock_basis_rub"` // включая комиссию входа
	StockPnL     float64 `json:"stock_pnl_rub"`

	FutCode      string  `json:"fut_code,omitempty"`
	FutUID       string  `json:"fut_uid,omitempty"`
	FutExpiry    string  `json:"fut_expiry,omitempty"`
	FutContracts int64   `json:"fut_contracts"`
	FutPointVal  float64 `json:"fut_point_val"`
	FutMarkPx    float64 `json:"fut_mark_px"`
	FutVM        float64 `json:"fut_vm_rub"`
	FutFees      float64 `json:"fut_fees_rub"`
	Rolls        int     `json:"rolls"`

	DivAccrued bool    `json:"div_accrued"`
	NetDivRUB  float64 `json:"net_div_rub"`
	Cancelled  bool    `json:"cancelled"`
	PairPnL    float64 `json:"pair_pnl_rub"`
}

// PendingDividend — право на дивиденд, начисленное на ex_date и ожидающее зачисления кэшем.
type PendingDividend struct {
	EventID string  `json:"event_id"`
	Ticker  string  `json:"ticker"`
	DueDate string  `json:"due_date"` // record_date + 15 календарных дней
	NetRUB  float64 `json:"net_rub"`
}

// PaperPortfolio — состояние одного изолированного бумажного портфеля.
type PaperPortfolio struct {
	Name           string        `json:"name"`
	Kind           PortfolioKind `json:"kind"`
	FundTicker     string        `json:"fund_ticker"` // SBFR | LQDT | TMON@
	FundFee        float64       `json:"fund_fee"`    // 0.0006 для SBFR/LQDT, 0.0002 для TMON@
	InitialCapital float64       `json:"initial_capital_rub"`
	MaxSlots       int           `json:"max_slots"`
	MarginReserve  float64       `json:"margin_reserve"`
	CashCushion    float64       `json:"cash_cushion"`
	TaxRate        float64       `json:"tax_rate"`

	StartedAt     string                `json:"started_at,omitempty"`
	LastDate      string                `json:"last_date,omitempty"`
	CashRUB       float64               `json:"cash_rub"`
	FundUnits     int64                 `json:"fund_units"`
	FundBasisRUB  float64               `json:"fund_basis_rub"`
	FundLastPrice float64               `json:"fund_last_price"`
	FundQueue     []FIFOLot             `json:"fund_queue,omitempty"`
	FundGrossRUB  float64               `json:"fund_gross_rub"`
	FundFeesRUB   float64               `json:"fund_fees_rub"`
	OpenPairs     map[string]*PaperPair `json:"open_pairs"` // issuer -> pair
	ClosedPairs   []PaperPair           `json:"closed_pairs,omitempty"`
	PendingDivs   []PendingDividend     `json:"pending_divs,omitempty"`

	AnnualSpotPnL float64 `json:"annual_spot_pnl_rub"`
	AnnualFutPnL  float64 `json:"annual_fut_pnl_rub"`
	PaidTaxRUB    float64 `json:"paid_tax_rub"`

	PeakNLV        float64 `json:"peak_nlv_rub"`
	MaxDrawdown    float64 `json:"max_drawdown"`
	LastNLV        float64 `json:"last_nlv_rub"`
	LastDeferredTx float64 `json:"last_deferred_tax_rub"`
	MinBufferRatio float64 `json:"min_buffer_ratio"`
	BufferBreaches int     `json:"buffer_breaches"`
}

// PortfolioSummary — компактная сводка для отчёта и MCP-ответа.
type PortfolioSummary struct {
	Name             string  `json:"name"`
	Kind             string  `json:"kind"`
	FundTicker       string  `json:"fund_ticker"`
	InitialRUB       float64 `json:"initial_rub"`
	NLV              float64 `json:"nlv_rub"`
	ProfitRUB        float64 `json:"profit_rub"`
	ReturnPct        float64 `json:"return_pct"`
	MaxDrawdownPct   float64 `json:"max_drawdown_pct"`
	CashRUB          float64 `json:"cash_rub"`
	FundUnits        int64   `json:"fund_units"`
	ReceivablesRUB   float64 `json:"receivables_rub"`
	OpenPairs        int     `json:"open_pairs"`
	ClosedPairs      int     `json:"closed_pairs"`
	Wins             int     `json:"wins"`
	MinBufferPct     float64 `json:"min_buffer_pct"`
	BufferBreaches   int     `json:"buffer_breaches"`
	ReconcileDiffRUB float64 `json:"reconcile_diff_rub"`
	ReconciledOK     bool    `json:"reconciled_ok"`
}

// MarketSnapshot — дневной снимок цен для шага бумажного симулятора.
type MarketSnapshot struct {
	Date        string                  // YYYY-MM-DD
	FundPrices  map[string]float64      // "SBFR" / "LQDT" / "TMON@" -> price
	StockQuotes map[string]MarketQuote  // TICKER -> quote
	FutPrices   map[string]float64      // "MMH7" -> price
	FutSellGO   map[string]float64      // "MMH7" -> live GO RUB
	FrontMXI    *instruments.Instrument // ближайший ликвидный MXI (>=12д до эксп.)
	Events      []Event                 // актуальные события журнала
	EvalOpts    EvalOptions
}

func defaultPortfolios() map[string]*PaperPortfolio {
	mk := func(name string, kind PortfolioKind, fund string, fundFee, capRUB, reserve, cushion float64) *PaperPortfolio {
		return &PaperPortfolio{
			Name:           name,
			Kind:           kind,
			FundTicker:     fund,
			FundFee:        fundFee,
			InitialCapital: capRUB,
			MaxSlots:       5,
			MarginReserve:  reserve,
			CashCushion:    cushion,
			TaxRate:        0.13,
			CashRUB:        capRUB,
			OpenPairs:      map[string]*PaperPair{},
			PeakNLV:        capRUB,
			LastNLV:        capRUB,
			MinBufferRatio: 1.0,
		}
	}
	return map[string]*PaperPortfolio{
		"P5_POST_50K":  mk("P5_POST_50K", KindP5Post, "SBFR", 0.0006, 50_000, 0, 0),
		"P5_POST_300K": mk("P5_POST_300K", KindP5Post, "SBFR", 0.0006, 300_000, 0, 0),
		"C4_POST_300K": mk("C4_POST_300K", KindC4Post, "SBFR", 0.0006, 300_000, 0.30, 0.05),
		"C4_PRE_300K":  mk("C4_PRE_300K", KindC4Pre, "SBFR", 0.0006, 300_000, 0.30, 0.05),
		"C4_POST_600K": mk("C4_POST_600K", KindC4Post, "SBFR", 0.0006, 600_000, 0.30, 0.05),
		"BENCH_SBFR":   mk("BENCH_SBFR", KindHold, "SBFR", 0.0006, 300_000, 0, 0),
		"BENCH_LQDT":   mk("BENCH_LQDT", KindHold, "LQDT", 0.0006, 300_000, 0, 0),
		"BENCH_TMON":   mk("BENCH_TMON", KindHold, "TMON@", 0.0002, 300_000, 0, 0),
	}
}

func (p *PaperPortfolio) rebalanceFund(surplus, price float64) float64 {
	if !(price > 0) {
		return 0
	}
	if surplus >= 0 {
		buyPx := price * (1 + p.FundFee)
		n := int64(math.Floor(surplus / buyPx))
		if n > 0 {
			p.FundQueue = append(p.FundQueue, FIFOLot{Units: n, UnitCost: buyPx})
			p.FundUnits += n
			p.FundBasisRUB += float64(n) * buyPx
			p.FundFeesRUB += float64(n) * price * p.FundFee
			p.CashRUB -= float64(n) * buyPx
		}
		return 0
	}
	sellPx := price * (1 - p.FundFee)
	needUnits := int64(math.Ceil((-surplus) / sellPx))
	if needUnits > p.FundUnits {
		needUnits = p.FundUnits
	}
	if needUnits <= 0 {
		return 0
	}
	p.FundUnits -= needUnits
	p.FundFeesRUB += float64(needUnits) * price * p.FundFee
	rem := needUnits
	var cost float64
	for rem > 0 && len(p.FundQueue) > 0 {
		head := &p.FundQueue[0]
		take := rem
		if head.Units < take {
			take = head.Units
		}
		cost += float64(take) * head.UnitCost
		rem -= take
		head.Units -= take
		if head.Units == 0 {
			p.FundQueue = p.FundQueue[1:]
		}
	}
	p.FundBasisRUB -= cost
	proceeds := float64(needUnits) * sellPx
	p.CashRUB += proceeds
	return proceeds - cost
}

// Step продвигает бумажный портфель на одну торговую сессию по снимку snap.
// Идемпотентен по дате (повторный вызов за ту же или более раннюю дату пропускается).
func (p *PaperPortfolio) Step(snap MarketSnapshot) error {
	if snap.Date == "" {
		return errors.New("dividend: market snapshot date required")
	}
	if p.LastDate != "" && snap.Date <= p.LastDate {
		return nil
	}
	fundPx := snap.FundPrices[p.FundTicker]
	if !(fundPx > 0) {
		return fmt.Errorf("dividend: missing price for parking fund %s on %s", p.FundTicker, snap.Date)
	}
	asOf, err := time.Parse(time.DateOnly, snap.Date)
	if err != nil {
		return fmt.Errorf("dividend: invalid snapshot date %q: %w", snap.Date, err)
	}
	opts := snap.EvalOpts
	if opts.StockSideCost <= 0 {
		opts = DefaultEvalOptions()
	}

	if p.StartedAt == "" {
		p.StartedAt = snap.Date
	}

	// 1. Прирост стоимости паёв фонда и годовой НДФЛ при переходе календарного года.
	if p.LastDate != "" && p.FundLastPrice > 0 {
		p.FundGrossRUB += float64(p.FundUnits) * (fundPx - p.FundLastPrice)
		if snap.Date[:4] != p.LastDate[:4] {
			taxable := p.AnnualSpotPnL + p.AnnualFutPnL
			if taxable > 0 {
				tax := taxable * p.TaxRate
				p.CashRUB -= tax
				p.PaidTaxRUB += tax
			}
			p.AnnualSpotPnL = 0
			p.AnnualFutPnL = 0
		}
	}
	p.FundLastPrice = fundPx

	// 2. Зачисление пришедших дивидендов.
	var stillPending []PendingDividend
	for _, pd := range p.PendingDivs {
		if pd.DueDate <= snap.Date {
			p.CashRUB += pd.NetRUB
		} else {
			stillPending = append(stillPending, pd)
		}
	}
	p.PendingDivs = stillPending

	// Индекс актуальных событий журнала по EventID для отслеживания отмен ГОСА.
	evByID := make(map[string]Event, len(snap.Events))
	for _, ev := range snap.Events {
		evByID[ev.ID] = ev
	}

	// 3. Ежедневная переоценка вариационной маржи, роллы и закрытия пар.
	prevCash := p.CashRUB
	var priorShortNotional, todaysVM float64
	for _, pair := range p.OpenPairs {
		if pair.FutContracts > 0 {
			priorShortNotional += float64(pair.FutContracts) * pair.FutMarkPx * pair.FutPointVal
		}
	}

	issuers := make([]string, 0, len(p.OpenPairs))
	for iss := range p.OpenPairs {
		issuers = append(issuers, iss)
	}
	sort.Strings(issuers)

	for _, iss := range issuers {
		pair := p.OpenPairs[iss]
		q, hasQ := snap.StockQuotes[strings.ToUpper(pair.Ticker)]
		if hasQ && q.ExecPrice > 0 {
			pair.StockLastPx = q.ExecPrice
		}
		// Обновляем статус отмены, если ГОСА отменило дивиденд.
		if latest, ok := evByID[pair.EventID]; ok && latest.Status == StatusCancelled {
			pair.Cancelled = true
		}

		// Начисление права на дивиденд на ex_date (для Post-стратегий, если не было отмены).
		if (p.Kind == KindC4Post || p.Kind == KindP5Post) && !pair.Cancelled && !pair.DivAccrued && snap.Date >= pair.TargetExit {
			pair.NetDivRUB = float64(pair.StockQty) * pair.DividendRUB * (1 - p.TaxRate)
			pair.DivAccrued = true
			recTime, rerr := time.Parse(time.DateOnly, pair.RecordDate)
			due := snap.Date
			if rerr == nil {
				due = recTime.AddDate(0, 0, 15).Format(time.DateOnly)
			}
			p.PendingDivs = append(p.PendingDivs, PendingDividend{
				EventID: pair.EventID,
				Ticker:  pair.Ticker,
				DueDate: due,
				NetRUB:  pair.NetDivRUB,
			})
		}

		exitNow := hasQ && q.ExecPrice > 0 && (snap.Date >= pair.TargetExit || pair.Cancelled)

		// Обслуживание фьючерсной ноги (вариационная маржа, ролл, закрытие).
		if pair.FutContracts > 0 {
			fPx := snap.FutPrices[pair.FutCode]
			if fPx <= 0 {
				fPx = pair.FutMarkPx
			}
			needRoll := !exitNow && NeedsRoll(asOf, pair.FutExpiry, opts.RollDays) &&
				snap.FrontMXI != nil && snap.FrontMXI.Ticker != pair.FutCode && snap.FutPrices[snap.FrontMXI.Ticker] > 0

			vm := (pair.FutMarkPx - fPx) * pair.FutPointVal * float64(pair.FutContracts)
			pair.FutMarkPx = fPx
			var fees float64
			if exitNow || needRoll {
				fees += fPx * pair.FutPointVal * float64(pair.FutContracts) * opts.FutSideCost
			}
			if needRoll {
				newPx := snap.FutPrices[snap.FrontMXI.Ticker]
				newPt := snap.FrontMXI.PointValueRUB()
				if newPt <= 0 {
					newPt = pair.FutPointVal
				}
				fees += newPx * newPt * float64(pair.FutContracts) * opts.FutSideCost
				pair.FutCode = snap.FrontMXI.Ticker
				pair.FutUID = snap.FrontMXI.UID
				pair.FutExpiry = snap.FrontMXI.ExpirationDate
				pair.FutPointVal = newPt
				pair.FutMarkPx = newPx
				pair.Rolls++
			}
			delta := vm - fees
			pair.FutVM += vm
			pair.FutFees += fees
			p.CashRUB += delta
			p.AnnualFutPnL += delta
			todaysVM += delta
		}

		if exitNow {
			proceeds := float64(pair.StockQty) * pair.StockLastPx * (1 - opts.StockSideCost)
			p.CashRUB += proceeds
			pair.StockPnL = proceeds - pair.StockBasis
			p.AnnualSpotPnL += pair.StockPnL
			pair.ExitDate = snap.Date
			pair.PairPnL = pair.StockPnL + pair.FutVM - pair.FutFees + pair.NetDivRUB
			p.ClosedPairs = append(p.ClosedPairs, *pair)
			delete(p.OpenPairs, iss)
		}
	}

	// Контроль рублёвого буфера под вариационную маржу (условный индикатор риска < 12%).
	if priorShortNotional > 0 {
		buf := (prevCash + todaysVM) / priorShortNotional
		if buf < p.MinBufferRatio {
			p.MinBufferRatio = buf
		}
		if buf < 0.12 {
			p.BufferBreaches++
		}
	}

	// 4. Новые входы (для активных стратегий).
	if p.Kind != KindHold {
		hedged := p.Kind == KindC4Post || p.Kind == KindC4Pre
		lockedRUB := p.lockedReserveRUB(snap.FutSellGO)
		fundLiquidation := float64(p.FundUnits) * fundPx * (1 - p.FundFee)
		stockMV := p.openStockValueRUB()
		recMV := p.receivablesRUB()
		grossEquity := p.CashRUB + fundLiquidation + stockMV + recMV
		cushionRUB := grossEquity * p.CashCushion

		var mxiPx, mxiGO float64
		if snap.FrontMXI != nil {
			mxiPx = snap.FutPrices[snap.FrontMXI.Ticker]
			mxiGO = snap.FutSellGO[snap.FrontMXI.Ticker]
		}
		eval := EvaluateCandidates(asOf, snap.Events, snap.StockQuotes, snap.FrontMXI, mxiPx, mxiGO, grossEquity/float64(p.MaxSlots), opts)

		for _, cand := range eval.Candidates {
			if len(p.OpenPairs) >= p.MaxSlots {
				break
			}
			issuer := CanonicalIssuer(cand.Event.Ticker)
			if _, dup := p.OpenPairs[issuer]; dup {
				continue
			}
			targetExit := cand.Event.ExDate
			if p.Kind == KindC4Pre {
				targetExit = cand.Event.PreExitDate
			}
			if snap.Date >= targetExit {
				continue
			}
			avail := p.CashRUB + float64(p.FundUnits)*fundPx*(1-p.FundFee) - lockedRUB - cushionRUB
			slotBudget := math.Min(avail, grossEquity/float64(p.MaxSlots))
			if slotBudget <= 0 {
				continue
			}

			var sz PairSizing
			if hedged {
				if snap.FrontMXI == nil || !(mxiPx > 0) {
					continue
				}
				goSell := mxiGO
				if goSell <= 0 {
					goSell = snap.FrontMXI.InitialMarginOnSell
				}
				sz = SizeHedgedPair(
					slotBudget, cand.ExecPrice, cand.Lot,
					mxiPx, snap.FrontMXI.PointValueRUB(), goSell,
					p.MarginReserve, opts.StockSideCost, opts.FutSideCost, opts.MaxHedgeRatio,
				)
				if sz.StockQty <= 0 || sz.FutContracts <= 0 {
					continue
				}
			} else {
				sz = SizeSpot(slotBudget, cand.ExecPrice, cand.Lot, opts.StockSideCost)
				if sz.StockQty <= 0 {
					continue
				}
			}

			// Списываем покупку акции и комиссию входа фьючерса (резерв остаётся в рублях на CashRUB).
			stockBasis := sz.StockNotional * (1 + opts.StockSideCost)
			futFee := sz.FutNotional * opts.FutSideCost
			p.CashRUB -= stockBasis + futFee
			p.AnnualFutPnL -= futFee
			lockedRUB += sz.GOReserveRUB

			pair := &PaperPair{
				EventID:      cand.Event.ID,
				Ticker:       cand.Event.Ticker,
				Issuer:       issuer,
				UID:          cand.Event.UID,
				EntryDate:    snap.Date,
				TargetExit:   targetExit,
				RecordDate:   cand.Event.RecordDate,
				DividendRUB:  cand.Event.DividendRUB,
				StockQty:     sz.StockQty,
				StockLot:     cand.Lot,
				StockEntryPx: cand.ExecPrice,
				StockLastPx:  cand.ExecPrice,
				StockBasis:   stockBasis,
				FutFees:      futFee,
			}
			if hedged && snap.FrontMXI != nil {
				pair.FutCode = snap.FrontMXI.Ticker
				pair.FutUID = snap.FrontMXI.UID
				pair.FutExpiry = snap.FrontMXI.ExpirationDate
				pair.FutContracts = sz.FutContracts
				pair.FutPointVal = snap.FrontMXI.PointValueRUB()
				pair.FutMarkPx = mxiPx
			}
			p.OpenPairs[issuer] = pair
		}
	}

	// 5. Парковка свободного рублёвого остатка сверх (резерва ГО + кэш-буфера) в защитный фонд.
	lockedNow := p.lockedReserveRUB(snap.FutSellGO)
	estEq := p.CashRUB + float64(p.FundUnits)*fundPx*(1-p.FundFee) + p.openStockValueRUB() + p.receivablesRUB()
	requiredCash := lockedNow + estEq*p.CashCushion
	realizedFund := p.rebalanceFund(p.CashRUB-requiredCash, fundPx)
	p.AnnualSpotPnL += realizedFund

	// 6. Ежедневная ликвидационная стоимость (NLV) после комиссий выхода и отложенного НДФЛ 13%.
	nlv, defTax := p.computeNLV(fundPx, opts.StockSideCost, opts.FutSideCost)
	p.LastNLV = nlv
	p.LastDeferredTx = defTax
	if nlv > p.PeakNLV {
		p.PeakNLV = nlv
	}
	if p.PeakNLV > 0 {
		if dd := nlv/p.PeakNLV - 1.0; dd < p.MaxDrawdown {
			p.MaxDrawdown = dd
		}
	}
	p.LastDate = snap.Date
	return nil
}

func (p *PaperPortfolio) lockedReserveRUB(futSellGO map[string]float64) float64 {
	var locked float64
	for _, pair := range p.OpenPairs {
		if pair.FutContracts <= 0 {
			continue
		}
		perContract := pair.FutMarkPx * pair.FutPointVal * p.MarginReserve
		if goBroker := futSellGO[pair.FutCode]; goBroker > perContract {
			perContract = goBroker
		}
		locked += float64(pair.FutContracts) * perContract
	}
	return locked
}

func (p *PaperPortfolio) openStockValueRUB() float64 {
	var sum float64
	for _, pair := range p.OpenPairs {
		sum += float64(pair.StockQty) * pair.StockLastPx
	}
	return sum
}

func (p *PaperPortfolio) receivablesRUB() float64 {
	var sum float64
	for _, pd := range p.PendingDivs {
		sum += pd.NetRUB
	}
	return sum
}

func (p *PaperPortfolio) computeNLV(fundPx, stockSideCost, futSideCost float64) (nlv, deferredTax float64) {
	fundExit := float64(p.FundUnits) * fundPx * (1 - p.FundFee)
	var stockExit, stockBasis, futCloseFees float64
	for _, pair := range p.OpenPairs {
		stockExit += float64(pair.StockQty) * pair.StockLastPx * (1 - stockSideCost)
		stockBasis += pair.StockBasis
		if pair.FutContracts > 0 {
			futCloseFees += float64(pair.FutContracts) * pair.FutMarkPx * pair.FutPointVal * futSideCost
		}
	}
	spotTaxable := p.AnnualSpotPnL + (fundExit - p.FundBasisRUB) + (stockExit - stockBasis)
	futTaxable := p.AnnualFutPnL - futCloseFees
	if totalTaxable := spotTaxable + futTaxable; totalTaxable > 0 {
		deferredTax = totalTaxable * p.TaxRate
	}
	nlv = p.CashRUB + fundExit + stockExit + p.receivablesRUB() - futCloseFees - deferredTax
	return nlv, deferredTax
}

// VerifyBalance сверяет бухгалтерское тождество баланса с точностью до 0.01 ₽:
// InitialCapital + FundGross - (FundFees + ExitFundFee) + ClosedPairs + OpenPairsNet - PaidTax - DeferredTax == LastNLV.
func (p *PaperPortfolio) VerifyBalance(stockSideCost, futSideCost float64) (float64, error) {
	if p.LastDate == "" {
		return 0, nil
	}
	exitFundFee := float64(p.FundUnits) * p.FundLastPrice * p.FundFee
	var closedSum float64
	for _, cp := range p.ClosedPairs {
		closedSum += cp.PairPnL
	}
	var openNet float64
	for _, op := range p.OpenPairs {
		stockExit := float64(op.StockQty) * op.StockLastPx * (1 - stockSideCost)
		futCloseFee := float64(op.FutContracts) * op.FutMarkPx * op.FutPointVal * futSideCost
		openNet += (stockExit - op.StockBasis) + op.FutVM - op.FutFees - futCloseFee + op.NetDivRUB
	}
	reconstructed := p.InitialCapital + p.FundGrossRUB - (p.FundFeesRUB + exitFundFee) + closedSum + openNet - p.PaidTaxRUB - p.LastDeferredTx
	diff := math.Abs(reconstructed - p.LastNLV)
	if diff > 0.02 {
		return diff, fmt.Errorf("dividend paper balance mismatch in %s: reconstructed=%.4f nlv=%.4f diff=%.4f",
			p.Name, reconstructed, p.LastNLV, diff)
	}
	return diff, nil
}

// Summary формирует сводные метрики портфеля.
func (p *PaperPortfolio) Summary(stockSideCost, futSideCost float64) PortfolioSummary {
	diff, err := p.VerifyBalance(stockSideCost, futSideCost)
	wins := 0
	for _, cp := range p.ClosedPairs {
		if cp.PairPnL > 0 {
			wins++
		}
	}
	profit := p.LastNLV - p.InitialCapital
	retPct := 0.0
	if p.InitialCapital > 0 {
		retPct = (profit / p.InitialCapital) * 100
	}
	return PortfolioSummary{
		Name:             p.Name,
		Kind:             string(p.Kind),
		FundTicker:       p.FundTicker,
		InitialRUB:       p.InitialCapital,
		NLV:              math.Round(p.LastNLV*100) / 100,
		ProfitRUB:        math.Round(profit*100) / 100,
		ReturnPct:        math.Round(retPct*100) / 100,
		MaxDrawdownPct:   math.Round(p.MaxDrawdown*10000) / 100,
		CashRUB:          math.Round(p.CashRUB*100) / 100,
		FundUnits:        p.FundUnits,
		ReceivablesRUB:   math.Round(p.receivablesRUB()*100) / 100,
		OpenPairs:        len(p.OpenPairs),
		ClosedPairs:      len(p.ClosedPairs),
		Wins:             wins,
		MinBufferPct:     math.Round(p.MinBufferRatio*10000) / 100,
		BufferBreaches:   p.BufferBreaches,
		ReconcileDiffRUB: math.Round(diff*10000) / 10000,
		ReconciledOK:     err == nil,
	}
}

type paperFile struct {
	Version    int                        `json:"version"`
	UpdatedAt  string                     `json:"updated_at"`
	Portfolios map[string]*PaperPortfolio `json:"portfolios"`
}

// PaperStore управляет набором параллельных виртуальных портфелей с сохранением на диск.
type PaperStore struct {
	mu         sync.RWMutex
	path       string
	portfolios map[string]*PaperPortfolio
}

// OpenPaperStore загружает существующее состояние бумажных портфелей или создаёт дефолтный набор.
func OpenPaperStore(path string) (*PaperStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("dividend: paper store path is required")
	}
	ps := &PaperStore{
		path:       path,
		portfolios: defaultPortfolios(),
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ps, nil
		}
		return nil, fmt.Errorf("dividend: read paper store %s: %w", path, err)
	}
	var pf paperFile
	if err := json.Unmarshal(raw, &pf); err != nil {
		return nil, fmt.Errorf("dividend: decode paper store %s: %w", path, err)
	}
	if len(pf.Portfolios) > 0 {
		for k, v := range pf.Portfolios {
			if v.OpenPairs == nil {
				v.OpenPairs = map[string]*PaperPair{}
			}
			ps.portfolios[k] = v
		}
	}
	return ps, nil
}

// StepAll синхронно обновляет все виртуальные портфели по одному рыночному снимку,
// проверяет бухгалтерское тождество каждого портфеля и атомарно сохраняет состояние.
func (ps *PaperStore) StepAll(snap MarketSnapshot, now time.Time) ([]PortfolioSummary, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	opts := snap.EvalOpts
	if opts.StockSideCost <= 0 {
		opts = DefaultEvalOptions()
	}

	names := make([]string, 0, len(ps.portfolios))
	for k := range ps.portfolios {
		names = append(names, k)
	}
	sort.Strings(names)

	summaries := make([]PortfolioSummary, 0, len(names))
	for _, name := range names {
		p := ps.portfolios[name]
		if _, ok := snap.FundPrices[p.FundTicker]; !ok {
			// Если цена конкретного бенчмарк-фонда (например LQDT) не передана, пропускаем его без сбоя остальных.
			summaries = append(summaries, p.Summary(opts.StockSideCost, opts.FutSideCost))
			continue
		}
		if err := p.Step(snap); err != nil {
			return nil, fmt.Errorf("step %s: %w", name, err)
		}
		if _, err := p.VerifyBalance(opts.StockSideCost, opts.FutSideCost); err != nil {
			return nil, err
		}
		summaries = append(summaries, p.Summary(opts.StockSideCost, opts.FutSideCost))
	}
	if err := ps.saveLocked(now.UTC().Format(time.RFC3339)); err != nil {
		return nil, err
	}
	return summaries, nil
}

// Summaries возвращает текущие метрики всех бумажных портфелей без изменения состояния.
func (ps *PaperStore) Summaries(opts EvalOptions) []PortfolioSummary {
	if opts.StockSideCost <= 0 {
		opts = DefaultEvalOptions()
	}
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	names := make([]string, 0, len(ps.portfolios))
	for k := range ps.portfolios {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]PortfolioSummary, 0, len(names))
	for _, name := range names {
		out = append(out, ps.portfolios[name].Summary(opts.StockSideCost, opts.FutSideCost))
	}
	return out
}

func (ps *PaperStore) saveLocked(ts string) error {
	if err := os.MkdirAll(filepath.Dir(ps.path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(paperFile{
		Version:    1,
		UpdatedAt:  ts,
		Portfolios: ps.portfolios,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := ps.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ps.path)
}
