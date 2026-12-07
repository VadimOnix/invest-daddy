package mcptools

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VadimOnix/invest-daddy/internal/dfa"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/signals"
)

func (h *Handlers) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Handlers) paperExtraOrders() []signals.ExtraOrder {
	if h.Cfg == nil || !h.Cfg.PaperTrading {
		return nil
	}
	h.paperMu.RLock()
	defer h.paperMu.RUnlock()
	if len(h.paperOrders) == 0 {
		return nil
	}
	out := make([]signals.ExtraOrder, 0, len(h.paperOrders))
	for _, po := range h.paperOrders {
		out = append(out, signals.ExtraOrder{
			OrderID:       po.out.OrderID,
			UID:           po.uid,
			Direction:     po.direction,
			LotsRemaining: po.lots,
			Price:         po.out.InitialPrice,
			CreatedAt:     po.createdAt,
		})
	}
	return out
}

func (h *Handlers) newScanner() *signals.Scanner {
	sc := signals.NewScanner(h.Cfg, h.CL, h.Cache, h.Risk)
	sc.ExtraOrders = h.paperExtraOrders
	return sc
}

type GetCandlesIn struct {
	ID       string `json:"id" jsonschema:"uid или тикер инструмента (для неоднозначных тикеров указывайте uid)"`
	Interval string `json:"interval" jsonschema:"интервал свечей: 1m, 5m, 15m, 1h или 1d"`
	Count    int    `json:"count,omitempty" jsonschema:"число возвращаемых свечей от 20 до 300 (по умолчанию 60)"`
}

type CandleOut struct {
	Time       string  `json:"time"`
	Open       float64 `json:"open"`
	High       float64 `json:"high"`
	Low        float64 `json:"low"`
	Close      float64 `json:"close"`
	Volume     int64   `json:"volume"`
	IsComplete bool    `json:"is_complete"`
}

type GetCandlesOut struct {
	UID               string             `json:"uid"`
	Ticker            string             `json:"ticker"`
	Name              string             `json:"name,omitempty"`
	Currency          string             `json:"currency,omitempty"`
	Lot               int32              `json:"lot,omitempty"`
	MinPriceIncrement float64            `json:"min_price_increment,omitempty"`
	Interval          string             `json:"interval"`
	Count             int                `json:"count"`
	Candles           []CandleOut        `json:"candles"`
	Indicators        signals.Indicators `json:"indicators"`
}

func (h *Handlers) GetCandles(ctx context.Context, _ *mcp.CallToolRequest, in GetCandlesIn) (*mcp.CallToolResult, GetCandlesOut, error) {
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, GetCandlesOut{}, fmt.Errorf("id must not be empty")
	}
	count := in.Count
	if count == 0 {
		count = 60
	} else if count < 20 || count > 300 {
		return nil, GetCandlesOut{}, fmt.Errorf("count must be between 20 and 300, got %d", count)
	}
	interval := strings.ToLower(strings.TrimSpace(in.Interval))
	if _, _, err := signals.ParseInterval(interval); err != nil {
		return nil, GetCandlesOut{}, err
	}

	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, GetCandlesOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	inst, ok := h.Cache.Resolve(id)
	if !ok {
		if h.Cache.IsAmbiguousTicker(id) {
			return nil, GetCandlesOut{}, fmt.Errorf("ticker %q is ambiguous (multiple instruments share it), specify exact uid", id)
		}
		return nil, GetCandlesOut{}, fmt.Errorf("instrument %q not found", id)
	}

	candles, ind, err := signals.FetchCandles(h.roCtx(ctx), h.CL.MarketData, inst, interval, count, h.now())
	if err != nil {
		return nil, GetCandlesOut{}, err
	}

	msk := signals.MoscowLocation()
	cOut := make([]CandleOut, len(candles))
	for i, c := range candles {
		cOut[i] = CandleOut{
			Time:       c.Time.In(msk).Format(time.RFC3339),
			Open:       c.Open,
			High:       c.High,
			Low:        c.Low,
			Close:      c.Close,
			Volume:     c.Volume,
			IsComplete: c.IsComplete,
		}
	}

	return nil, GetCandlesOut{
		UID:               inst.UID,
		Ticker:            inst.Ticker,
		Name:              inst.Name,
		Currency:          inst.Currency,
		Lot:               inst.Lot,
		MinPriceIncrement: minStepRUB(inst, true),
		Interval:          interval,
		Count:             len(cOut),
		Candles:           cOut,
		Indicators:        ind,
	}, nil
}

type GetMarketStatusIn struct {
	IDs []string `json:"ids,omitempty" jsonschema:"список uid или тикеров инструментов; пусто — весь INSTRUMENT_WHITELIST"`
}

type GetMarketStatusOut struct {
	Timestamp             string                     `json:"timestamp"`
	MSKTime               string                     `json:"msk_time"`
	MarketOpen            bool                       `json:"market_open"`
	SessionPhase          string                     `json:"session_phase"`
	EntryWindowOpen       bool                       `json:"entry_window_open"`
	EODFlattenWindow      bool                       `json:"eod_flatten_window"`
	MinutesToMainClose    int                        `json:"minutes_to_main_close"`
	MinutesToEveningClose int                        `json:"minutes_to_evening_close"`
	Instruments           []signals.InstrumentStatus `json:"instruments"`
}

