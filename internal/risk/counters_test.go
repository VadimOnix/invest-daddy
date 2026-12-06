package risk

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func mustStore(t *testing.T, path string) *CounterStore {
	t.Helper()
	s, err := NewCounterStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCountersPersistAndRollover(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counters.json")
	s := mustStore(t, path)
	if err := s.Reserve("2026-08-06", 5000, 10, 100000); err != nil {
		t.Fatal(err)
	}
	if err := s.Reserve("2026-08-06", 2500, 10, 100000); err != nil {
		t.Fatal(err)
	}
	orders, turnover := s.Get("2026-08-06")
	if orders != 2 || turnover != 7500 {
		t.Errorf("got %d/%v", orders, turnover)
	}

	s2 := mustStore(t, path) // рестарт
	orders, turnover = s2.Get("2026-08-06")
	if orders != 2 || turnover != 7500 {
		t.Errorf("after restart: %d/%v", orders, turnover)
	}
	orders, turnover = s2.Get("2026-08-07") // новая дата
	if orders != 0 || turnover != 0 {
		t.Errorf("new day must be zero: %d/%v", orders, turnover)
	}
}

func TestReserveRejectsOverCap(t *testing.T) {
	s := mustStore(t, filepath.Join(t.TempDir(), "counters.json"))
	if err := s.Reserve("2026-08-06", 5000, 1, 100000); err != nil {
		t.Fatal(err)
	}
	err := s.Reserve("2026-08-06", 5000, 1, 100000)
	if !errors.Is(err, ErrTooManyOrders) {
		t.Fatalf("want ErrTooManyOrders, got %v", err)
	}
	// Отказ не должен ничего мутировать.
	orders, turnover := s.Get("2026-08-06")
	if orders != 1 || turnover != 5000 {
		t.Errorf("rejected reserve must not change counters: %d/%v", orders, turnover)
	}
}

func TestReserveRejectsOverTurnover(t *testing.T) {
	s := mustStore(t, filepath.Join(t.TempDir(), "counters.json"))
	if err := s.Reserve("2026-08-06", 9000, 10, 10000); err != nil {
		t.Fatal(err)
	}
	err := s.Reserve("2026-08-06", 2000, 10, 10000) // 9000+2000 > 10000
	if !errors.Is(err, ErrTurnoverLimit) {
		t.Fatalf("want ErrTurnoverLimit, got %v", err)
	}
}

func TestReserveRejectsInvalidSum(t *testing.T) {
	s := mustStore(t, filepath.Join(t.TempDir(), "counters.json"))
	for _, sum := range []float64{0, -1, math.Inf(1), math.Inf(-1), math.NaN()} {
		if err := s.Reserve("2026-08-06", sum, 10, 100000); err == nil {
			t.Errorf("sum=%v: want error, got nil", sum)
		}
	}
}

func TestReleaseFreesSlotAndFloorsAtZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counters.json")
	s := mustStore(t, path)
	if err := s.Reserve("2026-08-06", 5000, 1, 100000); err != nil {
		t.Fatal(err)
	}
	if err := s.Release("2026-08-06", 5000); err != nil {
		t.Fatal(err)
	}
	orders, turnover := s.Get("2026-08-06")
	if orders != 0 || turnover != 0 {
		t.Fatalf("release must free the slot: %d/%v", orders, turnover)
	}
	// Releasing more than was ever reserved must floor at zero, not go negative.
	if err := s.Release("2026-08-06", 999); err != nil {
		t.Fatal(err)
	}
	orders, turnover = s.Get("2026-08-06")
	if orders != 0 || turnover != 0 {
		t.Errorf("floor at zero: got %d/%v", orders, turnover)
	}

	// Slot must be reusable after release, surviving restart too.
	if err := s.Reserve("2026-08-06", 5000, 1, 100000); err != nil {
		t.Fatalf("slot must be free after release: %v", err)
	}
	s2 := mustStore(t, path)
	orders, turnover = s2.Get("2026-08-06")
	if orders != 1 || turnover != 5000 {
		t.Errorf("after restart: %d/%v", orders, turnover)
	}
}

func TestNewCounterStoreFailsClosedOnCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counters.json")
	if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCounterStore(path); err == nil {
		t.Fatal("want error for corrupt counters file, got nil (silent reset of daily budget)")
	}
}

func TestNewCounterStoreMissingFileIsFreshZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.json")
	s, err := NewCounterStore(path)
	if err != nil {
		t.Fatalf("missing file must not be an error: %v", err)
	}
	orders, turnover := s.Get("2026-08-06")
	if orders != 0 || turnover != 0 {
		t.Errorf("fresh store must be zero: %d/%v", orders, turnover)
	}
}

func TestCounterStoreRejectsNegativeCorruptValuesAndClearsFloatDust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counters.json")
	if err := os.WriteFile(path, []byte(`{"date":"2026-08-06","orders":-5,"turnover":100}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCounterStore(path); err == nil {
		t.Fatal("expected error for negative orders in counters file")
	}
	if err := os.WriteFile(path, []byte(`{"date":"2026-08-06","orders":1,"turnover":-100}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCounterStore(path); err == nil {
		t.Fatal("expected error for negative turnover in counters file")
	}

	s := mustStore(t, filepath.Join(t.TempDir(), "clean.json"))
	// 0.1 + 0.2 - 0.3 в IEEE-754 оставляет ~5.55e-17, если не обнулять при Orders==0.
	if err := s.Reserve("2026-08-06", 0.1, 10, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.Reserve("2026-08-06", 0.2, 10, 10); err != nil {
		t.Fatal(err)
	}
	_ = s.Release("2026-08-06", 0.15)
	_ = s.Release("2026-08-06", 0.15)
	orders, turnover := s.Get("2026-08-06")
	if orders != 0 || turnover != 0 {
		t.Errorf("when orders reaches 0, turnover must be exact 0 (no float dust), got orders=%d turnover=%g", orders, turnover)
	}
}
