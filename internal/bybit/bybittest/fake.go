// Package bybittest предоставляет in-memory фейковый сервер Bybit V5 API
// с настоящей проверкой HMAC-SHA256 подписи для юнит- и интеграционных тестов.
package bybittest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
)

// Fake — настраиваемый локальный Bybit V5 HTTP-сервер для тестов.
type Fake struct {
	mu sync.Mutex

	ROKey       string
	ROSecret    string
	TradeKey    string
	TradeSecret string
	UserID      string

	Wallet      bybit.WalletBalance
	AccountInfo bybit.AccountInfo
	Positions   []bybit.Position
	OpenOrders  []bybit.Order
	Instruments map[string][]bybit.Instrument // category -> list
	Tickers     map[string][]bybit.Ticker     // category -> list
	Orderbooks  map[string]bybit.Orderbook    // "cat:SYM" -> ob
	Klines      map[string][]bybit.Kline      // "cat:SYM:int" -> klines
	Funding     map[string][]bybit.FundingRatePoint
	Executions  []bybit.Execution
	ClosedPnLs  []bybit.ClosedPnL

	// Инъекция ошибок и отслеживание вызовов
	PlaceOrderErrCode int
	PlaceOrderErrMsg  string
	PlaceOrderHTTP    int
	RateLimitOnce     bool
	rateLimitDone     bool

	PlacedOrders   []bybit.PlaceOrderReq
	CanceledOrders []bybit.CancelOrderReq
	LeverageCalls  map[string]float64
	StopCalls      []bybit.SetTradingStopReq
	DemoApplyCalls int
	orderSeq       int
}

