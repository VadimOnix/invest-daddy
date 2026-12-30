package mcptools

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/dividend"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/signals"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func (h *Handlers) evalDividendOpts() dividend.EvalOptions {
	opts := dividend.DefaultEvalOptions()
	if h.Cfg == nil {
		return opts
	}
	if h.Cfg.DividendMinYield > 0 {
		opts.MinYield = h.Cfg.DividendMinYield
	}
	if h.Cfg.DividendMaxYield > 0 {
		opts.MaxYield = h.Cfg.DividendMaxYield
	}
	if h.Cfg.DividendMinADVRUB > 0 {
		opts.MinADVRUB = h.Cfg.DividendMinADVRUB
	}
	if h.Cfg.DividendMaxSlots > 0 {
		opts.MaxSlots = h.Cfg.DividendMaxSlots
	}
	if h.Cfg.HedgedFuturesMarginReserve > 0 {
		opts.MarginReserve = h.Cfg.HedgedFuturesMarginReserve
	}
	if h.Cfg.HedgedFuturesCashCushion >= 0 {
		opts.CashCushion = h.Cfg.HedgedFuturesCashCushion
	}
	if h.Cfg.HedgedFuturesMaxRatio > 0 {
		opts.MaxHedgeRatio = h.Cfg.HedgedFuturesMaxRatio
	}
	if h.Cfg.DividendRollDays > 0 {
		opts.RollDays = h.Cfg.DividendRollDays
	}
	if h.Cfg.DividendMinExpiryDays > 0 {
		opts.MinExpiryDays = h.Cfg.DividendMinExpiryDays
	}
	return opts
}

func (h *Handlers) ensureDividendJournal() (*dividend.JournalStore, error) {
	if h.DivJournal != nil {
		return h.DivJournal, nil
	}
	dir := "data"
	if h.Cfg != nil && strings.TrimSpace(h.Cfg.CacheDir) != "" {
		dir = h.Cfg.CacheDir
	}
	return dividend.OpenJournal(filepath.Join(dir, "dividend_journal.json"))
}

func (h *Handlers) ensureDividendPaper() (*dividend.PaperStore, error) {
	if h.DivPaper != nil {
		return h.DivPaper, nil
	}
	dir := "data"
	if h.Cfg != nil && strings.TrimSpace(h.Cfg.CacheDir) != "" {
		dir = h.Cfg.CacheDir
	}
	return dividend.OpenPaperStore(filepath.Join(dir, "dividend_paper.json"))
}

// GetFuturesMarginIn — параметры запроса живого ГО фьючерсов FORTS.
type GetFuturesMarginIn struct {
	ID string `json:"id,omitempty" jsonschema:"тикер или uid фьючерса (например MMH7, IMOEXF); пусто — автоподбор ближайшего MXI и IMOEXF"`
}

// FutureMarginInfo описывает параметры контракта и актуальное ГО из T-Invest API.
type FutureMarginInfo struct {
	UID                     string  `json:"uid"`
	Ticker                  string  `json:"ticker"`
	Name                    string  `json:"name"`
	BasicAsset              string  `json:"basic_asset,omitempty"`
	ExpirationDate          string  `json:"expiration_date,omitempty"`
	MinPriceIncrement       float64 `json:"min_price_increment"`
	MinPriceIncrementAmount float64 `json:"min_price_increment_amount"`
	PointValueRUB           float64 `json:"point_value_rub"`
	LastPrice               float64 `json:"last_price,omitempty"`
	ContractNotionalRUB     float64 `json:"contract_notional_rub,omitempty"`
	InitialMarginOnBuyRUB   float64 `json:"initial_margin_on_buy_rub"`
	InitialMarginOnSellRUB  float64 `json:"initial_margin_on_sell_rub"`
	RecommendedReserve30RUB float64 `json:"recommended_reserve_30pct_rub,omitempty"`
	IsFrontMXI              bool    `json:"is_front_mxi,omitempty"`
	NeedsRoll               bool    `json:"needs_roll,omitempty"`
}

// GetFuturesMarginOut — ответ инструмента get_futures_margin.
type GetFuturesMarginOut struct {
	AsOf           string             `json:"as_of"`
	FrontMXITicker string             `json:"front_mxi_ticker,omitempty"`
	FrontMXIUID    string             `json:"front_mxi_uid,omitempty"`
	Contracts      []FutureMarginInfo `json:"contracts"`
}

func (h *Handlers) listMXIFutures(includePerp bool) []instruments.Instrument {
	return h.Cache.Search("", "future", func(in instruments.Instrument) bool {
		if dividend.IsMXIContract(in) {
			return true
		}
		return includePerp && strings.EqualFold(in.Ticker, "IMOEXF")
	}, 100)
}

