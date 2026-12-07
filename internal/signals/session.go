package signals

import (
	"context"
	"sync"
	"time"
	_ "time/tzdata"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

const (
	PhaseClosed         = "closed"
	PhaseClosedWeekend  = "closed_weekend"
	PhaseClosedHoliday  = "closed_holiday"
	PhaseMorning        = "morning"
	PhaseOpeningAuction = "opening_auction"
	PhaseMain           = "main"
	PhaseClosingAuction = "closing_auction"
	PhaseEvening        = "evening"

	moexMorningAuctionMin = 6*60 + 50  // 06:50 MSK (аукцион открытия утренней сессии)
	moexMorningOpenMin    = 7 * 60     // 07:00 MSK (торги утренней сессии)
	moexMainOpenMin       = 9 * 60     // 09:00 MSK (основная сессия MOEX-2026)
	defaultMainCloseMin   = 18*60 + 55 // 18:55 MSK (аукцион закрытия основной сессии MOEX-2026)
	moexEveningOpenMin    = 19 * 60    // 19:00 MSK (вечерняя сессия)
	moexEveningCloseMin   = 23*60 + 50 // 23:50 MSK (конец вечерней сессии)
)

var (
	mskOnce sync.Once
	mskLoc  *time.Location
)

// MoscowLocation возвращает часовой пояс Europe/Moscow (встроенный через time/tzdata
// для distroless-образа, с фолбэком UTC+3).
func MoscowLocation() *time.Location {
	mskOnce.Do(func() {
		loc, err := time.LoadLocation("Europe/Moscow")
		if err != nil || loc == nil {
			loc = time.FixedZone("MSK", 3*3600)
		}
		mskLoc = loc
	})
	return mskLoc
}

// SessionInfo — расчётная фаза торговой сессии Мосбиржи в часовом поясе МСК.
type SessionInfo struct {
	Timestamp             string `json:"timestamp"`
	MSKTime               string `json:"msk_time"`
	MarketOpen            bool   `json:"market_open"`
	SessionPhase          string `json:"session_phase"`
	EntryWindowOpen       bool   `json:"entry_window_open"`
	EODFlattenWindow      bool   `json:"eod_flatten_window"`
	MinutesToMainClose    int    `json:"minutes_to_main_close"`
	MinutesToEveningClose int    `json:"minutes_to_evening_close"`
}

// InstrumentStatus — статус торгов конкретного инструмента из MarketDataService.
type InstrumentStatus struct {
	UID               string  `json:"uid"`
	Ticker            string  `json:"ticker,omitempty"`
	Name              string  `json:"name,omitempty"`
	Lot               int32   `json:"lot,omitempty"`
	MinPriceIncrement float64 `json:"min_price_increment,omitempty"`
	TradingStatus     string  `json:"trading_status"`
	NormalTrading     bool    `json:"normal_trading"`
	APITradeAvail     bool    `json:"api_trade_available"`
	LimitOrderAvail   bool    `json:"limit_order_available"`
	TradableNow       bool    `json:"tradable_now"`

	rawStatus investapi.SecurityTradingStatus
}

// EvaluateSession определяет фазу сессии Мосбиржи и временные окна по часам Europe/Moscow.
func EvaluateSession(now time.Time, entryStartMin, entryEndMin, eodFlattenStartMin int, mainCloseMinOpt ...int) SessionInfo {
	mainCloseMin := defaultMainCloseMin
	if len(mainCloseMinOpt) > 0 && mainCloseMinOpt[0] > 0 {
		mainCloseMin = mainCloseMinOpt[0]
	}
	eveningOpenMin := moexEveningOpenMin
	if mainCloseMin+5 > eveningOpenMin {
		eveningOpenMin = mainCloseMin + 5
	}

	utc := now.UTC()
	msk := now.In(MoscowLocation())
	info := SessionInfo{
		Timestamp: utc.Format(time.RFC3339),
		MSKTime:   msk.Format(time.RFC3339),
	}

	wd := msk.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		info.SessionPhase = PhaseClosedWeekend
		return info
	}

	minOfDay := msk.Hour()*60 + msk.Minute()
	switch {
	case minOfDay < moexMorningAuctionMin || minOfDay >= moexEveningCloseMin:
		info.SessionPhase = PhaseClosed
		return info
	case minOfDay < moexMorningOpenMin:
		info.SessionPhase = PhaseOpeningAuction
		info.MarketOpen = true
	case minOfDay < moexMainOpenMin:
		info.SessionPhase = PhaseMorning
		info.MarketOpen = true
	case minOfDay < mainCloseMin:
		info.SessionPhase = PhaseMain
		info.MarketOpen = true
	case minOfDay < eveningOpenMin:
		info.SessionPhase = PhaseClosingAuction
		info.MarketOpen = true
	default:
		info.SessionPhase = PhaseEvening
		info.MarketOpen = true
	}

	if minOfDay < mainCloseMin {
		info.MinutesToMainClose = mainCloseMin - minOfDay
	}
	if minOfDay < moexEveningCloseMin {
		info.MinutesToEveningClose = moexEveningCloseMin - minOfDay
	}
	if minOfDay >= eodFlattenStartMin && minOfDay < moexEveningCloseMin {
		info.EODFlattenWindow = true
	}
	if info.SessionPhase == PhaseMain && minOfDay >= entryStartMin && minOfDay < entryEndMin && !info.EODFlattenWindow {
		info.EntryWindowOpen = true
	}
	return info
}

