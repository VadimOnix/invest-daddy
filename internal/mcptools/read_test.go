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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
				{UID: "uid-sber", Ticker: "SBER", Name: "Сбербанк", Lot: 10, Currency: "rub", Type: "share", MinPriceIncrement: 0.01},
				{UID: "uid-ofz", Ticker: "SU26238", Name: "ОФЗ 26238", Lot: 1, Currency: "rub", Type: "bond", Nominal: 1000, NominalCurrency: "rub", MinPriceIncrement: 0.01},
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
				TotalAmountPortfolio:  money("rub", 100000),
				TotalAmountShares:     money("rub", 75000),
				TotalAmountBonds:      money("rub", 20000),
				TotalAmountCurrencies: money("rub", 5000),
				Positions: []*investapi.PortfolioPosition{
					{
						InstrumentUid:        "uid-sber",
						InstrumentType:       "share",
						Quantity:             tinvest.FloatToQuotation(300),
						AveragePositionPrice: money("rub", 240),
						CurrentPrice:         money("rub", 250),
					},
					{
						InstrumentUid:        "uid-ofz",
						InstrumentType:       "bond",
						Quantity:             tinvest.FloatToQuotation(10),
						AveragePositionPrice: money("rub", 950),
						CurrentPrice:         money("rub", 985),
						CurrentNkd:           money("rub", 15),
					},
				},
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
	if p.Type != "share" {
		t.Errorf("position type: %+v", p)
	}
	if p.AvgPrice != 240 || p.CurrentPrice != 250 || math.Abs(p.Share-0.75) > 1e-9 {
		t.Errorf("position prices/share: %+v", p)
	}
	bond := out.Positions[1]
	if bond.Ticker != "SU26238" || bond.Name != "ОФЗ 26238" || bond.ValueRUB != 10000 {
		t.Errorf("bond position (with NKD): %+v", bond)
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

func TestGetPortfolioAPIError(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return nil, status.Error(codes.Unavailable, "boom")
		},
	}
	h := testDeps(t, f)
	_, _, err := h.GetPortfolio(context.Background(), nil, GetPortfolioIn{AccountID: "acc-1"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestGetPortfolioUnknownInstrument(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountShares: money("rub", 1000),
				Positions: []*investapi.PortfolioPosition{{
					InstrumentUid:        "uid-unknown",
					InstrumentType:       "share",
					Quantity:             tinvest.FloatToQuotation(5),
					AveragePositionPrice: money("rub", 100),
					CurrentPrice:         money("rub", 200),
				}},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPortfolio(context.Background(), nil, GetPortfolioIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Positions) != 1 {
		t.Fatalf("positions: %+v", out.Positions)
	}
	p := out.Positions[0]
	if p.Ticker != "" || p.Name != "" {
		t.Errorf("expected empty ticker/name for unknown instrument: %+v", p)
	}
	if p.ValueRUB != 1000 {
		t.Errorf("value: %+v", p)
	}
}

func TestGetPortfolioEmpty(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPortfolio(context.Background(), nil, GetPortfolioIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalRUB != 0 {
		t.Errorf("total: %v", out.TotalRUB)
	}
	if len(out.Aggregates) != 0 {
		t.Errorf("aggregates: %+v", out.Aggregates)
	}
	if out.Positions == nil {
		t.Error("expected non-nil empty Positions slice")
	}
	if len(out.Positions) != 0 {
		t.Errorf("positions: %+v", out.Positions)
	}
}

// TestGetPortfolioZeroTotalsFallsBackToPositions воспроизводит баг со
// «Смарт-счётом»: T-Invest отдаёт TotalAmountPortfolio и все семь
// TotalAmount<Class> нулевыми/незаполненными, хотя позиции держат реальную
// стоимость. TotalRUB должен считаться как сумма стоимостей позиций
// (qty*price + qty*nkd), а не оставаться нулём.
func TestGetPortfolioZeroTotalsFallsBackToPositions(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				// TotalAmountPortfolio и все TotalAmount<Class> намеренно не
				// заполнены (nil) — именно так ведёт себя API для «Смарт-счёта».
				Positions: []*investapi.PortfolioPosition{
					{
						InstrumentUid:        "uid-sber",
						InstrumentType:       "share",
						Quantity:             tinvest.FloatToQuotation(10),
						AveragePositionPrice: money("rub", 90),
						CurrentPrice:         money("rub", 100),
						CurrentNkd:           money("rub", 0),
					},
					{
						InstrumentUid:        "uid-ofz",
						InstrumentType:       "bond",
						Quantity:             tinvest.FloatToQuotation(5),
						AveragePositionPrice: money("rub", 190),
						CurrentPrice:         money("rub", 200),
					},
				},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPortfolio(context.Background(), nil, GetPortfolioIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalRUB != 2000 {
		t.Errorf("total: %v, want 2000 (fallback to sum of position values)", out.TotalRUB)
	}
	for _, p := range out.Positions {
		if math.Abs(p.Share-0.5) > 1e-9 {
			t.Errorf("position %s share: %v, want 0.5", p.UID, p.Share)
		}
	}
	if len(out.Aggregates) != 0 {
		t.Errorf("aggregates should stay empty when all class totals are zero: %+v", out.Aggregates)
	}
}

func TestGetPortfolioNonRubPositionDoesNotPolluteValueRUB(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				Positions: []*investapi.PortfolioPosition{
					{
						InstrumentUid:  "uid-sber",
						InstrumentType: "share",
						Quantity:       tinvest.FloatToQuotation(10),
						CurrentPrice:   money("rub", 250),
					},
					{
						InstrumentUid:  "uid-aapl",
						InstrumentType: "share",
						Quantity:       tinvest.FloatToQuotation(5),
						CurrentPrice:   money("usd", 200),
					},
				},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPortfolio(context.Background(), nil, GetPortfolioIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalRUB != 2500 {
		t.Errorf("TotalRUB must not mix USD as RUB: got %v, want 2500", out.TotalRUB)
	}
	usdPos := out.Positions[1]
	if usdPos.Currency != "usd" || usdPos.Value != 1000 || usdPos.ValueRUB != 0 {
		t.Errorf("unexpected USD position mapping: %+v", usdPos)
	}
}