// GetFuturesMargin запрашивает актуальное ГО и шаг цены FORTS-фьючерсов через RO-токен.
func (h *Handlers) GetFuturesMargin(ctx context.Context, _ *mcp.CallToolRequest, in GetFuturesMarginIn) (*mcp.CallToolResult, GetFuturesMarginOut, error) {
	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, GetFuturesMarginOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	now := h.now()
	opts := h.evalDividendOpts()

	allFuts := h.listMXIFutures(true)
	frontMXI, hasFront := dividend.PickFrontMXI(now, allFuts, opts.MinExpiryDays)

	var targets []instruments.Instrument
	if id := strings.TrimSpace(in.ID); id != "" {
		inst, ok := h.resolveInstrument(ctx, id)
		if !ok {
			return nil, GetFuturesMarginOut{}, fmt.Errorf("future %q not found", id)
		}
		if inst.Type != "future" {
			return nil, GetFuturesMarginOut{}, fmt.Errorf("instrument %q is %q, want future", id, inst.Type)
		}
		targets = []instruments.Instrument{inst}
	} else {
		for _, f := range allFuts {
			if dividend.IsMXIContract(f) || strings.EqualFold(f.Ticker, "IMOEXF") {
				targets = append(targets, f)
			}
		}
		sort.Slice(targets, func(i, j int) bool {
			if targets[i].ExpirationDate != targets[j].ExpirationDate {
				return targets[i].ExpirationDate < targets[j].ExpirationDate
			}
			return targets[i].Ticker < targets[j].Ticker
		})
	}

	uids := make([]string, 0, len(targets))
	for _, f := range targets {
		uids = append(uids, f.UID)
	}
	lastPx := map[string]float64{}
	if len(uids) > 0 && h.CL != nil && h.CL.MarketData != nil {
		if resp, err := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: uids}); err == nil && resp != nil {
			for _, lp := range resp.GetLastPrices() {
				if v := tinvest.QuotationToFloat(lp.GetPrice()); v > 0 {
					lastPx[lp.GetInstrumentUid()] = v
				}
			}
		}
	}

	out := GetFuturesMarginOut{
		AsOf:      now.UTC().Format(time.RFC3339),
		Contracts: make([]FutureMarginInfo, 0, len(targets)),
	}
	if hasFront {
		out.FrontMXITicker = frontMXI.Ticker
		out.FrontMXIUID = frontMXI.UID
	}

	for _, f := range targets {
		step := f.MinPriceIncrement
		stepAmt := f.MinPriceIncrementAmount
		goBuy := f.InitialMarginOnBuy
		goSell := f.InitialMarginOnSell
		if h.CL != nil && h.CL.Instruments != nil {
			if mResp, err := h.CL.Instruments.GetFuturesMargin(h.roCtx(ctx), &investapi.GetFuturesMarginRequest{InstrumentId: f.UID}); err == nil && mResp != nil {
				if v := tinvest.MoneyToFloat(mResp.GetInitialMarginOnBuy()); v > 0 {
					goBuy = v
				}
				if v := tinvest.MoneyToFloat(mResp.GetInitialMarginOnSell()); v > 0 {
					goSell = v
				}
				if v := tinvest.QuotationToFloat(mResp.GetMinPriceIncrement()); v > 0 {
					step = v
				}
				if v := tinvest.QuotationToFloat(mResp.GetMinPriceIncrementAmount()); v > 0 {
					stepAmt = v
				}
			}
		}
		ptVal := 0.0
		if step > 0 && stepAmt > 0 {
			ptVal = stepAmt / step
		}
		px := lastPx[f.UID]
		notional := px * ptVal
		rec30 := math.Max(goSell, notional*opts.MarginReserve)
		out.Contracts = append(out.Contracts, FutureMarginInfo{
			UID:                     f.UID,
			Ticker:                  f.Ticker,
			Name:                    f.Name,
			BasicAsset:              f.BasicAsset,
			ExpirationDate:          f.ExpirationDate,
			MinPriceIncrement:       step,
			MinPriceIncrementAmount: stepAmt,
			PointValueRUB:           ptVal,
			LastPrice:               px,
			ContractNotionalRUB:     math.Round(notional*100) / 100,
			InitialMarginOnBuyRUB:   math.Round(goBuy*100) / 100,
			InitialMarginOnSellRUB:  math.Round(goSell*100) / 100,
			RecommendedReserve30RUB: math.Round(rec30*100) / 100,
			IsFrontMXI:              hasFront && f.UID == frontMXI.UID,
			NeedsRoll:               dividend.NeedsRoll(now, f.ExpirationDate, opts.RollDays),
		})
	}
	return nil, out, nil
}

// RecordDividendEventIn — параметры добавления/обновления события в теневом журнале.
type RecordDividendEventIn struct {
	Ticker           string  `json:"ticker" jsonschema:"тикер акции MOEX (например SBER, LKOH, HEAD)"`
	DividendRUB      float64 `json:"dividend_rub" jsonschema:"рекомендованный дивиденд в рублях на 1 акцию"`
	RecordDate       string  `json:"record_date" jsonschema:"дата закрытия реестра YYYY-MM-DD"`
	AnnouncementDate string  `json:"announcement_date,omitempty" jsonschema:"дата объявления рекомендации СД YYYY-MM-DD (по умолчанию сегодня UTC)"`
	LastBuyDate      string  `json:"last_buy_date,omitempty" jsonschema:"официальный последний день покупки YYYY-MM-DD; пусто — расчёт по T+1"`
	Status           string  `json:"status,omitempty" jsonschema:"recommended | approved | modified | cancelled | expired"`
	CancelDate       string  `json:"cancel_date,omitempty" jsonschema:"дата решения ГОСА об отмене YYYY-MM-DD (для status=cancelled)"`
	Source           string  `json:"source,omitempty" jsonschema:"источник (например e-disclosure, moex, smart-lab, dohod)"`
	SourceURL        string  `json:"source_url,omitempty" jsonschema:"ссылка на первоисточник/сообщение эмитента"`
	Notes            string  `json:"notes,omitempty" jsonschema:"дополнительные примечания"`
}

// RecordDividendEvent записывает версионированное дивидендное событие в локальный теневой журнал
// и сверяет его с T-Invest GetDividends (только RO-запрос, никаких заявок).
func (h *Handlers) RecordDividendEvent(ctx context.Context, _ *mcp.CallToolRequest, in RecordDividendEventIn) (*mcp.CallToolResult, dividend.Event, error) {
	journal, err := h.ensureDividendJournal()
	if err != nil {
		return nil, dividend.Event{}, err
	}
	_ = h.Cache.Ensure(ctx)

	ticker := strings.ToUpper(strings.TrimSpace(in.Ticker))
	var uid string
	if inst, ok := h.Cache.Resolve(ticker); ok && inst.Type == "share" {
		uid = inst.UID
	}

	// Best-effort сверка с GetDividends API брокера (только чтение).
	var brokerVerified bool
	var brokerDiv float64
	var brokerRec string
	if uid != "" && h.CL != nil && h.CL.Instruments != nil {
		if recTime, perr := time.Parse(time.DateOnly, strings.TrimSpace(in.RecordDate)); perr == nil {
			resp, derr := h.CL.Instruments.GetDividends(h.roCtx(ctx), &investapi.GetDividendsRequest{
				InstrumentId: uid,
				From:         timestamppb.New(recTime.AddDate(0, 0, -45)),
				To:           timestamppb.New(recTime.AddDate(0, 0, 45)),
			})
			if derr == nil && resp != nil {
				for _, d := range resp.GetDividends() {
					netVal := tinvest.MoneyToFloat(d.GetDividendNet())
					if netVal <= 0 {
						continue
					}
					if rd := d.GetRecordDate(); rd != nil && rd.IsValid() {
						brokerVerified = true
						brokerDiv = netVal
						brokerRec = rd.AsTime().UTC().Format(time.DateOnly)
						break
					}
				}
			}
		}
	}

	ev, err := journal.Upsert(dividend.UpsertInput{
		Ticker:            ticker,
		UID:               uid,
		DividendRUB:       in.DividendRUB,
		AnnouncementDate:  in.AnnouncementDate,
		RecordDate:        in.RecordDate,
		LastBuyDate:       in.LastBuyDate,
		Status:            dividend.EventStatus(strings.ToLower(strings.TrimSpace(in.Status))),
		CancelDate:        in.CancelDate,
		Source:            in.Source,
		SourceURL:         in.SourceURL,
		Notes:             in.Notes,
		BrokerVerified:    brokerVerified,
		BrokerDividendRUB: brokerDiv,
		BrokerRecordDate:  brokerRec,
	}, h.now())
	if err != nil {
		return nil, dividend.Event{}, err
	}
	return nil, ev, nil
}