// isExchangeSessionActive отличает реальные биржевые режимы MOEX от закрытого
// рынка и внебиржевой дилерской ликвидности брокера (DEALER_*), которая бывает
// включена по выходным и праздничным дням с огромным спредом.
func isExchangeSessionActive(st investapi.SecurityTradingStatus) bool {
	switch st {
	case investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING,
		investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_OPENING_PERIOD,
		investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_OPENING_AUCTION_PERIOD,
		investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_CLOSING_PERIOD,
		investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_CLOSING_AUCTION,
		investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_TRADING_AT_CLOSING_AUCTION_PRICE,
		investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_DISCRETE_AUCTION,
		investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_DARK_POOL_AUCTION,
		investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_SESSION_OPEN:
		return true
	default:
		return false
	}
}

// ReconcileSessionWithBroker сверяет расписание часов МСК с фактическими статусами
// бумаг на бирже: если по часам будний день, но ни одна бумага не открыта на
// бирже (праздничный/нерабочий день Мосбиржи), закрывает сессию и окно входа.
func ReconcileSessionWithBroker(info SessionInfo, statuses []InstrumentStatus) SessionInfo {
	if !info.MarketOpen || len(statuses) == 0 {
		return info
	}
	for _, st := range statuses {
		if isExchangeSessionActive(st.rawStatus) {
			return info
		}
	}
	info.MarketOpen = false
	info.SessionPhase = PhaseClosedHoliday
	info.EntryWindowOpen = false
	info.EODFlattenWindow = false
	info.MinutesToMainClose = 0
	info.MinutesToEveningClose = 0
	return info
}

