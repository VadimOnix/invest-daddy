// Package risk — серверные риск-лимиты. Модель может обойти промпт,
// но не эти проверки: каждая выполняется до обращения к API брокера.
package risk

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

var (
	ErrAccountForbidden    = errors.New("account is not the allowed trade account")
	ErrTradingDisabled     = errors.New("trading is disabled")
	ErrNotWhitelisted      = errors.New("instrument is not in whitelist")
	ErrUnsupportedCurrency = errors.New("only RUB instruments are tradable")
	ErrInvalidOrder        = errors.New("invalid order parameters")
	ErrOrderTooBig         = errors.New("order exceeds MAX_ORDER_RUB")
	ErrTooManyOrders       = errors.New("MAX_ORDERS_PER_DAY reached")
	ErrTurnoverLimit       = errors.New("MAX_TURNOVER_PER_DAY exceeded")
	ErrShortForbidden      = errors.New("sell exceeds current position (shorts forbidden)")
	ErrInsufficientCash    = errors.New("not enough free RUB (margin forbidden)")
	ErrPositionShare       = errors.New("position would exceed MAX_POSITION_SHARE")
)

// instrumentTypes — допустимые instruments.Instrument.Type для торговли.
// Всё остальное (например, "futures") отклоняется как не прошедшее
// инструментальный whitelist: тип — тоже часть допуска инструмента, не
// экономический параметр заявки.
var instrumentTypes = map[string]bool{
	"share": true, "bond": true, "etf": true, "currency": true,
}

type OrderIntent struct {
	AccountID    string  `json:"account_id"`
	InstrumentID string  `json:"instrument_id"`
	Lots         int64   `json:"lots"`
	Price        float64 `json:"price"`
	Direction    string  `json:"direction"` // buy|sell
}

// Snapshot — состояние счёта на момент проверки (в рублях).
type Snapshot struct {
	TotalRUB float64
	FreeRUB  float64
	// PositionValueRUB — текущая рыночная стоимость позиции по uid.
	PositionValueRUB map[string]float64
	// PositionLots — ДОСТУПНЫЕ лоты по uid: баланс брокера за вычетом лотов,
	// заблокированных открытыми заявками на продажу. GetPositions
	// (Securities[].Balance) уже исключает Blocked — брокер сам блокирует
	// лоты под открытые sell-заявки. Строитель снапшота ОБЯЗАН использовать
	// GetPositions.Balance, а НЕ Quantity из GetPortfolio: количество в
	// портфеле не учитывает блокировку, и два последовательных sell поверх
	// одного и того же непересчитанного снапшота обошли бы проверку шорта
	// (заявка A блокирует лоты у брокера, но Quantity из портфеля их всё ещё
	// показывает свободными для заявки B). Отслеживание in-flight заявок на
	// стороне движка не требуется — блокировку делает брокер.
	PositionLots map[string]int64
}

type Engine struct {
	cfg      *config.Config
	counters *CounterStore
	audit    *Audit
	today    func() string
}

// NewEngine паникует на nil-зависимостях: без счётчиков или аудит-лога
// движок не может дать никаких гарантий (безлимитная торговля или торговля
// без следа), поэтому ошибка конфигурации должна убить процесс на старте, а
// не всплыть как незаметный "always allow" на первой же заявке.
func NewEngine(cfg *config.Config, counters *CounterStore, audit *Audit) *Engine {
	if counters == nil {
		panic("risk: NewEngine requires a non-nil CounterStore")
	}
	if audit == nil {
		panic("risk: NewEngine requires a non-nil Audit")
	}
	return &Engine{cfg: cfg, counters: counters, audit: audit,
		// Граница суток по UTC (00:00 UTC = 03:00 MSK) попадает в ночное
		// затишье биржи — вечерний клиринг MOEX завершается ~23:50 MSK,
		// утренняя сессия открывается ~06:50 MSK, так что дата по UTC
		// совпадает с торговым днём MOEX. Это load-bearing допущение для
		// суточных лимитов (счётчики привязаны к календарной дате UTC).
		today: func() string { return time.Now().UTC().Format("2006-01-02") }}
}

