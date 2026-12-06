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
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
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

	for _, name := range []string{"search_instruments", "get_order_book", "get_trading_status"} {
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
