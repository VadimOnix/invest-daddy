package mcptools

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybitrisk"
)

type BybitPlaceOrderIn struct {
	Category    string  `json:"category" jsonschema:"linear (бессрочный фьючерс USDT) или spot"`
	Symbol      string  `json:"symbol" jsonschema:"тикер из BYBIT_SYMBOL_WHITELIST, например BTCUSDT"`
	Side        string  `json:"side" jsonschema:"Buy или Sell"`
	Qty         float64 `json:"qty" jsonschema:"количество в базовой монете (кратно qtyStep инструмента)"`
	Price       float64 `json:"price" jsonschema:"лимитная цена в USDT (кратна tickSize инструмента)"`
	TimeInForce string  `json:"time_in_force,omitempty" jsonschema:"PostOnly (по умолчанию для мейкера), GTC или IOC"`
	ReduceOnly  bool    `json:"reduce_only,omitempty" jsonschema:"true для закрытия/уменьшения открытой linear-позиции"`
	StopLoss    float64 `json:"stop_loss,omitempty" jsonschema:"опциональный биржевой StopLoss (только для linear)"`
	TakeProfit  float64 `json:"take_profit,omitempty" jsonschema:"опциональный биржевой TakeProfit (только для linear)"`
	OrderLinkID string  `json:"order_link_id,omitempty" jsonschema:"ключ идемпотентности (до 36 символов); если пусто — генерируется автоматически"`
}

type BybitPlaceOrderOut struct {
	OrderID      string  `json:"order_id"`
	OrderLinkID  string  `json:"order_link_id"`
	Status       string  `json:"status"`
	Paper        bool    `json:"paper"`
	NotionalUSDT float64 `json:"notional_usdt"`
	Message      string  `json:"message,omitempty"`
}

