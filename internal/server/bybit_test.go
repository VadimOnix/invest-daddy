package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybit/bybittest"
	"github.com/VadimOnix/invest-daddy/internal/bybitrisk"
	"github.com/VadimOnix/invest-daddy/internal/bybitstrategy"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
	"github.com/VadimOnix/invest-daddy/internal/risk"
)

func TestBybitOnlyServerToolsAndPrecheckEndpoint(t *testing.T) {
	dir := t.TempDir()
	f := bybittest.NewDefaultFake()
	tsFake, cl := f.Start(t)

	m := map[string]string{
		"MCP_SECRET":             secret,
		"BYBIT_ENABLED":          "true",
		"BYBIT_PAPER_TRADING":    "true",
		"BYBIT_BASE_URL":         tsFake.URL,
		"BYBIT_SYMBOL_WHITELIST": "BTCUSDT,ETHUSDT,XAUTUSDT",
		"CACHE_DIR":              dir,
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	cache := bybit.NewInstrumentCache(filepath.Join(dir, "bi.json"), time.Hour, bybit.FetchAllInstruments(cl))
	counters, _ := risk.NewCounterStore(filepath.Join(dir, "bc.json"))
	audit, _ := risk.OpenAudit(filepath.Join(dir, "ba.jsonl"))
	t.Cleanup(func() { _ = audit.Close() })
	eq, _ := bybitrisk.NewEquityTracker(filepath.Join(dir, "beq.json"))
	riskEng := bybitrisk.NewEngine(&cfg.Bybit, counters, audit, eq)
	paper, _ := bybitrisk.NewPaperBroker(filepath.Join(dir, "bp.json"), 10000)
	sc := &bybitstrategy.Scanner{Cfg: &cfg.Bybit, Client: cl, Cache: cache, Risk: riskEng, Paper: paper}

	h := &mcptools.Handlers{
		Cfg: cfg,
		Bybit: &mcptools.BybitHandlers{
			Cfg: &cfg.Bybit, Client: cl, Cache: cache, Risk: riskEng, Paper: paper, Scanner: sc,
		},
	}

	ts := httptest.NewServer(Handler(cfg, h))
	defer ts.Close()

	// 1. /bybit/signals/check requires Bearer auth
	resp, err := http.Get(ts.URL + "/bybit/signals/check")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/bybit/signals/check unauth status=%d want 401", resp.StatusCode)
	}

	// 2. /bybit/signals/check with Bearer returns valid JSON
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/bybit/signals/check", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/bybit/signals/check status=%d body=%s", resp.StatusCode, raw)
	}
	var out mcptools.BybitSignalsCheckOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if !out.OK || out.Mode != "paper" {
		t.Errorf("unexpected signals check: %+v", out)
	}

	// 3. MCP initialize + tools/list exposes Bybit tools (and omits T-Invest tools in Bybit-only mode)
	initResp := post(t, ts.URL+"/mcp", "Bearer "+secret)
	sid := initResp.Header.Get("Mcp-Session-Id")
	initResp.Body.Close()
	if sid == "" {
		t.Fatal("missing Mcp-Session-Id")
	}

	listReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set("Accept", "application/json, text/event-stream")
	listReq.Header.Set("Authorization", "Bearer "+secret)
	listReq.Header.Set("Mcp-Session-Id", sid)
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	listRaw, _ := io.ReadAll(listResp.Body)
	listResp.Body.Close()
	body := string(listRaw)
	for _, want := range []string{"bybit_get_account", "bybit_scan_strategy", "bybit_place_order", "bybit_set_leverage"} {
		if !strings.Contains(body, `"`+want+`"`) {
			t.Errorf("missing expected tool %s in %s", want, body)
		}
	}
	if strings.Contains(body, `"post_limit_order"`) {
		t.Errorf("tinvest trade tool should not be registered in bybit-only mode")
	}
}
