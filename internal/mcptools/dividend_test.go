package mcptools

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/dividend"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
)

func TestDividendAndFuturesMCPTools(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{
		"MCP_SECRET":       "0123456789abcdef0123456789abcdef",
		"TINVEST_TOKEN_RO": "ro-token",
		"CACHE_DIR":        dir,
	}
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2027, 3, 2, 15, 0, 0, 0, time.UTC)
	f := &tinvesttest.Fake{
		GetFuturesMarginFunc: func(_ context.Context, r *investapi.GetFuturesMarginRequest) (*investapi.GetFuturesMarginResponse, error) {
			return &investapi.GetFuturesMarginResponse{
				InitialMarginOnBuy:      &investapi.MoneyValue{Currency: "rub", Units: 2643, Nano: 880_000_000},
				InitialMarginOnSell:     &investapi.MoneyValue{Currency: "rub", Units: 2643, Nano: 880_000_000},
				MinPriceIncrement:       &investapi.Quotation{Nano: 50_000_000},
				MinPriceIncrementAmount: &investapi.Quotation{Nano: 500_000_000},
			}, nil
		},
		GetDividendsFunc: func(_ context.Context, r *investapi.GetDividendsRequest) (*investapi.GetDividendsResponse, error) {
			return &investapi.GetDividendsResponse{Dividends: []*investapi.Dividend{
				{
					DividendNet: &investapi.MoneyValue{Currency: "rub", Units: 30},
					RecordDate:  timestamppb.New(time.Date(2027, 3, 22, 0, 0, 0, 0, time.UTC)),
				},
			}}, nil
		},
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			prices := map[string]*investapi.Quotation{
				"uid-sber":                             {Units: 300},
				"uid-mmh7":                             {Units: 2250},
				"d608ce11-401c-4052-9aba-c72d61146337": {Units: 16},
				"a240edc6-a605-44b3-9801-37b9f7c3d1ff": {Units: 2, Nano: 150_000_000},
				"498ec3ff-ef27-4729-9703-a5aac48d5789": {Units: 170},
			}
			var out []*investapi.LastPrice
			for _, id := range r.GetInstrumentId() {
				if q, ok := prices[id]; ok {
					out = append(out, &investapi.LastPrice{InstrumentUid: id, Price: q})
				}
			}
			return &investapi.GetLastPricesResponse{LastPrices: out}, nil
		},
		GetTradingStatusesFunc: func(_ context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
			var out []*investapi.GetTradingStatusResponse
			for _, id := range r.GetInstrumentId() {
				out = append(out, &investapi.GetTradingStatusResponse{
					InstrumentUid:           id,
					TradingStatus:           investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING,
					ApiTradeAvailableFlag:   true,
					LimitOrderAvailableFlag: true,
				})
			}
			return &investapi.GetTradingStatusesResponse{TradingStatuses: out}, nil
		},
		GetCandlesFunc: func(_ context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
			var cs []*investapi.HistoricCandle
			// 20 завершённых дневных свечей строго ДО 2027-03-02 с оборотом 300 * 1_000_000 = 300M ₽ >= 50M.
			for d := 22; d >= 1; d-- {
				ts := now.AddDate(0, 0, -d)
				cs = append(cs, &investapi.HistoricCandle{
					Close:      &investapi.Quotation{Units: 300},
					Volume:     1_000_000,
					Time:       timestamppb.New(ts),
					IsComplete: true,
				})
			}
			return &investapi.GetCandlesResponse{Candles: cs}, nil
		},
	}
	conn := f.Start(t)
	cl := tinvest.NewClients(conn)

	cache := instruments.New(filepath.Join(dir, "inst.json"), 24*time.Hour, func(context.Context) ([]instruments.Instrument, error) {
		list := make([]instruments.Instrument, 0, 160)
		// Регрессия: 150 фьючерсов раньше по алфавиту не должны вытеснять MMH7 за limit=100!
		for i := 0; i < 150; i++ {
			list = append(list, instruments.Instrument{
				UID: fmt.Sprintf("uid-aa-%03d", i), Ticker: fmt.Sprintf("AA%02d", i), ClassCode: "SPBFUT",
				Currency: "rub", Type: "future", Lot: 1, BasicAsset: "OTHER", ExpirationDate: "2027-03-18",
			})
		}
		list = append(list,
			instruments.Instrument{UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Currency: "rub", Type: "share", Lot: 1, MinPriceIncrement: 0.01},
			instruments.Instrument{UID: "uid-mmh7", Ticker: "MMH7", ClassCode: "SPBFUT", Currency: "rub", Type: "future", Lot: 1, BasicAsset: "Индекс московской биржи", ExpirationDate: "2027-03-18", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50, InitialMarginOnSell: 2643.88, ShortEnabled: true},
			instruments.Instrument{UID: "d608ce11-401c-4052-9aba-c72d61146337", Ticker: "SBFR", ClassCode: "TQBR", Currency: "rub", Type: "etf", Lot: 1, MinPriceIncrement: 0.002},
			instruments.Instrument{UID: "a240edc6-a605-44b3-9801-37b9f7c3d1ff", Ticker: "LQDT", ClassCode: "SPBRU", Currency: "rub", Type: "etf", Lot: 1, MinPriceIncrement: 0.0001},
			instruments.Instrument{UID: "498ec3ff-ef27-4729-9703-a5aac48d5789", Ticker: "TMON@", ClassCode: "SPBRU", Currency: "rub", Type: "etf", Lot: 1, MinPriceIncrement: 0.01},
		)
		return list, nil
	})
	journal, err := dividend.OpenJournal(filepath.Join(dir, "journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	paper, err := dividend.OpenPaperStore(filepath.Join(dir, "paper.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := &Handlers{
		Cfg:        cfg,
		CL:         cl,
		Cache:      cache,
		DivJournal: journal,
		DivPaper:   paper,
		Now:        func() time.Time { return now },
	}

	// 1. get_futures_margin автоподбирает MMH7 и запрашивает живое ГО.
	_, mOut, err := h.GetFuturesMargin(context.Background(), nil, GetFuturesMarginIn{})
	if err != nil {
		t.Fatal(err)
	}
	if mOut.FrontMXITicker != "MMH7" || len(mOut.Contracts) != 1 || mOut.Contracts[0].PointValueRUB != 10 {
		t.Fatalf("unexpected GetFuturesMargin: %+v", mOut)
	}

	// 2. record_dividend_event записывает событие и сверяет с GetDividends брокера.
	_, evOut, err := h.RecordDividendEvent(context.Background(), nil, RecordDividendEventIn{
		Ticker:           "SBER",
		DividendRUB:      30.0,
		AnnouncementDate: "2027-03-01",
		RecordDate:       "2027-03-22",
		Source:           "e-disclosure",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !evOut.BrokerVerified || evOut.BrokerMismatch != "" || evOut.UID != "uid-sber" {
		t.Fatalf("unexpected recorded event: %+v", evOut)
	}

	// 3. scan_dividend_signals находит SBER и рассчитывает целые лоты + 4 контракта MXI для 600k ₽ (слот 120k).
	_, scOut, err := h.ScanDividendSignals(context.Background(), nil, ScanDividendSignalsIn{CapitalRUB: 600_000})
	if err != nil {
		t.Fatal(err)
	}
	if len(scOut.Evaluation.Candidates) != 1 {
		t.Fatalf("want 1 candidate, got %+v (rejections=%+v)", scOut.Evaluation.Candidates, scOut.Evaluation.Rejections)
	}
	cand := scOut.Evaluation.Candidates[0]
	if cand.HedgeSizing.FutContracts != 4 || cand.SpotSizing.StockLots <= 0 {
		t.Fatalf("unexpected 600k sizing: hedge=%+v spot=%+v", cand.HedgeSizing, cand.SpotSizing)
	}

	// 4. dividend_paper_step открывает позиции во всех бумажных портфелях и сходится по балансу.
	_, pOut, err := h.DividendPaperStep(context.Background(), nil, DividendPaperStepIn{Step: true})
	if err != nil {
		t.Fatal(err)
	}
	if !pOut.Stepped || len(pOut.Portfolios) < 8 {
		t.Fatalf("unexpected paper step: %+v", pOut)
	}
	for _, pf := range pOut.Portfolios {
		if !pf.ReconciledOK {
			t.Errorf("portfolio %s failed reconciliation: diff=%v", pf.Name, pf.ReconcileDiffRUB)
		}
		if pf.Name == "C4_POST_600K" && pf.OpenPairs != 1 {
			t.Errorf("C4_POST_600K expected 1 open pair, got %+v", pf)
		}
		if pf.Name == "P5_POST_50K" && pf.OpenPairs != 1 {
			t.Errorf("P5_POST_50K expected 1 open pair, got %+v", pf)
		}
	}

	// 5. sync_broker_dividends идемпотентно сверяет существующее событие, не перетирая AnnouncementDate.
	_, syncOut, err := h.SyncBrokerDividends(context.Background(), nil, SyncBrokerDividendsIn{Tickers: []string{"SBER"}})
	if err != nil {
		t.Fatalf("SyncBrokerDividends failed: %v", err)
	}
	if syncOut.CheckedShares != 1 || syncOut.Unchanged != 1 || syncOut.Mismatches != 0 {
		t.Fatalf("unexpected SyncBrokerDividends result: %+v", syncOut)
	}
}