func (b *BybitHandlers) PlaceOrder(ctx context.Context, _ *mcp.CallToolRequest, in BybitPlaceOrderIn) (*mcp.CallToolResult, BybitPlaceOrderOut, error) {
	cat := strings.ToLower(strings.TrimSpace(in.Category))
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	tif := strings.TrimSpace(in.TimeInForce)
	if tif == "" {
		tif = bybit.TIFPostOnly
	}
	linkID := strings.TrimSpace(in.OrderLinkID)
	switch {
	case linkID == "":
		linkID = uuid.NewString()
	case len(linkID) > 36:
		return nil, BybitPlaceOrderOut{}, fmt.Errorf("%w: order_link_id too long (max 36 chars), got %d", bybitrisk.ErrInvalidOrder, len(linkID))
	}

	if err := b.Cache.Ensure(ctx); err != nil {
		return nil, BybitPlaceOrderOut{}, fmt.Errorf("bybit instrument cache unavailable: %w", err)
	}
	inst, ok := b.Cache.Resolve(cat, sym)
	if !ok {
		return nil, BybitPlaceOrderOut{}, fmt.Errorf("%w: instrument %s:%s not found", bybitrisk.ErrInvalidOrder, cat, sym)
	}

	b.tradeMu.Lock()
	defer b.tradeMu.Unlock()

	snap, prices, err := b.buildSnapshot(ctx)
	if err != nil {
		return nil, BybitPlaceOrderOut{}, fmt.Errorf("build snapshot: %w", err)
	}
	refPx := prices[sym]
	if refPx <= 0 {
		if tks, terr := b.Client.GetTickers(ctx, cat, sym); terr == nil && len(tks) > 0 {
			refPx = tks[0].LastPrice
		}
	}

	intent := bybitrisk.OrderIntent{
		Category:    cat,
		Symbol:      sym,
		Side:        in.Side,
		OrderType:   bybit.OrderTypeLimit,
		TimeInForce: tif,
		Qty:         in.Qty,
		Price:       in.Price,
		RefPrice:    refPx,
		ReduceOnly:  in.ReduceOnly,
		StopLoss:    in.StopLoss,
		TakeProfit:  in.TakeProfit,
		OrderLinkID: linkID,
	}

	res, err := b.Risk.CheckOrder(intent, inst, snap)
	if err != nil {
		return nil, BybitPlaceOrderOut{}, err
	}

	// Аудит ДО отправки заявки: fail-closed (без следа в аудите не торгуем).
	if logErr := b.Risk.Audit().Log("bybit_order_post", intent); logErr != nil {
		_ = res.Release()
		return nil, BybitPlaceOrderOut{}, fmt.Errorf("audit unavailable, order refused: %w", logErr)
	}

	// Paper-режим: исполнение в локальном симуляторе по актуальному стакану Bybit.
	if b.Cfg.PaperTrading && b.Paper != nil {
		ob, _ := b.Client.GetOrderbook(ctx, cat, sym, 1)
		ord, perr := b.Paper.PlaceOrder(intent, ob.BestBid, ob.BestAsk)
		if perr != nil {
			_ = b.Risk.Audit().Log("bybit_order_error", map[string]any{"order_link_id": linkID, "symbol": sym, "paper": true, "error": perr.Error()})
			_ = res.Release()
			return nil, BybitPlaceOrderOut{}, perr
		}
		b.Risk.AuditPosted(intent, ord.OrderID, res.NotionalUSDT, true)
		return nil, BybitPlaceOrderOut{
			OrderID:      ord.OrderID,
			OrderLinkID:  ord.OrderLinkID,
			Status:       ord.OrderStatus,
			Paper:        true,
			NotionalUSDT: res.NotionalUSDT,
		}, nil
	}

	_, qtyStr, err := bybit.QuantizeQty(in.Qty, inst)
	if err != nil {
		_ = res.Release()
		return nil, BybitPlaceOrderOut{}, err
	}
	_, priceStr, err := bybit.QuantizePrice(in.Price, inst)
	if err != nil {
		_ = res.Release()
		return nil, BybitPlaceOrderOut{}, err
	}
	var slStr, tpStr string
	if in.StopLoss > 0 && cat == bybit.CategoryLinear {
		_, slStr, _ = bybit.QuantizePrice(in.StopLoss, inst)
	}
	if in.TakeProfit > 0 && cat == bybit.CategoryLinear {
		_, tpStr, _ = bybit.QuantizePrice(in.TakeProfit, inst)
	}

	req := bybit.PlaceOrderReq{
		Category:    cat,
		Symbol:      sym,
		Side:        in.Side,
		OrderType:   bybit.OrderTypeLimit,
		Qty:         qtyStr,
		Price:       priceStr,
		TimeInForce: tif,
		OrderLinkID: linkID,
		ReduceOnly:  in.ReduceOnly,
		StopLoss:    slStr,
		TakeProfit:  tpStr,
	}

	resp, err := b.Client.PlaceOrder(ctx, req)
	if err != nil {
		_ = b.Risk.Audit().Log("bybit_order_error", map[string]any{
			"order_link_id": linkID, "category": cat, "symbol": sym, "error": err.Error(),
		})
		if bybit.IsDefinitiveRejection(err) {
			_ = res.Release()
			return nil, BybitPlaceOrderOut{}, fmt.Errorf("bybit place order failed (order_link_id=%s safe to retry): %w", linkID, err)
		}
		// Неоднозначный исход (таймаут / 5xx): бронь сохраняем, order_link_id возвращаем структурированно!
		return &mcp.CallToolResult{IsError: true}, BybitPlaceOrderOut{
			OrderLinkID:  linkID,
			Status:       "UNKNOWN",
			NotionalUSDT: res.NotionalUSDT,
			Message:      fmt.Sprintf("ambiguous error (order may have reached Bybit); check bybit_get_orders before retrying with same order_link_id=%s: %v", linkID, err),
		}, nil
	}

	b.Risk.AuditPosted(intent, resp.OrderID, res.NotionalUSDT, false)
	return nil, BybitPlaceOrderOut{
		OrderID:      resp.OrderID,
		OrderLinkID:  resp.OrderLinkID,
		Status:       "ACCEPTED",
		Paper:        false,
		NotionalUSDT: res.NotionalUSDT,
	}, nil
}

type BybitCancelOrderIn struct {
	Category    string `json:"category" jsonschema:"linear или spot"`
	Symbol      string `json:"symbol" jsonschema:"тикер пары, например BTCUSDT"`
	OrderID     string `json:"order_id,omitempty" jsonschema:"биржевой orderId"`
	OrderLinkID string `json:"order_link_id,omitempty" jsonschema:"пользовательский orderLinkId"`
}

type BybitCancelOrderOut struct {
	OrderID     string `json:"order_id"`
	OrderLinkID string `json:"order_link_id"`
	Paper       bool   `json:"paper"`
}

