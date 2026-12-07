// Package bybit — легковесный Go-клиент Bybit V5 REST API (Unified Trading Account,
// Spot + Linear Perpetuals) без внешних зависимостей.
package bybit

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	CategoryLinear = "linear"
	CategorySpot   = "spot"

	SideBuy  = "Buy"
	SideSell = "Sell"

	OrderTypeLimit  = "Limit"
	OrderTypeMarket = "Market"

	TIFGTC      = "GTC"
	TIFPostOnly = "PostOnly"
	TIFIOC      = "IOC"
	TIFFOK      = "FOK"
)

// Credentials хранит пару API-ключа и секрета (RO или TRADE).
type Credentials struct {
	APIKey    string
	APISecret string
}

// APIError — структурированная ошибка Bybit V5 API.
type APIError struct {
	HTTPStatus int
	RetCode    int
	RetMsg     string
	Endpoint   string
}

func (e *APIError) Error() string {
	if e.RetCode != 0 {
		return fmt.Sprintf("bybit api %s: retCode=%d retMsg=%q (http=%d)", e.Endpoint, e.RetCode, e.RetMsg, e.HTTPStatus)
	}
	return fmt.Sprintf("bybit api %s: http=%d %s", e.Endpoint, e.HTTPStatus, e.RetMsg)
}

// IsDefinitiveRejection отличает окончательный отказ биржи (ордер гарантированно
// НЕ создан — бронь дневного лимита можно освободить) от неоднозначного сбоя
// (таймаут, 5xx, 10000 internal — ордер мог дойти до биржи, бронь сохраняем).
func IsDefinitiveRejection(err error) bool {
	if err == nil {
		return false
	}
	ae, ok := err.(*APIError)
	if !ok {
		return false
	}
	if ae.HTTPStatus == 400 || ae.HTTPStatus == 401 || ae.HTTPStatus == 403 || ae.HTTPStatus == 429 {
		return true
	}
	switch ae.RetCode {
	case 10001, // invalid params
		10002, // invalid timestamp/recv_window
		10003, // invalid api key
		10004, // invalid sign
		10005, // permission denied
		10006, // rate limit exceeded before matching engine
		10010, // IP unmatched
		10024, // compliance restriction
		110001, // order does not exist
		110003, // order price out of permissible range
		110004, // wallet balance insufficient
		110006, // position cannot be modified
		110007, // available balance insufficient
		110012, // insufficient available balance
		110017, // reduce-only rule not satisfied
		110043, // leverage not modified
		110051, // user's order cost exceeds available balance
		110072, // orderLinkId duplicate
		170130, // spot order value too low
		170131, // spot insufficient balance
		170134, // spot invalid price/qty
		170137, // spot decimal precision invalid
		170140: // spot order quantity out of range
		return true
	}
	// Все 110xxx / 170xxx (валидация/баланс/риск-лимиты матчинга), кроме системных 10000/10016
	if (ae.RetCode >= 110000 && ae.RetCode < 110200) || (ae.RetCode >= 170100 && ae.RetCode < 170300) {
		return true
	}
	return false
}

// Instrument — нормализованный справочник инструмента (spot или linear).
type Instrument struct {
	Category           string  `json:"category"` // linear | spot
	Symbol             string  `json:"symbol"`
	BaseCoin           string  `json:"base_coin"`
	QuoteCoin          string  `json:"quote_coin"`
	Status             string  `json:"status"` // Trading, PreLaunch, Settling, Closed
	TickSize           float64 `json:"tick_size"`
	TickSizeStr        string  `json:"tick_size_str"`
	QtyStep            float64 `json:"qty_step"`
	QtyStepStr         string  `json:"qty_step_str"`
	MinOrderQty        float64 `json:"min_order_qty"`
	MaxOrderQty        float64 `json:"max_order_qty"`
	MinNotional        float64 `json:"min_notional"`
	MaxLeverage        float64 `json:"max_leverage,omitempty"`
	FundingIntervalMin int     `json:"funding_interval_min,omitempty"` // 480 = 8h, 240 = 4h
}

// Ticker — рыночные котировки и параметры фандинга инструмента.
type Ticker struct {
	Category            string  `json:"category"`
	Symbol              string  `json:"symbol"`
	LastPrice           float64 `json:"last_price"`
	IndexPrice          float64 `json:"index_price,omitempty"`
	MarkPrice           float64 `json:"mark_price,omitempty"`
	Bid1Price           float64 `json:"bid1_price"`
	Bid1Size            float64 `json:"bid1_size"`
	Ask1Price           float64 `json:"ask1_price"`
	Ask1Size            float64 `json:"ask1_size"`
	High24h             float64 `json:"high_24h"`
	Low24h              float64 `json:"low_24h"`
	Price24hPcnt        float64 `json:"price_24h_pcnt"`
	Volume24h           float64 `json:"volume_24h"`
	Turnover24h         float64 `json:"turnover_24h"`
	OpenInterest        float64 `json:"open_interest,omitempty"`
	OpenInterestValue   float64 `json:"open_interest_value,omitempty"`
	FundingRate         float64 `json:"funding_rate,omitempty"`
	NextFundingTimeMS   int64   `json:"next_funding_time_ms,omitempty"`
	FundingIntervalHour int     `json:"funding_interval_hour,omitempty"`
}

