package bybit

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultRecvWindow = "5000"
	maxGETRetries     = 3
	maxRespBytes      = 16 << 20 // 16 MiB cap against runaway responses
)

// Client — потокобезопасный HTTP-клиент Bybit V5 API.
type Client struct {
	baseURL    string
	httpClient *http.Client
	roCreds    Credentials
	tradeCreds Credentials
	recvWindow string

	clockMu       sync.RWMutex
	clockOffsetMS int64 // serverMS - localMS
	nowFunc       func() time.Time
}

// NewClient создаёт Bybit V5 клиент с разделёнными RO и TRADE ключами.
func NewClient(baseURL string, ro, trade Credentials) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				MaxIdleConns:        32,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     60 * time.Second,
			},
		},
		roCreds:    ro,
		tradeCreds: trade,
		recvWindow: defaultRecvWindow,
		nowFunc:    time.Now,
	}
}

// BaseURL возвращает базовый URL эндпоинта.
func (c *Client) BaseURL() string { return c.baseURL }

// HasROCreds сообщает, заданы ли RO-ключи для приватных запросов чтения.
func (c *Client) HasROCreds() bool { return c.roCreds.APIKey != "" && c.roCreds.APISecret != "" }

// HasTradeCreds сообщает, заданы ли TRADE-ключи.
func (c *Client) HasTradeCreds() bool {
	return c.tradeCreds.APIKey != "" && c.tradeCreds.APISecret != ""
}

// Sign вычисляет официальную HMAC-SHA256 подпись Bybit V5:
// hex(HMAC_SHA256(secret, timestamp + apiKey + recvWindow + payload)).
func Sign(secret, timestampMS, apiKey, recvWindow, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestampMS))
	mac.Write([]byte(apiKey))
	mac.Write([]byte(recvWindow))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *Client) timestampMS() int64 {
	c.clockMu.RLock()
	off := c.clockOffsetMS
	c.clockMu.RUnlock()
	return c.nowFunc().UnixMilli() + off
}

// SyncTime синхронизирует локальный сдвиг часов с /v5/market/time.
func (c *Client) SyncTime(ctx context.Context) (int64, error) {
	before := c.nowFunc().UnixMilli()
	var res struct {
		TimeSecond string `json:"timeSecond"`
		TimeNano   string `json:"timeNano"`
	}
	if err := c.doPublicGET(ctx, "/v5/market/time", nil, &res); err != nil {
		return 0, err
	}
	after := c.nowFunc().UnixMilli()
	serverMS := parseI64(res.TimeNano) / 1_000_000
	if serverMS == 0 {
		serverMS = parseI64(res.TimeSecond) * 1000
	}
	if serverMS == 0 {
		return 0, fmt.Errorf("bybit: empty server time response")
	}
	localMid := (before + after) / 2
	offset := serverMS - localMid
	c.clockMu.Lock()
	c.clockOffsetMS = offset
	c.clockMu.Unlock()
	return offset, nil
}

type v5Envelope struct {
	RetCode int             `json:"retCode"`
	RetMsg  string          `json:"retMsg"`
	Result  json.RawMessage `json:"result"`
	Time    int64           `json:"time"`
}

func encodeSortedQuery(params url.Values) string {
	if len(params) == 0 {
		return ""
	}
	// url.Values.Encode() уже сортирует ключи лексикографически.
	return params.Encode()
}

func (c *Client) doPublicGET(ctx context.Context, path string, params url.Values, out any) error {
	return c.doGET(ctx, path, params, Credentials{}, out)
}

func (c *Client) doROGET(ctx context.Context, path string, params url.Values, out any) error {
	if !c.HasROCreds() {
		return &APIError{RetCode: 10003, RetMsg: "BYBIT_API_KEY_RO/SECRET_RO not configured", Endpoint: path}
	}
	return c.doGET(ctx, path, params, c.roCreds, out)
}

