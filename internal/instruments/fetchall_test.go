package instruments

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

// TestFetchAll покрывает боевой FetchFunc: четыре последовательных вызова
// InstrumentsService (Shares/Bonds/Etfs/Currencies), их слияние в один список
// и проброс токена через tinvest.WithToken.
func TestFetchAll(t *testing.T) {
	f := &tinvesttest.Fake{
		SharesFunc: func(context.Context, *investapi.InstrumentsRequest) (*investapi.SharesResponse, error) {
			return &investapi.SharesResponse{Instruments: []*investapi.Share{
				{Uid: "uid-share", Figi: "figi-share", Ticker: "SHARE", ClassCode: "TQBR", Name: "Share Co", Currency: "rub", Lot: 10},
			}}, nil
		},
		BondsFunc: func(context.Context, *investapi.InstrumentsRequest) (*investapi.BondsResponse, error) {
			return &investapi.BondsResponse{Instruments: []*investapi.Bond{
				{
					Uid: "uid-bond", Figi: "figi-bond", Ticker: "BOND", ClassCode: "TQOB", Name: "Bond Co", Currency: "rub", Lot: 1,
					Nominal:  &investapi.MoneyValue{Currency: "rub", Units: 1000},
					AciValue: &investapi.MoneyValue{Currency: "rub", Units: 15, Nano: 500_000_000},
				},
			}}, nil
		},
		EtfsFunc: func(context.Context, *investapi.InstrumentsRequest) (*investapi.EtfsResponse, error) {
			return &investapi.EtfsResponse{Instruments: []*investapi.Etf{
				{Uid: "uid-etf", Figi: "figi-etf", Ticker: "ETF", ClassCode: "TQTF", Name: "Etf Co", Currency: "rub", Lot: 1},
			}}, nil
		},
		CurrenciesFunc: func(context.Context, *investapi.InstrumentsRequest) (*investapi.CurrenciesResponse, error) {
			return &investapi.CurrenciesResponse{Instruments: []*investapi.Currency{
				{Uid: "uid-cur", Figi: "figi-cur", Ticker: "USD000UTSTOM", ClassCode: "CETS", Name: "US Dollar", Currency: "usd", Lot: 1000},
			}}, nil
		},
	}
	conn := f.Start(t)
	cl := tinvest.NewClients(conn)

	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		FetchAll(cl, func() string { return "ro-token" }))

	if err := c.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		ticker string
		typ    string
	}{
		{"SHARE", "share"},
		{"BOND", "bond"},
		{"ETF", "etf"},
		{"USD000UTSTOM", "currency"},
	} {
		inst, ok := c.Resolve(tc.ticker)
		if !ok {
			t.Errorf("%s: expected to resolve after FetchAll", tc.ticker)
			continue
		}
		if inst.Type != tc.typ {
			t.Errorf("%s: type=%q, want %q", tc.ticker, inst.Type, tc.typ)
		}
	}

	if got := f.Auth(); got != "Bearer ro-token" {
		t.Errorf("auth header: %q, want %q", got, "Bearer ro-token")
	}
	bond, ok := c.Resolve("BOND")
	if !ok || bond.Nominal != 1000 || bond.NominalCurrency != "rub" || bond.AciValue != 15.5 {
		t.Errorf("bond nominal/aci metadata not cached: %+v", bond)
	}
}
