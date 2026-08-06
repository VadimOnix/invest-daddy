// Package instruments — суточный JSON-кэш справочника инструментов.
package instruments

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

type Instrument struct {
	UID               string  `json:"uid"`
	FIGI              string  `json:"figi"`
	Ticker            string  `json:"ticker"`
	ClassCode         string  `json:"class_code"`
	Name              string  `json:"name"`
	Currency          string  `json:"currency"`
	Type              string  `json:"type"` // share|bond|etf|currency
	Lot               int32   `json:"lot"`
	MinPriceIncrement float64 `json:"min_price_increment"`
}

type FetchFunc func(ctx context.Context) ([]Instrument, error)

type fileFormat struct {
	FetchedAt   time.Time    `json:"fetched_at"`
	Instruments []Instrument `json:"instruments"`
}

type Cache struct {
	mu        sync.Mutex
	path      string
	ttl       time.Duration
	fetch     FetchFunc
	fetchedAt time.Time
	byUID     map[string]Instrument
	byTicker  map[string][]Instrument
}

func New(path string, ttl time.Duration, fetch FetchFunc) *Cache {
	return &Cache{path: path, ttl: ttl, fetch: fetch}
}

// Ensure гарантирует свежий кэш: память → файл → fetch (в этом порядке).
func (c *Cache) Ensure(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byUID != nil && time.Since(c.fetchedAt) < c.ttl {
		return nil
	}
	if c.loadFileLocked() && time.Since(c.fetchedAt) < c.ttl {
		return nil
	}
	list, err := c.fetch(ctx)
	if err != nil {
		if c.byUID != nil {
			return nil // API недоступен — работаем на устаревшем кэше
		}
		return fmt.Errorf("instruments fetch: %w", err)
	}
	c.index(list, time.Now())
	return c.saveFileLocked(list)
}

func (c *Cache) loadFileLocked() bool {
	data, err := os.ReadFile(c.path)
	if err != nil {
		return false
	}
	var f fileFormat
	if json.Unmarshal(data, &f) != nil {
		return false
	}
	c.index(f.Instruments, f.FetchedAt)
	return true
}

func (c *Cache) saveFileLocked(list []Instrument) error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(fileFormat{FetchedAt: c.fetchedAt, Instruments: list})
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

func (c *Cache) index(list []Instrument, at time.Time) {
	c.byUID = make(map[string]Instrument, len(list))
	c.byTicker = make(map[string][]Instrument)
	for _, in := range list {
		c.byUID[in.UID] = in
		c.byTicker[in.Ticker] = append(c.byTicker[in.Ticker], in)
	}
	c.fetchedAt = at
}

// Resolve — по uid, затем по уникальному тикеру.
func (c *Cache) Resolve(idOrTicker string) (Instrument, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if in, ok := c.byUID[idOrTicker]; ok {
		return in, true
	}
	if list := c.byTicker[idOrTicker]; len(list) == 1 {
		return list[0], true
	}
	return Instrument{}, false
}

// FetchAll — боевой FetchFunc поверх InstrumentsService (базовые ликвидные бумаги).
func FetchAll(cl *tinvest.Clients, token func() string) FetchFunc {
	return func(ctx context.Context) ([]Instrument, error) {
		ctx = tinvest.WithToken(ctx, token())
		req := &investapi.InstrumentsRequest{InstrumentStatus: investapi.InstrumentStatus_INSTRUMENT_STATUS_BASE.Enum()}
		var out []Instrument

		shares, err := cl.Instruments.Shares(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, s := range shares.GetInstruments() {
			out = append(out, Instrument{UID: s.GetUid(), FIGI: s.GetFigi(), Ticker: s.GetTicker(),
				ClassCode: s.GetClassCode(), Name: s.GetName(), Currency: s.GetCurrency(), Type: "share",
				Lot: s.GetLot(), MinPriceIncrement: tinvest.QuotationToFloat(s.GetMinPriceIncrement())})
		}
		bonds, err := cl.Instruments.Bonds(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, b := range bonds.GetInstruments() {
			out = append(out, Instrument{UID: b.GetUid(), FIGI: b.GetFigi(), Ticker: b.GetTicker(),
				ClassCode: b.GetClassCode(), Name: b.GetName(), Currency: b.GetCurrency(), Type: "bond",
				Lot: b.GetLot(), MinPriceIncrement: tinvest.QuotationToFloat(b.GetMinPriceIncrement())})
		}
		etfs, err := cl.Instruments.Etfs(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, e := range etfs.GetInstruments() {
			out = append(out, Instrument{UID: e.GetUid(), FIGI: e.GetFigi(), Ticker: e.GetTicker(),
				ClassCode: e.GetClassCode(), Name: e.GetName(), Currency: e.GetCurrency(), Type: "etf",
				Lot: e.GetLot(), MinPriceIncrement: tinvest.QuotationToFloat(e.GetMinPriceIncrement())})
		}
		curs, err := cl.Instruments.Currencies(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, cu := range curs.GetInstruments() {
			out = append(out, Instrument{UID: cu.GetUid(), FIGI: cu.GetFigi(), Ticker: cu.GetTicker(),
				ClassCode: cu.GetClassCode(), Name: cu.GetName(), Currency: cu.GetCurrency(), Type: "currency",
				Lot: cu.GetLot(), MinPriceIncrement: tinvest.QuotationToFloat(cu.GetMinPriceIncrement())})
		}
		return out, nil
	}
}