func (c *Client) doGET(ctx context.Context, path string, params url.Values, creds Credentials, out any) error {
	query := encodeSortedQuery(params)
	fullURL := c.baseURL + path
	if query != "" {
		fullURL += "?" + query
	}

	backoff := 350 * time.Millisecond
	resyncedClock := false

	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", "invest-daddy-bybit/1.0")
		if creds.APIKey != "" {
			ts := strconv.FormatInt(c.timestampMS(), 10)
			sig := Sign(creds.APISecret, ts, creds.APIKey, c.recvWindow, query)
			req.Header.Set("X-BAPI-API-KEY", creds.APIKey)
			req.Header.Set("X-BAPI-TIMESTAMP", ts)
			req.Header.Set("X-BAPI-RECV-WINDOW", c.recvWindow)
			req.Header.Set("X-BAPI-SIGN", sig)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if attempt >= maxGETRetries-1 || ctx.Err() != nil {
				return fmt.Errorf("bybit GET %s: %w", path, err)
			}
			if !sleepCtx(ctx, backoff) {
				return ctx.Err()
			}
			backoff *= 2
			continue
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
		resp.Body.Close()
		if readErr != nil {
			if attempt >= maxGETRetries-1 {
				return fmt.Errorf("bybit GET %s read: %w", path, readErr)
			}
			if !sleepCtx(ctx, backoff) {
				return ctx.Err()
			}
			backoff *= 2
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			if attempt < maxGETRetries-1 {
				if !sleepCtx(ctx, backoff) {
					return ctx.Err()
				}
				backoff *= 2
				continue
			}
			return &APIError{HTTPStatus: resp.StatusCode, RetMsg: strings.TrimSpace(string(raw)), Endpoint: path}
		}

		var env v5Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return &APIError{HTTPStatus: resp.StatusCode, RetMsg: fmt.Sprintf("decode json: %v", err), Endpoint: path}
		}
		if env.RetCode == 10002 && creds.APIKey != "" && !resyncedClock {
			// Рассинхронизация времени: синхронизируемся один раз и повторяем GET.
			resyncedClock = true
			if _, serr := c.SyncTime(ctx); serr == nil {
				continue
			}
		}
		if env.RetCode == 10006 && attempt < maxGETRetries-1 {
			if !sleepCtx(ctx, backoff) {
				return ctx.Err()
			}
			backoff *= 2
			continue
		}
		if env.RetCode != 0 {
			return &APIError{HTTPStatus: resp.StatusCode, RetCode: env.RetCode, RetMsg: env.RetMsg, Endpoint: path}
		}
		if resp.StatusCode >= 400 {
			return &APIError{HTTPStatus: resp.StatusCode, RetMsg: env.RetMsg, Endpoint: path}
		}
		if out != nil && len(env.Result) > 0 && string(env.Result) != "null" {
			if err := json.Unmarshal(env.Result, out); err != nil {
				return fmt.Errorf("bybit GET %s unmarshal result: %w", path, err)
			}
		}
		return nil
	}
}

// doTradePOST выполняет подписанный POST-запрос торговым ключом БЕЗ авторетраев:
// для создания ордеров идемпотентность обеспечивается orderLinkId на уровне вызывающего кода.
func (c *Client) doTradePOST(ctx context.Context, path string, bodyObj any, out any) error {
	if !c.HasTradeCreds() {
		return &APIError{RetCode: 10003, RetMsg: "BYBIT_API_KEY_TRADE/SECRET_TRADE not configured", Endpoint: path}
	}
	payloadBytes, err := json.Marshal(bodyObj)
	if err != nil {
		return fmt.Errorf("bybit POST %s marshal: %w", path, err)
	}
	payload := string(payloadBytes)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payloadBytes))
	if err != nil {
		return err
	}
	ts := strconv.FormatInt(c.timestampMS(), 10)
	sig := Sign(c.tradeCreds.APISecret, ts, c.tradeCreds.APIKey, c.recvWindow, payload)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "invest-daddy-bybit/1.0")
	req.Header.Set("X-BAPI-API-KEY", c.tradeCreds.APIKey)
	req.Header.Set("X-BAPI-TIMESTAMP", ts)
	req.Header.Set("X-BAPI-RECV-WINDOW", c.recvWindow)
	req.Header.Set("X-BAPI-SIGN", sig)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("bybit POST %s: %w", path, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("bybit POST %s read: %w", path, readErr)
	}

	var env v5Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return &APIError{HTTPStatus: resp.StatusCode, RetMsg: strings.TrimSpace(string(raw)), Endpoint: path}
	}
	if env.RetCode != 0 {
		return &APIError{HTTPStatus: resp.StatusCode, RetCode: env.RetCode, RetMsg: env.RetMsg, Endpoint: path}
	}
	if resp.StatusCode >= 400 {
		return &APIError{HTTPStatus: resp.StatusCode, RetMsg: env.RetMsg, Endpoint: path}
	}
	if out != nil && len(env.Result) > 0 && string(env.Result) != "null" {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("bybit POST %s unmarshal result: %w", path, err)
		}
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// --- Public Market Data Methods ---

