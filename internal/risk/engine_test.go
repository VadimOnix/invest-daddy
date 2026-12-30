package risk

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"MCP_SECRET":               strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":         "ro",
		"TINVEST_TOKEN_TRADE":      "trade",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": "acc-exp",
		"INSTRUMENT_WHITELIST":     "uid-sber,SU26238",
		"KILL_SWITCH_FILE":         filepath.Join(dir, "ks"),
		"MAX_ORDER_RUB":            "10000",
		"MAX_POSITION_SHARE":       "0.5",
		"MAX_ORDERS_PER_DAY":       "2",
		"MAX_TURNOVER_PER_DAY":     "15000",
	}
	c, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testEngine(t *testing.T, cfg *config.Config) *Engine {
	t.Helper()
	dir := t.TempDir()
	audit, err := OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	cs, err := NewCounterStore(filepath.Join(dir, "counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	return NewEngine(cfg, cs, audit)
}

var sber = instruments.Instrument{UID: "uid-sber", Ticker: "SBER", Lot: 10, Currency: "rub", Type: "share"}

func snap() Snapshot {
	return Snapshot{
		TotalRUB: 100000, FreeRUB: 50000,
		PositionValueRUB: map[string]float64{"uid-sber": 10000},
		PositionLots:     map[string]int64{"uid-sber": 4},
	}
}

// intent: 2 лота * 10 акций * 250 ₽ = 5000 ₽
func intent() OrderIntent {
	return OrderIntent{AccountID: "acc-exp", InstrumentID: "uid-sber", Lots: 2, Price: 250, Direction: "buy"}
}

func TestHappyPath(t *testing.T) {
	e := testEngine(t, testConfig(t))
	res, err := e.CheckOrder(intent(), sber, snap())
	if err != nil {
		t.Fatalf("must pass: %v", err)
	}
	if res == nil || res.Sum != 5000 {
		t.Fatalf("want reservation with sum 5000, got %+v", res)
	}
}

func TestWrongAccount(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.AccountID = "acc-main"
	if _, err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrAccountForbidden) {
		t.Fatalf("want ErrAccountForbidden, got %v", err)
	}
}

func TestTradingDisabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.TradingEnabled = false
	if _, err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("want ErrTradingDisabled, got %v", err)
	}
}

func TestKillSwitchBlocks(t *testing.T) {
	cfg := testConfig(t)
	os.WriteFile(cfg.KillSwitchFile, nil, 0o644)
	if _, err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("want ErrTradingDisabled, got %v", err)
	}
}

func TestWhitelist(t *testing.T) {
	e := testEngine(t, testConfig(t))
	other := instruments.Instrument{UID: "uid-x", Ticker: "GAZP", Lot: 10, Currency: "rub", Type: "share"}
	i := intent()
	i.InstrumentID = "uid-x"
	if _, err := e.CheckOrder(i, other, snap()); !errors.Is(err, ErrNotWhitelisted) {
		t.Fatalf("want ErrNotWhitelisted, got %v", err)
	}
}

func TestNonRubRejected(t *testing.T) {
	cfg := testConfig(t)
	cfg.Whitelist["uid-usd"] = struct{}{}
	usd := instruments.Instrument{UID: "uid-usd", Ticker: "AAPL", Lot: 1, Currency: "usd", Type: "share"}
	i := intent()
	i.InstrumentID = "uid-usd"
	if _, err := testEngine(t, cfg).CheckOrder(i, usd, snap()); !errors.Is(err, ErrUnsupportedCurrency) {
		t.Fatalf("want ErrUnsupportedCurrency, got %v", err)
	}
}

// Валюта из кэша инструментов не гарантированно в нижнем регистре — сравнение
// обязано быть case-insensitive, как и в trade.go (EqualFold там же).
func TestRubCurrencyCaseInsensitive(t *testing.T) {
	e := testEngine(t, testConfig(t))
	upper := sber
	upper.Currency = "RUB"
	if _, err := e.CheckOrder(intent(), upper, snap()); err != nil {
		t.Fatalf("uppercase RUB currency must pass whitelist+currency check: %v", err)
	}
}

func TestOrderTooBig(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.Lots = 5 // 5*10*250 = 12500 > 10000
	if _, err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrOrderTooBig) {
		t.Fatalf("want ErrOrderTooBig, got %v", err)
	}
}

func TestDailyOrderCount(t *testing.T) {
	e := testEngine(t, testConfig(t)) // MAX_ORDERS_PER_DAY=2
	if _, err := e.CheckOrder(intent(), sber, snap()); err != nil {
		t.Fatalf("order 1 must pass: %v", err)
	}
	if _, err := e.CheckOrder(intent(), sber, snap()); err != nil {
		t.Fatalf("order 2 must pass: %v", err)
	}
	if _, err := e.CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTooManyOrders) {
		t.Fatalf("want ErrTooManyOrders, got %v", err)
	}
}

