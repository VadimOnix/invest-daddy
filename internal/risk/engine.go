// Package risk — серверные риск-лимиты. Модель может обойти промпт,
// но не эти проверки: каждая выполняется до обращения к API брокера.
package risk

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/dfa"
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
	ErrDFASellForbidden    = errors.New("DFA sell orders are disabled (Buy-to-Maturity policy)")
	ErrDFAIssuerShare      = errors.New("DFA issuer concentration would exceed DFA_MAX_ISSUER_SHARE")
	ErrDFABBBShare         = errors.New("DFA BBB-tier bucket would exceed DFA_MAX_BBB_SHARE")

	ErrFuturesForbidden          = errors.New("futures trading is disabled or speculative direction forbidden")
	ErrUnhedgedFutureShort       = errors.New("future short notional exceeds hedged spot share exposure")
	ErrInsufficientMarginReserve = errors.New("insufficient free RUB for futures GO reserve and cash cushion")
	ErrSpotHedgeLocked           = errors.New("cannot sell spot shares while open futures short exceeds remaining hedge")
)

// instrumentTypes — допустимые instruments.Instrument.Type для торговли.
// Валютные инструменты ("currency") исключены намеренно: их остатки хранятся в
// Money, а не Securities, котировки зависят от кратности Nominal, и покупка FX
// нарушала бы политику "только RUB-инструменты".
var instrumentTypes = map[string]bool{
	"share": true, "bond": true, "etf": true,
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
	// FutureLots — знаковый баланс фьючерсов по uid (>0 лонг, <0 шорт).
	// Заполняется из GetPositions().Futures[].Balance (с учётом блокировки).
	FutureLots map[string]int64
	// FutureShortNotionalRUB — суммарный текущий номинал открытых коротких
	// фьючерсов (в рублях, >= 0) по всему счёту.
	FutureShortNotionalRUB float64
	// SpotShareValueRUB — суммарная рыночная стоимость открытых спотовых акций
	// (строго type=="share", НЕ включая БПИФы SBFR/TMON@/LQDT и облигации),
	// выступающих базой для хеджированного шорта FORTS.
	SpotShareValueRUB float64
}