// fetchMarketQuotesForEvents собирает честные рыночные данные (20-дн. ADV, вчерашнее закрытие,
// текущую цену и статус торгов) для акций из теневого журнала через RO-токен.
func (h *Handlers) fetchMarketQuotesForEvents(ctx context.Context, events []dividend.Event, now time.Time) map[string]dividend.MarketQuote {
	out := map[string]dividend.MarketQuote{}
	if h.CL == nil || h.CL.MarketData == nil {
		return out
	}
	byTicker := map[string]instruments.Instrument{}
	var uids []string
	for _, ev := range events {
		t := strings.ToUpper(strings.TrimSpace(ev.Ticker))
		if _, dup := byTicker[t]; dup {
			continue
		}
		var inst instruments.Instrument
		var ok bool
		if ev.UID != "" {
			inst, ok = h.resolveInstrument(ctx, ev.UID)
		}
		if !ok {
			inst, ok = h.resolveInstrument(ctx, t)
		}
		if !ok || inst.UID == "" || inst.Lot <= 0 {
			continue
		}
		byTicker[t] = inst
		uids = append(uids, inst.UID)
	}
	if len(uids) == 0 {
		return out
	}

	lastPx := map[string]float64{}
	if resp, err := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: uids}); err == nil && resp != nil {
		for _, lp := range resp.GetLastPrices() {
			if v := tinvest.QuotationToFloat(lp.GetPrice()); v > 0 {
				lastPx[lp.GetInstrumentUid()] = v
			}
		}
	}

	normalStatus := map[string]bool{}
	if resp, err := h.CL.MarketData.GetTradingStatuses(h.roCtx(ctx), &investapi.GetTradingStatusesRequest{InstrumentId: uids}); err == nil && resp != nil {
		for _, st := range resp.GetTradingStatuses() {
			ok := st.GetTradingStatus() == investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING &&
				st.GetApiTradeAvailableFlag() && st.GetLimitOrderAvailableFlag()
			normalStatus[st.GetInstrumentUid()] = ok
		}
	}

	today := now.UTC().Format(time.DateOnly)
	from := now.UTC().AddDate(0, 0, -45)
	for ticker, inst := range byTicker {
		cResp, err := h.CL.MarketData.GetCandles(h.roCtx(ctx), &investapi.GetCandlesRequest{
			InstrumentId: &inst.UID,
			From:         timestamppb.New(from),
			To:           timestamppb.New(now.UTC()),
			Interval:     investapi.CandleInterval_CANDLE_INTERVAL_DAY,
		})
		if err != nil || cResp == nil {
			continue
		}
		var priorVals []float64
		var priorClose float64
		for _, c := range cResp.GetCandles() {
			if !c.GetIsComplete() {
				continue
			}
			cd := c.GetTime().AsTime().UTC().Format(time.DateOnly)
			if cd >= today {
				continue // строго до сегодняшней сессии (zero-lookahead)
			}
			clPx := tinvest.QuotationToFloat(c.GetClose())
			if clPx <= 0 {
				continue
			}
			priorClose = clPx
			// Volume в T-Invest дневной свече в лотах -> оборот в рублях = volume * lot * close.
			priorVals = append(priorVals, float64(c.GetVolume())*float64(inst.Lot)*clPx)
		}
		if len(priorVals) == 0 || priorClose <= 0 {
			continue
		}
		if len(priorVals) > 20 {
			priorVals = priorVals[len(priorVals)-20:]
		}
		adv20 := medianFloat(priorVals)
		execPx := lastPx[inst.UID]
		if execPx <= 0 {
			execPx = priorClose
		}
		out[ticker] = dividend.MarketQuote{
			Ticker:        ticker,
			UID:           inst.UID,
			PriorClose:    priorClose,
			ExecPrice:     execPx,
			ADV20RUB:      adv20,
			Lot:           inst.Lot,
			TradingNormal: normalStatus[inst.UID],
		}
	}
	return out
}

func medianFloat(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}

// ScanDividendSignalsIn — параметры сканирования дивидендных сигналов.
type ScanDividendSignalsIn struct {
	CapitalRUB float64 `json:"capital_rub,omitempty" jsonschema:"расчётный капитал для сайзинга слота в рублях (по умолчанию 300000; например 50000, 300000, 600000)"`
}

// ScanDividendSignalsOut — ответ сканера дивидендных сигналов (только чтение + лог отказов).
type ScanDividendSignalsOut struct {
	CapitalRUB     float64                   `json:"capital_rub"`
	SlotBudgetRUB  float64                   `json:"slot_budget_rub"`
	FrontMXIPrice  float64                   `json:"front_mxi_price,omitempty"`
	FrontMXISellGO float64                   `json:"front_mxi_sell_go_rub,omitempty"`
	TotalEvents    int                       `json:"total_journal_events"`
	Evaluation     dividend.EvaluationResult `json:"evaluation"`
}