func TestDailyTurnover(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxOrdersPerDay = 10 // изолируем именно лимит оборота от лимита числа заявок
	e := testEngine(t, cfg)
	// 3 заявки по 5000 = 15000, укладывается день-в-день; 4-я выталкивает за лимит.
	for i := 0; i < 3; i++ {
		if _, err := e.CheckOrder(intent(), sber, snap()); err != nil {
			t.Fatalf("order %d must pass: %v", i+1, err)
		}
	}
	if _, err := e.CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTurnoverLimit) {
		t.Fatalf("want ErrTurnoverLimit, got %v", err)
	}
}

func TestShortForbidden(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.Direction = "sell"
	i.Lots = 5 // позиция всего 4 лота; заодно 5*10*250=12500 > MAX_ORDER_RUB —
	// шорт должен отклоняться раньше и вместо проверки размера заявки.
	if _, err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrShortForbidden) {
		t.Fatalf("want ErrShortForbidden, got %v", err)
	}
}

func TestInsufficientCash(t *testing.T) {
	e := testEngine(t, testConfig(t))
	s := snap()
	s.FreeRUB = 1000
	if _, err := e.CheckOrder(intent(), sber, s); !errors.Is(err, ErrInsufficientCash) {
		t.Fatalf("want ErrInsufficientCash, got %v", err)
	}
}

// Доля считается к ТЕКУЩЕМУ TotalRUB (покупка меняет состав портфеля, не
// итог): (10000+5000)/100000 = 0.15.
func TestPositionShare(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxPositionShare = 0.10 // 0.15 > 0.10 — должно сработать
	if _, err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrPositionShare) {
		t.Fatalf("want ErrPositionShare, got %v", err)
	}
}

func TestPositionShareFailsClosedOnUnknownTotal(t *testing.T) {
	e := testEngine(t, testConfig(t))
	for _, total := range []float64{0, -1, math.Inf(1), math.NaN()} {
		s := snap()
		s.TotalRUB = total
		if _, err := e.CheckOrder(intent(), sber, s); !errors.Is(err, ErrPositionShare) {
			t.Errorf("total=%v: want ErrPositionShare, got %v", total, err)
		}
	}
}

func TestSellSkipsCashAndShare(t *testing.T) {
	e := testEngine(t, testConfig(t))
	s := snap()
	s.FreeRUB = 0
	s.TotalRUB = 0 // тоже не должно иметь значения для sell
	i := intent()
	i.Direction = "sell"
	i.Lots = 2
	if _, err := e.CheckOrder(i, sber, s); err != nil {
		t.Fatalf("sell within position must pass: %v", err)
	}
}

func TestAuditWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	audit, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := NewCounterStore(filepath.Join(dir, "c.json"))
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(testConfig(t), cs, audit)
	if _, err := e.CheckOrder(intent(), sber, snap()); err != nil {
		t.Fatal(err)
	}
	audit.Close()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"event":"order_check"`) || !strings.Contains(string(data), `"ts"`) {
		t.Errorf("audit content: %s", data)
	}
}

// Аудит обязан отражать и отклонённые заявки, не только успешные — это
// журнал попыток, а не только исполнений.
func TestAuditWritesRejection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	audit, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := NewCounterStore(filepath.Join(dir, "c.json"))
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(testConfig(t), cs, audit)
	i := intent()
	i.AccountID = "acc-main"
	if _, err := e.CheckOrder(i, sber, snap()); err == nil {
		t.Fatal("expected rejection")
	}
	audit.Close()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"event":"order_check"`) ||
		!strings.Contains(string(data), ErrAccountForbidden.Error()) {
		t.Errorf("audit must record the rejection verdict: %s", data)
	}
}

// Если аудит-лог недоступен, заявка отклоняется целиком — включая уже
// сделанную бронь в счётчиках, которая обязана откатиться (иначе лимит
// расходуется на заявку, которая никогда не будет отправлена брокеру).
func TestCheckOrderFailsClosedWhenAuditUnavailable(t *testing.T) {
	dir := t.TempDir()
	audit, err := OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	cs, err := NewCounterStore(filepath.Join(dir, "c.json"))
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(testConfig(t), cs, audit)
	audit.Close() // ломаем аудит-лог до проверки

	if _, err := e.CheckOrder(intent(), sber, snap()); err == nil {
		t.Fatal("want error when audit log is unavailable")
	}
	orders, turnover := cs.Get(time.Now().UTC().Format("2006-01-02"))
	if orders != 0 || turnover != 0 {
		t.Errorf("reservation must be released when audit fails, got orders=%d turnover=%v", orders, turnover)
	}
}

func TestNewEnginePanicsOnNilDeps(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	audit, err := OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer audit.Close()
	cs, err := NewCounterStore(filepath.Join(dir, "c.json"))
	if err != nil {
		t.Fatal(err)
	}

	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: want panic, got none", name)
			}
		}()
		fn()
	}
	mustPanic("nil counters", func() { NewEngine(cfg, nil, audit) })
	mustPanic("nil audit", func() { NewEngine(cfg, cs, nil) })
}

