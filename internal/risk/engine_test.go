package risk

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	return NewEngine(cfg, NewCounterStore(filepath.Join(dir, "counters.json")), audit)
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
	if err := e.CheckOrder(intent(), sber, snap()); err != nil {
		t.Fatalf("must pass: %v", err)
	}
}

func TestWrongAccount(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.AccountID = "acc-main"
	if err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrAccountForbidden) {
		t.Fatalf("want ErrAccountForbidden, got %v", err)
	}
}

func TestTradingDisabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.TradingEnabled = false
	if err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("want ErrTradingDisabled, got %v", err)
	}
}

func TestKillSwitchBlocks(t *testing.T) {
	cfg := testConfig(t)
	os.WriteFile(cfg.KillSwitchFile, nil, 0o644)
	if err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("want ErrTradingDisabled, got %v", err)
	}
}

func TestWhitelist(t *testing.T) {
	e := testEngine(t, testConfig(t))
	other := instruments.Instrument{UID: "uid-x", Ticker: "GAZP", Lot: 10, Currency: "rub"}
	i := intent()
	i.InstrumentID = "uid-x"
	if err := e.CheckOrder(i, other, snap()); !errors.Is(err, ErrNotWhitelisted) {
		t.Fatalf("want ErrNotWhitelisted, got %v", err)
	}
}

func TestNonRubRejected(t *testing.T) {
	cfg := testConfig(t)
	cfg.Whitelist["uid-usd"] = struct{}{}
	usd := instruments.Instrument{UID: "uid-usd", Ticker: "AAPL", Lot: 1, Currency: "usd"}
	i := intent()
	i.InstrumentID = "uid-usd"
	if err := testEngine(t, cfg).CheckOrder(i, usd, snap()); !errors.Is(err, ErrUnsupportedCurrency) {
		t.Fatalf("want ErrUnsupportedCurrency, got %v", err)
	}
}

func TestOrderTooBig(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.Lots = 5 // 5*10*250 = 12500 > 10000
	if err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrOrderTooBig) {
		t.Fatalf("want ErrOrderTooBig, got %v", err)
	}
}

func TestDailyOrderCount(t *testing.T) {
	e := testEngine(t, testConfig(t))
	e.RegisterPosted(intent(), 5000)
	e.RegisterPosted(intent(), 5000)
	if err := e.CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTooManyOrders) {
		t.Fatalf("want ErrTooManyOrders, got %v", err)
	}
}

func TestDailyTurnover(t *testing.T) {
	e := testEngine(t, testConfig(t))
	e.RegisterPosted(intent(), 12000) // осталось 3000 из 15000
	if err := e.CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTurnoverLimit) {
		t.Fatalf("want ErrTurnoverLimit, got %v", err)
	}
}

func TestShortForbidden(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.Direction = "sell"
	i.Lots = 5 // позиция всего 4 лота
	if err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrShortForbidden) {
		t.Fatalf("want ErrShortForbidden, got %v", err)
	}
}

func TestInsufficientCash(t *testing.T) {
	e := testEngine(t, testConfig(t))
	s := snap()
	s.FreeRUB = 1000
	if err := e.CheckOrder(intent(), sber, s); !errors.Is(err, ErrInsufficientCash) {
		t.Fatalf("want ErrInsufficientCash, got %v", err)
	}
}

func TestPositionShare(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxPositionShare = 0.10
	if err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrPositionShare) {
		t.Fatalf("want ErrPositionShare, got %v", err)
	}
}

func TestSellSkipsCashAndShare(t *testing.T) {
	e := testEngine(t, testConfig(t))
	s := snap()
	s.FreeRUB = 0
	i := intent()
	i.Direction = "sell"
	i.Lots = 2
	if err := e.CheckOrder(i, sber, s); err != nil {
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
	e := NewEngine(testConfig(t), NewCounterStore(filepath.Join(dir, "c.json")), audit)
	e.CheckOrder(intent(), sber, snap())
	audit.Close()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"event":"order_check"`) || !strings.Contains(string(data), `"ts"`) {
		t.Errorf("audit content: %s", data)
	}
}
