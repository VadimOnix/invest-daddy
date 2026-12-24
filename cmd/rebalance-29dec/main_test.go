package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func TestSellAndKeepListsDisjoint(t *testing.T) {
	seen := map[string]bool{}
	for _, sp := range mainSellSpecs {
		if sp.UID == "" {
			t.Fatalf("empty UID in mainSellSpecs: %+v", sp)
		}
		if seen[sp.UID] {
			t.Fatalf("duplicate UID in mainSellSpecs: %s", sp.UID)
		}
		seen[sp.UID] = true
		if keptName, clash := mainKeepBondUIDs[sp.UID]; clash {
			t.Fatalf("UID %s (%s) is in both mainSellSpecs and mainKeepBondUIDs (%s)", sp.UID, sp.Ticker, keptName)
		}
	}
	if len(mainSellSpecs) != 22 {
		t.Fatalf("expected 22 sell instruments on main account, got %d", len(mainSellSpecs))
	}
	if len(mainKeepBondUIDs) != 5 {
		t.Fatalf("expected 5 kept HQ RUB bonds, got %d", len(mainKeepBondUIDs))
	}
}

func TestValidateOptionsGuards(t *testing.T) {
	base := options{phase: "check", mainLQDTShare: 0.6, iisLQDTShare: 0.25, aiTransferRUB: 550000, iisReserveRUB: 268600, cashBufferRUB: 500}
	if err := validateOptions(base); err != nil {
		t.Fatalf("dry-run check should pass: %v", err)
	}

	// Execute on check must be rejected
	bad := base
	bad.execute = true
	bad.confirm = confirmMagic
	if err := validateOptions(bad); err == nil {
		t.Fatal("execute on check must fail")
	}

	// Execute without magic confirmation must be rejected
	bad2 := base
	bad2.phase = "sell"
	bad2.execute = true
	bad2.confirm = "YES"
	if err := validateOptions(bad2); err == nil {
		t.Fatal("execute with wrong confirm must fail")
	}

	// Execute with exact confirm passes validation
	ok := bad2
	ok.confirm = confirmMagic
	if err := validateOptions(ok); err != nil {
		t.Fatalf("valid execute options failed: %v", err)
	}
}

func TestWalkBookForSellAndBuy(t *testing.T) {
	bids := []*investapi.Order{
		{Price: tinvest.FloatToQuotation(57.08), Quantity: 1},
		{Price: tinvest.FloatToQuotation(57.07), Quantity: 1},
		{Price: tinvest.FloatToQuotation(57.01), Quantity: 427},
	}
	asks := []*investapi.Order{
		{Price: tinvest.FloatToQuotation(57.39), Quantity: 3},
		{Price: tinvest.FloatToQuotation(57.40), Quantity: 387},
	}
	q, bb, ba, sp, slip, err := walkBookForSell(bids, asks, 132)
	if err != nil {
		t.Fatalf("walkBookForSell error: %v", err)
	}
	if got := tinvest.QuotationToFloat(q); got != 57.01 {
		t.Fatalf("want limit 57.01, got %.4f", got)
	}
	if bb != 57.08 || ba != 57.39 {
		t.Fatalf("unexpected best bid/ask: %.2f / %.2f", bb, ba)
	}
	if sp <= 50 || sp >= 60 {
		t.Fatalf("unexpected spread bps: %.2f", sp)
	}
	if slip <= 10 || slip >= 15 {
		t.Fatalf("unexpected slippage bps: %.2f", slip)
	}

	// Insufficient depth fails cleanly
	if _, _, _, _, _, err := walkBookForSell(bids, asks, 500); err == nil {
		t.Fatal("expected error when depth < lots")
	}

	// Buy walk picks level 2 for 100 lots
	bq, _, _, _, bslip, err := walkBookForBuy(bids, asks, 100)
	if err != nil {
		t.Fatalf("walkBookForBuy error: %v", err)
	}
	if got := tinvest.QuotationToFloat(bq); got != 57.40 {
		t.Fatalf("want buy limit 57.40, got %.4f", got)
	}
	if bslip <= 1 || bslip >= 3 {
		t.Fatalf("unexpected buy slip bps: %.2f", bslip)
	}
}

func TestBuildCurrencyTransferPayload(t *testing.T) {
	b, err := buildCurrencyTransferPayload(mainAccountID, aiAccountID, 550000.50, "tx-123")
	if err != nil {
		t.Fatalf("payload error: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["fromAccountId"] != mainAccountID || m["toAccountId"] != aiAccountID || m["transactionId"] != "tx-123" {
		t.Fatalf("unexpected body: %s", string(b))
	}
	amt := m["amount"].(map[string]any)
	if amt["currency"] != "rub" || amt["units"] != "550000" || int(amt["nano"].(float64)) != 500000000 {
		t.Fatalf("unexpected amount: %+v", amt)
	}
}

func TestLoadTokenFromFile(t *testing.T) {
	t.Setenv("TINVEST_TOKEN_REBALANCE", "")
	dir := t.TempDir()
	p := filepath.Join(dir, "rebalance.env")
	if err := os.WriteFile(p, []byte("# comment\nTINVEST_TOKEN_REBALANCE='synthetic-test-val'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, warn, err := loadToken(p)
	if err != nil {
		t.Fatalf("loadToken failed: %v", err)
	}
	if tok != "synthetic-test-val" {
		t.Fatalf("unexpected token parse result")
	}
	if warn != "" {
		t.Fatalf("unexpected perm warning for 0600 file: %s", warn)
	}
}

func TestCallCurrencyTransferMock(t *testing.T) {
	var gotAuth, gotPath string
	var gotReq currencyTransferReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	err := callCurrencyTransfer(context.Background(), srv.URL, "dummy-token", mainAccountID, aiAccountID, 550000, "uuid-1")
	if err != nil {
		t.Fatalf("callCurrencyTransfer: %v", err)
	}
	if gotAuth != "Bearer dummy-token" {
		t.Fatalf("unexpected auth header")
	}
	if gotPath != "/rest/tinkoff.public.invest.api.contract.v1.UsersService/CurrencyTransfer" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
	if gotReq.FromAccountID != mainAccountID || gotReq.ToAccountID != aiAccountID || gotReq.Amount.Units != "550000" {
		t.Fatalf("unexpected req: %+v", gotReq)
	}
}