// --- Input hardening: раздел B рабочего задания -----------------------

func TestRejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*OrderIntent, *instruments.Instrument)
		wantErr error
	}{
		{"lots zero", func(i *OrderIntent, _ *instruments.Instrument) { i.Lots = 0 }, ErrInvalidOrder},
		{"lots negative", func(i *OrderIntent, _ *instruments.Instrument) { i.Lots = -1 }, ErrInvalidOrder},
		{"price zero", func(i *OrderIntent, _ *instruments.Instrument) { i.Price = 0 }, ErrInvalidOrder},
		{"price negative", func(i *OrderIntent, _ *instruments.Instrument) { i.Price = -1 }, ErrInvalidOrder},
		{"price NaN", func(i *OrderIntent, _ *instruments.Instrument) { i.Price = math.NaN() }, ErrInvalidOrder},
		{"price +Inf", func(i *OrderIntent, _ *instruments.Instrument) { i.Price = math.Inf(1) }, ErrInvalidOrder},
		{"lot zero", func(_ *OrderIntent, in *instruments.Instrument) { in.Lot = 0 }, ErrInvalidOrder},
		{"lot negative", func(_ *OrderIntent, in *instruments.Instrument) { in.Lot = -1 }, ErrInvalidOrder},
		{"direction empty", func(i *OrderIntent, _ *instruments.Instrument) { i.Direction = "" }, ErrInvalidOrder},
		{"direction BUY uppercase", func(i *OrderIntent, _ *instruments.Instrument) { i.Direction = "BUY" }, ErrInvalidOrder},
		{"direction Sell mixed case", func(i *OrderIntent, _ *instruments.Instrument) { i.Direction = "Sell" }, ErrInvalidOrder},
		{"instrument id mismatch", func(i *OrderIntent, _ *instruments.Instrument) { i.InstrumentID = "uid-other" }, ErrInvalidOrder},
		{"instrument type futures", func(_ *OrderIntent, in *instruments.Instrument) { in.Type = "futures" }, ErrNotWhitelisted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t, testConfig(t))
			i := intent()
			inst := sber
			tc.mutate(&i, &inst)
			_, err := e.CheckOrder(i, inst, snap())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}
		})
	}
}

// --- Reserve-then-commit: раздел A рабочего задания --------------------

// 20 конкурентных заявок при MAX_ORDERS_PER_DAY=2 не должны пропустить
// больше двух — Reserve обязан быть одной атомарной секцией "прочитать
// лимит + занять место", иначе параллельные заявки могут все увидеть один
// и тот же остаток лимита до того, как кто-либо из них его займёт (TOCTOU).
func TestConcurrentReservationsRespectDailyCap(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxOrdersPerDay = 2
	cfg.MaxTurnoverPerDay = 1_000_000 // не должен быть узким местом в этом тесте
	e := testEngine(t, cfg)

	var succeeded int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.CheckOrder(intent(), sber, snap()); err == nil {
				atomic.AddInt64(&succeeded, 1)
			}
		}()
	}
	wg.Wait()

	if succeeded != 2 {
		t.Fatalf("want exactly 2 successful reservations out of 20, got %d", succeeded)
	}
	orders, _ := e.counters.Get(e.today())
	if orders != 2 {
		t.Errorf("counter store must show exactly 2 orders, got %d", orders)
	}
}

func TestReservationReleaseFreesSlot(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxOrdersPerDay = 1
	e := testEngine(t, cfg)

	res1, err := e.CheckOrder(intent(), sber, snap())
	if err != nil {
		t.Fatalf("first order must pass: %v", err)
	}
	if _, err := e.CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTooManyOrders) {
		t.Fatalf("second order must be capped: %v", err)
	}

	if err := res1.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := res1.Release(); err != nil { // идемпотентность: повторный Release — no-op
		t.Fatalf("second release must be a no-op, got: %v", err)
	}

	if _, err := e.CheckOrder(intent(), sber, snap()); err != nil {
		t.Fatalf("slot must be free after release: %v", err)
	}
}

func TestRejectsMisalignedMinPriceIncrement(t *testing.T) {
	e := testEngine(t, testConfig(t))
	inst := sber
	inst.MinPriceIncrement = 0.10

	bad := intent()
	bad.Price = 250.05 // не кратно 0.10
	if _, err := e.CheckOrder(bad, inst, snap()); !errors.Is(err, ErrInvalidOrder) {
		t.Fatalf("want ErrInvalidOrder for misaligned price, got %v", err)
	}

	good := intent()
	good.Price = 250.30 // 250.30 / 0.10 — классическая ловушка float64, должна проходить точно
	if _, err := e.CheckOrder(good, inst, snap()); err != nil {
		t.Fatalf("aligned 250.30 at step 0.10 must pass, got %v", err)
	}
}