// OrderbookLevel — уровень стакана [price, size].
type OrderbookLevel struct {
	Price float64 `json:"price"`
	Size  float64 `json:"size"`
}

// Orderbook — срез биржевого стакана с вычисленными метриками ликвидности.
type Orderbook struct {
	Category      string           `json:"category"`
	Symbol        string           `json:"symbol"`
	TimestampMS   int64            `json:"timestamp_ms"`
	Bids          []OrderbookLevel `json:"bids"`
	Asks          []OrderbookLevel `json:"asks"`
	BestBid       float64          `json:"best_bid"`
	BestAsk       float64          `json:"best_ask"`
	MidPrice      float64          `json:"mid_price"`
	SpreadBps     float64          `json:"spread_bps"`
	BidDepthUSDT  float64          `json:"bid_depth_usdt"`
	AskDepthUSDT  float64          `json:"ask_depth_usdt"`
	Imbalance     float64          `json:"imbalance"` // (bidDepth - askDepth) / (bidDepth + askDepth)
}

// Kline — свеча OHLCV (отсортирована от старых к новым).
type Kline struct {
	StartTimeMS int64   `json:"start_time_ms"`
	Open        float64 `json:"open"`
	High        float64 `json:"high"`
	Low         float64 `json:"low"`
	Close       float64 `json:"close"`
	Volume      float64 `json:"volume"`
	Turnover    float64 `json:"turnover"`
}

// FundingRatePoint — историческая точка ставки фандинга.
type FundingRatePoint struct {
	Symbol      string  `json:"symbol"`
	TimestampMS int64   `json:"timestamp_ms"`
	Rate        float64 `json:"rate"`
}

// CoinBalance — баланс конкретной монеты внутри UTA.
type CoinBalance struct {
	Coin                string  `json:"coin"`
	Equity              float64 `json:"equity"`
	WalletBalance       float64 `json:"wallet_balance"`
	AvailableToWithdraw float64 `json:"available_to_withdraw"`
	Locked              float64 `json:"locked"`
	UsdValue            float64 `json:"usd_value"`
	UnrealisedPnl       float64 `json:"unrealised_pnl"`
	BorrowAmount        float64 `json:"borrow_amount"`
	CollateralSwitch    bool    `json:"collateral_switch"`
	MarginCollateral    bool    `json:"margin_collateral"`
}

// WalletBalance — агрегированный баланс Unified Trading Account.
type WalletBalance struct {
	AccountType           string        `json:"account_type"`
	TotalEquity           float64       `json:"total_equity"`
	TotalWalletBalance    float64       `json:"total_wallet_balance"`
	TotalMarginBalance    float64       `json:"total_margin_balance"`
	TotalAvailableBalance float64       `json:"total_available_balance"`
	TotalPerpUPL          float64       `json:"total_perp_upl"`
	TotalInitialMargin    float64       `json:"total_initial_margin"`
	TotalMaintenanceMargin float64      `json:"total_maintenance_margin"`
	AccountIMRate         float64       `json:"account_im_rate"`
	AccountMMRate         float64       `json:"account_mm_rate"`
	Coins                 []CoinBalance `json:"coins"`
}

// AccountInfo — метаданные UTA-счёта.
type AccountInfo struct {
	UnifiedMarginStatus int    `json:"unified_margin_status"` // 3,4,5,6 = UTA
	MarginMode          string `json:"margin_mode"`           // REGULAR_MARGIN, PORTFOLIO_MARGIN, ISOLATED_MARGIN
	DcpStatus           string `json:"dcp_status"`
	IsMasterTrader      bool   `json:"is_master_trader"`
}

// APIKeyInfo — права и идентификация текущего API-ключа (/v5/user/query-api).
type APIKeyInfo struct {
	UserID      string              `json:"user_id"`
	ReadOnly    int                 `json:"read_only"` // 1 = read-only, 0 = read/write
	Note        string              `json:"note"`
	ExpiredAt   string              `json:"expired_at"`
	IPs         []string            `json:"ips"`
	Permissions map[string][]string `json:"permissions"`
}

