package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/signals"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const secret = "0123456789abcdef0123456789abcdef"

func testHandler(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{"MCP_SECRET": secret, "TINVEST_TOKEN_RO": "ro"}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	f := &tinvesttest.Fake{}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	audit, err := risk.OpenAudit(filepath.Join(dir, "a.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	counters, err := risk.NewCounterStore(filepath.Join(dir, "c.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := &mcptools.Handlers{Cfg: cfg, CL: tinvest.NewClients(conn),
		Cache: instruments.New(filepath.Join(dir, "i.json"), 24*time.Hour,
			func(context.Context) ([]instruments.Instrument, error) { return nil, nil }),
		Risk: risk.NewEngine(cfg, counters, audit)}
	return Handler(cfg, h)
}

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

// postWithHost — как post, но позволяет подменить Host-заголовок исходящего
// запроса: имитирует запрос, пришедший через туннель (Cloudflare Tunnel) с
// публичным именем, при этом TCP-соединение всё равно идёт на loopback-адрес
// httptest-сервера.
func postWithHost(t *testing.T, url, auth, host string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func post(t *testing.T, url, auth string) *http.Response {
	t.Helper()
	return postWithHost(t, url, auth, "")
}

func TestAuthRequired(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	for _, auth := range []string{"", "Bearer wrong", "Basic abc", "Bearer " + secret + "x"} {
		resp := post(t, ts.URL+"/mcp", auth)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q: status %d, want 401", auth, resp.StatusCode)
		}
		if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("auth %q: WWW-Authenticate = %q, want %q", auth, got, "Bearer")
		}
		resp.Body.Close()
	}

	// /healthz — контейнерный healthcheck не может держать секрет, поэтому
	// именно этот путь обязан оставаться доступным без Authorization, в отличие
	// от /mcp выше.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz without auth: status %d, want 200", resp.StatusCode)
	}
}

func TestInitializeWithAuth(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	resp := post(t, ts.URL+"/mcp", "Bearer "+secret)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "tinvest-mcp") {
		t.Errorf("body: %s", body)
	}
}

func TestNonMCPPathNotFound(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()
	resp := post(t, ts.URL+"/", "Bearer "+secret)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("root path: %d, want 404", resp.StatusCode)
	}
}

// TestInitializeWithTunneledHost — регрессия на встроенную в SDK защиту от
// DNS rebinding: сервер слушает только 127.0.0.1 (loopback), а реальный
// трафик приходит через туннель (Cloudflare Tunnel) с публичным
// Host-заголовком. Без DisableLocalhostProtection в StreamableHTTPOptions
// SDK видит loopback-адрес TCP-соединения вместе с не-loopback Host и
// отвечает 403 даже на полностью легитимный, аутентифицированный запрос.
func TestInitializeWithTunneledHost(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	resp := postWithHost(t, ts.URL+"/mcp", "Bearer "+secret, "mcp.example.com")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status: %d, body: %s", resp.StatusCode, body)
	}
}

// TestHealthzNoAuth — контейнерный healthcheck ходит без секрета: /healthz
// обязан отвечать 200 и своим JSON-телом не должен палить конфигурацию
// (в частности MCP_SECRET).
func TestHealthzNoAuth(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Errorf("healthz body leaks MCP_SECRET: %s", raw)
	}

	var body struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if body.Status != "ok" {
		t.Errorf("status = %q, want %q", body.Status, "ok")
	}
	if body.Version != Version {
		t.Errorf("version = %q, want %q", body.Version, Version)
	}
}

// TestHealthzMethodNotAllowed — /healthz — это только GET; всё остальное 405.
func TestHealthzMethodNotAllowed(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/healthz", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status: %d, want 405", resp.StatusCode)
	}
}