func TestBondOrderIncludesACIAndChecksNominalCurrency(t *testing.T) {
	cfg := testConfig(t)
	e := testEngine(t, cfg)

	ofz := instruments.Instrument{
		UID: "uid-ofz", Ticker: "SU26238", Lot: 1, Currency: "rub", Type: "bond",
		Nominal: 1000, NominalCurrency: "rub", AciValue: 30,
	}
	// 10 * (980 + 30) = 10100 > MAX_ORDER_RUB (10000)
	in := OrderIntent{AccountID: "acc-exp", InstrumentID: "uid-ofz", Lots: 10, Price: 980, Direction: "buy"}
	if _, err := e.CheckOrder(in, ofz, snap()); !errors.Is(err, ErrOrderTooBig) {
		t.Fatalf("want ErrOrderTooBig when clean+ACI exceeds MAX_ORDER_RUB, got %v", err)
	}

	// Замещающая облигация: расчёты в RUB, но номинал в USD — запрещено.
	fxBond := ofz
	fxBond.NominalCurrency = "usd"
	in.Lots = 1
	if _, err := e.CheckOrder(in, fxBond, snap()); !errors.Is(err, ErrUnsupportedCurrency) {
		t.Fatalf("want ErrUnsupportedCurrency for non-RUB nominal bond, got %v", err)
	}
}

func TestBuyChecksCommissionBuffer(t *testing.T) {
	cfg := testConfig(t) // CommissionBps по умолчанию 30 (0.30%)
	e := testEngine(t, cfg)
	s := snap()
	s.FreeRUB = 5000 // ровно сумма чистой сделки, но на комиссию 15 ₽ денег нет
	if _, err := e.CheckOrder(intent(), sber, s); !errors.Is(err, ErrInsufficientCash) {
		t.Fatalf("want ErrInsufficientCash when FreeRUB lacks commission buffer, got %v", err)
	}
}

func TestBondTickSizeInPercentOfNominalAndSubNanoPriceAndCurrencyType(t *testing.T) {
	cfg := testConfig(t)
	e := testEngine(t, cfg)

	// Амортизированная облигация: Nominal = 250 ₽, MinPriceIncrement = 0.01 (% номинала)
	// => рублёвый шаг = 0.01 / 100 * 250 = 0.025 ₽.
	amortBond := instruments.Instrument{
		UID: "uid-ofz", Ticker: "SU26238", Lot: 1, Currency: "rub", Type: "bond",
		Nominal: 250, NominalCurrency: "rub", MinPriceIncrement: 0.01,
		AciValue: 5, AciCurrency: "rub",
	}
	// 246.275 ₽ = 98.51% от 250 ₽ (кратно 0.025 ₽) — обязано пройти!
	okIn := OrderIntent{AccountID: "acc-exp", InstrumentID: "uid-ofz", Lots: 1, Price: 246.275, Direction: "buy"}
	if _, err := e.CheckOrder(okIn, amortBond, snap()); err != nil {
		t.Fatalf("valid bond price 246.275 (98.51%% of 250) must pass, got %v", err)
	}

	// Стандартная ОФЗ: Nominal = 1000 ₽, MinPriceIncrement = 0.01 (%) => рублёвый шаг 0.10 ₽.
	// Цена 985.01 ₽ НЕ кратна 0.10 ₽ — обязана отклоняться!
	stdBond := amortBond
	stdBond.Nominal = 1000
	badBondIn := OrderIntent{AccountID: "acc-exp", InstrumentID: "uid-ofz", Lots: 1, Price: 985.01, Direction: "buy"}
	if _, err := testEngine(t, testConfig(t)).CheckOrder(badBondIn, stdBond, snap()); !errors.Is(err, ErrInvalidOrder) {
		t.Fatalf("985.01 RUB must be rejected when bond step is 0.01%% of 1000 (=0.10 RUB), got %v", err)
	}

	// Облигация без известного положительного Nominal или с пустой NominalCurrency — fail-closed.
	noNom := stdBond
	noNom.NominalCurrency = ""
	if _, err := testEngine(t, testConfig(t)).CheckOrder(OrderIntent{AccountID: "acc-exp", InstrumentID: "uid-ofz", Lots: 1, Price: 985.10, Direction: "buy"}, noNom, snap()); err == nil {
		t.Fatal("bond with empty NominalCurrency must fail closed")
	}

	// Облигация с валютным НКД — fail-closed.
	fxAci := stdBond
	fxAci.AciCurrency = "usd"
	if _, err := testEngine(t, testConfig(t)).CheckOrder(OrderIntent{AccountID: "acc-exp", InstrumentID: "uid-ofz", Lots: 1, Price: 985.10, Direction: "buy"}, fxAci, snap()); !errors.Is(err, ErrUnsupportedCurrency) {
		t.Fatalf("bond with non-RUB ACI currency must fail with ErrUnsupportedCurrency, got %v", err)
	}

	// Суб-наносовая цена (4e-10 округляется к Quotation{0,0}) — обязана отклоняться!
	subNano := intent()
	subNano.Price = 4e-10
	if _, err := testEngine(t, testConfig(t)).CheckOrder(subNano, sber, snap()); !errors.Is(err, ErrInvalidOrder) {
		t.Fatalf("sub-nano price rounding to zero Quotation must be rejected, got %v", err)
	}

	// Тип "currency" запрещён для торговли (остатки в Money, номинал кратности не поддержан).
	cfgCur := testConfig(t)
	cfgCur.Whitelist["uid-cny"] = struct{}{}
	cny := instruments.Instrument{UID: "uid-cny", Ticker: "CNYRUB_TOM", Lot: 1000, Currency: "rub", Type: "currency"}
	if _, err := testEngine(t, cfgCur).CheckOrder(OrderIntent{AccountID: "acc-exp", InstrumentID: "uid-cny", Lots: 1, Price: 13, Direction: "buy"}, cny, snap()); !errors.Is(err, ErrNotWhitelisted) {
		t.Fatalf("currency instrument type must be rejected as non-tradable, got %v", err)
	}

	// FreeRUB = NaN в снапшоте не должен проходить проверку кэша.
	nanSnap := snap()
	nanSnap.FreeRUB = math.NaN()
	if _, err := testEngine(t, testConfig(t)).CheckOrder(intent(), sber, nanSnap); !errors.Is(err, ErrInsufficientCash) {
		t.Fatalf("NaN FreeRUB must fail closed with ErrInsufficientCash, got %v", err)
	}

	// Отрицательная текущая позиция (ручной шорт) не должна уменьшать расчётную долю покупки.
	negPosCfg := testConfig(t)
	negPosCfg.MaxPositionShare = 0.04 // покупка 5000 / 100000 = 0.05 > 0.04
	negSnap := snap()
	negSnap.PositionValueRUB["uid-sber"] = -10000 // без зажима (-10000+5000)/100000 = -0.05 <= 0.04!
	if _, err := testEngine(t, negPosCfg).CheckOrder(intent(), sber, negSnap); !errors.Is(err, ErrPositionShare) {
		t.Fatalf("negative existing position must be clamped to 0 for buy share check, got %v", err)
	}
}

