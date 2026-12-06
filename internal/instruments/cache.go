// Package instruments — суточный JSON-кэш справочника инструментов.
package instruments

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
	Nominal           float64 `json:"nominal,omitempty"`
	NominalCurrency   string  `json:"nominal_currency,omitempty"`
	AciValue          float64 `json:"aci_value,omitempty"`
}

type FetchFunc func(ctx context.Context) ([]Instrument, error)

type fileFormat struct {
	FetchedAt   time.Time    `json:"fetched_at"`
	Instruments []Instrument `json:"instruments"`
}

// defaultFailureCooldown — значение Cache.failureCooldown по умолчанию:
// после неудачного fetch не запускаем новый сетевой вызов минимум столько
// времени, чтобы недоступный API не долбился на каждый Ensure. Вынесено в
// поле, а не const, чтобы тесты могли укоротить окно без реального sleep.
const defaultFailureCooldown = 30 * time.Second

type Cache struct {
	mu   sync.Mutex
	cond *sync.Cond // будит горутины, ждущие завершения fetchInFlight

	path            string
	ttl             time.Duration
	fetch           FetchFunc
	failureCooldown time.Duration

	fetchedAt time.Time
	loaded    bool // true, только если byUID/byTicker реально содержат данные
	byUID     map[string]Instrument
	byTicker  map[string][]Instrument

	fileTried     bool // файл на диске читаем не более одного раза за жизнь Cache
	fetchInFlight bool
	lastErr       error
	lastFailedAt  time.Time
}

func New(path string, ttl time.Duration, fetch FetchFunc) *Cache {
	c := &Cache{path: path, ttl: ttl, fetch: fetch, failureCooldown: defaultFailureCooldown}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// Ensure гарантирует свежий кэш: память → файл (один раз за жизнь Cache) →
// сеть.
//
// Сетевой fetch выполняется без удержания мьютекса — конкурентные
// Resolve/Ensure не блокируются на время сетевого вызова. Пока fetch уже
// летит, повторные Ensure либо немедленно отдают устаревшие данные (если
// они уже есть), либо ждут результата текущего fetch (если данных ещё нет
// вообще). После неудачного fetch (включая панику внутри FetchFunc —
// см. safeFetch) действует cooldown (failureCooldown): соседние Ensure не
// запускают новый сетевой вызов, а отдают старые данные (если есть) или
// последнюю ошибку (если данных нет).
func (c *Cache) Ensure(ctx context.Context) error {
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
			c.cond.Wait() // отпускает mu, реблокирует перед возвратом
			continue
		}

		c.fetchInFlight = true
		c.mu.Unlock()

		// safeFetch гарантирует, что паника внутри FetchFunc не развернёт эту
		// горутину мимо relock'а ниже: без неё fetchInFlight остался бы true
		// навсегда, конкурентные Ensure зависли бы в cond.Wait() (холодный
		// кэш) либо молча никогда не обновлялись бы (тёплый).
		list, err := safeFetch(ctx, c.fetch)

		c.mu.Lock()
		c.fetchInFlight = false
		if err != nil {
			c.lastErr = fmt.Errorf("instruments fetch: %w", err)
			c.lastFailedAt = time.Now()
			c.cond.Broadcast()
			loaded, lastErr := c.loaded, c.lastErr
			c.mu.Unlock()
			if loaded {
				return nil // API недоступен — работаем на устаревшем кэше
			}
			return lastErr
		}

		c.index(list, time.Now())
		c.lastErr = nil
		c.lastFailedAt = time.Time{}
		if len(list) > 0 {
			// Файл на диске — best-effort кэш: ошибка записи не должна валить
			// Ensure, раз in-memory индекс уже актуален (следующий успешный
			// fetch или следующий процесс перезапишет файл снова). Пустой
			// список index() и так не применяет — сохранять вырожденный
			// {старый timestamp, []} незачем и вредно (затирает валидный файл).
			_ = c.saveFileLocked(list)
		}
		c.cond.Broadcast()
		c.mu.Unlock()
		return nil
	}
}

// safeFetch запускает fn, превращая панику внутри неё в обычную ошибку, а не
// в разворачивание стека горутины Ensure. Это критично: паника, случившаяся
// пока мьютекс отпущен (см. Ensure), иначе никогда не дала бы горутине
// вернуться к relock/fetchInFlight=false/cond.Broadcast().
func safeFetch(ctx context.Context, fn FetchFunc) (list []Instrument, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("instruments fetch panic: %v", r)
		}
	}()
	return fn(ctx)
}

