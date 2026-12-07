package mcptools

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybitstrategy"
)

type BybitAccountOut struct {
	Mode        string               `json:"mode"`
	Env         string               `json:"env"`
	Wallet      bybit.WalletBalance  `json:"wallet"`
	AccountInfo *bybit.AccountInfo   `json:"account_info,omitempty"`
	APIKeyInfo  *bybit.APIKeyInfo    `json:"api_key_info,omitempty"`
}

func (b *BybitHandlers) GetAccount(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, BybitAccountOut, error) {
	out := BybitAccountOut{Mode: b.Cfg.Mode(), Env: b.Cfg.Env}
	if b.Cfg.PaperTrading && b.Paper != nil {
		prices, _ := b.livePriceMap(ctx)
		b.Paper.MarkToMarket(prices)
		out.Wallet = b.Paper.WalletBalance(prices)
		return nil, out, nil
	}
	wb, err := b.Client.GetWalletBalance(ctx)
	if err != nil {
		return nil, BybitAccountOut{}, err
	}
	out.Wallet = wb
	if ai, err := b.Client.GetAccountInfo(ctx); err == nil {
		out.AccountInfo = &ai
	}
	if ki, err := b.Client.GetAPIKeyInfo(ctx, false); err == nil {
		out.APIKeyInfo = &ki
	}
	return nil, out, nil
}

type BybitPositionsIn struct {
	Symbol string `json:"symbol,omitempty" jsonschema:"фильтр по тикеру, например BTCUSDT (пусто = все позиции)"`
}

type BybitPositionsOut struct {
	Mode             string              `json:"mode"`
	TotalEquityUSDT  float64             `json:"total_equity_usdt"`
	LinearPositions  []bybit.Position    `json:"linear_positions"`
	SpotBalances     []bybit.CoinBalance `json:"spot_balances"`
}

func (b *BybitHandlers) GetPositions(ctx context.Context, _ *mcp.CallToolRequest, in BybitPositionsIn) (*mcp.CallToolResult, BybitPositionsOut, error) {
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	out := BybitPositionsOut{Mode: b.Cfg.Mode(), LinearPositions: []bybit.Position{}, SpotBalances: []bybit.CoinBalance{}}

	if b.Cfg.PaperTrading && b.Paper != nil {
		prices, _ := b.livePriceMap(ctx)
		b.Paper.MarkToMarket(prices)
		wb := b.Paper.WalletBalance(prices)
		out.TotalEquityUSDT = wb.TotalEquity
		for _, p := range b.Paper.Positions(prices) {
			if sym == "" || p.Symbol == sym {
				out.LinearPositions = append(out.LinearPositions, p)
			}
		}
		for _, cn := range wb.Coins {
			if cn.WalletBalance > 0 {
				out.SpotBalances = append(out.SpotBalances, cn)
			}
		}
		return nil, out, nil
	}

	wb, err := b.Client.GetWalletBalance(ctx)
	if err != nil {
		return nil, BybitPositionsOut{}, err
	}
	out.TotalEquityUSDT = wb.TotalEquity
	for _, cn := range wb.Coins {
		if cn.WalletBalance > 0 || cn.Equity != 0 {
			out.SpotBalances = append(out.SpotBalances, cn)
		}
	}
	pos, err := b.Client.GetPositions(ctx, sym)
	if err != nil {
		return nil, BybitPositionsOut{}, err
	}
	out.LinearPositions = pos
	return nil, out, nil
}

type BybitMarketDataIn struct {
	Symbol   string `json:"symbol" jsonschema:"торговая пара, например BTCUSDT или XAUTUSDT"`
	Interval string `json:"interval,omitempty" jsonschema:"интервал свечей: D (по умолчанию), 240 (4h), 60 (1h), 15"`
	Limit    int    `json:"limit,omitempty" jsonschema:"число свечей (по умолчанию 90, макс 200)"`
}