func TestCashParkingInstrumentRules(t *testing.T) {
	const uidTMON = "498ec3ff-ef27-4729-9703-a5aac48d5789"
	cfg := testConfig(t)
	cfg.AllowedTradeAccountID = "2306508045"
	cfg.MaxOrderRUB = 15000
	cfg.MaxPositionShare = 0.25
	cfg.MaxOrdersPerDay = 32
	cfg.MaxTurnoverPerDay = 300000
	cfg.CommissionBps = 4
	cfg.CashParkingUID = uidTMON
	cfg.CashParkingFeeBps = 0
	cfg.Whitelist[uidTMON] = struct{}{}

	tmon := instruments.Instrument{
		UID:               uidTMON,
		Ticker:            "TMON@",
		Currency:          "rub",
		Type:              "etf",
		Lot:               1,
		MinPriceIncrement: 0.01,
	}
	sber := instruments.Instrument{
		UID:               "uid-sber",
		Ticker:            "SBER",
		Currency:          "rub",
		Type:              "share",
		Lot:               1,
		MinPriceIncrement: 0.01,
	}

	eng := testEngine(t, cfg)
	sn := Snapshot{
		TotalRUB:         50126,
		FreeRUB:          50126,
		PositionValueRUB: map[string]float64{},
		PositionLots:     map[string]int64{},
	}

	// 1. Покупка TMON@ на 99.6% счёта (295 лотов * 169.18 = 49908.10 ₽ > MaxOrderRUB=15000 и > MaxPositionShare=0.25) проходит.
	res, err := eng.CheckOrder(OrderIntent{
		AccountID:    "2306508045",
		InstrumentID: uidTMON,
		Lots:         295,
		Price:        169.18,
		Direction:    "buy",
	}, tmon, sn)
	if err != nil {
		t.Fatalf("expected full-account TMON@ cash park to pass, got %v", err)
	}
	_ = res.Release()

	// 2. Плечо (сумма > FreeRUB) на TMON@ по-прежнему строго запрещено.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID:    "2306508045",
		InstrumentID: uidTMON,
		Lots:         300, // 300 * 169.18 = 50754 > 50126
		Price:        169.18,
		Direction:    "buy",
	}, tmon, sn); !errors.Is(err, ErrInsufficientCash) {
		t.Fatalf("expected ErrInsufficientCash for TMON@ order above FreeRUB, got %v", err)
	}

	// 3. Шорт на TMON@ строго запрещён.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID:    "2306508045",
		InstrumentID: uidTMON,
		Lots:         1,
		Price:        169.17,
		Direction:    "sell",
	}, tmon, sn); !errors.Is(err, ErrShortForbidden) {
		t.Fatalf("expected ErrShortForbidden for TMON@ sell without lots, got %v", err)
	}

	// 4. Обычные акции по-прежнему жёстко ограничены MaxOrderRUB=15000 и MaxPositionShare=0.25.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID:    "2306508045",
		InstrumentID: "uid-sber",
		Lots:         60, // 60 * 280 = 16800 > 15000
		Price:        280.00,
		Direction:    "buy",
	}, sber, sn); !errors.Is(err, ErrOrderTooBig) {
		t.Fatalf("expected normal equity to remain capped by MaxOrderRUB, got %v", err)
	}
}

