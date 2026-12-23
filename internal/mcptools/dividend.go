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

// GetFuturesMargin запрашивает актуальное ГО и шаг цены FORTS-фьючерсов через RO-токен.
func (h *Handlers) GetFuturesMargin(ctx context.Context, _ *mcp.CallToolRequest, in GetFuturesMarginIn) (*mcp.CallToolResult, GetFuturesMarginOut, error) {
	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, GetFuturesMarginOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	now := h.now()
	opts := h.evalDividendOpts()

	allFuts := h.Cache.Search("", "future", nil, 100)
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
	if capRUB <= 0 {
		capRUB = 300_000
	}
	slotBudget := capRUB / float64(opts.MaxSlots)

	events := journal.List()
	quotes := h.fetchMarketQuotesForEvents(ctx, events, now)

	allFuts := h.Cache.Search("", "future", nil, 100)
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

	allFuts := h.Cache.Search("", "future", nil, 100)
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
