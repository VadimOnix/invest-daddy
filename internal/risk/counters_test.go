package risk

import (
	"path/filepath"
	"testing"
)

func TestCountersPersistAndRollover(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counters.json")
	s := NewCounterStore(path)
	if err := s.Add("2026-08-06", 1, 5000); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("2026-08-06", 1, 2500); err != nil {
		t.Fatal(err)
	}
	orders, turnover := s.Get("2026-08-06")
	if orders != 2 || turnover != 7500 {
		t.Errorf("got %d/%v", orders, turnover)
	}

	s2 := NewCounterStore(path) // рестарт
	orders, turnover = s2.Get("2026-08-06")
	if orders != 2 || turnover != 7500 {
		t.Errorf("after restart: %d/%v", orders, turnover)
	}
	orders, turnover = s2.Get("2026-08-07") // новая дата
	if orders != 0 || turnover != 0 {
		t.Errorf("new day must be zero: %d/%v", orders, turnover)
	}
}