type Engine struct {
	cfg         *config.Config
	counters    *CounterStore
	dfaCounters *CounterStore
	audit       *Audit
	today       func() string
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

// AttachDFACounters подключает отдельный изолированный CounterStore для «Цифрового счёта» (ЦФА),
// чтобы лимиты заявок и оборота по ЦФА и интрадей-акциям никогда не смешивались.
func (e *Engine) AttachDFACounters(cs *CounterStore) {
	if e != nil {
		e.dfaCounters = cs
	}
}

// Audit возвращает аудит-лог для событий вне CheckOrder (тела заявок и ответов).
func (e *Engine) Audit() *Audit { return e.audit }

// TodayUsage возвращает текущий дневной расход лимитов основного счёта (число заявок и оборот в ₽).
func (e *Engine) TodayUsage() (orders int, turnover float64) {
	if e == nil || e.counters == nil {
		return 0, 0
	}
	return e.counters.Get(e.today())
}

// DFATodayUsage возвращает текущий дневной расход лимитов «Цифрового счёта».
func (e *Engine) DFATodayUsage() (orders int, turnover float64) {
	if e == nil {
		return 0, 0
	}
	store := e.dfaCounters
	if store == nil {
		store = e.counters
	}
	if store == nil {
		return 0, 0
	}
	return store.Get(e.today())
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
	isDFA := e.cfg.IsDFAAccount(in.AccountID)
	var sum float64
	var err error
	if isDFA {
		sum, err = e.checkDFA(in, inst, snap)
	} else {
		sum, err = e.check(in, inst, snap)
	}

	var res *Reservation
	if err == nil {
		date := e.today()
		store := e.counters
		maxOrders := e.cfg.MaxOrdersPerDay
		maxTurnover := e.cfg.MaxTurnoverPerDay
		if isDFA {
			if e.dfaCounters != nil {
				store = e.dfaCounters
			}
			maxOrders = e.cfg.DFAMaxOrdersPerDay
			maxTurnover = e.cfg.DFAMaxTurnoverPerDay
		}
		if rerr := store.Reserve(date, sum, maxOrders, maxTurnover); rerr != nil {
			err = rerr
		} else {
			res = &Reservation{Sum: sum, store: store, date: date}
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
	if inst.Type == "future" {
		return e.checkFuture(in, inst, snap)
	}
	if !instrumentTypes[inst.Type] {
		return 0, fmt.Errorf("%w: instrument type %q not tradable", ErrNotWhitelisted, inst.Type)
	}
	if inst.Type == "bond" {
		if !(inst.Nominal > 0) || math.IsInf(inst.Nominal, 0) {
			return 0, fmt.Errorf("%w: bond nominal must be positive and finite, got %v", ErrInvalidOrder, inst.Nominal)
		}
		if !strings.EqualFold(inst.NominalCurrency, "rub") {
			return 0, fmt.Errorf("%w: %s nominal currency is %q (want RUB)", ErrUnsupportedCurrency, inst.Ticker, inst.NominalCurrency)
		}
		if inst.AciCurrency != "" && !strings.EqualFold(inst.AciCurrency, "rub") {
			return 0, fmt.Errorf("%w: %s ACI currency is %s", ErrUnsupportedCurrency, inst.Ticker, inst.AciCurrency)
		}
	} else if inst.NominalCurrency != "" && !strings.EqualFold(inst.NominalCurrency, "rub") {
		return 0, fmt.Errorf("%w: %s nominal currency is %s", ErrUnsupportedCurrency, inst.Ticker, inst.NominalCurrency)
	}
	if inst.Lot <= 0 {
		return 0, fmt.Errorf("%w: instrument lot must be positive, got %d", ErrInvalidOrder, inst.Lot)
	}
	if in.Lots <= 0 {
		return 0, fmt.Errorf("%w: lots must be positive, got %d", ErrInvalidOrder, in.Lots)
	}
	if !(in.Price > 0) || math.IsInf(in.Price, 0) || in.Price > 1e9 {
		return 0, fmt.Errorf("%w: price must be a positive finite number <= 1e9, got %v", ErrInvalidOrder, in.Price)
	}
	priceQ := tinvest.FloatToQuotation(in.Price)
	priceNanos, okP := quotationNanos(priceQ)
	if !okP || priceNanos <= 0 {
		return 0, fmt.Errorf("%w: quantized price must be >= 1e-9 RUB, got %v", ErrInvalidOrder, in.Price)
	}
	if math.IsNaN(inst.MinPriceIncrement) || math.IsInf(inst.MinPriceIncrement, 0) || inst.MinPriceIncrement < 0 {
		return 0, fmt.Errorf("%w: invalid instrument min_price_increment %v", ErrInvalidOrder, inst.MinPriceIncrement)
	}
	if inst.MinPriceIncrement > 0 {
		stepNanos, okS := stepInRubNanos(inst)
		if !okS || stepNanos <= 0 || priceNanos%stepNanos != 0 {
			return 0, fmt.Errorf("%w: price %v RUB is not a multiple of price step %v RUB", ErrInvalidOrder, in.Price, float64(stepNanos)/1e9)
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

	unitGross := tinvest.QuotationToFloat(priceQ)
	if inst.Type == "bond" {
		unitGross += tinvest.QuotationToFloat(tinvest.FloatToQuotation(inst.AciValue))
	}
	sum := float64(in.Lots) * float64(inst.Lot) * unitGross
	if !(sum > 0) || math.IsInf(sum, 0) {
		return 0, fmt.Errorf("%w: order sum is not a positive finite number (%v)", ErrInvalidOrder, sum)
	}
	// Порядок закрытия хеджированной пары: при открытом коротком фьючерсе
	// нельзя продавать спотовые акции, если оставшийся объём акций перестаёт
	// покрывать текущий номинал шорта. Сначала необходимо сократить шорт.
	if in.Direction == "sell" && inst.Type == "share" && snap.FutureShortNotionalRUB > 0 {
		remainingSpot := snap.SpotShareValueRUB - sum
		if remainingSpot < 0 {
			remainingSpot = 0
		}
		maxRatio := e.cfg.HedgedFuturesMaxRatio
		if maxRatio <= 0 {
			maxRatio = 1.10
		}
		if remainingSpot*maxRatio+1e-6 < snap.FutureShortNotionalRUB {
			return 0, fmt.Errorf("%w: remaining spot shares %.2f * %.2f < open future short %.2f (close short first)",
				ErrSpotHedgeLocked, remainingSpot, maxRatio, snap.FutureShortNotionalRUB)
		}
	}
	isCashParking := e.cfg.IsCashParkingUID(inst.UID)
	maxOrder := e.cfg.MaxOrderRUB
	if isCashParking && snap.TotalRUB > 0 && !math.IsInf(snap.TotalRUB, 0) {
		if capFromTotal := snap.TotalRUB * 1.05; capFromTotal > maxOrder {
			maxOrder = capFromTotal
		}
	}
	if !(sum <= maxOrder) || math.IsInf(maxOrder, 0) {
		return 0, fmt.Errorf("%w: %.2f > %.2f", ErrOrderTooBig, sum, maxOrder)
	}

	if in.Direction == "buy" {
		feeBps := e.cfg.CommissionBps
		if isCashParking {
			feeBps = e.cfg.CashParkingFeeBps
		}
		if !(feeBps >= 0) || math.IsInf(feeBps, 0) {
			return 0, fmt.Errorf("%w: invalid commission_bps %v", ErrInvalidOrder, feeBps)
		}
		feeRate := feeBps / 10_000
		requiredCash := sum * (1 + feeRate)
		if !(requiredCash > 0) || math.IsInf(requiredCash, 0) || !(snap.FreeRUB >= requiredCash) {
			return 0, fmt.Errorf("%w: free %.2f < %.2f (order %.2f + commission %.2f%%)", ErrInsufficientCash, snap.FreeRUB, requiredCash, sum, feeRate*100)
		}
		// Если на счёте открыт хеджирующий шорт фьючерсов FORTS, ни одна спотовая покупка
		// (включая парковку кэша в SBFR/TMON@) не имеет права уменьшить свободные рубли ниже
		// обязательного резерва ГО + денежной подушки: БПИФы денежного рынка не являются
		// залоговым обеспечением на срочном рынке FORTS.
		if snap.FutureShortNotionalRUB > 0 {
			reserveFrac := e.cfg.HedgedFuturesMarginReserve
			if reserveFrac <= 0 {
				reserveFrac = 0.30
			}
			cushionFrac := e.cfg.HedgedFuturesCashCushion
			if cushionFrac < 0 {
				cushionFrac = 0
			}
			minFreeAfterBuy := snap.FutureShortNotionalRUB*reserveFrac + snap.TotalRUB*cushionFrac
			if snap.FreeRUB-requiredCash < minFreeAfterBuy-1e-6 {
				return 0, fmt.Errorf("%w: free RUB after buy %.2f < required FORTS reserve %.2f (short=%.2f * %.0f%% + cushion %.0f%%)",
					ErrInsufficientMarginReserve, snap.FreeRUB-requiredCash, minFreeAfterBuy,
					snap.FutureShortNotionalRUB, reserveFrac*100, cushionFrac*100)
			}
		}
		total := snap.TotalRUB
		if !(total > 0) || math.IsInf(total, 0) {
			return 0, fmt.Errorf("%w: portfolio total unknown (%v)", ErrPositionShare, total)
		}
		existingVal := snap.PositionValueRUB[inst.UID]
		if math.IsNaN(existingVal) || math.IsInf(existingVal, 0) {
			return 0, fmt.Errorf("%w: existing position value invalid (%v)", ErrPositionShare, existingVal)
		}
		if existingVal < 0 {
			existingVal = 0 // короткая позиция не должна уменьшать расчётную долю новой покупки
		}
		maxShare := e.cfg.MaxPositionShare
		if isCashParking {
			// Инструмент парковки денежного рынка (TMON@) может занимать до 100% портфеля;
			// запрет плеча гарантирован проверкой snap.FreeRUB >= requiredCash выше.
			maxShare = 1.02
		}
		share := (existingVal + sum) / total
		if !(share <= maxShare) || math.IsInf(share, 0) {
			return 0, fmt.Errorf("%w: %.4f > %.4f", ErrPositionShare, share, maxShare)
		}
	}
	return sum, nil
}

// checkFuture проверяет заявку на фьючерс FORTS (MXI / IMOEXF) строго в режиме
// хеджированного шорта под спотовые акции (по образцу internal/bybitrisk):
//   - отключено по умолчанию (ALLOW_HEDGED_FUTURES=false -> fail-closed);
//   - запрещён направленный (непокрытый) шорт и спекулятивный лонг;
//   - покупка (buy) разрешена только в пределах закрытия открытого шорта (reduce-only);
//   - продажа (sell) требует покрытия спотовыми акциями (type=="share", без SBFR/TMON@)
//     и наличия свободных рублей >= max(ГО брокера, 30% номинала) + 5% буфера портфеля + комиссии.
func (e *Engine) checkFuture(in OrderIntent, inst instruments.Instrument, snap Snapshot) (float64, error) {
	if !e.cfg.AllowHedgedFutures {
		return 0, fmt.Errorf("%w: ALLOW_HEDGED_FUTURES=false (%s)", ErrFuturesForbidden, inst.Ticker)
	}
	if inst.Lot <= 0 {
		return 0, fmt.Errorf("%w: future lot must be positive, got %d", ErrInvalidOrder, inst.Lot)
	}
	if in.Lots <= 0 {
		return 0, fmt.Errorf("%w: lots must be positive, got %d", ErrInvalidOrder, in.Lots)
	}
	if !(in.Price > 0) || math.IsInf(in.Price, 0) || in.Price > 1e9 {
		return 0, fmt.Errorf("%w: price must be positive finite <= 1e9, got %v", ErrInvalidOrder, in.Price)
	}
	ptVal := inst.PointValueRUB()
	if !(ptVal > 0) || math.IsInf(ptVal, 0) {
		return 0, fmt.Errorf("%w: future %s missing valid point value (step=%v amount=%v)",
			ErrInvalidOrder, inst.Ticker, inst.MinPriceIncrement, inst.MinPriceIncrementAmount)
	}
	priceQ := tinvest.FloatToQuotation(in.Price)
	priceNanos, okP := quotationNanos(priceQ)
	if !okP || priceNanos <= 0 {
		return 0, fmt.Errorf("%w: quantized price must be >= 1e-9, got %v", ErrInvalidOrder, in.Price)
	}
	if inst.MinPriceIncrement > 0 {
		stepNanos, okS := quotationNanos(tinvest.FloatToQuotation(inst.MinPriceIncrement))
		if !okS || stepNanos <= 0 || priceNanos%stepNanos != 0 {
			return 0, fmt.Errorf("%w: future price %v is not a multiple of min_price_increment %v",
				ErrInvalidOrder, in.Price, inst.MinPriceIncrement)
		}
	}
	if in.Direction != "buy" && in.Direction != "sell" {
		return 0, fmt.Errorf("%w: direction must be \"buy\" or \"sell\", got %q", ErrInvalidOrder, in.Direction)
	}

	unitPrice := tinvest.QuotationToFloat(priceQ)
	notionalRUB := float64(in.Lots) * float64(inst.Lot) * unitPrice * ptVal
	if !(notionalRUB > 0) || math.IsInf(notionalRUB, 0) {
		return 0, fmt.Errorf("%w: future notional invalid (%v)", ErrInvalidOrder, notionalRUB)
	}

	curLots := snap.FutureLots[inst.UID]
	if in.Direction == "buy" {
		// Покупка фьючерса разрешена только для сокращения/закрытия существующего шорта.
		if curLots >= 0 || in.Lots > -curLots {
			return 0, fmt.Errorf("%w: speculative future buy forbidden (current signed lots=%d, buying=%d)",
				ErrFuturesForbidden, curLots, in.Lots)
		}
		return notionalRUB, nil
	}

	// Direction == "sell": открытие/увеличение хеджирующего шорта.
	if inst.ExpirationDate != "" && inst.ExpirationDate < e.today() {
		return 0, fmt.Errorf("%w: future %s expired on %s", ErrInvalidOrder, inst.Ticker, inst.ExpirationDate)
	}
	if !(notionalRUB <= e.cfg.MaxOrderRUB) || math.IsInf(e.cfg.MaxOrderRUB, 0) {
		return 0, fmt.Errorf("%w: future notional %.2f > %.2f", ErrOrderTooBig, notionalRUB, e.cfg.MaxOrderRUB)
	}
	if math.IsNaN(snap.SpotShareValueRUB) || math.IsInf(snap.SpotShareValueRUB, 0) || snap.SpotShareValueRUB <= 0 {
		return 0, fmt.Errorf("%w: no verified spot share holdings to hedge (spot_shares=%.2f)",
			ErrUnhedgedFutureShort, snap.SpotShareValueRUB)
	}
	if math.IsNaN(snap.FutureShortNotionalRUB) || math.IsInf(snap.FutureShortNotionalRUB, 0) || snap.FutureShortNotionalRUB < 0 {
		return 0, fmt.Errorf("%w: invalid open future short notional (%v)", ErrInvalidOrder, snap.FutureShortNotionalRUB)
	}
	maxRatio := e.cfg.HedgedFuturesMaxRatio
	if maxRatio <= 0 {
		maxRatio = 1.10
	}
	newShortNotional := snap.FutureShortNotionalRUB + notionalRUB
	if newShortNotional > snap.SpotShareValueRUB*maxRatio+1e-6 {
		return 0, fmt.Errorf("%w: resulting short %.2f > spot shares %.2f * %.2f",
			ErrUnhedgedFutureShort, newShortNotional, snap.SpotShareValueRUB, maxRatio)
	}

	reserveFrac := e.cfg.HedgedFuturesMarginReserve
	if reserveFrac <= 0 {
		reserveFrac = 0.30
	}
	cushionFrac := e.cfg.HedgedFuturesCashCushion
	if cushionFrac < 0 {
		cushionFrac = 0
	}
	perContractNotional := float64(inst.Lot) * unitPrice * ptVal
	perContractReserve := perContractNotional * reserveFrac
	if inst.InitialMarginOnSell > perContractReserve {
		perContractReserve = inst.InitialMarginOnSell
	}
	feeRUB := notionalRUB * (e.cfg.HedgedFuturesCommissionBps / 10_000)
	requiredFreeRUB := snap.FutureShortNotionalRUB*reserveFrac + float64(in.Lots)*perContractReserve + snap.TotalRUB*cushionFrac + feeRUB
	if !(snap.FreeRUB >= requiredFreeRUB) || math.IsNaN(snap.FreeRUB) || math.IsInf(snap.FreeRUB, 0) {
		return 0, fmt.Errorf("%w: free RUB %.2f < required %.2f (GO/reserve %.2f + cushion %.2f + fee %.2f)",
			ErrInsufficientMarginReserve, snap.FreeRUB, requiredFreeRUB,
			snap.FutureShortNotionalRUB*reserveFrac+float64(in.Lots)*perContractReserve, snap.TotalRUB*cushionFrac, feeRUB)
	}
	return notionalRUB, nil
}

// checkDFA проверяет заявку строго в изолированном контуре «Цифрового счёта» (смарт-контракты debt_dfa):
//   - только ALLOWED_DFA_ACCOUNT_ID и только тип "debt_dfa" из DFA_WHITELIST в RUB;
//   - продажи запрещены по умолчанию (DFA_ALLOW_SELL=false, стратегия Buy-to-Maturity);
//   - комиссия покупки DFA_COMMISSION_BPS (20 bps = 0.20%), без маржи;
//   - лимит на одного эмитента (включая разные выпуски того же эмитента, например ВИС 2 + ВИС 3) <= DFA_MAX_ISSUER_SHARE (25%);
//   - совокупный лимит корзины BBB/BBB+ (включая уже удерживаемый Глоракс 3) <= DFA_MAX_BBB_SHARE (20%).
func (e *Engine) checkDFA(in OrderIntent, inst instruments.Instrument, snap Snapshot) (float64, error) {
	if !e.cfg.IsDFAAccount(in.AccountID) {
		return 0, fmt.Errorf("%w: %q", ErrAccountForbidden, in.AccountID)
	}
	if ok, reason := e.cfg.DFATradingAllowed(); !ok {
		return 0, fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
	}
	if in.InstrumentID != inst.UID {
		return 0, fmt.Errorf("%w: instrument mismatch: intent=%q resolved=%q", ErrInvalidOrder, in.InstrumentID, inst.UID)
	}
	if !e.cfg.InDFAWhitelist(inst.UID) {
		return 0, fmt.Errorf("%w: %s (%s) not in DFA_WHITELIST", ErrNotWhitelisted, inst.Ticker, inst.UID)
	}
	if !strings.EqualFold(inst.Currency, "rub") {
		return 0, fmt.Errorf("%w: %s is %s", ErrUnsupportedCurrency, inst.Ticker, inst.Currency)
	}
	if !strings.EqualFold(inst.Type, "debt_dfa") {
		return 0, fmt.Errorf("%w: instrument type %q is not debt_dfa", ErrNotWhitelisted, inst.Type)
	}
	if inst.Lot <= 0 {
		return 0, fmt.Errorf("%w: instrument lot must be positive, got %d", ErrInvalidOrder, inst.Lot)
	}
	if in.Lots <= 0 {
		return 0, fmt.Errorf("%w: lots must be positive, got %d", ErrInvalidOrder, in.Lots)
	}
	if !(in.Price > 0) || math.IsInf(in.Price, 0) || in.Price > 1e9 {
		return 0, fmt.Errorf("%w: price must be a positive finite number <= 1e9, got %v", ErrInvalidOrder, in.Price)
	}
	priceQ := tinvest.FloatToQuotation(in.Price)
	priceNanos, okP := quotationNanos(priceQ)
	if !okP || priceNanos <= 0 {
		return 0, fmt.Errorf("%w: quantized price must be >= 1e-9 RUB, got %v", ErrInvalidOrder, in.Price)
	}
	if math.IsNaN(inst.MinPriceIncrement) || math.IsInf(inst.MinPriceIncrement, 0) || inst.MinPriceIncrement < 0 {
		return 0, fmt.Errorf("%w: invalid instrument min_price_increment %v", ErrInvalidOrder, inst.MinPriceIncrement)
	}
	if inst.MinPriceIncrement > 0 {
		stepNanos, okS := stepInRubNanos(inst)
		if !okS || stepNanos <= 0 || priceNanos%stepNanos != 0 {
			return 0, fmt.Errorf("%w: price %v RUB is not a multiple of price step %v RUB", ErrInvalidOrder, in.Price, float64(stepNanos)/1e9)
		}
	}
	if in.Direction != "buy" && in.Direction != "sell" {
		return 0, fmt.Errorf("%w: direction must be \"buy\" or \"sell\", got %q", ErrInvalidOrder, in.Direction)
	}
	if in.Direction == "sell" {
		if !e.cfg.DFAAllowSell {
			return 0, fmt.Errorf("%w: %s", ErrDFASellForbidden, inst.Ticker)
		}
		if snap.PositionLots[inst.UID] < in.Lots {
			return 0, fmt.Errorf("%w: have %d lots, selling %d", ErrShortForbidden, snap.PositionLots[inst.UID], in.Lots)
		}
	}

	unitGross := tinvest.QuotationToFloat(priceQ)
	sum := float64(in.Lots) * float64(inst.Lot) * unitGross
	if !(sum > 0) || math.IsInf(sum, 0) {
		return 0, fmt.Errorf("%w: order sum is not a positive finite number (%v)", ErrInvalidOrder, sum)
	}
	if !(sum <= e.cfg.DFAMaxOrderRUB) || math.IsInf(e.cfg.DFAMaxOrderRUB, 0) {
		return 0, fmt.Errorf("%w: %.2f > %.2f (DFA_MAX_ORDER_RUB)", ErrOrderTooBig, sum, e.cfg.DFAMaxOrderRUB)
	}

	if in.Direction == "buy" {
		if !(e.cfg.DFACommissionBps >= 0) || math.IsInf(e.cfg.DFACommissionBps, 0) {
			return 0, fmt.Errorf("%w: invalid dfa_commission_bps %v", ErrInvalidOrder, e.cfg.DFACommissionBps)
		}
		feeRate := e.cfg.DFACommissionBps / 10_000.0
		requiredCash := sum * (1.0 + feeRate)
		if !(requiredCash > 0) || math.IsInf(requiredCash, 0) || !(snap.FreeRUB >= requiredCash) {
			return 0, fmt.Errorf("%w: free %.2f < %.2f (DFA order %.2f + commission %.2f%%)", ErrInsufficientCash, snap.FreeRUB, requiredCash, sum, feeRate*100)
		}
		total := snap.TotalRUB
		if !(total > 0) || math.IsInf(total, 0) {
			return 0, fmt.Errorf("%w: portfolio total unknown (%v)", ErrDFAIssuerShare, total)
		}

		targetIssuer := dfa.IssuerKeyFor(inst.UID, inst.Ticker)
		var issuerExposure, bbbExposure float64
		for heldUID, val := range snap.PositionValueRUB {
			if math.IsNaN(val) || math.IsInf(val, 0) {
				return 0, fmt.Errorf("%w: existing position value invalid (%v)", ErrDFAIssuerShare, val)
			}
			if val <= 0 {
				continue
			}
			if strings.EqualFold(dfa.IssuerKeyFor(heldUID, ""), targetIssuer) {
				issuerExposure += val
			}
			if dfa.TierFor(heldUID) == dfa.TierBBB {
				bbbExposure += val
			}
		}

		issuerShare := (issuerExposure + sum) / total
		if !(issuerShare <= e.cfg.DFAMaxIssuerShare) || math.IsInf(issuerShare, 0) {
			return 0, fmt.Errorf("%w: issuer %s %.4f > %.4f", ErrDFAIssuerShare, targetIssuer, issuerShare, e.cfg.DFAMaxIssuerShare)
		}
		if dfa.TierFor(inst.UID) == dfa.TierBBB {
			bbbShare := (bbbExposure + sum) / total
			if !(bbbShare <= e.cfg.DFAMaxBBBShare) || math.IsInf(bbbShare, 0) {
				return 0, fmt.Errorf("%w: BBB bucket %.4f > %.4f", ErrDFABBBShare, bbbShare, e.cfg.DFAMaxBBBShare)
			}
		}
	}
	return sum, nil
}

// stepInRubNanos переводит шаг цены инструмента в наносы рубля (1e-9 ₽).
// Для облигаций MinPriceIncrement в API задаётся в процентах от номинала
// (пунктах), поэтому рублёвый шаг равен (MinPriceIncrement / 100) * Nominal —
// вычисляется через big.Int без потерь точности float64 и без переполнения int64.
func stepInRubNanos(inst instruments.Instrument) (int64, bool) {
	rawStepNanos, ok := quotationNanos(tinvest.FloatToQuotation(inst.MinPriceIncrement))
	if !ok || rawStepNanos <= 0 {
		return 0, false
	}
	if inst.Type != "bond" {
		return rawStepNanos, true
	}
	nomNanos, ok := quotationNanos(tinvest.FloatToQuotation(inst.Nominal))
	if !ok || nomNanos <= 0 {
		return 0, false
	}
	// (rawStepNanos * nomNanos) / (100 * 1e9) с округлением к ближайшему наносу.
	denom := big.NewInt(100 * 1_000_000_000)
	num := new(big.Int).Mul(big.NewInt(rawStepNanos), big.NewInt(nomNanos))
	half := new(big.Int).Rsh(denom, 1)
	num.Add(num, half)
	res := new(big.Int).Quo(num, denom)
	if !res.IsInt64() {
		return 0, false
	}
	return res.Int64(), res.Int64() > 0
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