// ScanDividendSignals оценивает активные события теневого журнала против актуальных
// котировок, 20-дн. оборота и живого ГО ближайшего MXI (без выставления заявок).
func (h *Handlers) ScanDividendSignals(ctx context.Context, _ *mcp.CallToolRequest, in ScanDividendSignalsIn) (*mcp.CallToolResult, ScanDividendSignalsOut, error) {
	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, ScanDividendSignalsOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	journal, err := h.ensureDividendJournal()
	if err != nil {
		return nil, ScanDividendSignalsOut{}, err
	}
	now := h.now()
	opts := h.evalDividendOpts()
	capRUB := in.CapitalRUB
	if capRUB <= 0 && h.Cfg != nil && h.Cfg.AllowedTradeAccountID != "" && h.CL != nil && h.CL.Operations != nil {
		if snap, serr := h.buildSnapshot(ctx, h.Cfg.AllowedTradeAccountID); serr == nil && snap.TotalRUB > 0 {
			capRUB = snap.TotalRUB
		}
	}
	if capRUB <= 0 {
		capRUB = 300_000
	}
	slotBudget := capRUB / float64(opts.MaxSlots)

	events := journal.List()
	quotes := h.fetchMarketQuotesForEvents(ctx, events, now)

	allFuts := h.listMXIFutures(false)
	front, hasFront := dividend.PickFrontMXI(now, allFuts, opts.MinExpiryDays)
	var frontPtr *instruments.Instrument
	var mxiPx, mxiGO float64
	if hasFront {
		frontPtr = &front
		mxiGO = front.InitialMarginOnSell
		if h.CL != nil && h.CL.MarketData != nil {
			if lpResp, err := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: []string{front.UID}}); err == nil && lpResp != nil {
				for _, lp := range lpResp.GetLastPrices() {
					if v := tinvest.QuotationToFloat(lp.GetPrice()); v > 0 {
						mxiPx = v
					}
				}
			}
		}
		if h.CL != nil && h.CL.Instruments != nil {
			if mResp, err := h.CL.Instruments.GetFuturesMargin(h.roCtx(ctx), &investapi.GetFuturesMarginRequest{InstrumentId: front.UID}); err == nil && mResp != nil {
				if v := tinvest.MoneyToFloat(mResp.GetInitialMarginOnSell()); v > 0 {
					mxiGO = v
				}
			}
		}
	}

	eval := dividend.EvaluateCandidates(now, events, quotes, frontPtr, mxiPx, mxiGO, slotBudget, opts)
	for _, rej := range eval.Rejections {
		_ = journal.RecordRejection(rej, now)
	}
	return nil, ScanDividendSignalsOut{
		CapitalRUB:     capRUB,
		SlotBudgetRUB:  slotBudget,
		FrontMXIPrice:  mxiPx,
		FrontMXISellGO: mxiGO,
		TotalEvents:    len(events),
		Evaluation:     eval,
	}, nil
}

// DividendPaperStepIn — параметры просмотра или шага бумажного симулятора.
type DividendPaperStepIn struct {
	Step bool `json:"step,omitempty" jsonschema:"false (по умолчанию) — показать текущие метрики всех бумажных портфелей; true — выполнить шаг симуляции за текущую дату по рыночным ценам RO-API"`
}

// DividendPaperStepOut — отчёт по всем параллельным бумажным портфелям (P5/C4/SBFR/LQDT/TMON@).
type DividendPaperStepOut struct {
	AsOf       string                      `json:"as_of"`
	Stepped    bool                        `json:"stepped"`
	Portfolios []dividend.PortfolioSummary `json:"portfolios"`
}

// DividendPaperStep возвращает состояние или продвигает параллельные бумажные портфели
// (P5_POST_50K, P5_POST_300K, C4_POST_300K, C4_PRE_300K, C4_POST_600K, SBFR, LQDT, TMON@)
// без единой торговой заявки на биржу.
func (h *Handlers) DividendPaperStep(ctx context.Context, _ *mcp.CallToolRequest, in DividendPaperStepIn) (*mcp.CallToolResult, DividendPaperStepOut, error) {
	paper, err := h.ensureDividendPaper()
	if err != nil {
		return nil, DividendPaperStepOut{}, err
	}
	now := h.now()
	opts := h.evalDividendOpts()

	if !in.Step {
		return nil, DividendPaperStepOut{
			AsOf:       now.UTC().Format(time.RFC3339),
			Stepped:    false,
			Portfolios: paper.Summaries(opts),
		}, nil
	}

	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, DividendPaperStepOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	journal, err := h.ensureDividendJournal()
	if err != nil {
		return nil, DividendPaperStepOut{}, err
	}
	events := journal.List()
	quotes := h.fetchMarketQuotesForEvents(ctx, events, now)

	// Собираем живые цены защитных фондов (SBFR, LQDT, TMON@) и фьючерсов MXI.
	fundUIDs := map[string]string{
		"SBFR":  "d608ce11-401c-4052-9aba-c72d61146337",
		"LQDT":  "a240edc6-a605-44b3-9801-37b9f7c3d1ff",
		"TMON@": "498ec3ff-ef27-4729-9703-a5aac48d5789",
	}
	var priceQueryUIDs []string
	uidToFund := map[string]string{}
	for name, defaultUID := range fundUIDs {
		uid := defaultUID
		if inst, ok := h.Cache.Resolve(name); ok && inst.UID != "" {
			uid = inst.UID
		}
		priceQueryUIDs = append(priceQueryUIDs, uid)
		uidToFund[uid] = name
	}

	allFuts := h.listMXIFutures(false)
	front, hasFront := dividend.PickFrontMXI(now, allFuts, opts.MinExpiryDays)
	var frontPtr *instruments.Instrument
	if hasFront {
		frontPtr = &front
	}
	uidToFut := map[string]instruments.Instrument{}
	for _, f := range allFuts {
		if dividend.IsMXIContract(f) {
			priceQueryUIDs = append(priceQueryUIDs, f.UID)
			uidToFut[f.UID] = f
		}
	}

	fundPrices := map[string]float64{}
	futPrices := map[string]float64{}
	futGO := map[string]float64{}
	if len(priceQueryUIDs) > 0 && h.CL != nil && h.CL.MarketData != nil {
		if resp, lerr := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: priceQueryUIDs}); lerr == nil && resp != nil {
			for _, lp := range resp.GetLastPrices() {
				px := tinvest.QuotationToFloat(lp.GetPrice())
				if px <= 0 {
					continue
				}
				if fn, ok := uidToFund[lp.GetInstrumentUid()]; ok {
					fundPrices[fn] = px
				}
				if fi, ok := uidToFut[lp.GetInstrumentUid()]; ok {
					futPrices[fi.Ticker] = px
					futGO[fi.Ticker] = fi.InitialMarginOnSell
				}
			}
		}
	}
	if frontPtr != nil && h.CL != nil && h.CL.Instruments != nil {
		if mResp, merr := h.CL.Instruments.GetFuturesMargin(h.roCtx(ctx), &investapi.GetFuturesMarginRequest{InstrumentId: frontPtr.UID}); merr == nil && mResp != nil {
			if v := tinvest.MoneyToFloat(mResp.GetInitialMarginOnSell()); v > 0 {
				futGO[frontPtr.Ticker] = v
			}
		}
	}

	summaries, err := paper.StepAll(dividend.MarketSnapshot{
		Date:        now.UTC().Format(time.DateOnly),
		FundPrices:  fundPrices,
		StockQuotes: quotes,
		FutPrices:   futPrices,
		FutSellGO:   futGO,
		FrontMXI:    frontPtr,
		Events:      events,
		EvalOpts:    opts,
	}, now)
	if err != nil {
		return nil, DividendPaperStepOut{}, err
	}
	return nil, DividendPaperStepOut{
		AsOf:       now.UTC().Format(time.RFC3339),
		Stepped:    true,
		Portfolios: summaries,
	}, nil
}

