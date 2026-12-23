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
	UID                     string  `json:"uid"`
	FIGI                    string  `json:"figi"`
	Ticker                  string  `json:"ticker"`
	ClassCode               string  `json:"class_code"`
	Name                    string  `json:"name"`
	Currency                string  `json:"currency"`
	Type                    string  `json:"type"` // share|bond|etf|currency|debt_dfa|future
	Lot                     int32   `json:"lot"`
	MinPriceIncrement       float64 `json:"min_price_increment"`
	Nominal                 float64 `json:"nominal,omitempty"`
	NominalCurrency         string  `json:"nominal_currency,omitempty"`
	AciValue                float64 `json:"aci_value,omitempty"`
	AciCurrency             string  `json:"aci_currency,omitempty"`
	BasicAsset              string  `json:"basic_asset,omitempty"`
	BasicAssetSize          float64 `json:"basic_asset_size,omitempty"`
	ExpirationDate          string  `json:"expiration_date,omitempty"` // YYYY-MM-DD (UTC)
	LastTradeDate           string  `json:"last_trade_date,omitempty"` // YYYY-MM-DD (UTC)
	MinPriceIncrementAmount float64 `json:"min_price_increment_amount,omitempty"`
	InitialMarginOnBuy      float64 `json:"initial_margin_on_buy,omitempty"`
	InitialMarginOnSell     float64 `json:"initial_margin_on_sell,omitempty"`
	ShortEnabled            bool    `json:"short_enabled,omitempty"`
}