func (b *BybitHandlers) CancelOrder(ctx context.Context, _ *mcp.CallToolRequest, in BybitCancelOrderIn) (*mcp.CallToolResult, BybitCancelOrderOut, error) {
	if ok, reason := b.Cfg.TradingAllowed(); !ok {
		return nil, BybitCancelOrderOut{}, fmt.Errorf("%w: %s", bybitrisk.ErrTradingDisabled, reason)
	}
	if in.OrderID == "" && in.OrderLinkID == "" {
		return nil, BybitCancelOrderOut{}, fmt.Errorf("%w: either order_id or order_link_id is required", bybitrisk.ErrInvalidOrder)
	}

	b.tradeMu.Lock()
	defer b.tradeMu.Unlock()

	if logErr := b.Risk.Audit().Log("bybit_order_cancel", in); logErr != nil {
		return nil, BybitCancelOrderOut{}, fmt.Errorf("audit unavailable, cancel refused: %w", logErr)
	}
	if b.Cfg.PaperTrading && b.Paper != nil {
		resp, err := b.Paper.CancelOrder(in.OrderID, in.OrderLinkID)
		if err != nil {
			return nil, BybitCancelOrderOut{}, err
		}
		return nil, BybitCancelOrderOut{OrderID: resp.OrderID, OrderLinkID: resp.OrderLinkID, Paper: true}, nil
	}
	resp, err := b.Client.CancelOrder(ctx, bybit.CancelOrderReq{
		Category:    strings.ToLower(strings.TrimSpace(in.Category)),
		Symbol:      strings.ToUpper(strings.TrimSpace(in.Symbol)),
		OrderID:     in.OrderID,
		OrderLinkID: in.OrderLinkID,
	})
	if err != nil {
		_ = b.Risk.Audit().Log("bybit_order_cancel_error", map[string]any{"in": in, "error": err.Error()})
		return nil, BybitCancelOrderOut{}, err
	}
	_ = b.Risk.Audit().Log("bybit_order_cancel_response", resp)
	return nil, BybitCancelOrderOut{OrderID: resp.OrderID, OrderLinkID: resp.OrderLinkID, Paper: false}, nil
}

type BybitGetOrdersIn struct {
	Category string `json:"category,omitempty" jsonschema:"linear, spot или пусто (обе категории)"`
	Symbol   string `json:"symbol,omitempty" jsonschema:"опциональный фильтр по тикеру"`
}

type BybitGetOrdersOut struct {
	Mode   string        `json:"mode"`
	Orders []bybit.Order `json:"orders"`
}

func (b *BybitHandlers) GetOrders(ctx context.Context, _ *mcp.CallToolRequest, in BybitGetOrdersIn) (*mcp.CallToolResult, BybitGetOrdersOut, error) {
	cat := strings.ToLower(strings.TrimSpace(in.Category))
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	out := BybitGetOrdersOut{Mode: b.Cfg.Mode(), Orders: []bybit.Order{}}

	if b.Cfg.PaperTrading && b.Paper != nil {
		out.Orders = b.Paper.OpenOrders(cat, sym)
		return nil, out, nil
	}
	cats := []string{bybit.CategoryLinear, bybit.CategorySpot}
	if cat != "" {
		cats = []string{cat}
	}
	for _, c := range cats {
		ords, err := b.Client.GetOpenOrders(ctx, c, sym)
		if err != nil {
			return nil, BybitGetOrdersOut{}, err
		}
		out.Orders = append(out.Orders, ords...)
	}
	return nil, out, nil
}

type BybitSetLeverageIn struct {
	Symbol   string  `json:"symbol" jsonschema:"тикер linear-контракта из whitelist"`
	Leverage float64 `json:"leverage" jsonschema:"плечо в диапазоне [1.0, BYBIT_MAX_LEVERAGE]"`
}

type BybitSetLeverageOut struct {
	Symbol   string  `json:"symbol"`
	Leverage float64 `json:"leverage"`
	Paper    bool    `json:"paper"`
}

func (b *BybitHandlers) SetLeverage(ctx context.Context, _ *mcp.CallToolRequest, in BybitSetLeverageIn) (*mcp.CallToolResult, BybitSetLeverageOut, error) {
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	b.tradeMu.Lock()
	defer b.tradeMu.Unlock()

	uid, err := b.resolveAccountUID(ctx)
	if err != nil {
		return nil, BybitSetLeverageOut{}, err
	}
	if err := b.Risk.CheckLeverage(sym, in.Leverage, uid); err != nil {
		return nil, BybitSetLeverageOut{}, err
	}
	if b.Cfg.PaperTrading && b.Paper != nil {
		b.Paper.SetLeverage(sym, in.Leverage)
		return nil, BybitSetLeverageOut{Symbol: sym, Leverage: in.Leverage, Paper: true}, nil
	}
	if err := b.Client.SetLeverage(ctx, sym, in.Leverage); err != nil {
		return nil, BybitSetLeverageOut{}, err
	}
	return nil, BybitSetLeverageOut{Symbol: sym, Leverage: in.Leverage, Paper: false}, nil
}