type BybitMarketDataOut struct {
	Symbol          string                     `json:"symbol"`
	LinearInst      *bybit.Instrument          `json:"linear_instrument,omitempty"`
	SpotInst        *bybit.Instrument          `json:"spot_instrument,omitempty"`
	LinearTicker    *bybit.Ticker              `json:"linear_ticker,omitempty"`
	SpotTicker      *bybit.Ticker              `json:"spot_ticker,omitempty"`
	LinearOrderbook *bybit.Orderbook           `json:"linear_orderbook,omitempty"`
	SpotOrderbook   *bybit.Orderbook           `json:"spot_orderbook,omitempty"`
	Metrics         bybitstrategy.AssetMetrics `json:"metrics"`
	RecentKlines    []bybit.Kline              `json:"recent_klines"`
}

func (b *BybitHandlers) GetMarketData(ctx context.Context, _ *mcp.CallToolRequest, in BybitMarketDataIn) (*mcp.CallToolResult, BybitMarketDataOut, error) {
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	if sym == "" {
		return nil, BybitMarketDataOut{}, fmt.Errorf("symbol must not be empty")
	}
	interval := strings.TrimSpace(in.Interval)
	if interval == "" {
		interval = "D"
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 90
	} else if limit > 200 {
		limit = 200
	}

	_ = b.Cache.Ensure(ctx)
	out := BybitMarketDataOut{Symbol: sym, RecentKlines: []bybit.Kline{}}

	var fIntMin int
	if inst, ok := b.Cache.Resolve(bybit.CategoryLinear, sym); ok {
		out.LinearInst = &inst
		fIntMin = inst.FundingIntervalMin
	}
	if inst, ok := b.Cache.Resolve(bybit.CategorySpot, sym); ok {
		out.SpotInst = &inst
	}

	var liveLin, liveSpot, curFR float64
	if tks, err := b.Client.GetTickers(ctx, bybit.CategoryLinear, sym); err == nil && len(tks) > 0 {
		tk := tks[0]
		out.LinearTicker = &tk
		liveLin = tk.MarkPrice
		if liveLin <= 0 {
			liveLin = tk.LastPrice
		}
		curFR = tk.FundingRate
		if fIntMin <= 0 && tk.FundingIntervalHour > 0 {
			fIntMin = tk.FundingIntervalHour * 60
		}
	}
	if tks, err := b.Client.GetTickers(ctx, bybit.CategorySpot, sym); err == nil && len(tks) > 0 {
		tk := tks[0]
		out.SpotTicker = &tk
		liveSpot = tk.LastPrice
	}
	if ob, err := b.Client.GetOrderbook(ctx, bybit.CategoryLinear, sym, 5); err == nil {
		out.LinearOrderbook = &ob
	}
	if out.SpotInst != nil {
		if ob, err := b.Client.GetOrderbook(ctx, bybit.CategorySpot, sym, 5); err == nil {
			out.SpotOrderbook = &ob
		}
	}

	ks, err := b.Client.GetKlines(ctx, bybit.CategoryLinear, sym, interval, limit)
	if err != nil {
		return nil, BybitMarketDataOut{}, err
	}
	fpts, _ := b.Client.GetFundingHistory(ctx, sym, 45)
	if interval == "D" {
		out.Metrics = bybitstrategy.ComputeAssetMetrics(sym, ks, fpts, fIntMin, liveLin, liveSpot, curFR)
	}
	// Возвращаем последние 15 свечей, чтобы не раздувать контекст модели
	if len(ks) > 15 {
		out.RecentKlines = ks[len(ks)-15:]
	} else {
		out.RecentKlines = ks
	}
	return nil, out, nil
}

type BybitFundingHistoryIn struct {
	Symbol string `json:"symbol" jsonschema:"тикер linear-контракта, например BTCUSDT"`
	Limit  int    `json:"limit,omitempty" jsonschema:"количество интервалов (по умолчанию 45, макс 200)"`
}

type BybitFundingHistoryOut struct {
	Symbol            string                   `json:"symbol"`
	FundingIntervalMin int                     `json:"funding_interval_min"`
	AvgAPR3d          float64                  `json:"avg_apr_3d"`
	AvgAPR7d          float64                  `json:"avg_apr_7d"`
	PositiveRatio7d   float64                  `json:"positive_ratio_7d"`
	Points            []bybit.FundingRatePoint `json:"points"`
}