// FetchTradingStatuses запрашивает торговые статусы инструментов у брокера
// (пакетно через GetTradingStatuses с фолбэком на одиночный GetTradingStatus).
func FetchTradingStatuses(ctx context.Context, md investapi.MarketDataServiceClient, insts []instruments.Instrument) ([]InstrumentStatus, error) {
	if len(insts) == 0 {
		return []InstrumentStatus{}, nil
	}
	uids := make([]string, len(insts))
	byUID := make(map[string]instruments.Instrument, len(insts))
	for i, inst := range insts {
		uids[i] = inst.UID
		byUID[inst.UID] = inst
	}

	respMap := make(map[string]*investapi.GetTradingStatusResponse, len(insts))
	batchResp, err := md.GetTradingStatuses(ctx, &investapi.GetTradingStatusesRequest{InstrumentId: uids})
	if err != nil {
		if status.Code(err) != codes.Unimplemented {
			return nil, err
		}
		for _, uid := range uids {
			single, sErr := md.GetTradingStatus(ctx, &investapi.GetTradingStatusRequest{InstrumentId: proto.String(uid)})
			if sErr != nil {
				return nil, sErr
			}
			key := single.GetInstrumentUid()
			if key == "" {
				key = uid
			}
			respMap[key] = single
		}
	} else {
		for _, item := range batchResp.GetTradingStatuses() {
			respMap[item.GetInstrumentUid()] = item
		}
	}

	out := make([]InstrumentStatus, 0, len(insts))
	for _, inst := range insts {
		r := respMap[inst.UID]
		var raw investapi.SecurityTradingStatus
		var apiAvail, limAvail bool
		if r != nil {
			raw = r.GetTradingStatus()
			apiAvail = r.GetApiTradeAvailableFlag()
			limAvail = r.GetLimitOrderAvailableFlag()
		}
		normal := raw == investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NORMAL_TRADING
		out = append(out, InstrumentStatus{
			UID:               inst.UID,
			Ticker:            inst.Ticker,
			Name:              inst.Name,
			Lot:               inst.Lot,
			MinPriceIncrement: instStepRUB(inst),
			TradingStatus:     raw.String(),
			NormalTrading:     normal,
			APITradeAvail:     apiAvail,
			LimitOrderAvail:   limAvail,
			TradableNow:       normal && apiAvail && limAvail,
			rawStatus:         raw,
		})
	}
	return out, nil
}

func instStepRUB(inst instruments.Instrument) float64 {
	if inst.MinPriceIncrement <= 0 {
		return 0
	}
	if inst.Type == "bond" && inst.Nominal > 0 {
		return (inst.MinPriceIncrement / 100.0) * inst.Nominal
	}
	return inst.MinPriceIncrement
}

func instPriceRUB(raw float64, inst instruments.Instrument) float64 {
	if raw <= 0 {
		return 0
	}
	if inst.Type == "bond" && inst.Nominal > 0 {
		return (raw / 100.0) * inst.Nominal
	}
	return raw
}

// QuantizePriceFloor округляет цену ВНИЗ к ближайшему допустимому шагу цены инструмента.
func QuantizePriceFloor(price, step float64) float64 {
	if !isValidPositive(price) || price > 1e9 {
		return 0
	}
	if !isValidPositive(step) || step > 1e9 {
		return tinvest.QuotationToFloat(tinvest.FloatToQuotation(price))
	}
	pQ := tinvest.FloatToQuotation(price)
	sQ := tinvest.FloatToQuotation(step)
	if pQ.GetUnits() > 9_000_000_000 || sQ.GetUnits() > 9_000_000_000 {
		return 0
	}
	pNanos := pQ.GetUnits()*1_000_000_000 + int64(pQ.GetNano())
	sNanos := sQ.GetUnits()*1_000_000_000 + int64(sQ.GetNano())
	if pNanos <= 0 || sNanos <= 0 {
		return 0
	}
	qNanos := (pNanos / sNanos) * sNanos
	if qNanos <= 0 {
		qNanos = sNanos
	}
	return float64(qNanos) / 1e9
}

// QuantizePriceCeil округляет цену ВВЕРХ к ближайшему допустимому шагу цены инструмента.
func QuantizePriceCeil(price, step float64) float64 {
	if !isValidPositive(price) || price > 1e9 {
		return 0
	}
	if !isValidPositive(step) || step > 1e9 {
		return tinvest.QuotationToFloat(tinvest.FloatToQuotation(price))
	}
	pQ := tinvest.FloatToQuotation(price)
	sQ := tinvest.FloatToQuotation(step)
	if pQ.GetUnits() > 9_000_000_000 || sQ.GetUnits() > 9_000_000_000 {
		return 0
	}
	pNanos := pQ.GetUnits()*1_000_000_000 + int64(pQ.GetNano())
	sNanos := sQ.GetUnits()*1_000_000_000 + int64(sQ.GetNano())
	if pNanos <= 0 || sNanos <= 0 {
		return 0
	}
	qNanos := ((pNanos + sNanos - 1) / sNanos) * sNanos
	return float64(qNanos) / 1e9
}