func (c *Cache) loadFileLocked() {
	data, err := os.ReadFile(c.path)
	if err != nil {
		return
	}
	var f fileFormat
	if json.Unmarshal(data, &f) != nil {
		return
	}
	c.index(f.Instruments, f.FetchedAt)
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

// index применяет свежесобранный список инструментов. Пустой список — не
// данные: реальный справочник MOEX никогда не бывает пустым, поэтому нулевая
// длина трактуется как "нечего загружать" и не трогает уже имеющийся кэш
// (ни карты, ни fetchedAt, ни loaded).
func (c *Cache) index(list []Instrument, at time.Time) {
	if len(list) == 0 {
		return
	}
	byUID := make(map[string]Instrument, len(list))
	byTicker := make(map[string][]Instrument)
	for _, in := range list {
		byUID[in.UID] = in
		key := strings.ToUpper(strings.TrimSpace(in.Ticker))
		byTicker[key] = append(byTicker[key], in)
	}
	c.byUID = byUID
	c.byTicker = byTicker
	c.fetchedAt = at
	c.loaded = true
}

// Resolve — по uid, затем по уникальному тикеру (без учёта регистра).
func (c *Cache) Resolve(idOrTicker string) (Instrument, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if in, ok := c.byUID[idOrTicker]; ok {
		return in, true
	}
	if list := c.byTicker[strings.ToUpper(strings.TrimSpace(idOrTicker))]; len(list) == 1 {
		return list[0], true
	}
	return Instrument{}, false
}

// Search ищет инструменты в загруженном кэше по тикеру, UID, FIGI или подстроке
// названия (без учёта регистра). Точные совпадения тикера/UID идут первыми,
// затем префиксные по тикеру, затем подстрочные.
func (c *Cache) Search(query, typ string, filter func(Instrument) bool, limit int) []Instrument {
	if limit <= 0 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}
	q := strings.ToLower(strings.TrimSpace(query))
	typ = strings.ToLower(strings.TrimSpace(typ))

	type scored struct {
		rank int
		inst Instrument
	}

	c.mu.Lock()
	matches := make([]scored, 0)
	for _, in := range c.byUID {
		if typ != "" && !strings.EqualFold(in.Type, typ) {
			continue
		}
		if filter != nil && !filter(in) {
			continue
		}
		if q == "" {
			matches = append(matches, scored{rank: 3, inst: in})
			continue
		}
		tickerLow := strings.ToLower(in.Ticker)
		uidLow := strings.ToLower(in.UID)
		figiLow := strings.ToLower(in.FIGI)
		nameLow := strings.ToLower(in.Name)
		switch {
		case tickerLow == q || uidLow == q || figiLow == q:
			matches = append(matches, scored{rank: 0, inst: in})
		case strings.HasPrefix(tickerLow, q):
			matches = append(matches, scored{rank: 1, inst: in})
		case strings.Contains(tickerLow, q) || strings.Contains(nameLow, q) || strings.Contains(uidLow, q) || strings.Contains(figiLow, q):
			matches = append(matches, scored{rank: 2, inst: in})
		}
	}
	c.mu.Unlock()

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].rank != matches[j].rank {
			return matches[i].rank < matches[j].rank
		}
		if matches[i].inst.Ticker != matches[j].inst.Ticker {
			return matches[i].inst.Ticker < matches[j].inst.Ticker
		}
		return matches[i].inst.UID < matches[j].inst.UID
	})

	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]Instrument, len(matches))
	for i, m := range matches {
		out[i] = m.inst
	}
	return out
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
			out = append(out, Instrument{
				UID: b.GetUid(), FIGI: b.GetFigi(), Ticker: b.GetTicker(),
				ClassCode: b.GetClassCode(), Name: b.GetName(), Currency: b.GetCurrency(), Type: "bond",
				Lot:               b.GetLot(),
				MinPriceIncrement: tinvest.QuotationToFloat(b.GetMinPriceIncrement()),
				Nominal:           tinvest.MoneyToFloat(b.GetNominal()),
				NominalCurrency:   b.GetNominal().GetCurrency(),
				AciValue:          tinvest.MoneyToFloat(b.GetAciValue()),
			})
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