type BybitSetTradingStopIn struct {
	Symbol     string  `json:"symbol" jsonschema:"тикер открытой linear-позиции"`
	StopLoss   float64 `json:"stop_loss,omitempty" jsonschema:"цена биржевого StopLoss (USDT)"`
	TakeProfit float64 `json:"take_profit,omitempty" jsonschema:"цена биржевого TakeProfit (USDT)"`
}

type BybitSetTradingStopOut struct {
	Symbol     string `json:"symbol"`
	StopLoss   string `json:"stop_loss,omitempty"`
	TakeProfit string `json:"take_profit,omitempty"`
	Paper      bool   `json:"paper"`
}

func (b *BybitHandlers) SetTradingStop(ctx context.Context, _ *mcp.CallToolRequest, in BybitSetTradingStopIn) (*mcp.CallToolResult, BybitSetTradingStopOut, error) {
	if ok, reason := b.Cfg.TradingAllowed(); !ok {
		return nil, BybitSetTradingStopOut{}, fmt.Errorf("%w: %s", bybitrisk.ErrTradingDisabled, reason)
	}
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	if !b.Cfg.InWhitelist(sym) {
		return nil, BybitSetTradingStopOut{}, fmt.Errorf("%w: %s", bybitrisk.ErrNotWhitelisted, sym)
	}
	if in.StopLoss <= 0 && in.TakeProfit <= 0 {
		return nil, BybitSetTradingStopOut{}, fmt.Errorf("%w: stop_loss or take_profit required", bybitrisk.ErrInvalidOrder)
	}
	if err := b.Cache.Ensure(ctx); err != nil {
		return nil, BybitSetTradingStopOut{}, err
	}
	inst, ok := b.Cache.Resolve(bybit.CategoryLinear, sym)
	if !ok {
		return nil, BybitSetTradingStopOut{}, fmt.Errorf("%w: linear %s not found", bybitrisk.ErrInvalidOrder, sym)
	}

	var slStr, tpStr string
	var slF, tpF float64
	if in.StopLoss > 0 {
		slF, slStr, _ = bybit.QuantizePrice(in.StopLoss, inst)
	}
	if in.TakeProfit > 0 {
		tpF, tpStr, _ = bybit.QuantizePrice(in.TakeProfit, inst)
	}

	b.tradeMu.Lock()
	defer b.tradeMu.Unlock()

	if logErr := b.Risk.Audit().Log("bybit_trading_stop", map[string]any{"symbol": sym, "sl": slStr, "tp": tpStr}); logErr != nil {
		return nil, BybitSetTradingStopOut{}, fmt.Errorf("audit unavailable: %w", logErr)
	}
	if b.Cfg.PaperTrading && b.Paper != nil {
		if err := b.Paper.SetTradingStop(sym, slF, tpF); err != nil {
			return nil, BybitSetTradingStopOut{}, err
		}
		return nil, BybitSetTradingStopOut{Symbol: sym, StopLoss: slStr, TakeProfit: tpStr, Paper: true}, nil
	}
	if err := b.Client.SetTradingStop(ctx, bybit.SetTradingStopReq{
		Category:   bybit.CategoryLinear,
		Symbol:     sym,
		StopLoss:   slStr,
		TakeProfit: tpStr,
	}); err != nil {
		return nil, BybitSetTradingStopOut{}, err
	}
	return nil, BybitSetTradingStopOut{Symbol: sym, StopLoss: slStr, TakeProfit: tpStr, Paper: false}, nil
}

func registerBybitTrade(s *mcp.Server, b *BybitHandlers) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "bybit_place_order",
		Description: "Выставить ЛИМИТНУЮ заявку на Bybit (spot или linear). Все риск-лимиты (whitelist, ценовой коридор, " +
			"лимит ордера, доля позиции, плечо, дневные счётчики, drawdown circuit-breaker) проверяются на сервере " +
			"и не могут быть обойдены. При неоднозначной ошибке возвращает status=UNKNOWN и order_link_id — " +
			"сначала проверьте bybit_get_orders, прежде чем повторять заявку с тем же order_link_id.",
	}, b.PlaceOrder)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_cancel_order",
		Description: "Отменить активную лимитную заявку на Bybit (или в paper-симуляторе) по order_id или order_link_id.",
	}, b.CancelOrder)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_get_orders",
		Description: "Список открытых заявок на Bybit (linear и/или spot).",
	}, b.GetOrders)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_set_leverage",
		Description: "Установить плечо для linear-контракта Bybit (жёстко ограничено BYBIT_MAX_LEVERAGE на сервере).",
	}, b.SetLeverage)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "bybit_set_trading_stop",
		Description: "Установить или подтянуть биржевой StopLoss / TakeProfit на открытой linear-позиции Bybit.",
	}, b.SetTradingStop)
}