func (h *Handlers) GetMarketStatus(ctx context.Context, _ *mcp.CallToolRequest, in GetMarketStatusIn) (*mcp.CallToolResult, GetMarketStatusOut, error) {
	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, GetMarketStatusOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}

	seen := map[string]struct{}{}
	var insts []instruments.Instrument
	add := func(inst instruments.Instrument) {
		if inst.UID == "" {
			return
		}
		if _, dup := seen[inst.UID]; !dup {
			seen[inst.UID] = struct{}{}
			insts = append(insts, inst)
		}
	}

	if len(in.IDs) > 0 {
		for _, raw := range in.IDs {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			inst, ok := h.Cache.Resolve(raw)
			if !ok {
				if h.Cache.IsAmbiguousTicker(raw) {
					return nil, GetMarketStatusOut{}, fmt.Errorf("ticker %q is ambiguous (multiple instruments share it), specify exact uid", raw)
				}
				return nil, GetMarketStatusOut{}, fmt.Errorf("instrument %q not found", raw)
			}
			add(inst)
		}
	} else {
		for item := range h.Cfg.Whitelist {
			if inst, ok := h.Cache.Resolve(item); ok {
				add(inst)
			}
		}
	}
	sort.Slice(insts, func(i, j int) bool {
		if insts[i].Ticker != insts[j].Ticker {
			return insts[i].Ticker < insts[j].Ticker
		}
		return insts[i].UID < insts[j].UID
	})

	now := h.now()
	sess := signals.EvaluateSession(now, h.Cfg.SignalEntryStartMin, h.Cfg.SignalEntryEndMin, h.Cfg.SignalEODFlattenStartMin, h.Cfg.SignalMainCloseMin)
	statuses, err := signals.FetchTradingStatuses(h.roCtx(ctx), h.CL.MarketData, insts)
	if err != nil {
		return nil, GetMarketStatusOut{}, err
	}
	sess = signals.ReconcileSessionWithBroker(sess, statuses)

	return nil, GetMarketStatusOut{
		Timestamp:             sess.Timestamp,
		MSKTime:               sess.MSKTime,
		MarketOpen:            sess.MarketOpen,
		SessionPhase:          sess.SessionPhase,
		EntryWindowOpen:       sess.EntryWindowOpen,
		EODFlattenWindow:      sess.EODFlattenWindow,
		MinutesToMainClose:    sess.MinutesToMainClose,
		MinutesToEveningClose: sess.MinutesToEveningClose,
		Instruments:           statuses,
	}, nil
}

type ScanIntradaySignalsIn struct {
	IDs []string `json:"ids,omitempty" jsonschema:"опциональный фильтр uid или тикеров; пусто — весь INSTRUMENT_WHITELIST плюс открытые позиции и заявки счёта"`
}

func (h *Handlers) ScanIntradaySignals(ctx context.Context, _ *mcp.CallToolRequest, in ScanIntradaySignalsIn) (*mcp.CallToolResult, signals.ScanResult, error) {
	res, err := h.newScanner().ScanAt(ctx, in.IDs, h.now())
	if err != nil {
		return nil, signals.ScanResult{}, err
	}
	return nil, res, nil
}

// CheckIntradaySignals возвращает компактный срез сигналов для HTTP-эндпоинта GET /signals/check.
func (h *Handlers) CheckIntradaySignals(ctx context.Context) (signals.CheckResponse, error) {
	res, err := h.newScanner().ScanAt(ctx, nil, h.now())
	if err != nil {
		return signals.CheckResponse{}, err
	}
	return res.CheckResponse, nil
}

func (h *Handlers) newDFAScanner() *dfa.Scanner {
	var usage dfa.UsageFunc
	if h.Risk != nil {
		usage = h.Risk.DFATodayUsage
	}
	return &dfa.Scanner{
		Cfg:   h.Cfg,
		CL:    h.CL,
		Cache: h.Cache,
		Usage: usage,
	}
}

// ScanDFASignals запускает полный скан «Цифрового счёта» (ALLOWED_DFA_ACCOUNT_ID) и стаканов ЦФА из DFA_WHITELIST.
func (h *Handlers) ScanDFASignals(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, dfa.ScanResult, error) {
	res, err := h.newDFAScanner().ScanAt(ctx, h.now())
	if err != nil {
		return nil, dfa.ScanResult{}, err
	}
	return nil, res, nil
}

// CheckDFASignals возвращает компактный срез сигналов ЦФА для HTTP-эндпоинта GET /dfa/check.
func (h *Handlers) CheckDFASignals(ctx context.Context) (dfa.CheckResponse, error) {
	res, err := h.newDFAScanner().ScanAt(ctx, h.now())
	if err != nil {
		return dfa.CheckResponse{}, err
	}
	return res.CheckResponse, nil
}