// SyncBrokerDividendsIn — параметры синхронизации календаря дивидендов через GetDividends брокера.
type SyncBrokerDividendsIn struct {
	Tickers      []string `json:"tickers,omitempty" jsonschema:"опциональный список тикеров/UID акций; пусто — все акции из INSTRUMENT_WHITELIST"`
	LookaheadDay int      `json:"lookahead_days,omitempty" jsonschema:"горизонт сканирования вперёд в календарных днях (по умолчанию 180)"`
}

// SyncBrokerDividendsOut — итог синхронизации официальных дивидендов брокера в dividend_journal.json.
type SyncBrokerDividendsOut struct {
	AsOf           string           `json:"as_of"`
	CheckedShares  int              `json:"checked_shares"`
	Added          int              `json:"added"`
	Updated        int              `json:"updated"`
	Unchanged      int              `json:"unchanged"`
	Mismatches     int              `json:"mismatches"`
	Errors         int              `json:"errors"`
	ActiveUpcoming []dividend.Event `json:"active_upcoming"`
}

// SyncBrokerDividends опрашивает Instruments.GetDividends по разрешённым акциям (только RO-токен),
// добавляет новые предстоящие выплаты и кросс-проверяет уже записанные события (фиксируя отмены и расхождения).
// Исходную дату объявления уже записанных событий не перетирает (сохраняет zero-lookahead).
func (h *Handlers) SyncBrokerDividends(ctx context.Context, _ *mcp.CallToolRequest, in SyncBrokerDividendsIn) (*mcp.CallToolResult, SyncBrokerDividendsOut, error) {
	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, SyncBrokerDividendsOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	journal, err := h.ensureDividendJournal()
	if err != nil {
		return nil, SyncBrokerDividendsOut{}, err
	}
	now := h.now()
	today := now.UTC().Format(time.DateOnly)
	lookahead := in.LookaheadDay
	if lookahead <= 0 {
		lookahead = 180
	}

	var targets []instruments.Instrument
	seen := map[string]struct{}{}
	addTarget := func(raw string) {
		inst, ok := h.resolveInstrument(ctx, raw)
		if !ok || inst.UID == "" || inst.Type != "share" || !isRUBOrEmpty(inst.Currency) {
			return
		}
		if _, dup := seen[inst.UID]; dup {
			return
		}
		seen[inst.UID] = struct{}{}
		targets = append(targets, inst)
	}
	if len(in.Tickers) > 0 {
		for _, t := range in.Tickers {
			addTarget(t)
		}
	} else if h.Cfg != nil {
		for item := range h.Cfg.Whitelist {
			addTarget(item)
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Ticker < targets[j].Ticker })

	out := SyncBrokerDividendsOut{
		AsOf:           now.UTC().Format(time.RFC3339),
		CheckedShares:  len(targets),
		ActiveUpcoming: []dividend.Event{},
	}
	if h.CL == nil || h.CL.Instruments == nil {
		return nil, out, nil
	}

	from := timestamppb.New(now.UTC().AddDate(0, 0, -7))
	to := timestamppb.New(now.UTC().AddDate(0, 0, lookahead))

	for _, inst := range targets {
		resp, derr := h.CL.Instruments.GetDividends(h.roCtx(ctx), &investapi.GetDividendsRequest{
			InstrumentId: inst.UID,
			From:         from,
			To:           to,
		})
		if derr != nil || resp == nil {
			out.Errors++
			continue
		}
		for _, d := range resp.GetDividends() {
			if d == nil || d.GetRecordDate() == nil || !d.GetRecordDate().IsValid() {
				continue
			}
			divCur := d.GetDividendNet().GetCurrency()
			if !isRUBOrEmpty(divCur) {
				continue
			}
			netVal := tinvest.MoneyToFloat(d.GetDividendNet())
			isCancelled := strings.EqualFold(strings.TrimSpace(d.GetDividendType()), "Cancelled")
			if netVal <= 0 && !isCancelled {
				continue
			}
			recDate := d.GetRecordDate().AsTime().UTC().Format(time.DateOnly)
			if recDate < today {
				continue
			}
			var lastBuy string
			if lb := d.GetLastBuyDate(); lb != nil && lb.IsValid() {
				lbStr := lb.AsTime().UTC().Format(time.DateOnly)
				if lbStr <= recDate {
					lastBuy = lbStr
				}
			}
			evID := dividend.EventID(inst.Ticker, recDate)
			existing, exists := journal.Get(evID)
			if exists {
				// Не перетираем исходную AnnouncementDate и не сбрасываем StatusCancelled.
				desiredStatus := existing.Status
				if isCancelled {
					desiredStatus = dividend.StatusCancelled
				}
				desiredLastBuy := existing.LastBuyDate
				if lastBuy != "" {
					desiredLastBuy = lastBuy
				}
				needUpdate := !existing.BrokerVerified ||
					math.Abs(existing.BrokerDividendRUB-netVal) > 1e-6 ||
					existing.BrokerRecordDate != recDate ||
					existing.Status != desiredStatus ||
					(lastBuy != "" && (!existing.LastBuyOfficial || existing.LastBuyDate != lastBuy))
				if !needUpdate {
					out.Unchanged++
					continue
				}
				ev, uerr := journal.Upsert(dividend.UpsertInput{
					Ticker:            inst.Ticker,
					UID:               inst.UID,
					DividendRUB:       existing.DividendRUB,
					AnnouncementDate:  existing.AnnouncementDate,
					RecordDate:        recDate,
					LastBuyDate:       desiredLastBuy,
					Status:            desiredStatus,
					CancelDate:        existing.CancelDate,
					Source:            existing.Source,
					SourceURL:         existing.SourceURL,
					Notes:             existing.Notes,
					BrokerVerified:    true,
					BrokerDividendRUB: netVal,
					BrokerRecordDate:  recDate,
				}, now)
				if uerr == nil {
					out.Updated++
					if ev.BrokerMismatch != "" {
						out.Mismatches++
					}
				}
				continue
			}

			// Новое событие, обнаруженное в официальном календаре брокера.
			annDate := today
			if dd := d.GetDeclaredDate(); dd != nil && dd.IsValid() {
				ddStr := dd.AsTime().UTC().Format(time.DateOnly)
				if ddStr <= today {
					annDate = ddStr
				}
			}
			st := dividend.StatusRecommended
			if isCancelled {
				st = dividend.StatusCancelled
			}
			ev, uerr := journal.Upsert(dividend.UpsertInput{
				Ticker:            inst.Ticker,
				UID:               inst.UID,
				DividendRUB:       netVal,
				AnnouncementDate:  annDate,
				RecordDate:        recDate,
				LastBuyDate:       lastBuy,
				Status:            st,
				Source:            "tinvest_api",
				Notes:             strings.TrimSpace(d.GetDividendType() + " " + d.GetRegularity()),
				BrokerVerified:    true,
				BrokerDividendRUB: netVal,
				BrokerRecordDate:  recDate,
			}, now)
			if uerr == nil {
				out.Added++
				if ev.BrokerMismatch != "" {
					out.Mismatches++
				}
			}
		}
	}

	for _, ev := range journal.List() {
		if ev.ExDate >= today && ev.Status != dividend.StatusExpired {
			out.ActiveUpcoming = append(out.ActiveUpcoming, ev)
		}
	}
	return nil, out, nil
}