// GetInstrumentsInfo загружает справочник инструментов по категории ("linear" или "spot") с пагинацией.
func (c *Client) GetInstrumentsInfo(ctx context.Context, category, symbol string) ([]Instrument, error) {
	var all []Instrument
	cursor := ""
	for {
		q := url.Values{"category": {category}, "limit": {"1000"}}
		if symbol != "" {
			q.Set("symbol", strings.ToUpper(symbol))
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var res struct {
			Category       string `json:"category"`
			NextPageCursor string `json:"nextPageCursor"`
			List           []struct {
				Symbol          string `json:"symbol"`
				BaseCoin        string `json:"baseCoin"`
				QuoteCoin       string `json:"quoteCoin"`
				Status          string `json:"status"`
				FundingInterval int    `json:"fundingInterval"`
				PriceFilter     struct {
					TickSize string `json:"tickSize"`
				} `json:"priceFilter"`
				LotSizeFilter struct {
					QtyStep          string `json:"qtyStep"`
					BasePrecision    string `json:"basePrecision"`
					MinOrderQty      string `json:"minOrderQty"`
					MaxOrderQty      string `json:"maxOrderQty"`
					MinNotionalValue string `json:"minNotionalValue"`
					MinOrderAmt      string `json:"minOrderAmt"`
				} `json:"lotSizeFilter"`
				LeverageFilter struct {
					MaxLeverage string `json:"maxLeverage"`
				} `json:"leverageFilter"`
			} `json:"list"`
		}
		if err := c.doPublicGET(ctx, "/v5/market/instruments-info", q, &res); err != nil {
			return nil, err
		}
		for _, it := range res.List {
			qtyStepStr := it.LotSizeFilter.QtyStep
			if qtyStepStr == "" {
				qtyStepStr = it.LotSizeFilter.BasePrecision
			}
			minNotional := parseF(it.LotSizeFilter.MinNotionalValue)
			if minNotional == 0 {
				minNotional = parseF(it.LotSizeFilter.MinOrderAmt)
			}
			all = append(all, Instrument{
				Category:           category,
				Symbol:             it.Symbol,
				BaseCoin:           it.BaseCoin,
				QuoteCoin:          it.QuoteCoin,
				Status:             it.Status,
				TickSize:           parseF(it.PriceFilter.TickSize),
				TickSizeStr:        it.PriceFilter.TickSize,
				QtyStep:            parseF(qtyStepStr),
				QtyStepStr:         qtyStepStr,
				MinOrderQty:        parseF(it.LotSizeFilter.MinOrderQty),
				MaxOrderQty:        parseF(it.LotSizeFilter.MaxOrderQty),
				MinNotional:        minNotional,
				MaxLeverage:        parseF(it.LeverageFilter.MaxLeverage),
				FundingIntervalMin: it.FundingInterval,
			})
		}
		if res.NextPageCursor == "" || res.NextPageCursor == cursor || symbol != "" {
			break
		}
		cursor = res.NextPageCursor
	}
	return all, nil
}

// GetTickers возвращает тикеры по категории и опциональному символу.
func (c *Client) GetTickers(ctx context.Context, category, symbol string) ([]Ticker, error) {
	q := url.Values{"category": {category}}
	if symbol != "" {
		q.Set("symbol", strings.ToUpper(symbol))
	}
	var res struct {
		List []struct {
			Symbol              string `json:"symbol"`
			LastPrice           string `json:"lastPrice"`
			IndexPrice          string `json:"indexPrice"`
			MarkPrice           string `json:"markPrice"`
			Bid1Price           string `json:"bid1Price"`
			Bid1Size            string `json:"bid1Size"`
			Ask1Price           string `json:"ask1Price"`
			Ask1Size            string `json:"ask1Size"`
			HighPrice24h        string `json:"highPrice24h"`
			LowPrice24h         string `json:"lowPrice24h"`
			Price24hPcnt        string `json:"price24hPcnt"`
			Volume24h           string `json:"volume24h"`
			Turnover24h         string `json:"turnover24h"`
			OpenInterest        string `json:"openInterest"`
			OpenInterestValue   string `json:"openInterestValue"`
			FundingRate         string `json:"fundingRate"`
			NextFundingTime     string `json:"nextFundingTime"`
			FundingIntervalHour string `json:"fundingIntervalHour"`
		} `json:"list"`
	}
	if err := c.doPublicGET(ctx, "/v5/market/tickers", q, &res); err != nil {
		return nil, err
	}
	out := make([]Ticker, 0, len(res.List))
	for _, r := range res.List {
		fh, _ := strconv.Atoi(r.FundingIntervalHour)
		out = append(out, Ticker{
			Category:            category,
			Symbol:              r.Symbol,
			LastPrice:           parseF(r.LastPrice),
			IndexPrice:          parseF(r.IndexPrice),
			MarkPrice:           parseF(r.MarkPrice),
			Bid1Price:           parseF(r.Bid1Price),
			Bid1Size:            parseF(r.Bid1Size),
			Ask1Price:           parseF(r.Ask1Price),
			Ask1Size:            parseF(r.Ask1Size),
			High24h:             parseF(r.HighPrice24h),
			Low24h:              parseF(r.LowPrice24h),
			Price24hPcnt:        parseF(r.Price24hPcnt),
			Volume24h:           parseF(r.Volume24h),
			Turnover24h:         parseF(r.Turnover24h),
			OpenInterest:        parseF(r.OpenInterest),
			OpenInterestValue:   parseF(r.OpenInterestValue),
			FundingRate:         parseF(r.FundingRate),
			NextFundingTimeMS:   parseI64(r.NextFundingTime),
			FundingIntervalHour: fh,
		})
	}
	return out, nil
}

// GetOrderbook возвращает стакан и вычисляет спред, глубину и дисбаланс.
func (c *Client) GetOrderbook(ctx context.Context, category, symbol string, limit int) (Orderbook, error) {
	if limit <= 0 {
		limit = 10
	}
	q := url.Values{
		"category": {category},
		"symbol":   {strings.ToUpper(symbol)},
		"limit":    {strconv.Itoa(limit)},
	}
	var res struct {
		S  string     `json:"s"`
		B  [][]string `json:"b"`
		A  [][]string `json:"a"`
		Ts int64      `json:"ts"`
	}
	if err := c.doPublicGET(ctx, "/v5/market/orderbook", q, &res); err != nil {
		return Orderbook{}, err
	}
	ob := Orderbook{
		Category:    category,
		Symbol:      res.S,
		TimestampMS: res.Ts,
		Bids:        make([]OrderbookLevel, 0, len(res.B)),
		Asks:        make([]OrderbookLevel, 0, len(res.A)),
	}
	for _, lvl := range res.B {
		if len(lvl) >= 2 {
			p, s := parseF(lvl[0]), parseF(lvl[1])
			ob.Bids = append(ob.Bids, OrderbookLevel{Price: p, Size: s})
			ob.BidDepthUSDT += p * s
		}
	}
	for _, lvl := range res.A {
		if len(lvl) >= 2 {
			p, s := parseF(lvl[0]), parseF(lvl[1])
			ob.Asks = append(ob.Asks, OrderbookLevel{Price: p, Size: s})
			ob.AskDepthUSDT += p * s
		}
	}
	if len(ob.Bids) > 0 {
		ob.BestBid = ob.Bids[0].Price
	}
	if len(ob.Asks) > 0 {
		ob.BestAsk = ob.Asks[0].Price
	}
	if ob.BestBid > 0 && ob.BestAsk > 0 {
		ob.MidPrice = (ob.BestBid + ob.BestAsk) / 2
		ob.SpreadBps = (ob.BestAsk - ob.BestBid) / ob.MidPrice * 10000
	}
	if tot := ob.BidDepthUSDT + ob.AskDepthUSDT; tot > 0 {
		ob.Imbalance = (ob.BidDepthUSDT - ob.AskDepthUSDT) / tot
	}
	return ob, nil
}

// GetKlines возвращает свечи, отсортированные строго от старых к новым.
// interval: "1", "5", "15", "60", "240", "D", "W".
func (c *Client) GetKlines(ctx context.Context, category, symbol, interval string, limit int) ([]Kline, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	q := url.Values{
		"category": {category},
		"symbol":   {strings.ToUpper(symbol)},
		"interval": {interval},
		"limit":    {strconv.Itoa(limit)},
	}
	var res struct {
		List [][]string `json:"list"`
	}
	if err := c.doPublicGET(ctx, "/v5/market/kline", q, &res); err != nil {
		return nil, err
	}
	out := make([]Kline, 0, len(res.List))
	for _, r := range res.List {
		if len(r) < 7 {
			continue
		}
		out = append(out, Kline{
			StartTimeMS: parseI64(r[0]),
			Open:        parseF(r[1]),
			High:        parseF(r[2]),
			Low:         parseF(r[3]),
			Close:       parseF(r[4]),
			Volume:      parseF(r[5]),
			Turnover:    parseF(r[6]),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartTimeMS < out[j].StartTimeMS })
	return out, nil
}

// GetFundingHistory возвращает историю ставок фандинга, отсортированную от старых к новым.
func (c *Client) GetFundingHistory(ctx context.Context, symbol string, limit int) ([]FundingRatePoint, error) {
	if limit <= 0 {
		limit = 60
	}
	if limit > 200 {
		limit = 200
	}
	q := url.Values{
		"category": {CategoryLinear},
		"symbol":   {strings.ToUpper(symbol)},
		"limit":    {strconv.Itoa(limit)},
	}
	var res struct {
		List []struct {
			Symbol               string `json:"symbol"`
			FundingRate          string `json:"fundingRate"`
			FundingRateTimestamp string `json:"fundingRateTimestamp"`
		} `json:"list"`
	}
	if err := c.doPublicGET(ctx, "/v5/market/funding/history", q, &res); err != nil {
		return nil, err
	}
	out := make([]FundingRatePoint, 0, len(res.List))
	for _, r := range res.List {
		out = append(out, FundingRatePoint{
			Symbol:      r.Symbol,
			TimestampMS: parseI64(r.FundingRateTimestamp),
			Rate:        parseF(r.FundingRate),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TimestampMS < out[j].TimestampMS })
	return out, nil
}

// --- Authenticated Read Methods (RO Key) ---

// GetWalletBalance читает баланс Unified Trading Account (UNIFIED).
func (c *Client) GetWalletBalance(ctx context.Context) (WalletBalance, error) {
	q := url.Values{"accountType": {"UNIFIED"}}
	var res struct {
		List []struct {
			AccountType            string `json:"accountType"`
			TotalEquity            string `json:"totalEquity"`
			TotalWalletBalance     string `json:"totalWalletBalance"`
			TotalMarginBalance     string `json:"totalMarginBalance"`
			TotalAvailableBalance  string `json:"totalAvailableBalance"`
			TotalPerpUPL           string `json:"totalPerpUPL"`
			TotalInitialMargin     string `json:"totalInitialMargin"`
			TotalMaintenanceMargin string `json:"totalMaintenanceMargin"`
			AccountIMRate          string `json:"accountIMRate"`
			AccountMMRate          string `json:"accountMMRate"`
			Coin                   []struct {
				Coin                string `json:"coin"`
				Equity              string `json:"equity"`
				WalletBalance       string `json:"walletBalance"`
				AvailableToWithdraw string `json:"availableToWithdraw"`
				Locked              string `json:"locked"`
				UsdValue            string `json:"usdValue"`
				UnrealisedPnl       string `json:"unrealisedPnl"`
				BorrowAmount        string `json:"borrowAmount"`
				CollateralSwitch    bool   `json:"collateralSwitch"`
				MarginCollateral    bool   `json:"marginCollateral"`
			} `json:"coin"`
		} `json:"list"`
	}
	if err := c.doROGET(ctx, "/v5/account/wallet-balance", q, &res); err != nil {
		return WalletBalance{}, err
	}
	if len(res.List) == 0 {
		return WalletBalance{AccountType: "UNIFIED"}, nil
	}
	a := res.List[0]
	wb := WalletBalance{
		AccountType:            a.AccountType,
		TotalEquity:            parseF(a.TotalEquity),
		TotalWalletBalance:     parseF(a.TotalWalletBalance),
		TotalMarginBalance:     parseF(a.TotalMarginBalance),
		TotalAvailableBalance:  parseF(a.TotalAvailableBalance),
		TotalPerpUPL:           parseF(a.TotalPerpUPL),
		TotalInitialMargin:     parseF(a.TotalInitialMargin),
		TotalMaintenanceMargin: parseF(a.TotalMaintenanceMargin),
		AccountIMRate:          parseF(a.AccountIMRate),
		AccountMMRate:          parseF(a.AccountMMRate),
		Coins:                  make([]CoinBalance, 0, len(a.Coin)),
	}
	for _, cn := range a.Coin {
		wb.Coins = append(wb.Coins, CoinBalance{
			Coin:                cn.Coin,
			Equity:              parseF(cn.Equity),
			WalletBalance:       parseF(cn.WalletBalance),
			AvailableToWithdraw: parseF(cn.AvailableToWithdraw),
			Locked:              parseF(cn.Locked),
			UsdValue:            parseF(cn.UsdValue),
			UnrealisedPnl:       parseF(cn.UnrealisedPnl),
			BorrowAmount:        parseF(cn.BorrowAmount),
			CollateralSwitch:    cn.CollateralSwitch,
			MarginCollateral:    cn.MarginCollateral,
		})
	}
	return wb, nil
}

// GetAccountInfo возвращает режим маржи и UTA-статус аккаунта.
func (c *Client) GetAccountInfo(ctx context.Context) (AccountInfo, error) {
	var res struct {
		UnifiedMarginStatus int    `json:"unifiedMarginStatus"`
		MarginMode          string `json:"marginMode"`
		DcpStatus           string `json:"dcpStatus"`
		IsMasterTrader      bool   `json:"isMasterTrader"`
	}
	if err := c.doROGET(ctx, "/v5/account/info", nil, &res); err != nil {
		return AccountInfo{}, err
	}
	return AccountInfo{
		UnifiedMarginStatus: res.UnifiedMarginStatus,
		MarginMode:          res.MarginMode,
		DcpStatus:           res.DcpStatus,
		IsMasterTrader:      res.IsMasterTrader,
	}, nil
}

// GetAPIKeyInfo возвращает метаданные и UID владельца API-ключа (/v5/user/query-api).
func (c *Client) GetAPIKeyInfo(ctx context.Context, useTradeKey bool) (APIKeyInfo, error) {
	creds := c.roCreds
	if useTradeKey {
		creds = c.tradeCreds
	}
	if creds.APIKey == "" || creds.APISecret == "" {
		return APIKeyInfo{}, &APIError{RetCode: 10003, RetMsg: "credentials not configured", Endpoint: "/v5/user/query-api"}
	}
	var res struct {
		UserID      json.RawMessage     `json:"userID"`
		ReadOnly    int                 `json:"readOnly"`
		Note        string              `json:"note"`
		ExpiredAt   string              `json:"expiredAt"`
		IPs         []string            `json:"ips"`
		Permissions map[string][]string `json:"permissions"`
	}
	if err := c.doGET(ctx, "/v5/user/query-api", nil, creds, &res); err != nil {
		return APIKeyInfo{}, err
	}
	uid := strings.Trim(strings.TrimSpace(string(res.UserID)), `"`)
	return APIKeyInfo{
		UserID:      uid,
		ReadOnly:    res.ReadOnly,
		Note:        res.Note,
		ExpiredAt:   res.ExpiredAt,
		IPs:         res.IPs,
		Permissions: res.Permissions,
	}, nil
}

// GetPositions возвращает все активные linear USDT позиции (с ненулевым размером).
func (c *Client) GetPositions(ctx context.Context, symbol string) ([]Position, error) {
	q := url.Values{"category": {CategoryLinear}, "limit": {"200"}}
	if symbol != "" {
		q.Set("symbol", strings.ToUpper(symbol))
	} else {
		q.Set("settleCoin", "USDT")
	}
	var res struct {
		List []struct {
			Symbol         string `json:"symbol"`
			Side           string `json:"side"`
			Size           string `json:"size"`
			AvgPrice       string `json:"avgPrice"`
			MarkPrice      string `json:"markPrice"`
			LiqPrice       string `json:"liqPrice"`
			PositionValue  string `json:"positionValue"`
			Leverage       string `json:"leverage"`
			UnrealisedPnl  string `json:"unrealisedPnl"`
			CurRealisedPnl string `json:"curRealisedPnl"`
			StopLoss       string `json:"stopLoss"`
			TakeProfit     string `json:"takeProfit"`
			PositionIM     string `json:"positionIM"`
			PositionMM     string `json:"positionMM"`
			PositionIdx    int    `json:"positionIdx"`
		} `json:"list"`
	}
	if err := c.doROGET(ctx, "/v5/position/list", q, &res); err != nil {
		return nil, err
	}
	out := make([]Position, 0, len(res.List))
	for _, r := range res.List {
		sz := parseF(r.Size)
		if sz == 0 {
			continue
		}
		out = append(out, Position{
			Symbol:         r.Symbol,
			Side:           r.Side,
			Size:           sz,
			AvgPrice:       parseF(r.AvgPrice),
			MarkPrice:      parseF(r.MarkPrice),
			LiqPrice:       parseF(r.LiqPrice),
			PositionValue:  parseF(r.PositionValue),
			Leverage:       parseF(r.Leverage),
			UnrealisedPnl:  parseF(r.UnrealisedPnl),
			CurRealisedPnl: parseF(r.CurRealisedPnl),
			StopLoss:       parseF(r.StopLoss),
			TakeProfit:     parseF(r.TakeProfit),
			PositionIM:     parseF(r.PositionIM),
			PositionMM:     parseF(r.PositionMM),
			PositionIdx:    r.PositionIdx,
		})
	}
	return out, nil
}

// GetOpenOrders возвращает открытые ордера для категории ("linear" или "spot").
func (c *Client) GetOpenOrders(ctx context.Context, category, symbol string) ([]Order, error) {
	q := url.Values{"category": {category}, "limit": {"50"}}
	if symbol != "" {
		q.Set("symbol", strings.ToUpper(symbol))
	} else if category == CategoryLinear {
		q.Set("settleCoin", "USDT")
	}
	var res struct {
		List []struct {
			OrderID     string `json:"orderId"`
			OrderLinkID string `json:"orderLinkId"`
			Symbol      string `json:"symbol"`
			Side        string `json:"side"`
			OrderType   string `json:"orderType"`
			TimeInForce string `json:"timeInForce"`
			Price       string `json:"price"`
			Qty         string `json:"qty"`
			CumExecQty  string `json:"cumExecQty"`
			CumExecVal  string `json:"cumExecValue"`
			CumExecFee  string `json:"cumExecFee"`
			AvgPrice    string `json:"avgPrice"`
			OrderStatus string `json:"orderStatus"`
			ReduceOnly  bool   `json:"reduceOnly"`
			StopLoss    string `json:"stopLoss"`
			TakeProfit  string `json:"takeProfit"`
			CreatedTime string `json:"createdTime"`
			UpdatedTime string `json:"updatedTime"`
		} `json:"list"`
	}
	if err := c.doROGET(ctx, "/v5/order/realtime", q, &res); err != nil {
		return nil, err
	}
	out := make([]Order, 0, len(res.List))
	for _, r := range res.List {
		out = append(out, Order{
			Category:    category,
			OrderID:     r.OrderID,
			OrderLinkID: r.OrderLinkID,
			Symbol:      r.Symbol,
			Side:        r.Side,
			OrderType:   r.OrderType,
			TimeInForce: r.TimeInForce,
			Price:       parseF(r.Price),
			Qty:         parseF(r.Qty),
			CumExecQty:  parseF(r.CumExecQty),
			CumExecVal:  parseF(r.CumExecVal),
			CumExecFee:  parseF(r.CumExecFee),
			AvgPrice:    parseF(r.AvgPrice),
			OrderStatus: r.OrderStatus,
			ReduceOnly:  r.ReduceOnly,
			StopLoss:    parseF(r.StopLoss),
			TakeProfit:  parseF(r.TakeProfit),
			CreatedTime: parseI64(r.CreatedTime),
			UpdatedTime: parseI64(r.UpdatedTime),
		})
	}
	return out, nil
}

// GetExecutions возвращает последние исполнения сделок.
func (c *Client) GetExecutions(ctx context.Context, category, symbol string, limit int) ([]Execution, error) {
	if limit <= 0 {
		limit = 50
	}
	q := url.Values{"category": {category}, "limit": {strconv.Itoa(limit)}}
	if symbol != "" {
		q.Set("symbol", strings.ToUpper(symbol))
	}
	var res struct {
		List []struct {
			Symbol      string `json:"symbol"`
			OrderID     string `json:"orderId"`
			OrderLinkID string `json:"orderLinkId"`
			Side        string `json:"side"`
			ExecPrice   string `json:"execPrice"`
			ExecQty     string `json:"execQty"`
			ExecValue   string `json:"execValue"`
			ExecFee     string `json:"execFee"`
			ExecType    string `json:"execType"`
			IsMaker     bool   `json:"isMaker"`
			ExecTime    string `json:"execTime"`
		} `json:"list"`
	}
	if err := c.doROGET(ctx, "/v5/execution/list", q, &res); err != nil {
		return nil, err
	}
	out := make([]Execution, 0, len(res.List))
	for _, r := range res.List {
		out = append(out, Execution{
			Symbol:      r.Symbol,
			OrderID:     r.OrderID,
			OrderLinkID: r.OrderLinkID,
			Side:        r.Side,
			ExecPrice:   parseF(r.ExecPrice),
			ExecQty:     parseF(r.ExecQty),
			ExecValue:   parseF(r.ExecValue),
			ExecFee:     parseF(r.ExecFee),
			ExecType:    r.ExecType,
			IsMaker:     r.IsMaker,
			ExecTimeMS:  parseI64(r.ExecTime),
		})
	}
	return out, nil
}

// GetClosedPnL возвращает историю закрытого PnL по linear perpetuals.
func (c *Client) GetClosedPnL(ctx context.Context, symbol string, limit int) ([]ClosedPnL, error) {
	if limit <= 0 {
		limit = 50
	}
	q := url.Values{"category": {CategoryLinear}, "limit": {strconv.Itoa(limit)}}
	if symbol != "" {
		q.Set("symbol", strings.ToUpper(symbol))
	}
	var res struct {
		List []struct {
			Symbol        string `json:"symbol"`
			Side          string `json:"side"`
			Qty           string `json:"qty"`
			AvgEntryPrice string `json:"avgEntryPrice"`
			AvgExitPrice  string `json:"avgExitPrice"`
			ClosedPnl     string `json:"closedPnl"`
			UpdatedTime   string `json:"updatedTime"`
		} `json:"list"`
	}
	if err := c.doROGET(ctx, "/v5/position/closed-pnl", q, &res); err != nil {
		return nil, err
	}
	out := make([]ClosedPnL, 0, len(res.List))
	for _, r := range res.List {
		out = append(out, ClosedPnL{
			Symbol:        r.Symbol,
			Side:          r.Side,
			Qty:           parseF(r.Qty),
			AvgEntryPrice: parseF(r.AvgEntryPrice),
			AvgExitPrice:  parseF(r.AvgExitPrice),
			ClosedPnl:     parseF(r.ClosedPnl),
			UpdatedTimeMS: parseI64(r.UpdatedTime),
		})
	}
	return out, nil
}

// --- Authenticated Trade Methods (TRADE Key, ZERO auto-retry!) ---

// PlaceOrder выставляет заявку (/v5/order/create).
func (c *Client) PlaceOrder(ctx context.Context, req PlaceOrderReq) (PlaceOrderResp, error) {
	var resp PlaceOrderResp
	if err := c.doTradePOST(ctx, "/v5/order/create", req, &resp); err != nil {
		return PlaceOrderResp{}, err
	}
	return resp, nil
}

// CancelOrder отменяет заявку (/v5/order/cancel).
func (c *Client) CancelOrder(ctx context.Context, req CancelOrderReq) (PlaceOrderResp, error) {
	var resp PlaceOrderResp
	if err := c.doTradePOST(ctx, "/v5/order/cancel", req, &resp); err != nil {
		return PlaceOrderResp{}, err
	}
	return resp, nil
}

// SetLeverage устанавливает кредитное плечо для linear symbol (/v5/position/set-leverage).
// Код 110043 ("leverage not modified") трактуется как успешный идемпотентный результат.
func (c *Client) SetLeverage(ctx context.Context, symbol string, leverage float64) error {
	levStr := strconv.FormatFloat(leverage, 'f', 2, 64)
	body := map[string]any{
		"category":     CategoryLinear,
		"symbol":       strings.ToUpper(symbol),
		"buyLeverage":  levStr,
		"sellLeverage": levStr,
	}
	err := c.doTradePOST(ctx, "/v5/position/set-leverage", body, nil)
	if ae, ok := err.(*APIError); ok && ae.RetCode == 110043 {
		return nil
	}
	return err
}

// SetTradingStop выставляет/обновляет биржевой StopLoss/TakeProfit по открытой linear-позиции.
func (c *Client) SetTradingStop(ctx context.Context, req SetTradingStopReq) error {
	err := c.doTradePOST(ctx, "/v5/position/trading-stop", req, nil)
	if ae, ok := err.(*APIError); ok && ae.RetCode == 34040 { // not modified
		return nil
	}
	return err
}

// RequestDemoFunds зачисляет виртуальные USDT на Demo Trading аккаунт (/v5/account/demo-apply-money).
func (c *Client) RequestDemoFunds(ctx context.Context, coin, amount string) error {
	body := map[string]any{
		"adjustType": 0, // 0 = add demo funds
		"utaDemoApplyMoney": []map[string]string{
			{"coin": strings.ToUpper(coin), "amountStr": amount},
		},
	}
	return c.doTradePOST(ctx, "/v5/account/demo-apply-money", body, nil)
}