// PointValueRUB возвращает рублёвую стоимость одного пункта цены инструмента.
// Для фьючерсов FORTS равна MinPriceIncrementAmount / MinPriceIncrement
// (например, для MXI: 0.50 / 0.05 = 10 ₽/пункт; для IMOEXF: 5.0 / 0.5 = 10 ₽/пункт).
// Для спот-инструментов возвращает 1.
func (in Instrument) PointValueRUB() float64 {
	if in.Type != "future" {
		return 1
	}
	if in.MinPriceIncrement > 0 && in.MinPriceIncrementAmount > 0 {
		return in.MinPriceIncrementAmount / in.MinPriceIncrement
	}
	return 0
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
const (
	defaultFailureCooldown = 30 * time.Second
	defaultFetchTimeout    = 30 * time.Second
)

type Cache struct {
	mu     sync.RWMutex
	saveMu sync.Mutex

	path            string
	ttl             time.Duration
	fetch           FetchFunc
	failureCooldown time.Duration
	fetchTimeout    time.Duration

	fetchedAt time.Time
	loaded    bool // true, только если byUID/byTicker реально содержат данные
	byUID     map[string]Instrument
	byTicker  map[string][]Instrument

	fileTried    bool          // файл на диске читаем не более одного раза за жизнь Cache
	fetchDone    chan struct{} // не-nil, пока фоновый fetch в полёте; закрывается по завершении
	lastErr      error
	lastFailedAt time.Time
}

func New(path string, ttl time.Duration, fetch FetchFunc) *Cache {
	return &Cache{
		path:            path,
		ttl:             ttl,
		fetch:           fetch,
		failureCooldown: defaultFailureCooldown,
		fetchTimeout:    defaultFetchTimeout,
	}
}

// Ensure гарантирует свежий кэш: память → файл (один раз за жизнь Cache) →
// сеть.
//
// Сетевой fetch выполняется в отдельной горутине с собственным таймаутом
// fetchTimeout без удержания мьютекса:
//   - отмена короткого контекста одного вызывающего не обрывает общий fetch и
//     не отравляет кэш ложным failureCooldown для соседних запросов;
//   - холодные вызывающие ждут закрытия канала fetchDone ИЛИ отмены своего
//     ctx.Done() (не зависают бесконечно при деградации сети);
//   - тёплые конкурентные вызывающие при уже летящем обновлении сразу получают
//     устаревшие данные без ожидания.
func (c *Cache) Ensure(ctx context.Context) error {
	c.mu.RLock()
	if c.loaded && time.Since(c.fetchedAt) < c.ttl {
		c.mu.RUnlock()
		return nil
	}
	warmAtEntry := c.loaded
	c.mu.RUnlock()

	if !warmAtEntry {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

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

		if c.fetchDone != nil {
			if c.loaded {
				c.mu.Unlock()
				return nil
			}
			done := c.fetchDone
			c.mu.Unlock()
			select {
			case <-done:
				c.mu.Lock()
				continue
			case <-ctx.Done():
				c.mu.RLock()
				loaded := c.loaded
				c.mu.RUnlock()
				if loaded {
					return nil
				}
				return ctx.Err()
			}
		}

		done := make(chan struct{})
		c.fetchDone = done
		c.mu.Unlock()

		go c.runFetch(done)

		select {
		case <-done:
			c.mu.RLock()
			loaded, lastErr := c.loaded, c.lastErr
			c.mu.RUnlock()
			if loaded {
				return nil
			}
			return lastErr
		case <-ctx.Done():
			c.mu.RLock()
			loaded := c.loaded
			c.mu.RUnlock()
			if loaded {
				return nil
			}
			return ctx.Err()
		}
	}
}

func (c *Cache) runFetch(done chan struct{}) {
	fetchCtx, cancel := context.WithTimeout(context.Background(), c.fetchTimeout)
	defer cancel()

	list, err := safeFetch(fetchCtx, c.fetch)
	if err == nil && len(list) == 0 {
		err = fmt.Errorf("empty instruments list returned by API")
	}

	c.mu.Lock()
	if err != nil {
		if c.fetchDone == done {
			c.fetchDone = nil
		}
		c.lastErr = fmt.Errorf("instruments fetch: %w", err)
		c.lastFailedAt = time.Now()
		close(done)
		c.mu.Unlock()
		return
	}

	now := time.Now()
	c.index(list, now)
	c.lastErr = nil
	c.lastFailedAt = time.Time{}
	c.mu.Unlock()

	// Запись многомегабайтного справочника на диск выполняется ВНЕ c.mu (читатели
	// Resolve/Search и новые Ensure уже видят свежий индекс в памяти без блокировок),
	// но ДО закрытия done, чтобы по возврате инициатора Ensure файл уже лежал на диске.
	_ = c.saveFile(list, now)

	c.mu.Lock()
	if c.fetchDone == done {
		c.fetchDone = nil
	}
	close(done)
	c.mu.Unlock()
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

func (c *Cache) saveFile(list []Instrument, fetchedAt time.Time) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(fileFormat{FetchedAt: fetchedAt, Instruments: list})
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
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
	c.mu.RLock()
	defer c.mu.RUnlock()
	if in, ok := c.byUID[idOrTicker]; ok {
		return in, true
	}
	if list := c.byTicker[strings.ToUpper(strings.TrimSpace(idOrTicker))]; len(list) == 1 {
		return list[0], true
	}
	return Instrument{}, false
}

// Upsert потокобезопасно добавляет или обновляет один инструмент в кэше памяти
// (используется для ленивого резолва смарт-контрактов ЦФА через GetInstrumentBy,
// не входящих в базовые списки Shares/Bonds/Etfs/Currencies).
func (c *Cache) Upsert(in Instrument) {
	if c == nil || in.UID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	newByUID := make(map[string]Instrument, len(c.byUID)+1)
	for k, v := range c.byUID {
		newByUID[k] = v
	}
	newByUID[in.UID] = in

	newByTicker := make(map[string][]Instrument, len(c.byTicker)+1)
	for _, v := range newByUID {
		key := strings.ToUpper(strings.TrimSpace(v.Ticker))
		newByTicker[key] = append(newByTicker[key], v)
	}
	c.byUID = newByUID
	c.byTicker = newByTicker
	if !c.loaded {
		c.loaded = true
		c.fetchedAt = time.Now()
	}
}

// IsAmbiguousTicker возвращает true, если одному тикеру соответствует более
// одного инструмента в справочнике (требуется явный UID).
func (c *Cache) IsAmbiguousTicker(ticker string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if _, ok := c.byUID[ticker]; ok {
		return false
	}
	return len(c.byTicker[strings.ToUpper(strings.TrimSpace(ticker))]) > 1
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

	c.mu.RLock()
	snapshot := c.byUID // c.byUID подменяется целиком в index() и никогда не мутируется на месте
	c.mu.RUnlock()

	matches := make([]scored, 0)
	for _, in := range snapshot {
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
				AciCurrency:       b.GetAciValue().GetCurrency(),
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
		// Best-effort подгрузка фьючерсов FORTS (SPBFUT: MXI MM*, IMOEXF и др.):
		// используется для хеджированной дивидендной стратегии C4 и мониторинга ГО.
		// Ошибка/Unimplemented не ломает базовый спотовый справочник.
		if futs, ferr := cl.Instruments.Futures(ctx, req); ferr == nil && futs != nil {
			for _, f := range futs.GetInstruments() {
				if f.GetUid() == "" {
					continue
				}
				lot := f.GetLot()
				if lot <= 0 {
					lot = 1
				}
				var expDate, lastTrade string
				if ts := f.GetExpirationDate(); ts != nil && ts.IsValid() {
					expDate = ts.AsTime().UTC().Format(time.DateOnly)
				}
				if ts := f.GetLastTradeDate(); ts != nil && ts.IsValid() {
					lastTrade = ts.AsTime().UTC().Format(time.DateOnly)
				}
				out = append(out, Instrument{
					UID:                     f.GetUid(),
					FIGI:                    f.GetFigi(),
					Ticker:                  f.GetTicker(),
					ClassCode:               f.GetClassCode(),
					Name:                    f.GetName(),
					Currency:                f.GetCurrency(),
					Type:                    "future",
					Lot:                     lot,
					MinPriceIncrement:       tinvest.QuotationToFloat(f.GetMinPriceIncrement()),
					BasicAsset:              f.GetBasicAsset(),
					BasicAssetSize:          tinvest.QuotationToFloat(f.GetBasicAssetSize()),
					ExpirationDate:          expDate,
					LastTradeDate:           lastTrade,
					MinPriceIncrementAmount: tinvest.QuotationToFloat(f.GetMinPriceIncrementAmount()),
					InitialMarginOnBuy:      tinvest.MoneyToFloat(f.GetInitialMarginOnBuy()),
					InitialMarginOnSell:     tinvest.MoneyToFloat(f.GetInitialMarginOnSell()),
					ShortEnabled:            f.GetShortEnabledFlag(),
				})
			}
		}
		// Best-effort подгрузка смарт-контрактов ЦФА (class=DFA / debt_dfa):
		// у T-Invest нет отдельного bulk-метода Dfas(), поэтому опрашиваем FindInstrument("NDM_").
		if dfas, derr := cl.Instruments.FindInstrument(ctx, &investapi.FindInstrumentRequest{Query: "NDM_"}); derr == nil && dfas != nil {
			seenUID := make(map[string]struct{}, len(out))
			for _, existing := range out {
				seenUID[existing.UID] = struct{}{}
			}
			for _, d := range dfas.GetInstruments() {
				uid := strings.TrimSpace(d.GetUid())
				if uid == "" {
					continue
				}
				if _, dup := seenUID[uid]; dup {
					continue
				}
				cls := strings.ToUpper(d.GetClassCode())
				tp := strings.ToLower(d.GetInstrumentType())
				if cls != "DFA" && !strings.Contains(tp, "dfa") {
					continue
				}
				seenUID[uid] = struct{}{}
				lot := d.GetLot()
				if lot <= 0 {
					lot = 1
				}
				out = append(out, Instrument{
					UID:               uid,
					FIGI:              d.GetFigi(),
					Ticker:            d.GetTicker(),
					ClassCode:         d.GetClassCode(),
					Name:              d.GetName(),
					Currency:          "rub",
					Type:              "debt_dfa",
					Lot:               lot,
					MinPriceIncrement: 0.01,
				})
			}
		}
		return out, nil
	}
}
