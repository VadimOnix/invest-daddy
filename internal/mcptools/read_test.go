package mcptools

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

func testDeps(t *testing.T, f *tinvesttest.Fake) *Handlers {
	t.Helper()
	m := map[string]string{
		"MCP_SECRET":       strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO": "ro",
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	cache := instruments.New(filepath.Join(t.TempDir(), "i.json"), 24*time.Hour,
		func(context.Context) ([]instruments.Instrument, error) {
			return []instruments.Instrument{
				{UID: "uid-sber", Ticker: "SBER", Name: "Сбербанк", Lot: 10, Currency: "rub", Type: "share"},
				{UID: "uid-ofz", Ticker: "SU26238", Name: "ОФЗ 26238", Lot: 1, Currency: "rub", Type: "bond"},
			}, nil
		})
	return &Handlers{Cfg: cfg, CL: tinvest.NewClients(conn), Cache: cache}
}

func TestListAccounts(t *testing.T) {
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			return &investapi.GetAccountsResponse{Accounts: []*investapi.Account{{
				Id: "acc-1", Name: "Брокерский",
				Type:        investapi.AccountType_ACCOUNT_TYPE_TINKOFF,
				Status:      investapi.AccountStatus_ACCOUNT_STATUS_OPEN,
				AccessLevel: investapi.AccessLevel_ACCOUNT_ACCESS_LEVEL_FULL_ACCESS,
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.ListAccounts(context.Background(), nil, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Accounts) != 1 || out.Accounts[0].ID != "acc-1" || out.Accounts[0].Name != "Брокерский" {
		t.Errorf("out: %+v", out)
	}
	if out.Accounts[0].Type == "" || out.Accounts[0].Status == "" || out.Accounts[0].AccessLevel == "" {
		t.Errorf("enum strings empty: %+v", out.Accounts[0])
	}
	if f.Auth() != "Bearer ro" {
		t.Errorf("auth: %q", f.Auth())
	}
}

func money(cur string, v float64) *investapi.MoneyValue {
	q := tinvest.FloatToQuotation(v)
	return &investapi.MoneyValue{Currency: cur, Units: q.Units, Nano: q.Nano}
}

func TestGetPortfolio(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			if r.GetAccountId() != "acc-1" {
				t.Errorf("account: %s", r.GetAccountId())
			}
			return &investapi.PortfolioResponse{
				TotalAmountShares:     money("rub", 75000),
				TotalAmountBonds:      money("rub", 20000),
				TotalAmountCurrencies: money("rub", 5000),
				Positions: []*investapi.PortfolioPosition{{
					InstrumentUid:        "uid-sber",
					InstrumentType:       "share",
					Quantity:             tinvest.FloatToQuotation(300),
					AveragePositionPrice: money("rub", 240),
					CurrentPrice:         money("rub", 250),
				}},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPortfolio(context.Background(), nil, GetPortfolioIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalRUB != 100000 {
		t.Errorf("total: %v", out.TotalRUB)
	}
	p := out.Positions[0]
	if p.Ticker != "SBER" || p.Name != "Сбербанк" || p.ValueRUB != 75000 || p.Quantity != 300 {
		t.Errorf("position: %+v", p)
	}
	if p.AvgPrice != 240 || p.CurrentPrice != 250 || math.Abs(p.Share-0.75) > 1e-9 {
		t.Errorf("position prices/share: %+v", p)
	}
	var sum float64
	for _, a := range out.Aggregates {
		sum += a.Share
	}
	if math.Abs(sum-1) > 1e-9 {
		t.Errorf("aggregate shares sum: %v", sum)
	}
	if f.Auth() != "Bearer ro" {
		t.Errorf("auth: %q", f.Auth())
	}
}