// Position — открытая позиция по linear perpetual.
type Position struct {
	Symbol        string  `json:"symbol"`
	Side          string  `json:"side"` // Buy | Sell | None
	Size          float64 `json:"size"`
	AvgPrice      float64 `json:"avg_price"`
	MarkPrice     float64 `json:"mark_price"`
	LiqPrice      float64 `json:"liq_price"`
	PositionValue float64 `json:"position_value"`
	Leverage      float64 `json:"leverage"`
	UnrealisedPnl float64 `json:"unrealised_pnl"`
	CurRealisedPnl float64 `json:"cur_realised_pnl"`
	StopLoss      float64 `json:"stop_loss"`
	TakeProfit    float64 `json:"take_profit"`
	PositionIM    float64 `json:"position_im"`
	PositionMM    float64 `json:"position_mm"`
	PositionIdx   int     `json:"position_idx"`
}

// Order — активная или историческая заявка Bybit V5.
type Order struct {
	Category    string  `json:"category"`
	OrderID     string  `json:"order_id"`
	OrderLinkID string  `json:"order_link_id"`
	Symbol      string  `json:"symbol"`
	Side        string  `json:"side"`
	OrderType   string  `json:"order_type"`
	TimeInForce string  `json:"time_in_force"`
	Price       float64 `json:"price"`
	Qty         float64 `json:"qty"`
	CumExecQty  float64 `json:"cum_exec_qty"`
	CumExecVal  float64 `json:"cum_exec_val"`
	CumExecFee  float64 `json:"cum_exec_fee"`
	AvgPrice    float64 `json:"avg_price"`
	OrderStatus string  `json:"order_status"`
	ReduceOnly  bool    `json:"reduce_only"`
	StopLoss    float64 `json:"stop_loss,omitempty"`
	TakeProfit  float64 `json:"take_profit,omitempty"`
	CreatedTime int64   `json:"created_time_ms"`
	UpdatedTime int64   `json:"updated_time_ms"`
}

// PlaceOrderReq — параметры создания заявки (/v5/order/create).
type PlaceOrderReq struct {
	Category    string `json:"category"`
	Symbol      string `json:"symbol"`
	Side        string `json:"side"`
	OrderType   string `json:"orderType"`
	Qty         string `json:"qty"`
	Price       string `json:"price,omitempty"`
	TimeInForce string `json:"timeInForce,omitempty"`
	OrderLinkID string `json:"orderLinkId,omitempty"`
	ReduceOnly  bool   `json:"reduceOnly,omitempty"`
	StopLoss    string `json:"stopLoss,omitempty"`
	TakeProfit  string `json:"takeProfit,omitempty"`
	PositionIdx int    `json:"positionIdx,omitempty"`
	MarketUnit  string `json:"marketUnit,omitempty"`
}

// PlaceOrderResp — ответ /v5/order/create.
type PlaceOrderResp struct {
	OrderID     string `json:"orderId"`
	OrderLinkID string `json:"orderLinkId"`
}

// CancelOrderReq — параметры отмены заявки (/v5/order/cancel).
type CancelOrderReq struct {
	Category    string `json:"category"`
	Symbol      string `json:"symbol"`
	OrderID     string `json:"orderId,omitempty"`
	OrderLinkID string `json:"orderLinkId,omitempty"`
}

// SetTradingStopReq — установка/обновление биржевого SL/TP (/v5/position/trading-stop).
type SetTradingStopReq struct {
	Category    string `json:"category"`
	Symbol      string `json:"symbol"`
	StopLoss    string `json:"stopLoss,omitempty"`
	TakeProfit  string `json:"takeProfit,omitempty"`
	PositionIdx int    `json:"positionIdx"`
}

// Execution — исполненная сделка (/v5/execution/list).
type Execution struct {
	Symbol      string  `json:"symbol"`
	OrderID     string  `json:"order_id"`
	OrderLinkID string  `json:"order_link_id"`
	Side        string  `json:"side"`
	ExecPrice   float64 `json:"exec_price"`
	ExecQty     float64 `json:"exec_qty"`
	ExecValue   float64 `json:"exec_value"`
	ExecFee     float64 `json:"exec_fee"`
	ExecType    string  `json:"exec_type"`
	IsMaker     bool    `json:"is_maker"`
	ExecTimeMS  int64   `json:"exec_time_ms"`
}

// ClosedPnL — закрытый финансовый результат позиции (/v5/position/closed-pnl).
type ClosedPnL struct {
	Symbol        string  `json:"symbol"`
	Side          string  `json:"side"`
	Qty           float64 `json:"qty"`
	AvgEntryPrice float64 `json:"avg_entry_price"`
	AvgExitPrice  float64 `json:"avg_exit_price"`
	ClosedPnl     float64 `json:"closed_pnl"`
	UpdatedTimeMS int64   `json:"updated_time_ms"`
}

func parseF(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseI64(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}
