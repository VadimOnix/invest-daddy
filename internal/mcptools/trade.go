package mcptools

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func (h *Handlers) tradeCtx(ctx context.Context) context.Context {
	return tinvest.WithToken(ctx, h.Cfg.TradeToken())
}

// guardAccount — обязательная первая проверка каждого торгового хендлера:
// торговать можно ТОЛЬКО со счётом, заданным оператором в
// ALLOWED_TRADE_ACCOUNT_ID, а не с тем, что прислала модель в аргументах
// вызова. Проверка выполняется до любого обращения к кэшу, API брокера или
// риск-движку — заявка/запрос на чужой счёт не должны оставить след в виде
// сетевого вызова или израсходованного дневного лимита.
func (h *Handlers) guardAccount(accountID string) error {
	if accountID == "" {
		return fmt.Errorf("%w: %q", risk.ErrAccountForbidden, accountID)
	}
	if h.Cfg.AllowedTradeAccountID != "" && accountID == h.Cfg.AllowedTradeAccountID {
		return nil
	}
	if h.Cfg.IsDFAAccount(accountID) {
		return nil
	}
	return fmt.Errorf("%w: %q", risk.ErrAccountForbidden, accountID)
}

// isDefinitiveRejection отличает ОКОНЧАТЕЛЬНЫЙ отказ брокера/шлюза (заявка
// точно не создана — бронь дневных лимитов можно и нужно освободить) от
// неоднозначного исхода (таймаут/недоступность/внутренняя ошибка — заявка
// могла в действительности дойти до брокера, и бронь обязана остаться:
// повторная отправка с тем же idempotency_key при недо-освобождённой броне
// безопаснее повторного расходования лимита на заявку, которая уже была
// выставлена один раз).
//
// ResourceExhausted и Unimplemented трактуются как окончательные СПЕЦИФИЧНО
// для PostOrder: 429 (ResourceExhausted) означает отказ на шлюзе ДО того,
// как заявка дошла до торгового движка (сам PostOrder намеренно исключён
// из ретраев на транспортном уровне — см. retryInterceptor в
// internal/tinvest/client.go, — так что здесь это гарантированно первая и
// единственная попытка), а Unimplemented — метод/фича недоступны, заявка
// в принципе не могла быть обработана.
//
// status.Code(err) для err == nil вернул бы codes.OK, но сюда всегда
// приходит НЕ-nil ошибка (вызывается только из ветки err != nil). Для
// ошибок, не реализующих интерфейс gRPC-статуса (в том числе для любой не-
// gRPC ошибки), status.Code возвращает codes.Unknown — это тоже
// неоднозначный случай и корректно попадает в default (бронь остаётся).
func isDefinitiveRejection(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.FailedPrecondition, codes.PermissionDenied,
		codes.NotFound, codes.AlreadyExists, codes.OutOfRange, codes.Unauthenticated,
		codes.ResourceExhausted, codes.Unimplemented:
		return true
	}
	return false
}

func directionEnum(direction string) investapi.OrderDirection {
	if direction == "sell" {
		return investapi.OrderDirection_ORDER_DIRECTION_SELL
	}
	return investapi.OrderDirection_ORDER_DIRECTION_BUY
}

