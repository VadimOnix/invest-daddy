package risk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

type dayCounters struct {
	Date     string  `json:"date"`
	Orders   int     `json:"orders"`
	Turnover float64 `json:"turnover"`
}

// CounterStore — дневные счётчики заявок/оборота с персистентностью в JSON.
type CounterStore struct {
	mu   sync.Mutex
	path string
	cur  dayCounters
}

func NewCounterStore(path string) *CounterStore {
	s := &CounterStore{path: path}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &s.cur)
	}
	return s
}

func (s *CounterStore) Get(date string) (orders int, turnover float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Date != date {
		return 0, 0
	}
	return s.cur.Orders, s.cur.Turnover
}

func (s *CounterStore) Add(date string, orders int, turnover float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Date != date {
		s.cur = dayCounters{Date: date}
	}
	s.cur.Orders += orders
	s.cur.Turnover += turnover
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(s.cur)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
