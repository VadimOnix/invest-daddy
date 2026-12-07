package mcptools

import (
	"context"
	"fmt"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybitrisk"
	"github.com/VadimOnix/invest-daddy/internal/bybitstrategy"
	"github.com/VadimOnix/invest-daddy/internal/config"
)

// BybitHandlers — обработчики MCP-инструментов и HTTP-пречека для Bybit V5 (UTA).
type BybitHandlers struct {
	Cfg     *config.BybitConfig
	Client  *bybit.Client
	Cache   *bybit.InstrumentCache
	Risk    *bybitrisk.Engine
	Paper   *bybitrisk.PaperBroker
	Scanner *bybitstrategy.Scanner

	tradeMu  sync.Mutex
	uidMu    sync.Mutex
	cachedID string
}

// TradeMutex возвращает общий мьютекс сериализации торговых операций Bybit.
func (b *BybitHandlers) TradeMutex() *sync.Mutex { return &b.tradeMu }

// resolveAccountUID кэширует UID аккаунта из /v5/user/query-api для проверки BYBIT_ALLOWED_UID.
func (b *BybitHandlers) resolveAccountUID(ctx context.Context) (string, error) {
	if b.Cfg.PaperTrading {
		return "PAPER", nil
	}
	if b.Cfg.AllowedUID == "" {
		return "", nil
	}
	b.uidMu.Lock()
	defer b.uidMu.Unlock()
	if b.cachedID != "" {
		return b.cachedID, nil
	}
	info, err := b.Client.GetAPIKeyInfo(ctx, true)
	if err != nil {
		return "", fmt.Errorf("query api key uid: %w", err)
	}
	b.cachedID = info.UserID
	return b.cachedID, nil
}

// livePriceMap собирает текущие mark/last цены linear тикеров для paper/снапшота.
func (b *BybitHandlers) livePriceMap(ctx context.Context) (map[string]float64, error) {
	tks, err := b.Client.GetTickers(ctx, bybit.CategoryLinear, "")
	if err != nil {
		return nil, err
	}
	m := make(map[string]float64, len(tks))
	for _, tk := range tks {
		if tk.MarkPrice > 0 {
			m[tk.Symbol] = tk.MarkPrice
		} else if tk.LastPrice > 0 {
			m[tk.Symbol] = tk.LastPrice
		}
	}
	return m, nil
}

func (b *BybitHandlers) buildSnapshot(ctx context.Context) (bybitrisk.AccountSnapshot, map[string]float64, error) {
	prices, err := b.livePriceMap(ctx)
	if err != nil {
		return bybitrisk.AccountSnapshot{}, nil, fmt.Errorf("get tickers: %w", err)
	}
	if b.Cfg.PaperTrading && b.Paper != nil {
		b.Paper.MarkToMarket(prices)
		wb := b.Paper.WalletBalance(prices)
		pos := b.Paper.Positions(prices)
		oLin := b.Paper.OpenOrders(bybit.CategoryLinear, "")
		oSpt := b.Paper.OpenOrders(bybit.CategorySpot, "")
		return bybitstrategy.BuildAccountSnapshot("PAPER", wb, pos, oLin, oSpt, prices), prices, nil
	}
	uid, err := b.resolveAccountUID(ctx)
	if err != nil {
		return bybitrisk.AccountSnapshot{}, nil, err
	}
	wb, err := b.Client.GetWalletBalance(ctx)
	if err != nil {
		return bybitrisk.AccountSnapshot{}, nil, fmt.Errorf("get wallet balance: %w", err)
	}
	pos, err := b.Client.GetPositions(ctx, "")
	if err != nil {
		return bybitrisk.AccountSnapshot{}, nil, fmt.Errorf("get positions: %w", err)
	}
	oLin, err := b.Client.GetOpenOrders(ctx, bybit.CategoryLinear, "")
	if err != nil {
		return bybitrisk.AccountSnapshot{}, nil, fmt.Errorf("get linear open orders: %w", err)
	}
	oSpt, err := b.Client.GetOpenOrders(ctx, bybit.CategorySpot, "")
	if err != nil {
		return bybitrisk.AccountSnapshot{}, nil, fmt.Errorf("get spot open orders: %w", err)
	}
	return bybitstrategy.BuildAccountSnapshot(uid, wb, pos, oLin, oSpt, prices), prices, nil
}

// BybitSignalsCheckOut — компактный JSON-ответ для zero-token эндпоинта GET /bybit/signals/check.
type BybitSignalsCheckOut struct {
	OK                bool                  `json:"ok"`
	Mode              string                `json:"mode"`
	Env               string                `json:"env"`
	Actionable        bool                  `json:"actionable"`
	Regime            string                `json:"regime"`
	Breadth           float64               `json:"breadth"`
	EquityUSDT        float64               `json:"equity_usdt"`
	DrawdownPct       float64               `json:"drawdown_pct"`
	RiskThrottleScale float64               `json:"risk_throttle_scale"`
	CircuitBreakerHit bool                  `json:"circuit_breaker_hit"`
	ActionsCount      int                   `json:"actions_count"`
	UrgentCount       int                   `json:"urgent_count"`
	Plan              bybitstrategy.Plan    `json:"plan"`
}

// CheckBybitSignals используется эндпоинтом GET /bybit/signals/check для zero-token пречека.
func (b *BybitHandlers) CheckBybitSignals(ctx context.Context) (BybitSignalsCheckOut, error) {
	scan, err := b.Scanner.Scan(ctx)
	if err != nil {
		return BybitSignalsCheckOut{}, err
	}
	urgent := 0
	for _, a := range scan.Plan.Actions {
		if a.Priority <= 2 {
			urgent++
		}
	}
	return BybitSignalsCheckOut{
		OK:                true,
		Mode:              scan.Mode,
		Env:               b.Cfg.Env,
		Actionable:        scan.Plan.Actionable,
		Regime:            scan.Plan.Regime,
		Breadth:           scan.Plan.Breadth,
		EquityUSDT:        scan.Plan.EquityUSDT,
		DrawdownPct:       scan.Plan.DrawdownPct,
		RiskThrottleScale: scan.Plan.RiskThrottleScale,
		CircuitBreakerHit: scan.Plan.CircuitBreakerHit,
		ActionsCount:      len(scan.Plan.Actions),
		UrgentCount:       urgent,
		Plan:              scan.Plan,
	}, nil
}

// RegisterBybit регистрирует все read-, strategy- и trade-инструменты Bybit на MCP-сервере.
func RegisterBybit(s *mcp.Server, b *BybitHandlers) {
	if b == nil {
		return
	}
	registerBybitRead(s, b)
	registerBybitTrade(s, b)
}