// CheckDividendSignals собирает компактный живой срез счёта C4 Post (ALLOWED_TRADE_ACCOUNT_ID)
// и журнала дивидендов для HTTP-эндпоинта GET /dividend/check (zero-token пречек Orca).
func (h *Handlers) CheckDividendSignals(ctx context.Context) (dividend.LiveCheckResult, error) {
	now := h.now()
	mskNow := now.In(signals.MoscowLocation())
	opts := h.evalDividendOpts()

	sess := signals.EvaluateSession(now, h.Cfg.SignalEntryStartMin, h.Cfg.SignalEntryEndMin, h.Cfg.SignalEODFlattenStartMin, h.Cfg.SignalMainCloseMin)
	if h.Cfg == nil || strings.TrimSpace(h.Cfg.AllowedTradeAccountID) == "" {
		return dividend.EvaluateLivePortfolio(dividend.LiveCheckInput{
			Now:          now,
			MSKHour:      mskNow.Hour(),
			MSKMinute:    mskNow.Minute(),
			MarketOpen:   false,
			SessionPhase: sess.SessionPhase,
			EvalOpts:     opts,
		}, sess.MSKTime), nil
	}

	if err := h.Cache.Ensure(ctx); err != nil {
		return dividend.LiveCheckResult{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	journal, err := h.ensureDividendJournal()
	if err != nil {
		return dividend.LiveCheckResult{}, err
	}
	events := journal.List()

	// Выбираем рабочий квартальный фьючерс MXI и парковочный БПИФ (SBFR).
	allFuts := h.listMXIFutures(false)
	front, hasFront := dividend.PickFrontMXI(now, allFuts, opts.MinExpiryDays)
	var frontPtr *instruments.Instrument
	if hasFront {
		frontPtr = &front
	}

	parkUID := strings.TrimSpace(h.Cfg.CashParkingUID)
	if parkUID == "" {
		parkUID = strings.TrimSpace(h.Cfg.DividendParkingUID)
	}
	var parkInst instruments.Instrument
	var hasParkInst bool
	if parkUID != "" {
		parkInst, hasParkInst = h.resolveInstrument(ctx, parkUID)
	}

	// Сверяем расписание MOEX с фактическим торговым статусом опорных инструментов
	// (исключаем ложные запуски в праздничные будние дни РФ).
	var probeInsts []instruments.Instrument
	if hasParkInst {
		probeInsts = append(probeInsts, parkInst)
	}
	if frontPtr != nil {
		probeInsts = append(probeInsts, *frontPtr)
	}
	if len(probeInsts) == 0 {
		for item := range h.Cfg.Whitelist {
			if inst, ok := h.Cache.Resolve(item); ok && inst.Type == "share" {
				probeInsts = append(probeInsts, inst)
				break
			}
		}
	}
	if sess.MarketOpen && len(probeInsts) > 0 && h.CL != nil && h.CL.MarketData != nil {
		if statuses, serr := signals.FetchTradingStatuses(h.roCtx(ctx), h.CL.MarketData, probeInsts); serr == nil && len(statuses) > 0 {
			sess = signals.ReconcileSessionWithBroker(sess, statuses)
		}
	}

	acctID := h.Cfg.AllowedTradeAccountID
	pf, err := h.CL.Operations.GetPortfolio(h.roCtx(ctx), &investapi.PortfolioRequest{
		AccountId: acctID,
		Currency:  investapi.PortfolioRequest_RUB.Enum(),
	})
	if err != nil {
		return dividend.LiveCheckResult{}, fmt.Errorf("get portfolio: %w", err)
	}
	pos, err := h.CL.Operations.GetPositions(h.roCtx(ctx), &investapi.PositionsRequest{AccountId: acctID})
	if err != nil {
		return dividend.LiveCheckResult{}, fmt.Errorf("get positions: %w", err)
	}
	if pos.GetLimitsLoadingInProgress() {
		return dividend.LiveCheckResult{}, fmt.Errorf("broker positions limits loading in progress")
	}
	ordsResp, err := h.CL.Orders.GetOrders(h.roCtx(ctx), &investapi.GetOrdersRequest{AccountId: acctID})
	if err != nil {
		return dividend.LiveCheckResult{}, fmt.Errorf("get orders: %w", err)
	}

	// Свободные рубли (за вычетом заблокированных) и доступные лоты бумаг/фьючерсов.
	var freeRUB, blockedRUB float64
	for _, m := range pos.GetMoney() {
		if strings.EqualFold(m.GetCurrency(), "rub") {
			freeRUB += tinvest.MoneyToFloat(m)
		}
	}
	for _, m := range pos.GetBlocked() {
		if strings.EqualFold(m.GetCurrency(), "rub") {
			blockedRUB += tinvest.MoneyToFloat(m)
		}
	}
	freeRUB -= blockedRUB
	if freeRUB < 0 {
		freeRUB = 0
	}

	availSecLots := map[string]int64{}
	for _, s := range pos.GetSecurities() {
		if inst, ok := h.resolveInstrument(ctx, s.GetInstrumentUid()); ok && inst.Lot > 0 {
			availSecLots[s.GetInstrumentUid()] = s.GetBalance() / int64(inst.Lot)
		}
	}
	futBalance := map[string]int64{}
	for _, fp := range pos.GetFutures() {
		if fp.GetInstrumentUid() != "" && fp.GetBalance() != 0 {
			futBalance[fp.GetInstrumentUid()] = fp.GetBalance()
		}
	}

	// Индексируем релевантные события журнала по каноническому эмитенту для привязки к открытым акциям.
	today := now.UTC().Format(time.DateOnly)
	bestEvByIssuer := map[string]dividend.Event{}
	for _, ev := range events {
		if ev.Status == dividend.StatusExpired {
			continue
		}
		iss := dividend.CanonicalIssuer(ev.Ticker)
		prev, ok := bestEvByIssuer[iss]
		if !ok {
			bestEvByIssuer[iss] = ev
			continue
		}
		// Предпочитаем отменённые или ближайшие активные события вокруг текущей даты.
		prevPast := prev.ExDate < today
		curPast := ev.ExDate < today
		if prevPast && !curPast {
			bestEvByIssuer[iss] = ev
		} else if prevPast == curPast && ev.RecordDate < prev.RecordDate {
			bestEvByIssuer[iss] = ev
		}
	}

	// Собираем текущие акции, парковочный БПИФ и цены.
	var positionsSum float64
	var shares []dividend.LiveSharePosition
	var parkedValueRUB, parkedPrice float64
	var parkedAvailLots int64
	priceUIDs := map[string]struct{}{}
	if hasParkInst {
		priceUIDs[parkInst.UID] = struct{}{}
	}
	if frontPtr != nil {
		priceUIDs[frontPtr.UID] = struct{}{}
	}
	for uid := range futBalance {
		priceUIDs[uid] = struct{}{}
	}

	for _, p := range pf.GetPositions() {
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		cur := tinvest.MoneyToFloat(p.GetCurrentPrice())
		curCur := p.GetCurrentPrice().GetCurrency()
		if isRUBCashPosition(p) {
			if cur == 0 {
				cur = 1.0
				curCur = "rub"
			}
			if qty > 0 {
				positionsSum += qty * cur
			}
			continue
		}
		inst, hasInst := h.resolveInstrument(ctx, p.GetInstrumentUid())
		isFut := strings.EqualFold(p.GetInstrumentType(), "futures") || (hasInst && inst.Type == "future")
		if isFut {
			if qty != 0 {
				if _, exists := futBalance[p.GetInstrumentUid()]; !exists {
					futBalance[p.GetInstrumentUid()] = int64(math.Round(qty))
				}
				priceUIDs[p.GetInstrumentUid()] = struct{}{}
			}
			continue
		}
		if !isRUBOrEmpty(curCur) {
			continue
		}
		nkd := tinvest.MoneyToFloat(p.GetCurrentNkd())
		val := qty*cur + qty*nkd
		if val > 0 {
			positionsSum += val
		}
		if parkUID != "" && strings.EqualFold(p.GetInstrumentUid(), parkUID) {
			parkedValueRUB = val
			if cur > 0 {
				parkedPrice = cur
			}
			parkedAvailLots = availSecLots[p.GetInstrumentUid()]
			continue
		}
		if (strings.EqualFold(p.GetInstrumentType(), "share") || (hasInst && inst.Type == "share")) && qty > 0 {
			ticker := p.GetTicker()
			var lot int32 = 1
			if hasInst {
				if inst.Ticker != "" {
					ticker = inst.Ticker
				}
				if inst.Lot > 0 {
					lot = inst.Lot
				}
			}
			sp := dividend.LiveSharePosition{
				UID:           p.GetInstrumentUid(),
				Ticker:        ticker,
				Issuer:        dividend.CanonicalIssuer(ticker),
				Lot:           lot,
				AvailableLots: availSecLots[p.GetInstrumentUid()],
				Quantity:      qty,
				AvgPrice:      tinvest.MoneyToFloat(p.GetAveragePositionPrice()),
				CurrentPrice:  cur,
				ValueRUB:      math.Round(val*100) / 100,
			}
			if ev, ok := bestEvByIssuer[sp.Issuer]; ok {
				sp.EventID = ev.ID
				sp.RecordDate = ev.RecordDate
				sp.ExDate = ev.ExDate
				sp.EventStatus = ev.Status
				sp.BrokerMismatch = ev.BrokerMismatch
			}
			shares = append(shares, sp)
		}
	}
	totalRUB := portfolioTotalRUB(pf, positionsSum)

	// Живые последние цены парковочного БПИФ, открытых фьючерсов и front MXI.
	lastPx := map[string]float64{}
	if len(priceUIDs) > 0 && h.CL != nil && h.CL.MarketData != nil {
		uids := make([]string, 0, len(priceUIDs))
		for u := range priceUIDs {
			uids = append(uids, u)
		}
		if lpResp, lerr := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: uids}); lerr == nil && lpResp != nil {
			for _, lp := range lpResp.GetLastPrices() {
				if v := tinvest.QuotationToFloat(lp.GetPrice()); v > 0 {
					lastPx[lp.GetInstrumentUid()] = v
				}
			}
		}
	}
	if hasParkInst && lastPx[parkInst.UID] > 0 {
		parkedPrice = lastPx[parkInst.UID]
	}

	var mxiPx, mxiGO float64
	if frontPtr != nil {
		mxiPx = lastPx[frontPtr.UID]
		mxiGO = frontPtr.InitialMarginOnSell
		if h.CL != nil && h.CL.Instruments != nil {
			if mResp, merr := h.CL.Instruments.GetFuturesMargin(h.roCtx(ctx), &investapi.GetFuturesMarginRequest{InstrumentId: frontPtr.UID}); merr == nil && mResp != nil {
				if v := tinvest.MoneyToFloat(mResp.GetInitialMarginOnSell()); v > 0 {
					mxiGO = v
				}
			}
		}
	}

	var futures []dividend.LiveFuturePosition
	for uid, signedLots := range futBalance {
		if signedLots == 0 {
			continue
		}
		inst, hasInst := h.resolveInstrument(ctx, uid)
		ptVal := 1.0
		var ticker, exp string
		if hasInst {
			ticker = inst.Ticker
			exp = inst.ExpirationDate
			if v := inst.PointValueRUB(); v > 0 {
				ptVal = v
			}
		}
		px := lastPx[uid]
		notional := math.Abs(float64(signedLots)) * px * ptVal
		futures = append(futures, dividend.LiveFuturePosition{
			UID:            uid,
			Ticker:         ticker,
			ExpirationDate: exp,
			SignedLots:     signedLots,
			CurrentPrice:   px,
			PointValueRUB:  ptVal,
			NotionalRUB:    math.Round(notional*100) / 100,
			NeedsRoll:      dividend.NeedsRoll(now, exp, opts.RollDays),
		})
	}
	sort.Slice(futures, func(i, j int) bool { return futures[i].Ticker < futures[j].Ticker })
	sort.Slice(shares, func(i, j int) bool { return shares[i].Ticker < shares[j].Ticker })

	var activeOrders []dividend.LiveOrder
	for _, o := range ordsResp.GetOrders() {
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
		ticker := ""
		if inst, ok := h.resolveInstrument(ctx, o.GetInstrumentUid()); ok {
			ticker = inst.Ticker
		}
		activeOrders = append(activeOrders, dividend.LiveOrder{
			OrderID:       o.GetOrderId(),
			InstrumentUID: o.GetInstrumentUid(),
			Ticker:        ticker,
			Direction:     o.GetDirection().String(),
			Status:        o.GetExecutionReportStatus().String(),
			LotsRemaining: rem,
			InitialPrice:  tinvest.MoneyToFloat(o.GetInitialSecurityPrice()),
		})
	}

	// Загружаем котировки и ADV20 для активных кандидатов только когда рынок открыт.
	var quotes map[string]dividend.MarketQuote
	if sess.MarketOpen && len(events) > 0 {
		quotes = h.fetchMarketQuotesForEvents(ctx, events, now)
	}

	tradingAllowed, blockedReason := h.Cfg.TradingAllowed()
	ordersUsed, turnoverUsed := 0, 0.0
	if h.Risk != nil {
		ordersUsed, turnoverUsed = h.Risk.TodayUsage()
	}
	ordersRem := h.Cfg.MaxOrdersPerDay - ordersUsed
	if ordersRem < 0 {
		ordersRem = 0
	}
	turnoverRem := h.Cfg.MaxTurnoverPerDay - turnoverUsed
	if turnoverRem < 0 {
		turnoverRem = 0
	}

	var parkedTicker string
	var parkedLot int32 = 1
	if hasParkInst {
		parkedTicker = parkInst.Ticker
		if parkInst.Lot > 0 {
			parkedLot = parkInst.Lot
		}
	}

	return dividend.EvaluateLivePortfolio(dividend.LiveCheckInput{
		Now:                    now,
		MSKHour:                mskNow.Hour(),
		MSKMinute:              mskNow.Minute(),
		MarketOpen:             sess.MarketOpen,
		SessionPhase:           sess.SessionPhase,
		EntryWindowOpen:        sess.EntryWindowOpen,
		TradingAllowed:         tradingAllowed,
		TradingBlockedReason:   blockedReason,
		AllowHedgedFutures:     h.Cfg.AllowHedgedFutures,
		AccountID:              acctID,
		TotalRUB:               totalRUB,
		FreeRUB:                freeRUB,
		ParkedUID:              parkUID,
		ParkedTicker:           parkedTicker,
		ParkedLot:              parkedLot,
		ParkedAvailableLots:    parkedAvailLots,
		ParkedPrice:            parkedPrice,
		ParkedValueRUB:         parkedValueRUB,
		ParkingBufferRUB:       h.Cfg.CashParkingBufferRUB,
		ParkingMinSweepRUB:     h.Cfg.CashParkingMinSweepRUB,
		ParkingFeeBps:          h.Cfg.CashParkingFeeBps,
		OrdersRemainingToday:   ordersRem,
		TurnoverRemainingToday: turnoverRem,
		SharePositions:         shares,
		FuturePositions:        futures,
		OpenOrders:             activeOrders,
		FrontMXI:               frontPtr,
		FrontMXIPrice:          mxiPx,
		FrontMXISellGO:         mxiGO,
		Events:                 events,
		Quotes:                 quotes,
		EvalOpts:               opts,
	}, sess.MSKTime), nil
}