func TestDFARiskIsolation_SellBlocked_IssuerCap_BBBCap_AndSeparateCounters(t *testing.T) {
	dir := t.TempDir()
	const (
		uidVIS2   = "a5c36a00-ed94-494f-9b45-250e44c3862d" // ВИС 2 (IG, VIS)
		uidVIS3   = "fb6a254b-c602-44e2-9874-7f66c13f00d7" // ВИС 3 (IG, VIS)
		uidGLRX3  = "1789194e-3b45-47a1-9515-d052f2656bc9" // Глоракс 3 (BBB, GLRX)
		uidCOLDY2 = "fb5238da-4eb6-4fb4-98d9-4c1a52b3aa78" // COLDY 2 (BBB, TLVN)
		uidYNML   = "3a97deec-9b75-42ec-b801-4a7d024c800a" // Яндекс Финтех (IG, YNML)
	)
	m := map[string]string{
		"MCP_SECRET":               strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":         "ro",
		"TINVEST_TOKEN_TRADE":      "trade",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": "2306508045",
		"INSTRUMENT_WHITELIST":     "uid-sber",
		"ALLOWED_DFA_ACCOUNT_ID":   "2303902779",
		"DFA_TRADING_ENABLED":      "true",
		"DFA_ALLOW_SELL":           "false",
		"DFA_WHITELIST":            strings.Join([]string{uidVIS3, uidCOLDY2, uidYNML}, ","),
		"DFA_MAX_ORDER_RUB":        "35000",
		"DFA_MAX_ISSUER_SHARE":     "0.25",
		"DFA_MAX_BBB_SHARE":        "0.20",
		"DFA_MAX_ORDERS_PER_DAY":   "16",
		"DFA_MAX_TURNOVER_PER_DAY": "180000",
		"DFA_COMMISSION_BPS":       "20",
		"KILL_SWITCH_FILE":         filepath.Join(dir, "ks"),
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	eng := testEngine(t, cfg)
	dfaCS, err := NewCounterStore(filepath.Join(dir, "dfa_counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng.AttachDFACounters(dfaCS)

	instYNML := instruments.Instrument{UID: uidYNML, Ticker: "NDM_YNML-PP-FIXPRCNT-04.27", Lot: 1, Currency: "rub", Type: "debt_dfa", MinPriceIncrement: 0.01}
	instVIS3 := instruments.Instrument{UID: uidVIS3, Ticker: "NDM_VIS-PP-FIXPRCNT-03.27", Lot: 1, Currency: "rub", Type: "debt_dfa", MinPriceIncrement: 0.01}
	instCOLDY2 := instruments.Instrument{UID: uidCOLDY2, Ticker: "NDM_TLVN-PP-FIXPRCNT-08.27", Lot: 1, Currency: "rub", Type: "debt_dfa", MinPriceIncrement: 0.01}

	dfaSnap := Snapshot{
		TotalRUB: 164627.23,
		FreeRUB:  43716.63,
		PositionValueRUB: map[string]float64{
			uidVIS2:  100700.00, // 61.17% эмитент VIS
			uidGLRX3: 20210.60,  // 12.28% корзина BBB
		},
		PositionLots: map[string]int64{
			uidVIS2:  100,
			uidGLRX3: 20,
			uidYNML:  5,
		},
	}

	// 1. Кросс-счётная изоляция: купить акцию SBER на Цифровом счёте нельзя, и купить ЦФА на акционном счёте нельзя.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2303902779", InstrumentID: "uid-sber", Lots: 1, Price: 250, Direction: "buy",
	}, sber, dfaSnap); !errors.Is(err, ErrNotWhitelisted) {
		t.Fatalf("expected equity on DFA account to fail ErrNotWhitelisted, got %v", err)
	}
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: uidYNML, Lots: 1, Price: 1010, Direction: "buy",
	}, instYNML, snap()); !errors.Is(err, ErrNotWhitelisted) {
		t.Fatalf("expected DFA on equity account to fail ErrNotWhitelisted, got %v", err)
	}

	// 2. Любая продажа на Цифровом счёте при DFA_ALLOW_SELL=false заблокирована.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2303902779", InstrumentID: uidYNML, Lots: 1, Price: 1015, Direction: "sell",
	}, instYNML, dfaSnap); !errors.Is(err, ErrDFASellForbidden) {
		t.Fatalf("expected ErrDFASellForbidden, got %v", err)
	}

	// 3. ВИС 3 блокируется из-за того, что другой выпуск того же эмитента (ВИС 2) уже занимает 61% > 25%.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2303902779", InstrumentID: uidVIS3, Lots: 1, Price: 1010, Direction: "buy",
	}, instVIS3, dfaSnap); !errors.Is(err, ErrDFAIssuerShare) {
		t.Fatalf("expected ErrDFAIssuerShare on VIS3, got %v", err)
	}

	// 4. COLDY 2 (BBB+) на 15 лотов (15 000 ₽ + 20 210.60 ₽ = 21.39% > 20%) блокируется, а на 12 лотов (12 000 ₽ -> 19.57%) проходит.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2303902779", InstrumentID: uidCOLDY2, Lots: 15, Price: 1000, Direction: "buy",
	}, instCOLDY2, dfaSnap); !errors.Is(err, ErrDFABBBShare) {
		t.Fatalf("expected ErrDFABBBShare on 15 lots COLDY 2, got %v", err)
	}
	resBBB, err := eng.CheckOrder(OrderIntent{
		AccountID: "2303902779", InstrumentID: uidCOLDY2, Lots: 12, Price: 1000, Direction: "buy",
	}, instCOLDY2, dfaSnap)
	if err != nil {
		t.Fatalf("expected 12 lots COLDY 2 within 20%% BBB bucket to pass, got %v", err)
	}
	if resBBB.Sum != 12000 {
		t.Fatalf("unexpected sum: %.2f", resBBB.Sum)
	}

	// 5. Дневные счётчики акционного и цифрового счетов полностью изолированы!
	eqOrders, eqTurn := eng.TodayUsage()
	dfaOrders, dfaTurn := eng.DFATodayUsage()
	if eqOrders != 0 || eqTurn != 0 {
		t.Fatalf("equity counters must remain untouched by DFA order: got %d / %.2f", eqOrders, eqTurn)
	}
	if dfaOrders != 1 || dfaTurn != 12000 {
		t.Fatalf("DFA counters must record 1 / 12000: got %d / %.2f", dfaOrders, dfaTurn)
	}
}

