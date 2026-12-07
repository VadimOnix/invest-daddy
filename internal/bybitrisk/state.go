// Package bybitrisk — серверные риск-лимиты, учёт просадки и paper-симулятор для Bybit V5.
package bybitrisk

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// EquitySnapshot хранит персистентный High-Water Mark и стартовый капитал дня (UTC)
// для расчёта просадки и дневного circuit-breaker.
type EquitySnapshot struct {
	PeakEquityUSDT     float64   `json:"peak_equity_usdt"`
	DayDate            string    `json:"day_date"`
	DayStartEquityUSDT float64   `json:"day_start_equity_usdt"`
	LastEquityUSDT     float64   `json:"last_equity_usdt"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// EquityTracker потокобезопасно отслеживает HWM и дневную просадку с атомарной записью на диск.
type EquityTracker struct {
	mu   sync.Mutex
	path string
	cur  EquitySnapshot
}

func NewEquityTracker(path string) (*EquityTracker, error) {
	t := &EquityTracker{path: path}
	if path == "" {
		return t, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return t, nil
		}
		return nil, fmt.Errorf("bybitrisk: read equity state %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &t.cur); err != nil {
		return nil, fmt.Errorf("bybitrisk: corrupt equity state %s: %w", path, err)
	}
	return t, nil
}

// Observe обновляет HWM и дневную базу по текущему TotalEquity и возвращает
// (drawdownFrac [0..1], dailyReturnFrac, snapshot).
func (t *EquityTracker) Observe(date string, equity float64) (ddFrac float64, dailyRetFrac float64, snap EquitySnapshot) {
	if !(equity > 0) || math.IsInf(equity, 0) {
		t.mu.Lock()
		defer t.mu.Unlock()
		return t.calcLocked(), t.calcDailyLocked(), t.cur
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	changed := false
	if equity > t.cur.PeakEquityUSDT {
		t.cur.PeakEquityUSDT = equity
		changed = true
	}
	if t.cur.DayDate != date || t.cur.DayStartEquityUSDT <= 0 {
		t.cur.DayDate = date
		t.cur.DayStartEquityUSDT = equity
		changed = true
	}
	if math.Abs(equity-t.cur.LastEquityUSDT) > 1e-6 {
		t.cur.LastEquityUSDT = equity
		t.cur.UpdatedAt = time.Now().UTC()
		changed = true
	}
	if changed && t.path != "" {
		_ = t.persistLocked()
	}
	return t.calcLocked(), t.calcDailyLocked(), t.cur
}

// Snapshot возвращает последнее известное состояние без сетевого обновления.
func (t *EquityTracker) Snapshot() (ddFrac float64, dailyRetFrac float64, snap EquitySnapshot) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calcLocked(), t.calcDailyLocked(), t.cur
}

func (t *EquityTracker) calcLocked() float64 {
	if t.cur.PeakEquityUSDT <= 0 || t.cur.LastEquityUSDT <= 0 {
		return 0
	}
	dd := (t.cur.PeakEquityUSDT - t.cur.LastEquityUSDT) / t.cur.PeakEquityUSDT
	if dd < 0 {
		return 0
	}
	return dd
}

func (t *EquityTracker) calcDailyLocked() float64 {
	if t.cur.DayStartEquityUSDT <= 0 || t.cur.LastEquityUSDT <= 0 {
		return 0
	}
	return (t.cur.LastEquityUSDT - t.cur.DayStartEquityUSDT) / t.cur.DayStartEquityUSDT
}

func (t *EquityTracker) persistLocked() error {
	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(t.cur, "", "  ")
	if err != nil {
		return err
	}
	tmp := t.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, t.path)
}