// Audit возвращает аудит-лог для событий вне CheckOrder (тела заявок и ответов).
func (e *Engine) Audit() *Audit { return e.audit }

// TodayUsage возвращает текущий дневной расход лимитов (число заявок и оборот в ₽).
func (e *Engine) TodayUsage() (orders int, turnover float64) {
	if e == nil || e.counters == nil {
		return 0, 0
	}
	return e.counters.Get(e.today())
}

// Reservation — забронированное место в дневных счётчиках, выданное
// успешным CheckOrder. Release идемпотентен (можно звать сколько угодно раз,
// эффект применяется один раз). Контракт для вызывающей стороны (Task 9):
// заявка отправлена брокеру; при ОКОНЧАТЕЛЬНОМ отказе брокера — Release();
// при успехе или неоднозначном исходе (таймаут, canceled, unavailable) —
// бронь НЕ освобождать. Недо-освобождение (бронь чуть завышает дневной
// расход) безопаснее повторного расходования лимита на самом деле не
// выставленную заявку.
type Reservation struct {
	Sum float64

	once  sync.Once
	err   error
	store *CounterStore
	date  string
}

func (r *Reservation) Release() error {
	if r == nil {
		return nil
	}
	r.once.Do(func() {
		r.err = r.store.Release(r.date, r.Sum)
	})
	return r.err
}