func TestToolsListExposesNewToolsAndAnnotations(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	initResp := post(t, ts.URL+"/mcp", "Bearer "+secret)
	sid := initResp.Header.Get("Mcp-Session-Id")
	initResp.Body.Close()
	if sid == "" {
		t.Fatal("missing Mcp-Session-Id")
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Mcp-Session-Id", sid)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	s := string(raw)

	for _, name := range []string{"search_instruments", "get_order_book", "get_trading_status", "get_candles", "get_market_status", "scan_intraday_signals", "get_futures_margin", "record_dividend_event", "sync_broker_dividends", "scan_dividend_signals", "dividend_paper_step"} {
		if !strings.Contains(s, `"`+name+`"`) {
			t.Errorf("expected tool %q in tools/list, got: %s", name, s)
		}
	}
	if !strings.Contains(s, `"readOnlyHint":true`) {
		t.Errorf("expected readOnlyHint:true in tools/list annotations, got: %s", s)
	}
	if !strings.Contains(s, `"destructiveHint":true`) {
		t.Errorf("expected destructiveHint:true in tools/list annotations, got: %s", s)
	}
}

func TestNewHTTPServerHasTimeoutsAndBodyLimit(t *testing.T) {
	m := map[string]string{"MCP_SECRET": secret, "TINVEST_TOKEN_RO": "ro"}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := NewHTTPServer(cfg, &mcptools.Handlers{Cfg: cfg})
	if httpSrv.ReadHeaderTimeout <= 0 || httpSrv.IdleTimeout <= 0 {
		t.Errorf("expected non-zero ReadHeaderTimeout and IdleTimeout, got %+v", httpSrv)
	}

	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()
	huge := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"pad":"` + strings.Repeat("x", 2<<20) + `"}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(huge))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Errorf("expected oversized body (>1MiB) to be rejected, got 200 OK")
	}
}

func TestHealthzHeadAllowed(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodHead, ts.URL+"/healthz", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("HEAD /healthz: got %d, want 200", resp.StatusCode)
	}
}

func testSignalsServer(t *testing.T, f *tinvesttest.Fake, now time.Time) http.Handler {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"MCP_SECRET":               secret,
		"TINVEST_TOKEN_RO":         "super-secret-ro-token-value",
		"TINVEST_TOKEN_TRADE":      "super-secret-trade-token-value",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": "2306508045",
		"INSTRUMENT_WHITELIST":     "SBER",
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	audit, err := risk.OpenAudit(filepath.Join(dir, "a.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	counters, err := risk.NewCounterStore(filepath.Join(dir, "c.json"))
	if err != nil {
		t.Fatal(err)
	}
	cache := instruments.New(filepath.Join(dir, "i.json"), 24*time.Hour, func(context.Context) ([]instruments.Instrument, error) {
		return []instruments.Instrument{
			{UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Name: "Сбербанк", Currency: "rub", Type: "share", Lot: 10, MinPriceIncrement: 0.01},
		}, nil
	})
	h := &mcptools.Handlers{
		Cfg:   cfg,
		CL:    tinvest.NewClients(conn),
		Cache: cache,
		Risk:  risk.NewEngine(cfg, counters, audit),
		Now:   func() time.Time { return now },
	}
	return Handler(cfg, h)
}

func TestSignalsCheckAuthFailClosedAndMethodCheck(t *testing.T) {
	f := &tinvesttest.Fake{}
	ts := httptest.NewServer(testSignalsServer(t, f, time.Date(2026, 12, 7, 12, 0, 0, 0, signals.MoscowLocation())))
	defer ts.Close()

	// Без валидного Bearer <MCP_SECRET> — строго 401 до любых обращений к брокеру.
	for _, auth := range []string{"", "Bearer wrong", "Basic abc", "Bearer " + secret + "x", "bearer " + secret} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/signals/check", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET /signals/check auth=%q: got %d, want 401", auth, resp.StatusCode)
		}
		if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
	}
	if f.CallCount("GetPortfolio") != 0 || f.CallCount("GetTradingStatuses") != 0 {
		t.Errorf("unauthenticated /signals/check must not trigger broker RPCs")
	}

	// POST /signals/check за валидным Bearer -> 405 Method Not Allowed.
	postReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/signals/check", nil)
	postReq.Header.Set("Authorization", "Bearer "+secret)
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /signals/check: got %d, want 405", postResp.StatusCode)
	}
}

