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

func TestPickFrontMXIRussianBasicAsset(t *testing.T) {
	futs := []instruments.Instrument{
		{UID: "u-h7", Ticker: "MMH7", Type: "future", Currency: "rub", BasicAsset: "Индекс московской биржи", ExpirationDate: "2027-03-19", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50},
		{UID: "u-m7", Ticker: "MMM7", Type: "future", Currency: "rub", BasicAsset: "Индекс московской биржи", ExpirationDate: "2027-06-18", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50},
		{UID: "u-bad", Ticker: "MMHX", Type: "future", Currency: "rub", BasicAsset: "Индекс московской биржи", ExpirationDate: "2027-03-19", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50},
		{UID: "u-mix", Ticker: "MXH7", Type: "future", Currency: "rub", BasicAsset: "IMOEX", ExpirationDate: "2027-03-19", MinPriceIncrement: 25, MinPriceIncrementAmount: 25},
	}
	if !IsMXIContract(futs[0]) || !IsMXIContract(futs[1]) {
		t.Fatal("Russian BasicAsset MMH7/MMM7 must be recognized as MXI contracts")
	}
	if IsMXIContract(futs[2]) || IsMXIContract(futs[3]) {
		t.Fatal("invalid ticker MMHX or full MIX MXH7 must NOT match IsMXIContract")
	}
	front, ok := PickFrontMXI(time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC), futs, 12)
	if !ok || front.Ticker != "MMH7" {
		t.Fatalf("want MMH7 on Dec 30 2026, got %+v (ok=%v)", front, ok)
	}
}