// buildSnapshot собирает risk.Snapshot ИСКЛЮЧИТЕЛЬНО через RO-токен: снапшот
// нужен только для проверки лимитов и права торговать не даёт.
//
// PositionLots заполняется из GetPositions().Securities[].Balance (штуки
// брокера ЗА ВЫЧЕТОМ заблокированных под открытые sell-заявки), а НЕ из
// Quantity в GetPortfolio — см. risk.Snapshot.PositionLots о том, почему
// использование Quantity открыло бы обход запрета шортов.
//
// FreeRUB = деньги за вычетом Blocked (тоже валютных, заблокированных под
// открытые заявки/расчёты): gross-vs-net остаток API не документирует явно
// — вычитаем блокировку консервативно (fail closed в сторону "денег
// меньше, чем кажется"), точная семантика поля подтверждается в песочнице
// на этапе 0.
func (h *Handlers) buildSnapshot(ctx context.Context, accountID string) (risk.Snapshot, error) {
	snap := risk.Snapshot{
		PositionValueRUB: map[string]float64{},
		PositionLots:     map[string]int64{},
		FutureLots:       map[string]int64{},
	}

	pf, err := h.CL.Operations.GetPortfolio(h.roCtx(ctx),
		&investapi.PortfolioRequest{AccountId: accountID, Currency: investapi.PortfolioRequest_RUB.Enum()})
	if err != nil {
		return risk.Snapshot{}, fmt.Errorf("get portfolio: %w", err)
	}
	type futShortEntry struct {
		uid         string
		absQty      float64
		curPrice    float64
		curCurrency string
		ptVal       float64
		initMargin  float64
	}
	var futShorts []futShortEntry
	seenFutUID := map[string]bool{}
	var positionsSum float64
	var portfolioRUBCash float64
	portfolioLots := map[string]int64{}
	for _, p := range pf.GetPositions() {
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		cur := tinvest.MoneyToFloat(p.GetCurrentPrice())
		curCurrency := p.GetCurrentPrice().GetCurrency()
		if isRUBCashPosition(p) {
			portfolioRUBCash += qty
			if cur == 0 {
				cur = 1.0
				curCurrency = "rub"
			}
		}
		nkd := tinvest.MoneyToFloat(p.GetCurrentNkd())
		nkdCurrency := p.GetCurrentNkd().GetCurrency()
		inst, hasInst := h.resolveInstrument(ctx, p.GetInstrumentUid())
		isFuture := !isRUBCashPosition(p) && (strings.EqualFold(p.GetInstrumentType(), "futures") || (hasInst && inst.Type == "future"))
		if isFuture {
			if hasInst && !isRUBOrEmpty(inst.Currency) {
				continue
			}
			if !isRUBOrEmpty(curCurrency) && !strings.EqualFold(curCurrency, "pt") {
				continue
			}
			ptVal := 1.0
			var initMargin float64
			if hasInst {
				if v := inst.PointValueRUB(); v > 0 {
					ptVal = v
				}
				initMargin = inst.InitialMarginOnSell
			}
			if qty < 0 {
				seenFutUID[p.GetInstrumentUid()] = true
				futShorts = append(futShorts, futShortEntry{
					uid:         p.GetInstrumentUid(),
					absQty:      math.Abs(qty),
					curPrice:    cur,
					curCurrency: curCurrency,
					ptVal:       ptVal,
					initMargin:  initMargin,
				})
			}
			continue
		}
		if curCurrency == "" && hasInst {
			curCurrency = inst.Currency
		}
		if !isRUBOrEmpty(curCurrency) {
			continue // не-RUB позиции на мультивалютном счёте не смешиваем как рубли
		}
		if nkd != 0 && !isRUBOrEmpty(nkdCurrency) {
			return risk.Snapshot{}, fmt.Errorf("position %s has non-RUB NKD currency %q", p.GetInstrumentUid(), nkdCurrency)
		}
		val := qty*cur + qty*nkd
		if !isRUBCashPosition(p) && !strings.EqualFold(p.GetInstrumentType(), "currency") {
			snap.PositionValueRUB[p.GetInstrumentUid()] += val
			if (strings.EqualFold(p.GetInstrumentType(), "share") || (hasInst && inst.Type == "share")) && val > 0 {
				snap.SpotShareValueRUB += val
			}
			blocked := int64(math.Round(tinvest.QuotationToFloat(p.GetBlockedLots())))
			tot := int64(math.Round(qty))
			if hasInst && inst.Lot > 0 {
				tot = tot / int64(inst.Lot)
			}
			avail := tot - blocked
			if avail < 0 {
				avail = 0
			}
			portfolioLots[p.GetInstrumentUid()] = avail
		}
		if val > 0 {
			positionsSum += val
		}
	}
	snap.TotalRUB = portfolioTotalRUB(pf, positionsSum)

	usedPortfolioFallback := false
	pos, err := h.CL.Operations.GetPositions(h.roCtx(ctx), &investapi.PositionsRequest{AccountId: accountID})
	if err != nil {
		if status.Code(err) == codes.NotFound && h.Cfg.IsDFAAccount(accountID) {
			// На «Цифровом счёте» (AccountType=7, ЦФА) T-Invest API не поддерживает GetPositions (50004 NotFound);
			// синтезируем кэш и доступные лоты из GetPortfolio и вычитаем активные BUY-заявки ниже.
			usedPortfolioFallback = true
			snap.FreeRUB = portfolioRUBCash
			if snap.FreeRUB < 0 {
				snap.FreeRUB = 0
			}
			for uid, lots := range portfolioLots {
				snap.PositionLots[uid] = lots
			}
		} else {
			return risk.Snapshot{}, fmt.Errorf("get positions: %w", err)
		}
	} else {
		if pos.GetLimitsLoadingInProgress() {
			return risk.Snapshot{}, fmt.Errorf("broker positions limits loading in progress, retry shortly")
		}
		var blockedRUB float64
		for _, m := range pos.GetMoney() {
			if strings.EqualFold(m.GetCurrency(), "rub") {
				snap.FreeRUB += tinvest.MoneyToFloat(m)
			}
		}
		for _, m := range pos.GetBlocked() {
			if strings.EqualFold(m.GetCurrency(), "rub") {
				blockedRUB += tinvest.MoneyToFloat(m)
			}
		}
		snap.FreeRUB -= blockedRUB
		if snap.FreeRUB < 0 {
			snap.FreeRUB = 0
		}
		for _, s := range pos.GetSecurities() {
			inst, ok := h.resolveInstrument(ctx, s.GetInstrumentUid())
			if !ok || inst.Lot <= 0 {
				continue // без известной лотности позицию в лоты не пересчитать — пропускаем, а не гадаем
			}
			snap.PositionLots[s.GetInstrumentUid()] = s.GetBalance() / int64(inst.Lot)
		}
		for _, fp := range pos.GetFutures() {
			if fp.GetInstrumentUid() != "" {
				snap.FutureLots[fp.GetInstrumentUid()] = fp.GetBalance()
				if fp.GetBalance() < 0 && !seenFutUID[fp.GetInstrumentUid()] {
					seenFutUID[fp.GetInstrumentUid()] = true
					ptVal := 1.0
					var initMargin float64
					if inst, ok := h.resolveInstrument(ctx, fp.GetInstrumentUid()); ok {
						if v := inst.PointValueRUB(); v > 0 {
							ptVal = v
						}
						initMargin = inst.InitialMarginOnSell
					}
					futShorts = append(futShorts, futShortEntry{
						uid:        fp.GetInstrumentUid(),
						absQty:     math.Abs(float64(fp.GetBalance())),
						ptVal:      ptVal,
						initMargin: initMargin,
					})
				}
			}
		}
	}

	// Вычисляем точный рублёвый номинал открытых коротких фьючерсов через живую цену в пунктах * PointValueRUB.
	if len(futShorts) > 0 {
		lastPt := map[string]float64{}
		if h.CL != nil && h.CL.MarketData != nil {
			uids := make([]string, 0, len(futShorts))
			for _, fs := range futShorts {
				uids = append(uids, fs.uid)
			}
			if lpResp, lerr := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: uids}); lerr == nil && lpResp != nil {
				for _, lp := range lpResp.GetLastPrices() {
					if v := tinvest.QuotationToFloat(lp.GetPrice()); v > 0 {
						lastPt[lp.GetInstrumentUid()] = v
					}
				}
			}
		}
		for _, fs := range futShorts {
			switch {
			case lastPt[fs.uid] > 0:
				snap.FutureShortNotionalRUB += fs.absQty * lastPt[fs.uid] * fs.ptVal
			case strings.EqualFold(fs.curCurrency, "pt") && fs.curPrice > 0:
				snap.FutureShortNotionalRUB += fs.absQty * fs.curPrice * fs.ptVal
			case fs.curPrice > 0:
				if fs.initMargin > 0 && fs.curPrice < fs.initMargin*3 && fs.curPrice*fs.ptVal > fs.initMargin*3 {
					snap.FutureShortNotionalRUB += fs.absQty * fs.curPrice * fs.ptVal
				} else {
					snap.FutureShortNotionalRUB += fs.absQty * fs.curPrice
				}
			}
		}
	}

	// Открытые BUY-заявки уже резервируют долю портфеля под инструмент, хотя ещё
	// не попали в GetPortfolio.Positions. Без их учёта серия лимиток ниже рынка
	// обходила бы MAX_POSITION_SHARE.
	activeOrders, err := h.CL.Orders.GetOrders(h.roCtx(ctx), &investapi.GetOrdersRequest{AccountId: accountID})
	if err != nil {
		return risk.Snapshot{}, fmt.Errorf("get active orders: %w", err)
	}
	for _, o := range activeOrders.GetOrders() {
		if o.GetDirection() != investapi.OrderDirection_ORDER_DIRECTION_BUY {
			continue
		}
		switch o.GetExecutionReportStatus() {
		case investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_FILL,
			investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_REJECTED,
			investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_CANCELLED:
			continue
		}
		remLots := o.GetLotsRequested() - o.GetLotsExecuted()
		if remLots <= 0 {
			continue
		}
		if ordCur := o.GetCurrency(); !isRUBOrEmpty(ordCur) {
			continue
		}
		var exposure float64
		initOrderPrice := o.GetInitialOrderPrice()
		if initOrderPrice != nil && !isRUBOrEmpty(initOrderPrice.GetCurrency()) {
			continue
		}
		if initTotal := tinvest.MoneyToFloat(initOrderPrice); initTotal > 0 && o.GetLotsRequested() > 0 {
			exposure = initTotal * (float64(remLots) / float64(o.GetLotsRequested()))
		} else {
			secPriceMV := o.GetInitialSecurityPrice()
			if !isRUBOrEmpty(secPriceMV.GetCurrency()) {
				continue
			}
			oi, ok := h.resolveInstrument(ctx, o.GetInstrumentUid())
			if !ok || oi.Lot <= 0 {
				return risk.Snapshot{}, fmt.Errorf("cannot resolve lot size for active buy order %s (%s)", o.GetOrderId(), o.GetInstrumentUid())
			}
			secPrice := tinvest.MoneyToFloat(secPriceMV)
			if !(secPrice > 0) || math.IsInf(secPrice, 0) {
				return risk.Snapshot{}, fmt.Errorf("cannot value active buy order %s (%s): missing or invalid price", o.GetOrderId(), o.GetInstrumentUid())
			}
			if oi.Type == "bond" {
				secPrice += oi.AciValue
			}
			exposure = float64(remLots) * float64(oi.Lot) * secPrice
		}
		if !(exposure > 0) || math.IsInf(exposure, 0) {
			return risk.Snapshot{}, fmt.Errorf("invalid exposure %v for active buy order %s", exposure, o.GetOrderId())
		}
		snap.PositionValueRUB[o.GetInstrumentUid()] += exposure
		if usedPortfolioFallback {
			feeRate := h.Cfg.DFACommissionBps / 10_000.0
			snap.FreeRUB -= exposure * (1.0 + feeRate)
			if snap.FreeRUB < 0 {
				snap.FreeRUB = 0
			}
		}
	}

	if h.Cfg.PaperTrading {
		h.paperMu.RLock()
		for _, po := range h.paperOrders {
			if po.direction == "buy" {
				snap.FreeRUB -= po.cashReserved
				if snap.FreeRUB < 0 {
					snap.FreeRUB = 0
				}
				snap.PositionValueRUB[po.uid] += po.sumRUB
			} else if po.direction == "sell" {
				rem := snap.PositionLots[po.uid] - po.lots
				if rem < 0 {
					rem = 0
				}
				snap.PositionLots[po.uid] = rem
			}
		}
		h.paperMu.RUnlock()
	}
	return snap, nil
}