func (b *BybitHandlers) GetFundingHistory(ctx context.Context, _ *mcp.CallToolRequest, in BybitFundingHistoryIn) (*mcp.CallToolResult, BybitFundingHistoryOut, error) {
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	if sym == "" {
		return nil, BybitFundingHistoryOut{}, fmt.Errorf("symbol must not be empty")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 45
	}
	_ = b.Cache.Ensure(ctx)
	fIntMin := 480
	if inst, ok := b.Cache.Resolve(bybit.CategoryLinear, sym); ok && inst.FundingIntervalMin > 0 {
		fIntMin = inst.FundingIntervalMin
	}
	pts, err := b.Client.GetFundingHistory(ctx, sym, limit)
	if err != nil {
		return nil, BybitFundingHistoryOut{}, err
	}
	met := bybitstrategy.ComputeAssetMetrics(sym, nil, pts, fIntMin, 0, 0, 0)
	return nil, BybitFundingHistoryOut{
		Symbol:             sym,
		FundingIntervalMin: fIntMin,
		AvgAPR3d:           met.FundingAPR3d,
		AvgAPR7d:           met.FundingAPR7d,
		PositiveRatio7d:    met.FundingPosRatio7d,
		Points:             pts,
	}, nil
}

type BybitExecutionsIn struct {
	Category string `json:"category,omitempty" jsonschema:"linear (по умолчанию) или spot"`
	Symbol   string `json:"symbol,omitempty" jsonschema:"опциональный фильтр по тикеру"`
	Limit    int    `json:"limit,omitempty" jsonschema:"размер выборки (по умолчанию 30)"`
}

type BybitExecutionsOut struct {
	Mode       string            `json:"mode"`
	Executions []bybit.Execution `json:"executions"`
	ClosedPnLs []bybit.ClosedPnL `json:"closed_pnls"`
}

func (b *BybitHandlers) GetExecutions(ctx context.Context, _ *mcp.CallToolRequest, in BybitExecutionsIn) (*mcp.CallToolResult, BybitExecutionsOut, error) {
	cat := strings.ToLower(strings.TrimSpace(in.Category))
	if cat == "" {
		cat = bybit.CategoryLinear
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 30
	}
	out := BybitExecutionsOut{Mode: b.Cfg.Mode(), Executions: []bybit.Execution{}, ClosedPnLs: []bybit.ClosedPnL{}}
	if b.Cfg.PaperTrading && b.Paper != nil {
		out.Executions = b.Paper.Executions()
		out.ClosedPnLs = b.Paper.ClosedPnLs()
		return nil, out, nil
	}
	execs, err := b.Client.GetExecutions(ctx, cat, in.Symbol, limit)
	if err != nil {
		return nil, BybitExecutionsOut{}, err
	}
	out.Executions = execs
	if cat == bybit.CategoryLinear {
		if pnls, err := b.Client.GetClosedPnL(ctx, in.Symbol, limit); err == nil {
			out.ClosedPnLs = pnls
		}
	}
	return nil, out, nil
}

type BybitTradingStatusOut struct {
	Mode                  string   `json:"mode"`
	Env                   string   `json:"env"`
	TradingAllowed        bool     `json:"trading_allowed"`
	BlockReason           string   `json:"block_reason,omitempty"`
	AllowShorts           bool     `json:"allow_shorts"`
	Whitelist             []string `json:"whitelist"`
	MaxOrderUSDT          float64  `json:"max_order_usdt"`
	MaxPositionShare      float64  `json:"max_position_share"`
	MaxGrossLeverage      float64  `json:"max_gross_leverage"`
	MaxLeverage           float64  `json:"max_leverage"`
	MaxOrdersPerDay       int      `json:"max_orders_per_day"`
	OrdersUsedToday       int      `json:"orders_used_today"`
	MaxTurnoverPerDayUSDT float64  `json:"max_turnover_per_day_usdt"`
	TurnoverUsedTodayUSDT float64  `json:"turnover_used_today_usdt"`
	PeakEquityUSDT        float64  `json:"peak_equity_usdt"`
	LastEquityUSDT        float64  `json:"last_equity_usdt"`
	DrawdownPct           float64  `json:"drawdown_pct"`
	DailyReturnPct        float64  `json:"daily_return_pct"`
	RiskThrottleScale     float64  `json:"risk_throttle_scale"`
}