func TestHedgedFuturesRiskControls(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{
		"MCP_SECRET":                    "0123456789abcdef0123456789abcdef",
		"TINVEST_TOKEN_RO":              "ro",
		"TINVEST_TOKEN_TRADE":           "tr",
		"ALLOWED_TRADE_ACCOUNT_ID":      "2306508045",
		"TRADING_ENABLED":               "true",
		"INSTRUMENT_WHITELIST":          "uid-sber,uid-mmh7",
		"MAX_ORDER_RUB":                 "200000",
		"MAX_TURNOVER_PER_DAY":          "1000000",
		"MAX_ORDERS_PER_DAY":            "20",
		"MAX_POSITION_SHARE":            "0.25",
		"ALLOW_HEDGED_FUTURES":          "false",
		"HEDGED_FUTURES_MARGIN_RESERVE": "0.30",
		"HEDGED_FUTURES_CASH_CUSHION":   "0.05",
		"HEDGED_FUTURES_MAX_RATIO":      "1.10",
		"HEDGED_FUTURES_COMMISSION_BPS": "2.5",
	}
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	audit, err := OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	cs, err := NewCounterStore(filepath.Join(dir, "counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, cs, audit)
	eng.today = func() string { return "2026-12-23" }

	mmh7 := instruments.Instrument{
		UID:                     "uid-mmh7",
		Ticker:                  "MMH7",
		ClassCode:               "SPBFUT",
		Currency:                "rub",
		Type:                    "future",
		Lot:                     1,
		MinPriceIncrement:       0.05,
		MinPriceIncrementAmount: 0.50, // 10 RUB / pt
		ExpirationDate:          "2027-03-18",
		InitialMarginOnSell:     2643.88,
		ShortEnabled:            true,
	}
	sber := instruments.Instrument{
		UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Currency: "rub", Type: "share", Lot: 1, MinPriceIncrement: 0.01,
	}

	baseSnap := Snapshot{
		TotalRUB:          300_000,
		FreeRUB:           45_000, // 30% of 44,800 = 13,440 + 5% of 300k = 15,000 -> req ~28,451 <= 45,000
		SpotShareValueRUB: 50_000,
		PositionValueRUB:  map[string]float64{"uid-sber": 50_000},
		PositionLots:      map[string]int64{"uid-sber": 185},
		FutureLots:        map[string]int64{},
	}

	// 1. По умолчанию ALLOW_HEDGED_FUTURES=false — любая заявка по фьючерсу блокируется.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-mmh7", Lots: 2, Price: 2240.00, Direction: "sell",
	}, mmh7, baseSnap); !errors.Is(err, ErrFuturesForbidden) {
		t.Fatalf("want ErrFuturesForbidden when disabled, got %v", err)
	}

	cfg.AllowHedgedFutures = true

	// 2. Спекулятивный лонг фьючерса запрещён (buy без открытого шорта).
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-mmh7", Lots: 1, Price: 2240.00, Direction: "buy",
	}, mmh7, baseSnap); !errors.Is(err, ErrFuturesForbidden) {
		t.Fatalf("want ErrFuturesForbidden for speculative long buy, got %v", err)
	}

	// 3. Непокрытый шорт (3 контракта = 67 200 ₽ > 50 000 * 1.10 = 55 000 ₽) блокируется.
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-mmh7", Lots: 3, Price: 2240.00, Direction: "sell",
	}, mmh7, baseSnap); !errors.Is(err, ErrUnhedgedFutureShort) {
		t.Fatalf("want ErrUnhedgedFutureShort, got %v", err)
	}

	// 4. Нехватка свободных рублей под резерв 30% + 5% буфер (даже если капитал в SBFR!) блокируется.
	lowCashSnap := baseSnap
	lowCashSnap.FreeRUB = 20_000 // меньше требуемых ~28 451 ₽
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-mmh7", Lots: 2, Price: 2240.00, Direction: "sell",
	}, mmh7, lowCashSnap); !errors.Is(err, ErrInsufficientMarginReserve) {
		t.Fatalf("want ErrInsufficientMarginReserve, got %v", err)
	}

	// 5. Хеджированный шорт 2 контрактов MXI (44 800 ₽ <= 55 000 ₽, FreeRUB 45 000 >= 28 451) проходит!
	resShort, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-mmh7", Lots: 2, Price: 2240.00, Direction: "sell",
	}, mmh7, baseSnap)
	if err != nil {
		t.Fatalf("hedged MXI short should pass, got %v", err)
	}
	if resShort.Sum != 44800 {
		t.Fatalf("notional sum = %.2f, want 44800", resShort.Sum)
	}

	// 6. Нельзя продать спотовые акции ДО закрытия короткого фьючерса (ErrSpotHedgeLocked).
	hedgedSnap := baseSnap
	hedgedSnap.FutureLots = map[string]int64{"uid-mmh7": -2}
	hedgedSnap.FutureShortNotionalRUB = 44_800
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-sber", Lots: 100, Price: 270.00, Direction: "sell",
	}, sber, hedgedSnap); !errors.Is(err, ErrSpotHedgeLocked) {
		t.Fatalf("want ErrSpotHedgeLocked when unwinding spot before short, got %v", err)
	}

	// 7. Закрытие шорта (buy 2 контрактов) разрешено даже при нулевых свободных рублях (reduce-only).
	hedgedSnap.FreeRUB = 0
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-mmh7", Lots: 2, Price: 2240.00, Direction: "buy",
	}, mmh7, hedgedSnap); err != nil {
		t.Fatalf("reduce-only buyback of short must pass, got %v", err)
	}

	// 8. Истёкший контракт блокируется при открытии шорта.
	expired := mmh7
	expired.ExpirationDate = "2026-12-17"
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-mmh7", Lots: 1, Price: 2240.00, Direction: "sell",
	}, expired, baseSnap); !errors.Is(err, ErrInvalidOrder) {
		t.Fatalf("want ErrInvalidOrder for expired future, got %v", err)
	}

	// 9. При открытом шорте MXI покупка SBFR (парковка кэша) не может съесть обязательный FORTS-резерв (30% ГО + 5% подушка).
	cfg.CashParkingUID = "uid-sbfr"
	cfg.Whitelist["uid-sbfr"] = struct{}{}
	sbfr := instruments.Instrument{
		UID: "uid-sbfr", Ticker: "SBFR", ClassCode: "TQBR", Currency: "rub", Type: "etf", Lot: 1, MinPriceIncrement: 0.01,
	}
	parkSnap := baseSnap
	parkSnap.FutureLots = map[string]int64{"uid-mmh7": -2}
	parkSnap.FutureShortNotionalRUB = 44_800 // req reserve = 44800*0.30 + 300000*0.05 = 13440 + 15000 = 28440
	parkSnap.FreeRUB = 35_000                // surplus = 6560 ₽
	// Покупка SBFR на 10 000 ₽ оставила бы 25 000 < 28 440 -> обязана отклониться ErrInsufficientMarginReserve!
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-sbfr", Lots: 625, Price: 16.00, Direction: "buy",
	}, sbfr, parkSnap); !errors.Is(err, ErrInsufficientMarginReserve) {
		t.Fatalf("want ErrInsufficientMarginReserve when parking cash violates FORTS reserve, got %v", err)
	}
	// Покупка SBFR на 5 000 ₽ оставляет 30 000 >= 28 440 -> разрешена!
	if _, err := eng.CheckOrder(OrderIntent{
		AccountID: "2306508045", InstrumentID: "uid-sbfr", Lots: 312, Price: 16.00, Direction: "buy",
	}, sbfr, parkSnap); err != nil {
		t.Fatalf("parking strictly surplus RUB above FORTS reserve should pass, got %v", err)
	}
}
