package server

import (
	"context"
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

func post(t *testing.T, url, auth string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestAuthRequired(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	for _, auth := range []string{"", "Bearer wrong", "Basic abc", "Bearer " + secret + "x"} {
		resp := post(t, ts.URL+"/mcp", auth)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q: status %d, want 401", auth, resp.StatusCode)
		}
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