func (b *BybitHandlers) GetTradingStatus(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, BybitTradingStatusOut, error) {
	ok, reason := b.Cfg.TradingAllowed()
	wl := make([]string, 0, len(b.Cfg.Whitelist))
	for s := range b.Cfg.Whitelist {
		wl = append(wl, s)
	}
	sort.Strings(wl)

	ordersUsed, turnUsed := b.Risk.Counters().Get(b.Risk.Today())
	ddFrac, dailyRet, eqSnap := b.Risk.Equity().Snapshot()
	sc := bybitstrategy.SmoothDrawdownScale(ddFrac, b.Cfg.Strategy.DDThrottleFrom, b.Cfg.Strategy.DDThrottleFull, b.Cfg.Strategy.DDMinScale)

	return nil, BybitTradingStatusOut{
		Mode:                  b.Cfg.Mode(),
		Env:                   b.Cfg.Env,
		TradingAllowed:        ok,
		BlockReason:           reason,
		AllowShorts:           b.Cfg.AllowShorts,
		Whitelist:             wl,
		MaxOrderUSDT:          b.Cfg.MaxOrderUSDT,
		MaxPositionShare:      b.Cfg.MaxPositionShare,
		MaxGrossLeverage:      b.Cfg.MaxGrossLeverage,
		MaxLeverage:           b.Cfg.MaxLeverage,
		MaxOrdersPerDay:       b.Cfg.MaxOrdersPerDay,
		OrdersUsedToday:       ordersUsed,
		MaxTurnoverPerDayUSDT: b.Cfg.MaxTurnoverPerDayUSDT,
		TurnoverUsedTodayUSDT: turnUsed,
		PeakEquityUSDT:        eqSnap.PeakEquityUSDT,
		LastEquityUSDT:        eqSnap.LastEquityUSDT,
		DrawdownPct:           ddFrac * 100.0,
		DailyReturnPct:        dailyRet * 100.0,
		RiskThrottleScale:     sc,
	}, nil
}

func (b *BybitHandlers) ScanStrategy(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, bybitstrategy.ScanResult, error) {
	res, err := b.Scanner.Scan(ctx)
	if err != nil {
		return nil, bybitstrategy.ScanResult{}, err
	}
	return nil, res, nil
}

func registerBybitRead(s *mcp.Server, b *BybitHandlers) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_get_account",
		Description: "Баланс Bybit Unified Trading Account (UTA): total equity, свободная маржа, IM/MM rate, монеты и права API-ключа.",
	}, b.GetAccount)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_get_positions",
		Description: "Открытые linear perpetual позиции (размер, средняя цена, mark, liq, UPL, SL/TP) и спот-остатки на Bybit UTA.",
	}, b.GetPositions)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_get_market_data",
		Description: "Котировки Spot + Linear, стакан (спред/глубина/дисбаланс), фандинг, базис, свечи и индикаторы стратегии (EMA20/50, RV20, ATR14, Mom14/30/60).",
	}, b.GetMarketData)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_get_funding_history",
		Description: "История ставок фандинга Bybit Linear с расчётом 3d/7d APR и доли положительных интервалов с учётом индивидуального fundingInterval.",
	}, b.GetFundingHistory)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_get_executions",
		Description: "Последние исполнения сделок и история закрытого PnL на Bybit (или в paper-симуляторе).",
	}, b.GetExecutions)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_get_trading_status",
		Description: "Текущий режим Bybit-плагина (read_only/paper/live_demo/live_mainnet), серверные риск-лимиты, дневные счётчики и статус drawdown-троттла.",
	}, b.GetTradingStatus)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_scan_strategy",
		Description: "Полный скан всепогодной стратегии среднего риска (Breadth-Adaptive Vol-Targeted Dual-Momentum + XAUT Gold + Idle-Margin Delta-Neutral Funding Carry). Возвращает режим рынка, рейтинги, целевые доли и готовые квантованные заявки.",
	}, b.ScanStrategy)
}
