package risk

import (
	"encoding/json"
	"fmt"
	"math"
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
// Reserve/Release — единственный безопасный способ их менять: обе операции
// атомарны под mu, что закрывает TOCTOU-гонку между "прочитать лимит" и
// "записать новое значение" при параллельных заявках.
type CounterStore struct {
	mu   sync.Mutex
	path string
	cur  dayCounters
}

// NewCounterStore читает счётчики с диска. Отсутствие файла — это старт с
// нуля (первый запуск). Любая другая ошибка чтения или разбора — fail
// closed: возвращаем ошибку, а не тихо обнуляем дневной бюджет (иначе
// повреждённый файл на диске стал бы способом сбросить лимиты).
func NewCounterStore(path string) (*CounterStore, error) {
	s := &CounterStore{path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("risk: read counters file %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &s.cur); err != nil {
		return nil, fmt.Errorf("risk: corrupt counters file %s: %w", path, err)
	}
	if s.cur.Orders < 0 || !(s.cur.Turnover >= 0) || math.IsInf(s.cur.Turnover, 0) {
		return nil, fmt.Errorf("risk: invalid counter values in %s: orders=%d turnover=%v", path, s.cur.Orders, s.cur.Turnover)
	}
	return s, nil
}

// Get возвращает счётчики за date; для любой другой даты (включая ещё не
// виденную) — нули, что и реализует суточный сброс.
func (s *CounterStore) Get(date string) (orders int, turnover float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Date != date {
		return 0, 0
	}
	return s.cur.Orders, s.cur.Turnover
}

// Reserve атомарно проверяет оба дневных лимита и, если заявка укладывается
// в оба, сразу учитывает её (+1 заявка, +sum оборота) и персистирует. Чтение
// текущих значений и инкремент — одна критическая секция: конкурентные
// Reserve не могут обе "увидеть" одно и то же значение до инкремента (TOCTOU
// закрыт). Возвращаемые ошибки — уже готовые сентинелы пакета risk.
func (s *CounterStore) Reserve(date string, sum float64, maxOrders int, maxTurnover float64) error {
	if !(sum > 0) || math.IsInf(sum, 0) {
		return fmt.Errorf("%w: reservation sum must be positive and finite, got %v", ErrInvalidOrder, sum)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	orders, turnover := 0, 0.0
	if s.cur.Date == date {
		orders, turnover = s.cur.Orders, s.cur.Turnover
	}
	if orders+1 > maxOrders {
		return fmt.Errorf("%w: %d today", ErrTooManyOrders, orders)
	}
	if !(turnover+sum <= maxTurnover) || math.IsInf(maxTurnover, 0) {
		return fmt.Errorf("%w: %.2f + %.2f > %.2f", ErrTurnoverLimit, turnover, sum, maxTurnover)
	}

	// Инкремент в памяти применяется независимо от результата persistLocked
	// ниже: если запись на диск не удалась, риск-движок обязан считать
	// заявку зарезервированной (и запрет её POST-а брокеру через возврат
	// ошибки из Reserve), а не тихо потерять счёт уже принятого решения.
	// Худший случай — на диске место "утекло" (не освободится Release, если
	// сама заявка так и не будет выставлена), что безопаснее двойного
	// расходования лимита.
	s.cur = dayCounters{Date: date, Orders: orders + 1, Turnover: turnover + sum}
	return s.persistLocked()
}

// Release отменяет бронь: -1 заявка, -sum оборота, с полом на нуле (двойной
// Release или Release после уже случившегося суточного сброса не могут увести
// счётчики в минус). Если date не совпадает с текущим "горячим" днём в
// памяти (сутки уже сменились), делать нечего — вчерашний бюджет и так
// сброшен Get/Reserve для новой даты, освобождать там нечего.
func (s *CounterStore) Release(date string, sum float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Date != date {
		return nil
	}
	s.cur.Orders--
	s.cur.Turnover -= sum
	if s.cur.Orders <= 0 {
		s.cur.Orders = 0
		s.cur.Turnover = 0
	} else if !(s.cur.Turnover >= 0) || math.IsInf(s.cur.Turnover, 0) {
		s.cur.Turnover = 0
	}
	return s.persistLocked()
}

// persistLocked пишет во временный файл, fsync'ит его (иначе при потере
// питания между write и rename на диске может остаться усечённый файл —
// NewCounterStore прочтёт его как повреждённый и откажет в старте, но хуже —
// на некоторых ФС можно потерять сам факт записи и тихо откатиться к
// нулевому бюджету) и атомарно переименовывает поверх основного файла.
// Вызывать только с удержанным s.mu.
func (s *CounterStore) persistLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(s.cur)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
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
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	if dirF, err := os.Open(filepath.Dir(s.path)); err == nil {
		_ = dirF.Sync()
		_ = dirF.Close()
	}
	return nil
}