type PostLimitOrderIn struct {
	AccountID      string  `json:"account_id" jsonschema:"идентификатор счёта, должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
	InstrumentID   string  `json:"instrument_id" jsonschema:"uid или тикер инструмента из whitelist"`
	Lots           int64   `json:"lots" jsonschema:"количество ЛОТОВ (не штук!)"`
	Price          float64 `json:"price" jsonschema:"лимитная цена за 1 инструмент: в ₽ для акций/облигаций/БПИФ/ЦФА; в пунктах для фьючерсов FORTS (например 2218.55 для MMH7)"`
	Direction      string  `json:"direction" jsonschema:"buy или sell"`
	IdempotencyKey string  `json:"idempotency_key,omitempty" jsonschema:"ключ идемпотентности (до 36 символов); если не задан — будет сгенерирован. При повторной попытке того же намерения (например, после таймаута) передайте тот же ключ, что вернул предыдущий вызов — это защищает от дублирования заявки, но НЕ бесплатно: каждая попытка (включая ретраи) расходует отдельный дневной слот MAX_ORDERS_PER_DAY"`
}

type PostLimitOrderOut struct {
	OrderID             string  `json:"order_id"`
	IdempotencyKey      string  `json:"idempotency_key"`
	Status              string  `json:"status"`
	Message             string  `json:"message,omitempty"`
	LotsRequested       int64   `json:"lots_requested"`
	LotsExecuted        int64   `json:"lots_executed"`
	TotalOrderAmountRUB float64 `json:"total_order_amount_rub"`
}

// PostLimitOrder — самый чувствительный путь всего сервера: единственный,
// который оставляет реальный след у брокера. Порядок шагов фиксирован и не
// подлежит реорганизации без пересмотра тестов:
//
//  1. guard счёта;
//  2. вся локальная валидация входа (направление, idempotency_key) — ДО
//     обращения к риск-движку: ошибка валидации после CheckOrder сожгла бы
//     дневной лимит на заявку, которая никогда не будет отправлена;
//  3. резолв инструмента через кэш;
//  4. под tradeMu (см. её doc-комментарий): снапшот счёта (RO-токен) →
//     риск-движок (атомарно проверяет лимиты и резервирует дневные
//     счётчики) → аудит запроса ДО отправки брокеру — без следа в аудите
//     торговли не будет: бронь освобождается, а вызов отклоняется → отправка
//     брокеру (TRADE-токен) → на ошибке/отказе брокера — аудит (best effort)
//     и решение release/keep брони по типу исхода; на успехе — аудит ответа
//     и фиксация брони как потраченной.
func (h *Handlers) PostLimitOrder(ctx context.Context, _ *mcp.CallToolRequest, in PostLimitOrderIn) (*mcp.CallToolResult, PostLimitOrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, PostLimitOrderOut{}, err
	}

	if in.Direction != "buy" && in.Direction != "sell" {
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: direction must be \"buy\" or \"sell\", got %q", risk.ErrInvalidOrder, in.Direction)
	}
	if in.Lots <= 0 {
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: lots must be positive, got %d", risk.ErrInvalidOrder, in.Lots)
	}
	if !(in.Price > 0) || math.IsInf(in.Price, 0) || in.Price > 1e9 {
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: price must be a positive finite number <= 1e9, got %v", risk.ErrInvalidOrder, in.Price)
	}
	key := in.IdempotencyKey
	switch {
	case key == "":
		key = uuid.NewString()
	case len(key) > 36:
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: idempotency_key too long (max 36 chars), got %d", risk.ErrInvalidOrder, len(key))
	}
	// Быстрый pre-check динамического запрета торговли ДО походов в сеть и кэш.
	if ok, reason := h.Cfg.TradingAllowedForAccount(in.AccountID); !ok {
		err := fmt.Errorf("%w: %s", risk.ErrTradingDisabled, reason)
		if h.Risk != nil && h.Risk.Audit() != nil {
			_ = h.Risk.Audit().Log("order_check", map[string]any{
				"intent":  risk.OrderIntent{AccountID: in.AccountID, InstrumentID: in.InstrumentID, Lots: in.Lots, Price: in.Price, Direction: in.Direction},
				"verdict": err.Error(),
			})
		}
		return nil, PostLimitOrderOut{}, err
	}

	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, PostLimitOrderOut{}, fmt.Errorf("instrument cache unavailable: %w", err)
	}
	inst, ok := h.resolveInstrument(ctx, in.InstrumentID)
	if !ok {
		if h.Cache.IsAmbiguousTicker(in.InstrumentID) {
			return nil, PostLimitOrderOut{}, fmt.Errorf("%w: ticker %q is ambiguous (multiple instruments share it), specify exact uid", risk.ErrInvalidOrder, in.InstrumentID)
		}
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: instrument %q not found", risk.ErrInvalidOrder, in.InstrumentID)
	}
	isDFA := h.Cfg.IsDFAAccount(in.AccountID)
	if !isDFA && !h.Cfg.InWhitelist(inst.UID) && h.Cache.IsAmbiguousTicker(inst.Ticker) {
		return nil, PostLimitOrderOut{}, fmt.Errorf("%w: ticker %q is shared by multiple instruments; whitelist exact uid %s", risk.ErrNotWhitelisted, inst.Ticker, inst.UID)
	}
	if inst.Type == "bond" {
		// Освежаем паспорт облигации у брокера (суточный кэш мог устареть по НКД
		// или номиналу после амортизации).
		bondResp, err := h.CL.Instruments.BondBy(h.roCtx(ctx), &investapi.InstrumentRequest{
			IdType: investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID, Id: inst.UID,
		})
		if err != nil {
			return nil, PostLimitOrderOut{}, fmt.Errorf("fetch bond details: %w", err)
		}
		b := bondResp.GetInstrument()
		if b == nil {
			return nil, PostLimitOrderOut{}, fmt.Errorf("bond %q missing instrument payload in BondBy", inst.UID)
		}
		if b.GetLot() > 0 {
			inst.Lot = b.GetLot()
		}
		if b.GetCurrency() != "" {
			inst.Currency = b.GetCurrency()
		}
		if b.GetMinPriceIncrement() != nil {
			inst.MinPriceIncrement = tinvest.QuotationToFloat(b.GetMinPriceIncrement())
		}
		inst.Nominal = tinvest.MoneyToFloat(b.GetNominal())
		inst.NominalCurrency = b.GetNominal().GetCurrency()
		inst.AciValue = tinvest.MoneyToFloat(b.GetAciValue())
		inst.AciCurrency = b.GetAciValue().GetCurrency()
	}
	if inst.Type == "future" && h.CL != nil && h.CL.Instruments != nil {
		// Освежаем актуальное ГО и шаг цены фьючерса FORTS у брокера:
		// в суточном кэше справочника гарантийное обеспечение может устареть.
		if mResp, merr := h.CL.Instruments.GetFuturesMargin(h.roCtx(ctx), &investapi.GetFuturesMarginRequest{
			InstrumentId: inst.UID,
		}); merr == nil && mResp != nil {
			if v := tinvest.MoneyToFloat(mResp.GetInitialMarginOnBuy()); v > 0 {
				inst.InitialMarginOnBuy = v
			}
			if v := tinvest.MoneyToFloat(mResp.GetInitialMarginOnSell()); v > 0 {
				inst.InitialMarginOnSell = v
			}
			if v := tinvest.QuotationToFloat(mResp.GetMinPriceIncrement()); v > 0 {
				inst.MinPriceIncrement = v
			}
			if v := tinvest.QuotationToFloat(mResp.GetMinPriceIncrementAmount()); v > 0 {
				inst.MinPriceIncrementAmount = v
			}
		}
	}

	// Сериализация снапшота и отправки заявки с отменой по ctx.Done().
	unlock, err := h.lockTrade(ctx)
	if err != nil {
		return nil, PostLimitOrderOut{}, err
	}
	defer unlock()

	snap, err := h.buildSnapshot(ctx, in.AccountID)
	if err != nil {
		return nil, PostLimitOrderOut{}, fmt.Errorf("build snapshot: %w", err)
	}

	intent := risk.OrderIntent{
		AccountID: in.AccountID, InstrumentID: inst.UID,
		Lots: in.Lots, Price: in.Price, Direction: in.Direction,
	}
	res, err := h.Risk.CheckOrder(intent, inst, snap)
	if err != nil {
		return nil, PostLimitOrderOut{}, err
	}

	priceType := investapi.PriceType_PRICE_TYPE_CURRENCY
	if inst.Type == "future" {
		// Для фьючерсов FORTS (MXI / IMOEXF) лимитная цена в стакане и в risk.checkFuture
		// задаётся в пунктах (например 2218.55 при шаге 0.05 = 0.50 ₽), поэтому передаём PRICE_TYPE_POINT.
		priceType = investapi.PriceType_PRICE_TYPE_POINT
	}

	req := &investapi.PostOrderRequest{
		AccountId:    in.AccountID,
		InstrumentId: inst.UID,
		Quantity:     in.Lots, // ЛОТЫ, не штуки — так же, как и на входе инструмента
		Price:        tinvest.FloatToQuotation(in.Price),
		Direction:    directionEnum(in.Direction),
		OrderType:    investapi.OrderType_ORDER_TYPE_LIMIT,
		OrderId:      key,
		// PRICE_TYPE_CURRENCY для акций/облигаций/БПИФ/ЦФА (цена в рублях);
		// PRICE_TYPE_POINT для фьючерсов FORTS (цена в пунктах контракта).
		PriceType: priceType,
	}

	// Paper-режим (Этап 2): заявка прошла реальный снапшот, риск-движок и
	// зарезервировала дневные счётчики, но вместо отправки брокеру пишется в
	// аудит-лог как симуляция.
	if h.Cfg.PaperTrading {
		if err := ctx.Err(); err != nil {
			_ = res.Release()
			return nil, PostLimitOrderOut{}, fmt.Errorf("context canceled before paper order: %w", err)
		}
		h.paperMu.RLock()
		_, dupKey := h.paperSeenKeys[key]
		h.paperMu.RUnlock()
		if dupKey {
			_ = res.Release()
			return nil, PostLimitOrderOut{}, status.Errorf(codes.AlreadyExists, "duplicate idempotency_key %q in paper mode", key)
		}
		if logErr := h.Risk.Audit().Log("order_paper", req); logErr != nil {
			_ = res.Release()
			return nil, PostLimitOrderOut{}, fmt.Errorf("audit unavailable, paper order refused: %w", logErr)
		}
		paperID := "paper-" + key
		feeBps := h.Cfg.CommissionBps
		if isDFA {
			feeBps = h.Cfg.DFACommissionBps
		}
		feeRate := feeBps / 10_000
		h.paperMu.Lock()
		if h.paperOrders == nil {
			h.paperOrders = map[string]paperOrder{}
		}
		if h.paperSeenKeys == nil {
			h.paperSeenKeys = map[string]struct{}{}
		}
		h.paperSeenKeys[key] = struct{}{}
		h.paperOrders[paperID] = paperOrder{
			out: OrderOut{
				OrderID:       paperID,
				InstrumentUID: inst.UID,
				Ticker:        inst.Ticker,
				Direction:     directionEnum(in.Direction).String(),
				Status:        "PAPER_SIMULATED",
				LotsRequested: in.Lots,
				LotsExecuted:  0,
				InitialPrice:  tinvest.QuotationToFloat(req.GetPrice()),
			},
			uid:          inst.UID,
			direction:    in.Direction,
			lots:         in.Lots,
			sumRUB:       res.Sum,
			cashReserved: res.Sum * (1 + feeRate),
			createdAt:    h.now(),
		}
		h.paperMu.Unlock()
		return nil, PostLimitOrderOut{
			OrderID:             paperID,
			IdempotencyKey:      key,
			Status:              "PAPER_SIMULATED",
			Message:             "paper mode: order passed risk checks and was logged without sending to broker",
			LotsRequested:       in.Lots,
			LotsExecuted:        0,
			TotalOrderAmountRUB: res.Sum,
		}, nil
	}

	// Аудит запроса ДО отправки брокеру: без следа в аудите — не торгуем.
	// Раз заявка ещё НЕ отправлена, бронь безопасно освобождается целиком.
	if logErr := h.Risk.Audit().Log("order_post", req); logErr != nil {
		_ = res.Release()
		return nil, PostLimitOrderOut{}, fmt.Errorf("audit unavailable, order refused: %w", logErr)
	}
	if err := ctx.Err(); err != nil {
		_ = res.Release()
		return nil, PostLimitOrderOut{}, fmt.Errorf("context canceled before post order: %w", err)
	}

	resp, err := h.CL.Orders.PostOrder(h.tradeCtx(ctx), req)
	if err != nil {
		// Аудит ошибки — best effort (ошибку игнорируем): к этому моменту
		// заявка уже могла уйти брокеру, откатывать нечего, а отказ
		// аудит-лога здесь не должен подменять настоящую причину отказа.
		_ = h.Risk.Audit().Log("order_error", map[string]any{
			"idempotency_key": key, "account_id": in.AccountID,
			"instrument_id": inst.UID, "error": err.Error(),
		})
		if isDefinitiveRejection(err) {
			_ = res.Release()
			return nil, PostLimitOrderOut{}, fmt.Errorf(
				"post order failed (idempotency_key=%s is safe to retry with the same key): %w", key, err)
		}
		// Неоднозначный исход (таймаут/недоступность/внутренняя ошибка
		// брокера): заявка могла реально дойти до брокера, поэтому бронь
		// СОЗНАТЕЛЬНО остаётся занятой. idempotency_key обязан дойти до
		// вызывающей стороны в СТРУКТУРИРОВАННОМ виде (а не только текстом
		// внутри error): если бы здесь была возвращена ошибка Go, SDK
		// (toolForErr в mcp-go-sdk) целиком отбрасывает Out и подставляет
		// пустой CallToolResult с текстом ошибки — ключ, безопасный для
		// повтора, стал бы недоступен вызывающей модели программно. Поэтому
		// результат помечается как ошибка через IsError, а не через err.
		return &mcp.CallToolResult{IsError: true}, PostLimitOrderOut{
			IdempotencyKey: key,
			Status:         "UNKNOWN",
			Message: fmt.Sprintf(
				"post order failed with an ambiguous error (broker may have received it); safe to retry with the same idempotency_key=%s: %v",
				key, err),
		}, nil
	}

	// Брокер ответил без транспортной/gRPC ошибки, но статус заявки —
	// окончательный отказ (например, отклонена биржей/риск-контролем
	// брокера): это НЕ успех, хотя err == nil. Без этой проверки счётчики
	// зафиксировали бы место под заявку, которой по факту нет, а аудит
	// молча записал бы её как выставленную.
	if resp.GetExecutionReportStatus() == investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_REJECTED ||
		(resp.GetExecutionReportStatus() == investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_CANCELLED && resp.GetLotsExecuted() == 0) {
		_ = h.Risk.Audit().Log("order_error", map[string]any{
			"idempotency_key": key, "account_id": in.AccountID, "instrument_id": inst.UID,
			"status": resp.GetExecutionReportStatus().String(), "message": resp.GetMessage(),
		})
		_ = res.Release()
		return nil, PostLimitOrderOut{}, fmt.Errorf(
			"broker rejected the order (idempotency_key=%s): %s", key, resp.GetMessage())
	}

	_ = h.Risk.Audit().Log("order_response", resp) // best effort: заявка уже выставлена, откатывать нечего
	h.Risk.AuditPosted(intent, res.Sum)

	return nil, PostLimitOrderOut{
		OrderID:             resp.GetOrderId(),
		IdempotencyKey:      key,
		Status:              resp.GetExecutionReportStatus().String(),
		Message:             resp.GetMessage(),
		LotsRequested:       resp.GetLotsRequested(),
		LotsExecuted:        resp.GetLotsExecuted(),
		TotalOrderAmountRUB: tinvest.MoneyToFloat(resp.GetTotalOrderAmount()),
	}, nil
}

type CancelOrderIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта, должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
	OrderID   string `json:"order_id" jsonschema:"биржевой идентификатор заявки"`
}

type CancelOrderOut struct {
	CancelledAt string `json:"cancelled_at,omitempty"`
}

func (h *Handlers) CancelOrder(ctx context.Context, _ *mcp.CallToolRequest, in CancelOrderIn) (*mcp.CallToolResult, CancelOrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, CancelOrderOut{}, err
	}
	in.OrderID = strings.TrimSpace(in.OrderID)
	if in.OrderID == "" {
		return nil, CancelOrderOut{}, fmt.Errorf("%w: order_id must not be empty", risk.ErrInvalidOrder)
	}
	if ok, reason := h.Cfg.TradingAllowedForAccount(in.AccountID); !ok {
		return nil, CancelOrderOut{}, fmt.Errorf("%w: %s", risk.ErrTradingDisabled, reason)
	}

	unlock, err := h.lockTrade(ctx)
	if err != nil {
		return nil, CancelOrderOut{}, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, CancelOrderOut{}, err
	}

	if h.Cfg.PaperTrading {
		if logErr := h.Risk.Audit().Log("order_cancel_paper", in); logErr != nil {
			return nil, CancelOrderOut{}, fmt.Errorf("audit unavailable, cancel refused: %w", logErr)
		}
		h.paperMu.Lock()
		delete(h.paperOrders, in.OrderID)
		h.paperMu.Unlock()
		return nil, CancelOrderOut{CancelledAt: time.Now().UTC().Format(time.RFC3339)}, nil
	}

	// Fail-closed: тот же принцип, что и для order_post — без следа в
	// аудите отмену не выполняем.
	if logErr := h.Risk.Audit().Log("order_cancel", in); logErr != nil {
		return nil, CancelOrderOut{}, fmt.Errorf("audit unavailable, cancel refused: %w", logErr)
	}
	resp, err := h.CL.Orders.CancelOrder(h.tradeCtx(ctx), &investapi.CancelOrderRequest{AccountId: in.AccountID, OrderId: in.OrderID})
	if err != nil {
		// Итог отмены — тоже best effort в аудите: у нас уже есть
		// предварительная запись order_cancel, эта — дополнительная,
		// её потеря не должна маскировать настоящую ошибку CancelOrder.
		_ = h.Risk.Audit().Log("order_cancel_error", map[string]any{
			"account_id": in.AccountID, "order_id": in.OrderID, "error": err.Error(),
		})
		return nil, CancelOrderOut{}, err
	}
	_ = h.Risk.Audit().Log("order_cancel_response", resp)

	out := CancelOrderOut{}
	if t := resp.GetTime(); t != nil {
		out.CancelledAt = t.AsTime().Format(time.RFC3339)
	}
	return nil, out, nil
}

type OrderOut struct {
	OrderID       string  `json:"order_id"`
	InstrumentUID string  `json:"instrument_uid"`
	Ticker        string  `json:"ticker,omitempty"`
	Direction     string  `json:"direction"`
	Status        string  `json:"status"`
	LotsRequested int64   `json:"lots_requested"`
	LotsExecuted  int64   `json:"lots_executed"`
	InitialPrice  float64 `json:"initial_price"`
}

// mapOrderState — общее представление одной заявки для get_orders и
// get_order_state.
func (h *Handlers) mapOrderState(o *investapi.OrderState) OrderOut {
	out := OrderOut{
		OrderID: o.GetOrderId(), InstrumentUID: o.GetInstrumentUid(),
		Direction: o.GetDirection().String(), Status: o.GetExecutionReportStatus().String(),
		LotsRequested: o.GetLotsRequested(), LotsExecuted: o.GetLotsExecuted(),
		InitialPrice: tinvest.MoneyToFloat(o.GetInitialSecurityPrice()),
	}
	if inst, ok := h.Cache.Resolve(o.GetInstrumentUid()); ok {
		out.Ticker = inst.Ticker
	}
	return out
}

type GetOrdersIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта, должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
}

type GetOrdersOut struct {
	Orders []OrderOut `json:"orders"`
}

func (h *Handlers) GetOrders(ctx context.Context, _ *mcp.CallToolRequest, in GetOrdersIn) (*mcp.CallToolResult, GetOrdersOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, GetOrdersOut{}, err
	}
	_ = h.Cache.Ensure(ctx) // best effort: деградация без кэша — заявки без тикеров
	resp, err := h.CL.Orders.GetOrders(h.roCtx(ctx), &investapi.GetOrdersRequest{AccountId: in.AccountID})
	if err != nil {
		return nil, GetOrdersOut{}, err
	}
	out := GetOrdersOut{Orders: []OrderOut{}}
	for _, o := range resp.GetOrders() {
		out.Orders = append(out.Orders, h.mapOrderState(o))
	}
	if h.Cfg.PaperTrading {
		h.paperMu.RLock()
		for _, po := range h.paperOrders {
			out.Orders = append(out.Orders, po.out)
		}
		h.paperMu.RUnlock()
	}
	return nil, out, nil
}

type GetOrderStateIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта, должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
	OrderID   string `json:"order_id" jsonschema:"биржевой идентификатор заявки"`
}

func (h *Handlers) GetOrderState(ctx context.Context, _ *mcp.CallToolRequest, in GetOrderStateIn) (*mcp.CallToolResult, OrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, OrderOut{}, err
	}
	if h.Cfg.PaperTrading {
		h.paperMu.RLock()
		po, ok := h.paperOrders[in.OrderID]
		h.paperMu.RUnlock()
		if ok {
			return nil, po.out, nil
		}
	}
	_ = h.Cache.Ensure(ctx) // best effort
	resp, err := h.CL.Orders.GetOrderState(h.roCtx(ctx), &investapi.GetOrderStateRequest{AccountId: in.AccountID, OrderId: in.OrderID})
	if err != nil {
		return nil, OrderOut{}, err
	}
	return nil, h.mapOrderState(resp), nil
}

func boolPtr(v bool) *bool { return &v }

// RegisterTrade вешает торговые инструменты на MCP-сервер. Заявки идут через
// TRADE-токен, снапшот для риск-проверки — через RO (см. buildSnapshot).
// Ограничение по счёту и все риск-лимиты — на стороне сервера и не могут быть
// обойдены со стороны модели/промпта.
func RegisterTrade(s *mcp.Server, h *Handlers) {
	roAnn := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(s, &mcp.Tool{Name: "post_limit_order",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(true), IdempotentHint: false},
		Description: "Выставить ЛИМИТНУЮ заявку. lots — количество ЛОТОВ (не штук). " +
			"Риск-лимиты (сумма заявки с учётом НКД, шаг цены, дневные лимиты числа заявок и оборота, доля позиции с учётом открытых лимиток, запрет шортов и буфер комиссии) " +
			"проверяются на сервере и не могут быть обойдены моделью. В режиме PAPER_TRADING=true заявка симулируется и пишется в аудит без отправки брокеру. idempotency_key возвращается в ответе — " +
			"в том числе когда результат помечен как ошибка при неоднозначном исходе (таймаут/недоступность брокера): " +
			"в этом случае повторный вызов с тем же ключом безопасен от дублирования заявки. Важно: сам повтор " +
			"(включая намеренный ретрай с тем же ключом) расходует ОТДЕЛЬНЫЙ дневной лимит числа заявок — " +
			"сервер не восстанавливает лимит за уже подтверждённые попытки."}, h.PostLimitOrder)
	mcp.AddTool(s, &mcp.Tool{Name: "cancel_order",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(true), IdempotentHint: true},
		Description: "Отменить активную заявку по счёту и её идентификатору."}, h.CancelOrder)
	mcp.AddTool(s, &mcp.Tool{Name: "get_orders", Annotations: roAnn,
		Description: "Список активных заявок по счёту."}, h.GetOrders)
	mcp.AddTool(s, &mcp.Tool{Name: "get_order_state", Annotations: roAnn,
		Description: "Статус одной заявки по счёту и идентификатору."}, h.GetOrderState)
}