func TestSignalsCheckSuccessAndUpstreamSecretRedaction(t *testing.T) {
	failUpstream := false
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			if failUpstream {
				return nil, status.Errorf(codes.Unavailable, "upstream failed with token super-secret-ro-token-value and secret %s", secret)
			}
			return &investapi.PortfolioResponse{
				TotalAmountPortfolio: &investapi.MoneyValue{Currency: "rub", Units: 50126},
			}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money: []*investapi.MoneyValue{{Currency: "rub", Units: 50126}},
			}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{}, nil
		},
		GetOpsByCursorFunc: func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			return &investapi.GetOperationsByCursorResponse{}, nil
		},
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			return &investapi.GetTradingStatusesResponse{
				TradingStatuses: []*investapi.GetTradingStatusResponse{{
					InstrumentUid:           "uid-sber",
					TradingStatus:           investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING,
					ApiTradeAvailableFlag:   true,
					LimitOrderAvailableFlag: true,
				}},
			}, nil
		},
		GetCandlesFunc: func(context.Context, *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			return &investapi.GetCandlesResponse{}, nil
		},
		GetOrderBookFunc: func(context.Context, *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			return &investapi.GetOrderBookResponse{InstrumentUid: "uid-sber"}, nil
		},
	}

	now := time.Date(2026, 12, 7, 13, 15, 0, 0, signals.MoscowLocation())
	ts := httptest.NewServer(testSignalsServer(t, f, now))
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/signals/check", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /signals/check status=%d body=%s", resp.StatusCode, raw)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode JSON %s: %v", raw, err)
	}
	for _, requiredKey := range []string{
		"ok", "timestamp", "msk_time", "market_open", "session_phase",
		"entry_window_open", "actionable", "reasons", "open_positions", "open_orders", "signals",
	} {
		if _, exists := parsed[requiredKey]; !exists {
			t.Errorf("missing required field %q in /signals/check JSON: %s", requiredKey, raw)
		}
	}
	if parsed["ok"] != true || parsed["market_open"] != true || parsed["session_phase"] != "main" {
		t.Errorf("unexpected /signals/check payload: %s", raw)
	}
	if !strings.Contains(string(raw), `"signals":[]`) || strings.Contains(string(raw), `"signals":null`) {
		t.Errorf("/signals/check empty signals must serialize as [], never null: %s", raw)
	}
	if strings.Contains(string(raw), `"reasons":null`) {
		t.Errorf("/signals/check reasons must never serialize as null: %s", raw)
	}

	// Сбой брокера -> 502 Bad Gateway с {"ok":false,"error":"..."} и обязательной редакцией секретов.
	failUpstream = true
	errResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	errRaw, _ := io.ReadAll(errResp.Body)
	errResp.Body.Close()
	if errResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on upstream failure, got %d (%s)", errResp.StatusCode, errRaw)
	}
	if strings.Contains(string(errRaw), "super-secret-ro-token-value") || strings.Contains(string(errRaw), secret) {
		t.Fatalf("error body leaked secret/token: %s", errRaw)
	}
}

func TestDFACheckEndpointAuthAndJSON(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	// Без Bearer-токена /dfa/check обязан вернуть 401 Unauthorized.
	unauthResp, err := http.Get(ts.URL + "/dfa/check")
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /dfa/check without auth: got %d, want 401", unauthResp.StatusCode)
	}

	// С валидным Bearer-токеном (и не настроенным ALLOWED_DFA_ACCOUNT_ID) возвращает чистый JSON 200 OK с actionable=false.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/dfa/check", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dfa/check with auth: got %d (%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"ok":true`) || !strings.Contains(string(raw), `"signals":[]`) {
		t.Fatalf("unexpected /dfa/check JSON: %s", raw)
	}
}

func TestDividendCheckEndpointAuthAndJSON(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	// Без Bearer-токена /dividend/check обязан вернуть 401 Unauthorized.
	unauthResp, err := http.Get(ts.URL + "/dividend/check")
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /dividend/check without auth: got %d, want 401", unauthResp.StatusCode)
	}

	// С валидным Bearer-токеном возвращает чистый JSON 200 OK с не-null actions:[] и reasons:[].
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/dividend/check", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dividend/check with auth: got %d (%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"ok":true`) || !strings.Contains(string(raw), `"actions":[]`) || strings.Contains(string(raw), `"actions":null`) {
		t.Fatalf("unexpected /dividend/check JSON: %s", raw)
	}
}

func TestAutopilotStatusEndpointAuthAndJSON(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	unauthResp, err := http.Get(ts.URL + "/autopilot/status")
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /autopilot/status without auth: got %d, want 401", unauthResp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/autopilot/status", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /autopilot/status with auth: got %d (%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"ok":true`) || !strings.Contains(string(raw), `"dividend_enabled":false`) {
		t.Fatalf("unexpected /autopilot/status JSON: %s", raw)
	}
}