func TestEvaluateLivePortfolioLifecycle(t *testing.T) {
	mmh7 := instruments.Instrument{
		UID: "u-h7", Ticker: "MMH7", Type: "future", Currency: "rub", BasicAsset: "Индекс московской биржи",
		ExpirationDate: "2027-03-19", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50, InitialMarginOnSell: 2661.43,
	}
	mmm7 := instruments.Instrument{
		UID: "u-m7", Ticker: "MMM7", Type: "future", Currency: "rub", BasicAsset: "Индекс московской биржи",
		ExpirationDate: "2027-06-18", MinPriceIncrement: 0.05, MinPriceIncrementAmount: 0.50, InitialMarginOnSell: 2700.0,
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
		DividendRUB:      30.0,
		Status:           StatusRecommended,
	}
	opts := DefaultEvalOptions()

	// 1. Вход в новую пару C4 Post на капитале 600k ₽ (весь кэш в SBFR): вычисляется UnparkLots с сохранением 30% ГО + 5% подушки!
	entryRes := EvaluateLivePortfolio(LiveCheckInput{
		Now:                    time.Date(2027, 3, 2, 10, 0, 0, 0, time.UTC),
		MSKHour:                13,
		MSKMinute:              0,
		MarketOpen:             true,
		SessionPhase:           "main",
		EntryWindowOpen:        true,
		TradingAllowed:         true,
		AllowHedgedFutures:     true,
		AccountID:              "2306508045",
		TotalRUB:               601_000,
		FreeRUB:                500,
		ParkedUID:              "uid-sbfr",
		ParkedTicker:           "SBFR",
		ParkedLot:              1,
		ParkedAvailableLots:    37_000,
		ParkedPrice:            16.20,
		ParkedValueRUB:         599_400,
		ParkingBufferRUB:       500,
		ParkingMinSweepRUB:     5000,
		ParkingFeeBps:          4,
		OrdersRemainingToday:   30,
		TurnoverRemainingToday: 1_500_000,
		FrontMXI:               &mmh7,
		FrontMXIPrice:          2220,
		FrontMXISellGO:         2661.43,
		Events:                 []Event{ev},
		Quotes: map[string]MarketQuote{
			"SBER": {Ticker: "SBER", UID: "uid-sber", PriorClose: 300, ExecPrice: 300, ADV20RUB: 5e9, Lot: 1, TradingNormal: true},
		},
		EvalOpts: opts,
	}, "2027-03-02T13:00:00+03:00")
	if !entryRes.Actionable || len(entryRes.Actions) != 1 || entryRes.Actions[0].Type != "DIV_ENTRY_PAIR" {
		t.Fatalf("expected DIV_ENTRY_PAIR, got %+v", entryRes.Actions)
	}
	act := entryRes.Actions[0]
	if act.FutureContracts != 4 || act.UnparkLots <= 0 || act.RequiredFreeRUBAfter < 50_000 {
		t.Fatalf("unexpected entry action sizing: %+v", act)
	}

	// 2. В день ExDate в 17:15 МСК: DIV_EXIT_PAIR с закрытием шорта MMH7 ПЕРВЫМ.
	exitRes := EvaluateLivePortfolio(LiveCheckInput{
		Now:                time.Date(2027, 3, 22, 14, 15, 0, 0, time.UTC),
		MSKHour:            17,
		MSKMinute:          15,
		MarketOpen:         true,
		SessionPhase:       "main",
		EntryWindowOpen:    true,
		TradingAllowed:     true,
		AllowHedgedFutures: true,
		AccountID:          "2306508045",
		TotalRUB:           605_000,
		FreeRUB:            60_000,
		SharePositions: []LiveSharePosition{{
			UID: "uid-sber", Ticker: "SBER", Issuer: "SBER", Lot: 1, AvailableLots: 300,
			Quantity: 300, CurrentPrice: 290, ValueRUB: 87_000,
			EventID: ev.ID, ExDate: ev.ExDate, EventStatus: StatusApproved,
		}},
		FuturePositions: []LiveFuturePosition{{
			UID: "u-h7", Ticker: "MMH7", ExpirationDate: "2027-06-18",
			SignedLots: -4, CurrentPrice: 2220, PointValueRUB: 10, NotionalRUB: 88_800,
		}},
		FrontMXI:       &mmm7,
		FrontMXIPrice:  2260,
		FrontMXISellGO: 2700,
		EvalOpts:       opts,
	}, "2027-03-22T17:15:00+03:00")
	if !exitRes.Actionable || len(exitRes.Actions) != 1 || exitRes.Actions[0].Type != "DIV_EXIT_PAIR" {
		t.Fatalf("expected DIV_EXIT_PAIR on ExDate >= 17:00 MSK, got %+v", exitRes.Actions)
	}
	if exitRes.Actions[0].FutureDirection != "buy" || exitRes.Actions[0].FutureContracts != 4 {
		t.Fatalf("exit must buy back 4 short contracts first, got %+v", exitRes.Actions[0])
	}

	// 3. Ролл за <= 5 дней до экспирации имеет приоритет #1 (DIV_ROLL_HEDGE).
	rollRes := EvaluateLivePortfolio(LiveCheckInput{
		Now:                time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC),
		MSKHour:            13,
		MSKMinute:          0,
		MarketOpen:         true,
		SessionPhase:       "main",
		TradingAllowed:     true,
		AllowHedgedFutures: true,
		AccountID:          "2306508045",
		TotalRUB:           600_000,
		FreeRUB:            60_000,
		SharePositions: []LiveSharePosition{{
			UID: "uid-sber", Ticker: "SBER", Issuer: "SBER", Lot: 1, AvailableLots: 300,
			Quantity: 300, CurrentPrice: 300, ValueRUB: 90_000, ExDate: "2027-03-22", EventStatus: StatusApproved,
		}},
		FuturePositions: []LiveFuturePosition{{
			UID: "u-h7", Ticker: "MMH7", ExpirationDate: "2027-03-19",
			SignedLots: -4, CurrentPrice: 2220, PointValueRUB: 10, NotionalRUB: 88_800, NeedsRoll: true,
		}},
		FrontMXI:       &mmm7,
		FrontMXIPrice:  2260,
		FrontMXISellGO: 2700,
		EvalOpts:       opts,
	}, "2027-03-15T13:00:00+03:00")
	if !rollRes.Actionable || rollRes.Actions[0].Type != "DIV_ROLL_HEDGE" || rollRes.Actions[0].RollToFutureTicker != "MMM7" {
		t.Fatalf("expected DIV_ROLL_HEDGE to MMM7, got %+v", rollRes.Actions)
	}

	// 4. Парковка кэша запрещена, если свободные рубли не превышают FORTS резерв + minSweep!
	noParkRes := EvaluateLivePortfolio(LiveCheckInput{
		Now:                  time.Date(2027, 3, 5, 10, 0, 0, 0, time.UTC),
		MSKHour:              13,
		MSKMinute:            0,
		MarketOpen:           true,
		SessionPhase:         "main",
		TradingAllowed:       true,
		AllowHedgedFutures:   true,
		AccountID:            "2306508045",
		TotalRUB:             600_000,
		FreeRUB:              58_000, // резерв = 88800*0.30 + 600000*0.05 = 56640 + 500 = 57140 -> surplus 860 < 5000!
		ParkedUID:            "uid-sbfr",
		ParkedTicker:         "SBFR",
		ParkedLot:            1,
		ParkedPrice:          16.20,
		ParkingBufferRUB:     500,
		ParkingMinSweepRUB:   5000,
		OrdersRemainingToday: 20,
		SharePositions: []LiveSharePosition{{
			UID: "uid-sber", Ticker: "SBER", Issuer: "SBER", Lot: 1, AvailableLots: 300,
			Quantity: 300, CurrentPrice: 300, ValueRUB: 90_000, ExDate: "2027-03-22", EventStatus: StatusApproved,
		}},
		FuturePositions: []LiveFuturePosition{{
			UID: "u-h7", Ticker: "MMH7", ExpirationDate: "2027-03-19",
			SignedLots: -4, CurrentPrice: 2220, PointValueRUB: 10, NotionalRUB: 88_800,
		}},
		FrontMXI: &mmh7, FrontMXIPrice: 2220, FrontMXISellGO: 2661.43,
		EvalOpts: opts,
	}, "2027-03-05T13:00:00+03:00")
	if noParkRes.Actionable {
		t.Fatalf("must NOT trigger cash park when free RUB is needed for FORTS margin reserve, got %+v", noParkRes.Actions)
	}
}
