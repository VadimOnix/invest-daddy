package bybit

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const defaultCacheCooldown = 30 * time.Second

type InstrumentFetchFunc func(ctx context.Context) ([]Instrument, error)

type cacheFile struct {
	FetchedAt   time.Time    `json:"fetched_at"`
	Instruments []Instrument `json:"instruments"`
}

// InstrumentCache — персистентный справочник спецификаций инструментов Bybit (spot + linear).
// Поддерживает single-flight сетевое обновление, cooldown на ошибки и panic-safe fetch.
type InstrumentCache struct {
	mu   sync.Mutex
	cond *sync.Cond

	path            string
	ttl             time.Duration
	fetch           InstrumentFetchFunc
	failureCooldown time.Duration

	fetchedAt time.Time
	loaded    bool
	byKey     map[string]Instrument // "<category>:<SYMBOL>"

	fileTried     bool
	fetchInFlight bool
	lastErr       error
	lastFailedAt  time.Time
}

func instKey(category, symbol string) string {
	return strings.ToLower(strings.TrimSpace(category)) + ":" + strings.ToUpper(strings.TrimSpace(symbol))
}

func NewInstrumentCache(path string, ttl time.Duration, fetch InstrumentFetchFunc) *InstrumentCache {
	c := &InstrumentCache{
		path:            path,
		ttl:             ttl,
		fetch:           fetch,
		failureCooldown: defaultCacheCooldown,
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// FetchAllInstruments загружает полные справочники linear и spot инструментов Bybit.
func FetchAllInstruments(cl *Client) InstrumentFetchFunc {
	return func(ctx context.Context) ([]Instrument, error) {
		lin, err := cl.GetInstrumentsInfo(ctx, CategoryLinear, "")
		if err != nil {
			return nil, fmt.Errorf("linear instruments: %w", err)
		}
		spot, err := cl.GetInstrumentsInfo(ctx, CategorySpot, "")
		if err != nil {
			return nil, fmt.Errorf("spot instruments: %w", err)
		}
		out := make([]Instrument, 0, len(lin)+len(spot))
		out = append(out, lin...)
		out = append(out, spot...)
		return out, nil
	}
}

func (c *InstrumentCache) Ensure(ctx context.Context) error {
	c.mu.Lock()
	for {
		if c.loaded && time.Since(c.fetchedAt) < c.ttl {
			c.mu.Unlock()
			return nil
		}
		if !c.loaded && !c.fileTried {
			c.fileTried = true
			c.loadFileLocked()
			continue
		}
		if !c.lastFailedAt.IsZero() && time.Since(c.lastFailedAt) < c.failureCooldown {
			loaded, lastErr := c.loaded, c.lastErr
			c.mu.Unlock()
			if loaded {
				return nil
			}
			return lastErr
		}
		if c.fetchInFlight {
			if c.loaded {
				c.mu.Unlock()
				return nil
			}
			c.cond.Wait()
			continue
		}
		c.fetchInFlight = true
		c.mu.Unlock()

		list, err := safeFetchInst(ctx, c.fetch)

		c.mu.Lock()
		c.fetchInFlight = false
		if err != nil {
			c.lastErr = fmt.Errorf("bybit instruments fetch: %w", err)
			c.lastFailedAt = time.Now()
			c.cond.Broadcast()
			loaded, lastErr := c.loaded, c.lastErr
			c.mu.Unlock()
			if loaded {
				return nil
			}
			return lastErr
		}
		c.indexLocked(list, time.Now())
		c.lastErr = nil
		c.lastFailedAt = time.Time{}
		if len(list) > 0 {
			_ = c.saveFileLocked(list)
		}
		c.cond.Broadcast()
		c.mu.Unlock()
		return nil
	}
}

func safeFetchInst(ctx context.Context, fn InstrumentFetchFunc) (list []Instrument, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("bybit instruments fetch panic: %v", r)
		}
	}()
	return fn(ctx)
}

func (c *InstrumentCache) loadFileLocked() {
	if c.path == "" {
		return
	}
	data, err := os.ReadFile(c.path)
	if err != nil {
		return
	}
	var f cacheFile
	if json.Unmarshal(data, &f) != nil {
		return
	}
	c.indexLocked(f.Instruments, f.FetchedAt)
}

func (c *InstrumentCache) saveFileLocked(list []Instrument) error {
	if c.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(cacheFile{FetchedAt: c.fetchedAt, Instruments: list})
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

func (c *InstrumentCache) indexLocked(list []Instrument, at time.Time) {
	if len(list) == 0 {
		return
	}
	m := make(map[string]Instrument, len(list))
	for _, it := range list {
		m[instKey(it.Category, it.Symbol)] = it
	}
	c.byKey = m
	c.fetchedAt = at
	c.loaded = true
}

// Resolve возвращает спецификацию инструмента по категории ("linear"|"spot") и символу.
func (c *InstrumentCache) Resolve(category, symbol string) (Instrument, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.byKey[instKey(category, symbol)]
	return it, ok
}
