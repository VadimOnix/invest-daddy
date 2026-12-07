package signals

import (
	"testing"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

func mskDate(year int, month time.Month, day, hour, min int) time.Time {
	return time.Date(year, month, day, hour, min, 0, 0, MoscowLocation())
}

func TestEvaluateSessionPhasesMSK(t *testing.T) {
	// 2026-12-07 — понедельник, 2026-12-05 — суббота.
	// MOEX-2026: утро 07:00-09:00 (аукцион 06:50-07:00), основная 09:00-18:55 (аукцион закрытия 18:55-19:00), вечер 19:00-23:50.
	entryStart, entryEnd, eodStart := 10*60, 18*60, 18*60+35

	cases := []struct {
		name      string
		at        time.Time
		wantPhase string
		wantOpen  bool
		wantEntry bool
		wantEOD   bool
		wantMainM int
		wantEveM  int
	}{
		{"night_closed", mskDate(2026, 12, 7, 3, 15), PhaseClosed, false, false, false, 0, 0},
		{"opening_auction", mskDate(2026, 12, 7, 6, 55), PhaseOpeningAuction, true, false, false, 720, 1015},
		{"morning_session", mskDate(2026, 12, 7, 7, 30), PhaseMorning, true, false, false, 685, 980},
		{"main_pre_entry", mskDate(2026, 12, 7, 9, 30), PhaseMain, true, false, false, 565, 860},
		{"main_entry_open", mskDate(2026, 12, 7, 12, 30), PhaseMain, true, true, false, 385, 680},
		{"main_post_entry", mskDate(2026, 12, 7, 18, 15), PhaseMain, true, false, false, 40, 335},
		{"main_eod_flatten", mskDate(2026, 12, 7, 18, 40), PhaseMain, true, false, true, 15, 310},
		{"closing_auction", mskDate(2026, 12, 7, 18, 57), PhaseClosingAuction, true, false, true, 0, 293},
		{"evening_session", mskDate(2026, 12, 7, 20, 0), PhaseEvening, true, false, true, 0, 230},
		{"late_closed", mskDate(2026, 12, 7, 23, 55), PhaseClosed, false, false, false, 0, 0},
		{"weekend_closed", mskDate(2026, 12, 5, 13, 0), PhaseClosedWeekend, false, false, false, 0, 0},
	}

	for _, tc := range cases {
		s := EvaluateSession(tc.at, entryStart, entryEnd, eodStart)
		if s.SessionPhase != tc.wantPhase || s.MarketOpen != tc.wantOpen || s.EntryWindowOpen != tc.wantEntry || s.EODFlattenWindow != tc.wantEOD {
			t.Errorf("%s: got phase=%q open=%v entry=%v eod=%v; want phase=%q open=%v entry=%v eod=%v",
				tc.name, s.SessionPhase, s.MarketOpen, s.EntryWindowOpen, s.EODFlattenWindow,
				tc.wantPhase, tc.wantOpen, tc.wantEntry, tc.wantEOD)
		}
		if s.MinutesToMainClose != tc.wantMainM || s.MinutesToEveningClose != tc.wantEveM {
			t.Errorf("%s: mins main=%d eve=%d, want main=%d eve=%d",
				tc.name, s.MinutesToMainClose, s.MinutesToEveningClose, tc.wantMainM, tc.wantEveM)
		}
	}
}

func TestReconcileSessionWithBrokerHolidayAndDealerMode(t *testing.T) {
	// Будний день 12:30 МСК (по часам была бы основная сессия), но на бирже праздник
	// или включён только внебиржевой DEALER_NORMAL_TRADING брокера.
	base := EvaluateSession(mskDate(2026, 12, 7, 12, 30), 10*60+10, 18*60+10, 18*60+25)
	if !base.MarketOpen || !base.EntryWindowOpen {
		t.Fatalf("precondition: %+v", base)
	}

	holidayStatuses := []InstrumentStatus{
		{
			UID:              "uid-sber",
			Ticker:           "SBER",
			TradingStatus:    investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NOT_AVAILABLE_FOR_TRADING.String(),
			rawStatus:        investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_NOT_AVAILABLE_FOR_TRADING,
			APITradeAvail:    true,
			LimitOrderAvail:  false,
		},
		{
			UID:              "uid-t",
			Ticker:           "T",
			TradingStatus:    investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_DEALER_NORMAL_TRADING.String(),
			rawStatus:        investapi.SecurityTradingStatus_SECURITY_TRADING_STATUS_DEALER_NORMAL_TRADING,
			APITradeAvail:    true,
			LimitOrderAvail:  true,
		},
	}

	rec := ReconcileSessionWithBroker(base, holidayStatuses)
	if rec.MarketOpen || rec.EntryWindowOpen || rec.SessionPhase != PhaseClosedHoliday {
		t.Fatalf("expected holiday/dealer-only session to close market, got %+v", rec)
	}
}