// CheckOrder прогоняет заявку через все лимиты и, если она проходит,
// атомарно резервирует место в дневных счётчиках (CounterStore.Reserve) —
// чтение лимита и его расходование происходят в одной критической секции
// внутри CounterStore, так что параллельные заявки не могут все разом
// проскочить один и тот же остаток лимита (TOCTOU).
//
// Порядок проверок фиксирован: счёт → торговля разрешена (kill switch) →
// соответствие инструмента заявке → whitelist → валюта → тип инструмента →
// корректность лота/количества/цены/направления → шорт (sell, раньше
// размера — шорт запрещён категорически, независимо от того, уложилась бы
// заявка в MAX_ORDER_RUB) → размер → нехватка средств/доля (buy) →
// резервирование дневных счётчиков.
//
// Аудит-запись отражает ИТОГОВЫЙ вердикт, включая отказ по счётчикам.
// Если аудит-лог ИСТИННО недоступен (errors.Is ErrAuditUnavailable — не
// удалось записать даже текстовый фолбэк), заявка отклоняется целиком (fail
// closed: без аудит-следа не торгуем), а уже сделанная бронь освобождается.
// Деградацию самой сериализации данных (Log вернул ошибку, но фолбэк-строка
// на диске есть — например, отклонённая заявка содержала NaN/Inf) в отказ
// НЕ превращаем: подменять настоящую причину отказа заявки на "аудит
// недоступен" было бы неверно, а след в логе всё равно остался.
func (e *Engine) CheckOrder(in OrderIntent, inst instruments.Instrument, snap Snapshot) (*Reservation, error) {
	sum, err := e.check(in, inst, snap)

	var res *Reservation
	if err == nil {
		date := e.today()
		if rerr := e.counters.Reserve(date, sum, e.cfg.MaxOrdersPerDay, e.cfg.MaxTurnoverPerDay); rerr != nil {
			err = rerr
		} else {
			res = &Reservation{Sum: sum, store: e.counters, date: date}
		}
	}

	verdict := "allowed"
	if err != nil {
		verdict = err.Error()
	}
	if logErr := e.audit.Log("order_check", map[string]any{"intent": in, "verdict": verdict}); errors.Is(logErr, ErrAuditUnavailable) {
		if res != nil {
			_ = res.Release() // не оставляем фантомную бронь под заявку, которую мы всё равно отклоняем
		}
		return nil, fmt.Errorf("risk: audit unavailable, order refused: %w", logErr)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// check выполняет все проверки, НЕ требующие мутации счётчиков, и на успехе
// возвращает сумму заявки в рублях (используется вызывающей стороной для
// CounterStore.Reserve).
func (e *Engine) check(in OrderIntent, inst instruments.Instrument, snap Snapshot) (float64, error) {
	if in.AccountID != e.cfg.AllowedTradeAccountID {
		return 0, fmt.Errorf("%w: %q", ErrAccountForbidden, in.AccountID)
	}
	if ok, reason := e.cfg.TradingAllowed(); !ok {
		return 0, fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
	}
	// Движок не доверяет согласованности входа вызывающей стороны: intent и
	// резолвленный инструмент обязаны указывать на одну и ту же бумагу,
	// иначе whitelist/валюта/лотность проверялись бы для одного
	// инструмента, а исполнялась бы заявка по InstrumentID из intent.
	if in.InstrumentID != inst.UID {
		return 0, fmt.Errorf("%w: instrument mismatch: intent=%q resolved=%q", ErrInvalidOrder, in.InstrumentID, inst.UID)
	}
	if !e.cfg.InWhitelist(inst.UID) && !e.cfg.InWhitelist(inst.Ticker) {
		return 0, fmt.Errorf("%w: %s (%s)", ErrNotWhitelisted, inst.Ticker, inst.UID)
	}
	if !strings.EqualFold(inst.Currency, "rub") {
		return 0, fmt.Errorf("%w: %s is %s", ErrUnsupportedCurrency, inst.Ticker, inst.Currency)
	}
	if inst.NominalCurrency != "" && !strings.EqualFold(inst.NominalCurrency, "rub") {
		return 0, fmt.Errorf("%w: %s nominal currency is %s", ErrUnsupportedCurrency, inst.Ticker, inst.NominalCurrency)
	}
	if !instrumentTypes[inst.Type] {
		return 0, fmt.Errorf("%w: instrument type %q not tradable", ErrNotWhitelisted, inst.Type)
	}
	if inst.Lot <= 0 {
		return 0, fmt.Errorf("%w: instrument lot must be positive, got %d", ErrInvalidOrder, inst.Lot)
	}
	if in.Lots <= 0 {
		return 0, fmt.Errorf("%w: lots must be positive, got %d", ErrInvalidOrder, in.Lots)
	}
	if !(in.Price > 0) || math.IsInf(in.Price, 0) || in.Price > 1e9 {
		// !(price > 0) уже ловит <=0 и NaN (любое сравнение с NaN — false);
		// IsInf и потолок 1e9 защищают от переполнения int64 в наносах.
		return 0, fmt.Errorf("%w: price must be a positive finite number <= 1e9, got %v", ErrInvalidOrder, in.Price)
	}
	if math.IsNaN(inst.MinPriceIncrement) || math.IsInf(inst.MinPriceIncrement, 0) || inst.MinPriceIncrement < 0 {
		return 0, fmt.Errorf("%w: invalid instrument min_price_increment %v", ErrInvalidOrder, inst.MinPriceIncrement)
	}
	if inst.MinPriceIncrement > 0 {
		priceNanos, okP := quotationNanos(tinvest.FloatToQuotation(in.Price))
		stepNanos, okS := quotationNanos(tinvest.FloatToQuotation(inst.MinPriceIncrement))
		if !okP || !okS || stepNanos <= 0 || priceNanos%stepNanos != 0 {
			return 0, fmt.Errorf("%w: price %v is not a multiple of min_price_increment %v", ErrInvalidOrder, in.Price, inst.MinPriceIncrement)
		}
	}
	if math.IsNaN(inst.AciValue) || math.IsInf(inst.AciValue, 0) || inst.AciValue < 0 {
		return 0, fmt.Errorf("%w: invalid instrument aci_value %v", ErrInvalidOrder, inst.AciValue)
	}
	if in.Direction != "buy" && in.Direction != "sell" {
		return 0, fmt.Errorf("%w: direction must be \"buy\" or \"sell\", got %q", ErrInvalidOrder, in.Direction)
	}

	// Шорты запрещены категорически — проверяется раньше размера заявки,
	// иначе крупная шорт-заявка ошибочно отклонялась бы как ErrOrderTooBig
	// вместо ErrShortForbidden.
	if in.Direction == "sell" && snap.PositionLots[inst.UID] < in.Lots {
		return 0, fmt.Errorf("%w: have %d lots, selling %d", ErrShortForbidden, snap.PositionLots[inst.UID], in.Lots)
	}

	unitGross := in.Price
	if inst.Type == "bond" {
		unitGross += inst.AciValue
	}
	sum := float64(in.Lots) * float64(inst.Lot) * unitGross
	if !(sum > 0) || math.IsInf(sum, 0) {
		return 0, fmt.Errorf("%w: order sum is not a positive finite number (%v)", ErrInvalidOrder, sum)
	}
	if sum > e.cfg.MaxOrderRUB {
		return 0, fmt.Errorf("%w: %.2f > %.2f", ErrOrderTooBig, sum, e.cfg.MaxOrderRUB)
	}

	if in.Direction == "buy" {
		feeRate := 0.0
		if e.cfg.CommissionBps > 0 {
			feeRate = e.cfg.CommissionBps / 10_000
		}
		requiredCash := sum * (1 + feeRate)
		if math.IsNaN(requiredCash) || math.IsInf(requiredCash, 0) || snap.FreeRUB < requiredCash {
			return 0, fmt.Errorf("%w: free %.2f < %.2f (order %.2f + commission %.2f%%)", ErrInsufficientCash, snap.FreeRUB, requiredCash, sum, feeRate*100)
		}
		// Покупка меняет СОСТАВ портфеля, а не его итог: рубли конвертируются
		// в бумаги, TotalRUB не меняется этой сделкой. Знаменатель — текущий
		// TotalRUB "как есть", без +sum. Fail closed: если итог портфеля
		// неизвестен (<=0, NaN, Inf) или получившаяся доля не является
		// конечным числом — считаем лимит превышенным, а не пропускаем заявку.
		total := snap.TotalRUB
		if !(total > 0) || math.IsInf(total, 0) {
			return 0, fmt.Errorf("%w: portfolio total unknown (%v)", ErrPositionShare, total)
		}
		share := (snap.PositionValueRUB[inst.UID] + sum) / total
		if math.IsNaN(share) || math.IsInf(share, 0) || share > e.cfg.MaxPositionShare {
			return 0, fmt.Errorf("%w: %.4f > %.4f", ErrPositionShare, share, e.cfg.MaxPositionShare)
		}
	}
	return sum, nil
}

func quotationNanos(q *investapi.Quotation) (int64, bool) {
	if q == nil {
		return 0, false
	}
	u := q.GetUnits()
	if u > 9_000_000_000 || u < -9_000_000_000 {
		return 0, false
	}
	return u*1_000_000_000 + int64(q.GetNano()), true
}

// AuditPosted фиксирует в аудит-логе факт успешной постановки заявки
// брокеру. Счётчики НЕ трогает: место в дневных лимитах уже занято
// Reservation, выданным CheckOrder — повторный учёт задвоил бы расход
// лимита. Ошибка записи здесь не возвращается вызывающей стороне: заявка
// уже отправлена брокеру, откатывать нечего, а откат Reservation из-за
// сбоя аудита после реального исполнения был бы хуже потерянной строки лога.
func (e *Engine) AuditPosted(in OrderIntent, sumRUB float64) {
	_ = e.audit.Log("order_posted", map[string]any{"intent": in, "sum": sumRUB})
}
