package dividend

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/instruments"
)

func TestCalculateT1DatesAndHolidays(t *testing.T) {
	// 2026-05-11 (понедельник) после праздника 9 мая (суббота) -> cum = пятница 2026-05-08, ex = вторник 2026-05-12
	lastBuy, preExit, exDate, err := CalculateT1Dates("2026-05-11", "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if lastBuy != "2026-05-08" || preExit != "2026-05-06" || exDate != "2026-05-11" {
		t.Fatalf("unexpected T+1 dates: lastBuy=%s preExit=%s exDate=%s", lastBuy, preExit, exDate)
	}

	// Реестр в субботу 2026-07-18 -> последняя сессия <= реестра = пятница 17.07 -> cum = 16.07, ex = 17.07
	lastBuy, preExit, exDate, err = CalculateT1Dates("2026-07-18", "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if lastBuy != "2026-07-16" || preExit != "2026-07-14" || exDate != "2026-07-17" {
		t.Fatalf("weekend record date: lastBuy=%s preExit=%s exDate=%s", lastBuy, preExit, exDate)
	}
}

func TestJournalVersioningCancellationAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.json")
	j, err := OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)
	ev1, err := j.Upsert(UpsertInput{
		Ticker:            "SBER",
		UID:               "uid-sber",
		DividendRUB:       37.0,
		AnnouncementDate:  "2026-04-21",
		RecordDate:        "2026-07-20",
		Status:            StatusRecommended,
		Source:            "e-disclosure",
		SourceURL:         "https://example.local/sber",
		BrokerVerified:    true,
		BrokerDividendRUB: 37.0,
		BrokerRecordDate:  "2026-07-20",
	}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if ev1.Version != 1 || ev1.Issuer != "SBER" || ev1.BrokerMismatch != "" {
		t.Fatalf("unexpected v1: %+v", ev1)
	}

	// Отмена на ГОСА должна создать v2 и сохранить историю версий.
	ev2, err := j.Upsert(UpsertInput{
		Ticker:      "SBER",
		DividendRUB: 37.0,
		RecordDate:  "2026-07-20",
		Status:      StatusCancelled,
		CancelDate:  "2026-06-25",
		Source:      "gosa",
		Notes:       "ГОСА не утвердило дивиденды",
	}, t0.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if ev2.Version != 2 || ev2.Status != StatusCancelled || len(ev2.Revisions) != 2 {
		t.Fatalf("unexpected v2: %+v", ev2)
	}

	// Проверка восстановления с диска.
	j2, err := OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	list := j2.List()
	if len(list) != 1 || list[0].Status != StatusCancelled || list[0].Version != 2 {
		t.Fatalf("reload failed: %+v", list)
	}
}

func TestSizeHedgedPairAcrossCapitals(t *testing.T) {
	// 1. 50 000 ₽ / 5 слотов = 10 000 ₽ -> не помещается 1 контракт MXI (~22 400 + 30% ГО = 29 120 ₽).
	sz50 := SizeHedgedPair(10_000, 270, 1, 2240, 10, 2643.88, 0.30, 0.0008, 0.0005, 1.10)
	if sz50.FutContracts != 0 || sz50.StockQty != 0 {
		t.Fatalf("50k slot must not force a short, got %+v", sz50)
	}

	// 2. 300 000 ₽ / 5 слотов = 60 000 ₽ -> 2 контракта MXI (44 800 ₽ + 13 440 ₽ ГО = 58 240 ₽ <= 60 000 ₽).
	sz300 := SizeHedgedPair(60_000, 270, 1, 2240, 10, 2643.88, 0.30, 0.0008, 0.0005, 1.10)
	if sz300.FutContracts != 2 || sz300.StockNotional < sz300.FutNotional || sz300.TotalNeedRUB > 60_000 {
		t.Fatalf("unexpected 300k sizing: %+v", sz300)
	}

	// 3. 600 000 ₽ / 5 слотов = 120 000 ₽ -> 4 контракта MXI (89 600 ₽ + 26 880 ₽ ГО <= 120 000 ₽).
	sz600 := SizeHedgedPair(120_000, 270, 1, 2240, 10, 2643.88, 0.30, 0.0008, 0.0005, 1.10)
	if sz600.FutContracts != 4 || sz600.TotalNeedRUB > 120_000 {
		t.Fatalf("unexpected 600k sizing: %+v", sz600)
	}
}

func TestPickFrontMXIAndRoll(t *testing.T) {
	futs := []instruments.Instrument{
		{UID: "u-z6", Ticker: "MMZ6", Type: "future", Currency: "rub", BasicAsset: "IMOEX", ExpirationDate: "2026-12-17", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50},
		{UID: "u-h7", Ticker: "MMH7", Type: "future", Currency: "rub", BasicAsset: "IMOEX", ExpirationDate: "2027-03-18", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50},
		{UID: "u-m7", Ticker: "MMM7", Type: "future", Currency: "rub", BasicAsset: "IMOEX", ExpirationDate: "2027-06-17", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50},
		{UID: "u-perp", Ticker: "IMOEXF", Type: "future", Currency: "rub", BasicAsset: "IMOEX", ExpirationDate: "2100-01-01", MinPriceIncrement: 0.5, MinPriceIncrementAmount: 5.0},
	}
	asOf := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if !NeedsRoll(asOf, "2026-12-17", 5) {
		t.Fatal("MMZ6 on Dec 14 must require roll (3 days left <= 5)")
	}
	front, ok := PickFrontMXI(asOf, futs, 12)
	if !ok || front.Ticker != "MMH7" {
		t.Fatalf("want MMH7 as front on Dec 14, got %+v (ok=%v)", front, ok)
	}
}

func TestPaperLifecycleRollExCloseDivAndRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paper.json")
	ps, err := OpenPaperStore(path)
	if err != nil {
		t.Fatal(err)
	}

	mmh7 := instruments.Instrument{
		UID: "u-h7", Ticker: "MMH7", Type: "future", Currency: "rub", BasicAsset: "IMOEX",
		ExpirationDate: "2027-03-18", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50, InitialMarginOnSell: 2643.88,
	}
	mmm7 := instruments.Instrument{
		UID: "u-m7", Ticker: "MMM7", Type: "future", Currency: "rub", BasicAsset: "IMOEX",
		ExpirationDate: "2027-06-17", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50, InitialMarginOnSell: 2700.0,
	}
	ev := Event{
		ID:               "SBER:2027-03-22",
		Ticker:           "SBER",
		Issuer:           "SBER",
		UID:              "uid-sber",
		AnnouncementDate: "2027-03-01",
		RecordDate:       "2027-03-22",
		LastBuyDate:      "2027-03-19",
		PreExitDate:      "2027-03-17",
		ExDate:           "2027-03-22",
		DividendRUB:      30.0, // ~10% при цене 300
		Status:           StatusRecommended,
	}
	opts := DefaultEvalOptions()
	opts.MaxStaleAnnDays = 30

	// День 1 (2027-03-02): вход в SBER + шорт MMH7 (до экспирации 16 дней >= 12).
	_, err = ps.StepAll(MarketSnapshot{
		Date:       "2027-03-02",
		FundPrices: map[string]float64{"SBFR": 16.00, "LQDT": 2.15, "TMON@": 170.00},
		StockQuotes: map[string]MarketQuote{
			"SBER": {Ticker: "SBER", UID: "uid-sber", PriorClose: 300, ExecPrice: 300, ADV20RUB: 5e9, Lot: 1, TradingNormal: true},
		},
		FutPrices: map[string]float64{"MMH7": 2250, "MMM7": 2300},
		FutSellGO: map[string]float64{"MMH7": 2643.88, "MMM7": 2700},
		FrontMXI:  &mmh7,
		Events:    []Event{ev},
		EvalOpts:  opts,
	}, time.Date(2027, 3, 2, 18, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}

	// День 2 (2027-03-15): до экспирации MMH7 3 дня <= 5 -> обязательный ролл в MMM7!
	_, err = ps.StepAll(MarketSnapshot{
		Date:       "2027-03-15",
		FundPrices: map[string]float64{"SBFR": 16.10, "LQDT": 2.16, "TMON@": 170.80},
		StockQuotes: map[string]MarketQuote{
			"SBER": {Ticker: "SBER", UID: "uid-sber", PriorClose: 310, ExecPrice: 312, ADV20RUB: 5e9, Lot: 1, TradingNormal: true},
		},
		FutPrices: map[string]float64{"MMH7": 2230, "MMM7": 2280},
		FutSellGO: map[string]float64{"MMH7": 2643.88, "MMM7": 2700},
		FrontMXI:  &mmm7,
		Events:    []Event{ev},
		EvalOpts:  opts,
	}, time.Date(2027, 3, 15, 18, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}

	// День 3 (2027-03-17): выход для C4_PRE_300K (cum-2).
	_, err = ps.StepAll(MarketSnapshot{
		Date:       "2027-03-17",
		FundPrices: map[string]float64{"SBFR": 16.12, "LQDT": 2.162, "TMON@": 170.95},
		StockQuotes: map[string]MarketQuote{
			"SBER": {Ticker: "SBER", UID: "uid-sber", PriorClose: 314, ExecPrice: 315, ADV20RUB: 5e9, Lot: 1, TradingNormal: true},
		},
		FutPrices: map[string]float64{"MMM7": 2270},
		FutSellGO: map[string]float64{"MMM7": 2700},
		FrontMXI:  &mmm7,
		Events:    []Event{ev},
		EvalOpts:  opts,
	}, time.Date(2027, 3, 17, 18, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}

	// День 4 (2027-03-22): ex_close -> дивгэп 0.80x (315 -> 291), начисление чистого дива 30*0.87=26.10, закрытие C4_POST и P5_POST!
	summaries, err := ps.StepAll(MarketSnapshot{
		Date:       "2027-03-22",
		FundPrices: map[string]float64{"SBFR": 16.16, "LQDT": 2.166, "TMON@": 171.20},
		StockQuotes: map[string]MarketQuote{
			"SBER": {Ticker: "SBER", UID: "uid-sber", PriorClose: 315, ExecPrice: 291, ADV20RUB: 5e9, Lot: 1, TradingNormal: true},
		},
		FutPrices: map[string]float64{"MMM7": 2250},
		FutSellGO: map[string]float64{"MMM7": 2700},
		FrontMXI:  &mmm7,
		Events:    []Event{ev},
		EvalOpts:  opts,
	}, time.Date(2027, 3, 22, 18, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}

	byName := map[string]PortfolioSummary{}
	for _, s := range summaries {
		byName[s.Name] = s
		if !s.ReconciledOK || s.ReconcileDiffRUB > 0.01 {
			t.Errorf("portfolio %s failed balance reconciliation: diff=%.4f", s.Name, s.ReconcileDiffRUB)
		}
	}
	if byName["C4_POST_300K"].ClosedPairs != 1 || byName["C4_POST_300K"].Wins != 1 {
		t.Fatalf("C4_POST_300K expected 1 winning closed pair: %+v", byName["C4_POST_300K"])
	}
	if byName["C4_POST_600K"].ClosedPairs != 1 || byName["C4_POST_600K"].ProfitRUB <= byName["C4_POST_300K"].ProfitRUB {
		t.Fatalf("C4_POST_600K expected higher profit than 300k: 600k=%+v 300k=%+v", byName["C4_POST_600K"], byName["C4_POST_300K"])
	}
	if byName["P5_POST_50K"].ClosedPairs != 1 || byName["P5_POST_50K"].ProfitRUB <= 0 {
		t.Fatalf("P5_POST_50K expected 1 profitable spot trade: %+v", byName["P5_POST_50K"])
	}
	if byName["C4_PRE_300K"].ReceivablesRUB != 0 || byName["C4_POST_300K"].ReceivablesRUB <= 0 {
		t.Fatalf("receivables mismatch: pre=%+v post=%+v", byName["C4_PRE_300K"], byName["C4_POST_300K"])
	}

	// День 5 (2027-04-07): зачисление дивидендов кэшем (record + 15d = 2027-04-06) + проверка перезагрузки с диска!
	psReloaded, err := OpenPaperStore(path)
	if err != nil {
		t.Fatal(err)
	}
	sumAfter, err := psReloaded.StepAll(MarketSnapshot{
		Date:       "2027-04-07",
		FundPrices: map[string]float64{"SBFR": 16.25, "LQDT": 2.18, "TMON@": 172.00},
		EvalOpts:   opts,
	}, time.Date(2027, 4, 7, 18, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sumAfter {
		if !s.ReconciledOK || math.Abs(s.ReconcileDiffRUB) > 0.01 {
			t.Errorf("after reload+payout %s balance diff=%.4f", s.Name, s.ReconcileDiffRUB)
		}
		if s.Name == "C4_POST_300K" && s.ReceivablesRUB != 0 {
			t.Errorf("C4_POST_300K receivables should settle to 0, got %.2f", s.ReceivablesRUB)
		}
	}
}