func NewDefaultFake() *Fake {
	return &Fake{
		ROKey:       "ro-key",
		ROSecret:    "ro-secret",
		TradeKey:    "trade-key",
		TradeSecret: "trade-secret",
		UserID:      "12345678",
		AccountInfo: bybit.AccountInfo{
			UnifiedMarginStatus: 4,
			MarginMode:          "REGULAR_MARGIN",
		},
		Wallet: bybit.WalletBalance{
			AccountType:           "UNIFIED",
			TotalEquity:           10000,
			TotalWalletBalance:    10000,
			TotalMarginBalance:    10000,
			TotalAvailableBalance: 9500,
			Coins: []bybit.CoinBalance{
				{Coin: "USDT", Equity: 10000, WalletBalance: 10000, AvailableToWithdraw: 9500, UsdValue: 10000},
			},
		},
		Instruments: map[string][]bybit.Instrument{
			bybit.CategoryLinear: {
				{Category: bybit.CategoryLinear, Symbol: "BTCUSDT", BaseCoin: "BTC", QuoteCoin: "USDT", Status: "Trading",
					TickSize: 0.1, TickSizeStr: "0.1", QtyStep: 0.001, QtyStepStr: "0.001", MinOrderQty: 0.001, MaxOrderQty: 100, MinNotional: 5, MaxLeverage: 100, FundingIntervalMin: 480},
				{Category: bybit.CategoryLinear, Symbol: "ETHUSDT", BaseCoin: "ETH", QuoteCoin: "USDT", Status: "Trading",
					TickSize: 0.01, TickSizeStr: "0.01", QtyStep: 0.01, QtyStepStr: "0.01", MinOrderQty: 0.01, MaxOrderQty: 1000, MinNotional: 5, MaxLeverage: 100, FundingIntervalMin: 480},
				{Category: bybit.CategoryLinear, Symbol: "XAUTUSDT", BaseCoin: "XAUT", QuoteCoin: "USDT", Status: "Trading",
					TickSize: 0.1, TickSizeStr: "0.1", QtyStep: 0.001, QtyStepStr: "0.001", MinOrderQty: 0.001, MaxOrderQty: 500, MinNotional: 5, MaxLeverage: 25, FundingIntervalMin: 240},
			},
			bybit.CategorySpot: {
				{Category: bybit.CategorySpot, Symbol: "BTCUSDT", BaseCoin: "BTC", QuoteCoin: "USDT", Status: "Trading",
					TickSize: 0.1, TickSizeStr: "0.1", QtyStep: 0.00001, QtyStepStr: "0.00001", MinOrderQty: 0.00001, MaxOrderQty: 100, MinNotional: 5},
				{Category: bybit.CategorySpot, Symbol: "ETHUSDT", BaseCoin: "ETH", QuoteCoin: "USDT", Status: "Trading",
					TickSize: 0.01, TickSizeStr: "0.01", QtyStep: 0.0001, QtyStepStr: "0.0001", MinOrderQty: 0.0001, MaxOrderQty: 1000, MinNotional: 5},
				{Category: bybit.CategorySpot, Symbol: "XAUTUSDT", BaseCoin: "XAUT", QuoteCoin: "USDT", Status: "Trading",
					TickSize: 0.1, TickSizeStr: "0.1", QtyStep: 0.0001, QtyStepStr: "0.0001", MinOrderQty: 0.0001, MaxOrderQty: 500, MinNotional: 5},
			},
		},
		Tickers: map[string][]bybit.Ticker{
			bybit.CategoryLinear: {
				{Category: bybit.CategoryLinear, Symbol: "BTCUSDT", LastPrice: 50000, MarkPrice: 50000, IndexPrice: 50005, Bid1Price: 49999.9, Ask1Price: 50000.1, Turnover24h: 1e9, FundingRate: 0.0001, FundingIntervalHour: 8},
				{Category: bybit.CategoryLinear, Symbol: "ETHUSDT", LastPrice: 2000, MarkPrice: 2000, IndexPrice: 2000.5, Bid1Price: 1999.9, Ask1Price: 2000.1, Turnover24h: 5e8, FundingRate: 0.0002, FundingIntervalHour: 8},
				{Category: bybit.CategoryLinear, Symbol: "XAUTUSDT", LastPrice: 3700, MarkPrice: 3700, IndexPrice: 3700, Bid1Price: 3699.8, Ask1Price: 3700.2, Turnover24h: 1e8, FundingRate: 0.00005, FundingIntervalHour: 4},
			},
			bybit.CategorySpot: {
				{Category: bybit.CategorySpot, Symbol: "BTCUSDT", LastPrice: 50005, Bid1Price: 50004.5, Ask1Price: 50005.5, Turnover24h: 3e8},
				{Category: bybit.CategorySpot, Symbol: "ETHUSDT", LastPrice: 2000.5, Bid1Price: 2000.3, Ask1Price: 2000.7, Turnover24h: 1e8},
				{Category: bybit.CategorySpot, Symbol: "XAUTUSDT", LastPrice: 3700, Bid1Price: 3699.5, Ask1Price: 3700.5, Turnover24h: 5e7},
			},
		},
		Orderbooks:    map[string]bybit.Orderbook{},
		Klines:        map[string][]bybit.Kline{},
		Funding:       map[string][]bybit.FundingRatePoint{},
		LeverageCalls: map[string]float64{},
	}
}

func (f *Fake) Start(t *testing.T) (*httptest.Server, *bybit.Client) {
	t.Helper()
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	cl := bybit.NewClient(
		ts.URL,
		bybit.Credentials{APIKey: f.ROKey, APISecret: f.ROSecret},
		bybit.Credentials{APIKey: f.TradeKey, APISecret: f.TradeSecret},
	)
	return ts, cl
}

func writeV5(w http.ResponseWriter, code int, msg string, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"retCode": code,
		"retMsg":  msg,
		"result":  result,
		"time":    time.Now().UnixMilli(),
	})
}

func (f *Fake) verifyAuth(r *http.Request, payload string, requireTrade bool) (string, int, string) {
	key := r.Header.Get("X-BAPI-API-KEY")
	ts := r.Header.Get("X-BAPI-TIMESTAMP")
	rw := r.Header.Get("X-BAPI-RECV-WINDOW")
	sig := r.Header.Get("X-BAPI-SIGN")

	var secret string
	switch {
	case requireTrade && key == f.TradeKey && f.TradeKey != "":
		secret = f.TradeSecret
	case !requireTrade && key == f.ROKey && f.ROKey != "":
		secret = f.ROSecret
	case !requireTrade && key == f.TradeKey && f.TradeKey != "":
		secret = f.TradeSecret
	default:
		return "", 10003, "invalid api key"
	}
	want := bybit.Sign(secret, ts, key, rw, payload)
	if sig != want {
		return "", 10004, "invalid sign"
	}
	return key, 0, ""
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.RateLimitOnce && !f.rateLimitDone && r.Method == http.MethodGet {
		f.rateLimitDone = true
		writeV5(w, 10006, "Too many visits", map[string]any{})
		return
	}

	switch r.URL.Path {
	case "/v5/market/time":
		now := time.Now()
		writeV5(w, 0, "OK", map[string]string{
			"timeSecond": strconv.FormatInt(now.Unix(), 10),
			"timeNano":   strconv.FormatInt(now.UnixNano(), 10),
		})
	case "/v5/market/instruments-info":
		cat := r.URL.Query().Get("category")
		sym := strings.ToUpper(r.URL.Query().Get("symbol"))
		var list []map[string]any
		for _, it := range f.Instruments[cat] {
			if sym != "" && it.Symbol != sym {
				continue
			}
			lot := map[string]any{
				"minOrderQty": strconv.FormatFloat(it.MinOrderQty, 'f', -1, 64),
				"maxOrderQty": strconv.FormatFloat(it.MaxOrderQty, 'f', -1, 64),
			}
			if cat == bybit.CategorySpot {
				lot["basePrecision"] = it.QtyStepStr
				lot["minOrderAmt"] = strconv.FormatFloat(it.MinNotional, 'f', -1, 64)
			} else {
				lot["qtyStep"] = it.QtyStepStr
				lot["minNotionalValue"] = strconv.FormatFloat(it.MinNotional, 'f', -1, 64)
			}
			list = append(list, map[string]any{
				"symbol":          it.Symbol,
				"baseCoin":        it.BaseCoin,
				"quoteCoin":       it.QuoteCoin,
				"status":          it.Status,
				"fundingInterval": it.FundingIntervalMin,
				"priceFilter":     map[string]any{"tickSize": it.TickSizeStr},
				"lotSizeFilter":   lot,
				"leverageFilter":  map[string]any{"maxLeverage": strconv.FormatFloat(it.MaxLeverage, 'f', -1, 64)},
			})
		}
		writeV5(w, 0, "OK", map[string]any{"category": cat, "list": list})
	case "/v5/market/tickers":
		cat := r.URL.Query().Get("category")
		sym := strings.ToUpper(r.URL.Query().Get("symbol"))
		var list []map[string]any
		for _, tk := range f.Tickers[cat] {
			if sym != "" && tk.Symbol != sym {
				continue
			}
			list = append(list, map[string]any{
				"symbol":              tk.Symbol,
				"lastPrice":           strconv.FormatFloat(tk.LastPrice, 'f', -1, 64),
				"markPrice":           strconv.FormatFloat(tk.MarkPrice, 'f', -1, 64),
				"indexPrice":          strconv.FormatFloat(tk.IndexPrice, 'f', -1, 64),
				"bid1Price":           strconv.FormatFloat(tk.Bid1Price, 'f', -1, 64),
				"ask1Price":           strconv.FormatFloat(tk.Ask1Price, 'f', -1, 64),
				"turnover24h":         strconv.FormatFloat(tk.Turnover24h, 'f', -1, 64),
				"fundingRate":         strconv.FormatFloat(tk.FundingRate, 'f', -1, 64),
				"fundingIntervalHour": strconv.Itoa(tk.FundingIntervalHour),
			})
		}
		writeV5(w, 0, "OK", map[string]any{"category": cat, "list": list})
	case "/v5/market/orderbook":
		cat := r.URL.Query().Get("category")
		sym := strings.ToUpper(r.URL.Query().Get("symbol"))
		ob, ok := f.Orderbooks[cat+":"+sym]
		if !ok {
			// Default synthetic tight orderbook from ticker
			px := 50000.0
			for _, tk := range f.Tickers[cat] {
				if tk.Symbol == sym {
					px = tk.LastPrice
					break
				}
			}
			ob = bybit.Orderbook{
				Symbol: sym,
				Bids:   []bybit.OrderbookLevel{{Price: px * 0.9999, Size: 10}},
				Asks:   []bybit.OrderbookLevel{{Price: px * 1.0001, Size: 10}},
			}
		}
		var b, a [][]string
		for _, l := range ob.Bids {
			b = append(b, []string{strconv.FormatFloat(l.Price, 'f', -1, 64), strconv.FormatFloat(l.Size, 'f', -1, 64)})
		}
		for _, l := range ob.Asks {
			a = append(a, []string{strconv.FormatFloat(l.Price, 'f', -1, 64), strconv.FormatFloat(l.Size, 'f', -1, 64)})
		}
		writeV5(w, 0, "OK", map[string]any{"s": sym, "b": b, "a": a, "ts": time.Now().UnixMilli()})
	case "/v5/market/kline":
		cat := r.URL.Query().Get("category")
		sym := strings.ToUpper(r.URL.Query().Get("symbol"))
		itv := r.URL.Query().Get("interval")
		ks := f.Klines[cat+":"+sym+":"+itv]
		var list [][]string
		for i := len(ks) - 1; i >= 0; i-- { // Bybit returns reverse-chronological!
			k := ks[i]
			list = append(list, []string{
				strconv.FormatInt(k.StartTimeMS, 10),
				strconv.FormatFloat(k.Open, 'f', -1, 64),
				strconv.FormatFloat(k.High, 'f', -1, 64),
				strconv.FormatFloat(k.Low, 'f', -1, 64),
				strconv.FormatFloat(k.Close, 'f', -1, 64),
				strconv.FormatFloat(k.Volume, 'f', -1, 64),
				strconv.FormatFloat(k.Turnover, 'f', -1, 64),
			})
		}
		writeV5(w, 0, "OK", map[string]any{"symbol": sym, "category": cat, "list": list})
	case "/v5/market/funding/history":
		sym := strings.ToUpper(r.URL.Query().Get("symbol"))
		pts := f.Funding[sym]
		var list []map[string]any
		for i := len(pts) - 1; i >= 0; i-- {
			list = append(list, map[string]any{
				"symbol":               sym,
				"fundingRate":          strconv.FormatFloat(pts[i].Rate, 'f', -1, 64),
				"fundingRateTimestamp": strconv.FormatInt(pts[i].TimestampMS, 10),
			})
		}
		writeV5(w, 0, "OK", map[string]any{"category": "linear", "list": list})
	case "/v5/account/wallet-balance":
		if _, code, msg := f.verifyAuth(r, r.URL.RawQuery, false); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		coins := make([]map[string]any, 0, len(f.Wallet.Coins))
		for _, cn := range f.Wallet.Coins {
			coins = append(coins, map[string]any{
				"coin":                cn.Coin,
				"equity":              strconv.FormatFloat(cn.Equity, 'f', -1, 64),
				"walletBalance":       strconv.FormatFloat(cn.WalletBalance, 'f', -1, 64),
				"availableToWithdraw": strconv.FormatFloat(cn.AvailableToWithdraw, 'f', -1, 64),
				"locked":              strconv.FormatFloat(cn.Locked, 'f', -1, 64),
				"usdValue":            strconv.FormatFloat(cn.UsdValue, 'f', -1, 64),
				"unrealisedPnl":       strconv.FormatFloat(cn.UnrealisedPnl, 'f', -1, 64),
				"borrowAmount":        strconv.FormatFloat(cn.BorrowAmount, 'f', -1, 64),
				"collateralSwitch":    cn.CollateralSwitch,
				"marginCollateral":    cn.MarginCollateral,
			})
		}
		writeV5(w, 0, "OK", map[string]any{
			"list": []map[string]any{{
				"accountType":            f.Wallet.AccountType,
				"totalEquity":            strconv.FormatFloat(f.Wallet.TotalEquity, 'f', -1, 64),
				"totalWalletBalance":     strconv.FormatFloat(f.Wallet.TotalWalletBalance, 'f', -1, 64),
				"totalMarginBalance":     strconv.FormatFloat(f.Wallet.TotalMarginBalance, 'f', -1, 64),
				"totalAvailableBalance":  strconv.FormatFloat(f.Wallet.TotalAvailableBalance, 'f', -1, 64),
				"totalPerpUPL":           strconv.FormatFloat(f.Wallet.TotalPerpUPL, 'f', -1, 64),
				"totalInitialMargin":     strconv.FormatFloat(f.Wallet.TotalInitialMargin, 'f', -1, 64),
				"totalMaintenanceMargin": strconv.FormatFloat(f.Wallet.TotalMaintenanceMargin, 'f', -1, 64),
				"accountIMRate":          strconv.FormatFloat(f.Wallet.AccountIMRate, 'f', -1, 64),
				"accountMMRate":          strconv.FormatFloat(f.Wallet.AccountMMRate, 'f', -1, 64),
				"coin":                   coins,
			}},
		})
	case "/v5/account/info":
		if _, code, msg := f.verifyAuth(r, r.URL.RawQuery, false); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		writeV5(w, 0, "OK", map[string]any{
			"unifiedMarginStatus": f.AccountInfo.UnifiedMarginStatus,
			"marginMode":          f.AccountInfo.MarginMode,
			"dcpStatus":           f.AccountInfo.DcpStatus,
			"isMasterTrader":      f.AccountInfo.IsMasterTrader,
		})
	case "/v5/user/query-api":
		key, code, msg := f.verifyAuth(r, r.URL.RawQuery, false)
		if code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		ro := 1
		if key == f.TradeKey {
			ro = 0
		}
		writeV5(w, 0, "OK", map[string]any{
			"userID":      f.UserID,
			"readOnly":    ro,
			"note":        "test-key",
			"permissions": map[string][]string{"ContractTrade": {"Order", "Position"}, "Spot": {"SpotTrade"}},
		})
	case "/v5/position/list":
		if _, code, msg := f.verifyAuth(r, r.URL.RawQuery, false); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		sym := strings.ToUpper(r.URL.Query().Get("symbol"))
		var list []map[string]any
		for _, p := range f.Positions {
			if sym != "" && p.Symbol != sym {
				continue
			}
			list = append(list, map[string]any{
				"symbol":         p.Symbol,
				"side":           p.Side,
				"size":           strconv.FormatFloat(p.Size, 'f', -1, 64),
				"avgPrice":       strconv.FormatFloat(p.AvgPrice, 'f', -1, 64),
				"markPrice":      strconv.FormatFloat(p.MarkPrice, 'f', -1, 64),
				"liqPrice":       strconv.FormatFloat(p.LiqPrice, 'f', -1, 64),
				"positionValue":  strconv.FormatFloat(p.PositionValue, 'f', -1, 64),
				"leverage":       strconv.FormatFloat(p.Leverage, 'f', -1, 64),
				"unrealisedPnl":  strconv.FormatFloat(p.UnrealisedPnl, 'f', -1, 64),
				"curRealisedPnl": strconv.FormatFloat(p.CurRealisedPnl, 'f', -1, 64),
				"stopLoss":       strconv.FormatFloat(p.StopLoss, 'f', -1, 64),
				"takeProfit":     strconv.FormatFloat(p.TakeProfit, 'f', -1, 64),
				"positionIM":     strconv.FormatFloat(p.PositionIM, 'f', -1, 64),
				"positionMM":     strconv.FormatFloat(p.PositionMM, 'f', -1, 64),
				"positionIdx":    p.PositionIdx,
			})
		}
		writeV5(w, 0, "OK", map[string]any{"category": "linear", "list": list})
	case "/v5/order/realtime":
		if _, code, msg := f.verifyAuth(r, r.URL.RawQuery, false); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		cat := r.URL.Query().Get("category")
		sym := strings.ToUpper(r.URL.Query().Get("symbol"))
		var list []map[string]any
		for _, o := range f.OpenOrders {
			if o.Category != cat || (sym != "" && o.Symbol != sym) {
				continue
			}
			list = append(list, map[string]any{
				"orderId":     o.OrderID,
				"orderLinkId": o.OrderLinkID,
				"symbol":      o.Symbol,
				"side":        o.Side,
				"orderType":   o.OrderType,
				"timeInForce": o.TimeInForce,
				"price":       strconv.FormatFloat(o.Price, 'f', -1, 64),
				"qty":         strconv.FormatFloat(o.Qty, 'f', -1, 64),
				"orderStatus": o.OrderStatus,
				"reduceOnly":  o.ReduceOnly,
				"createdTime": strconv.FormatInt(o.CreatedTime, 10),
			})
		}
		writeV5(w, 0, "OK", map[string]any{"category": cat, "list": list})
	case "/v5/execution/list":
		if _, code, msg := f.verifyAuth(r, r.URL.RawQuery, false); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		writeV5(w, 0, "OK", map[string]any{"list": []any{}})
	case "/v5/position/closed-pnl":
		if _, code, msg := f.verifyAuth(r, r.URL.RawQuery, false); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		writeV5(w, 0, "OK", map[string]any{"list": []any{}})
	case "/v5/order/create":
		raw, _ := io.ReadAll(r.Body)
		if _, code, msg := f.verifyAuth(r, string(raw), true); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		if f.PlaceOrderHTTP != 0 {
			http.Error(w, "injected failure", f.PlaceOrderHTTP)
			return
		}
		if f.PlaceOrderErrCode != 0 {
			writeV5(w, f.PlaceOrderErrCode, f.PlaceOrderErrMsg, nil)
			return
		}
		var req bybit.PlaceOrderReq
		_ = json.Unmarshal(raw, &req)
		f.PlacedOrders = append(f.PlacedOrders, req)
		f.orderSeq++
		oid := fmt.Sprintf("ord-%d", f.orderSeq)
		writeV5(w, 0, "OK", map[string]string{
			"orderId":     oid,
			"orderLinkId": req.OrderLinkID,
		})
	case "/v5/order/cancel":
		raw, _ := io.ReadAll(r.Body)
		if _, code, msg := f.verifyAuth(r, string(raw), true); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		var req bybit.CancelOrderReq
		_ = json.Unmarshal(raw, &req)
		f.CanceledOrders = append(f.CanceledOrders, req)
		writeV5(w, 0, "OK", map[string]string{
			"orderId":     req.OrderID,
			"orderLinkId": req.OrderLinkID,
		})
	case "/v5/position/set-leverage":
		raw, _ := io.ReadAll(r.Body)
		if _, code, msg := f.verifyAuth(r, string(raw), true); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		var body struct {
			Symbol      string `json:"symbol"`
			BuyLeverage string `json:"buyLeverage"`
		}
		_ = json.Unmarshal(raw, &body)
		lv, _ := strconv.ParseFloat(body.BuyLeverage, 64)
		f.LeverageCalls[body.Symbol] = lv
		writeV5(w, 0, "OK", map[string]any{})
	case "/v5/position/trading-stop":
		raw, _ := io.ReadAll(r.Body)
		if _, code, msg := f.verifyAuth(r, string(raw), true); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		var req bybit.SetTradingStopReq
		_ = json.Unmarshal(raw, &req)
		f.StopCalls = append(f.StopCalls, req)
		writeV5(w, 0, "OK", map[string]any{})
	case "/v5/account/demo-apply-money":
		raw, _ := io.ReadAll(r.Body)
		if _, code, msg := f.verifyAuth(r, string(raw), true); code != 0 {
			writeV5(w, code, msg, nil)
			return
		}
		f.DemoApplyCalls++
		writeV5(w, 0, "OK", map[string]any{})
	default:
		http.NotFound(w, r)
	}
}
