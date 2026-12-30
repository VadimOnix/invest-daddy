// Package dividend реализует теневой журнал дивидендных событий MOEX,
// строгий zero-lookahead оценщик сигналов и параллельный бумажный симулятор
// портфелей (P5 Post, C4 Post, C4 Pre, SBFR/LQDT/TMON@) без отправки боевых заявок.
package dividend

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// EventStatus описывает жизненный цикл дивидендной рекомендации.
type EventStatus string

const (
	StatusRecommended EventStatus = "recommended"
	StatusApproved    EventStatus = "approved"
	StatusModified    EventStatus = "modified"
	StatusCancelled   EventStatus = "cancelled"
	StatusExpired     EventStatus = "expired"
)

// EventRevision фиксирует историю версий одного дивидендного события.
type EventRevision struct {
	Version     int         `json:"version"`
	Timestamp   string      `json:"timestamp"`
	Status      EventStatus `json:"status"`
	DividendRUB float64     `json:"dividend_rub"`
	RecordDate  string      `json:"record_date"`
	LastBuyDate string      `json:"last_buy_date"`
	Source      string      `json:"source"`
	SourceURL   string      `json:"source_url,omitempty"`
	Notes       string      `json:"notes,omitempty"`
}

// Event — версионированное дивидендное событие в теневом журнале.
type Event struct {
	ID                string          `json:"id"`
	Version           int             `json:"version"`
	FirstSeenAt       string          `json:"first_seen_at"`
	UpdatedAt         string          `json:"updated_at"`
	AnnouncementDate  string          `json:"announcement_date"` // YYYY-MM-DD (МСК)
	Source            string          `json:"source"`
	SourceURL         string          `json:"source_url,omitempty"`
	Ticker            string          `json:"ticker"`
	Issuer            string          `json:"issuer"`
	UID               string          `json:"uid,omitempty"`
	DividendRUB       float64         `json:"dividend_rub"`
	RecordDate        string          `json:"record_date"`       // YYYY-MM-DD
	LastBuyDate       string          `json:"last_buy_date"`     // YYYY-MM-DD (официальная или расчётная T+1)
	LastBuyOfficial   bool            `json:"last_buy_official"` // true, если подтверждена биржей/документом
	PreExitDate       string          `json:"pre_exit_date"`     // cum - 2 торг. дня (для C4 Pre)
	ExDate            string          `json:"ex_date"`           // первый торг. день без дивиденда (для C4 Post / P5 Post)
	Status            EventStatus     `json:"status"`
	CancelDate        string          `json:"cancel_date,omitempty"` // YYYY-MM-DD решения ГОСА об отмене
	BrokerVerified    bool            `json:"broker_verified"`
	BrokerDividendRUB float64         `json:"broker_dividend_rub,omitempty"`
	BrokerRecordDate  string          `json:"broker_record_date,omitempty"`
	BrokerMismatch    string          `json:"broker_mismatch,omitempty"`
	Notes             string          `json:"notes,omitempty"`
	Revisions         []EventRevision `json:"revisions,omitempty"`
}

// RejectedSignal сохраняет отклонённые входы для исключения смещения отбора.
type RejectedSignal struct {
	Timestamp string `json:"timestamp"`
	Date      string `json:"date"`
	EventID   string `json:"event_id"`
	Ticker    string `json:"ticker"`
	Rule      string `json:"rule"`
	Reason    string `json:"reason"`
}

// sameIssuerPrefs сопоставляет привилегированные тикеры каноническому эмитенту,
// чтобы исключить двойной риск на одного эмитента (ao + ap).
var sameIssuerPrefs = map[string]string{
	"SBERP": "SBER",
	"TATNP": "TATN",
	"SNGSP": "SNGS",
	"TRNFP": "TRNF",
	"LSNGP": "LSNG",
	"BANEP": "BANE",
	"RTKMP": "RTKM",
	"MTLRP": "MTLR",
	"KZOSP": "KZOS",
	"NKNCP": "NKNC",
	"KAZTP": "KAZT",
	"LNZLP": "LNZL",
	"MGTSP": "MGTS",
	"PMSBP": "PMSB",
	"CNTLP": "CNTL",
	"KROTP": "KROT",
	"ROSTP": "ROST",
	"TGKBP": "TGKB",
	"KAZP":  "KAZ",
}

// CanonicalIssuer возвращает канонический ключ эмитента (объединяя обычку и префы).
func CanonicalIssuer(ticker string) string {
	t := strings.ToUpper(strings.TrimSpace(ticker))
	if canon, ok := sameIssuerPrefs[t]; ok {
		return canon
	}
	return t
}

// moexFixedHolidays — стандартные фиксированные нерабочие праздники РФ (MM-DD).
var moexFixedHolidays = map[string]bool{
	"01-01": true, "01-02": true, "01-03": true, "01-04": true,
	"01-05": true, "01-06": true, "01-07": true, "01-08": true,
	"02-23": true, "03-08": true, "05-01": true, "05-09": true,
	"06-12": true, "11-04": true,
}

// IsMOEXTradingDay проверяет, является ли дата базовым торговым днём MOEX
// (будний день, не попадающий в базовые праздничные даты РФ; опциональные
// списки переносов extraHolidays / workingWeekends имеют приоритет).
func IsMOEXTradingDay(d time.Time, extraHolidays, workingWeekends map[string]bool) bool {
	ds := d.Format(time.DateOnly)
	if workingWeekends != nil && workingWeekends[ds] {
		return true
	}
	if extraHolidays != nil && extraHolidays[ds] {
		return false
	}
	if wd := d.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return false
	}
	return !moexFixedHolidays[d.Format("01-02")]
}

// ShiftTradingDays сдвигает дату на delta торговых дней MOEX (>0 вперёд, <0 назад).
func ShiftTradingDays(d time.Time, delta int, extraHolidays, workingWeekends map[string]bool) time.Time {
	cur := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	if delta == 0 {
		return cur
	}
	step := 1
	rem := delta
	if delta < 0 {
		step = -1
		rem = -delta
	}
	for rem > 0 {
		cur = cur.AddDate(0, 0, step)
		if IsMOEXTradingDay(cur, extraHolidays, workingWeekends) {
			rem--
		}
	}
	return cur
}

// CalculateT1Dates рассчитывает last_buy_date (cum), pre_exit_date (cum-2) и
// ex_date (cum+1) по дате закрытия реестра в режиме расчётов MOEX T+1.
// Если передана официальная lastBuyOverride, она используется вместо расчётной.
func CalculateT1Dates(recordDate, lastBuyOverride string, extraHolidays, workingWeekends map[string]bool) (lastBuy, preExit, exDate string, err error) {
	rec, err := time.Parse(time.DateOnly, strings.TrimSpace(recordDate))
	if err != nil {
		return "", "", "", fmt.Errorf("invalid record_date %q: %w", recordDate, err)
	}
	var cum time.Time
	if strings.TrimSpace(lastBuyOverride) != "" {
		cum, err = time.Parse(time.DateOnly, strings.TrimSpace(lastBuyOverride))
		if err != nil {
			return "", "", "", fmt.Errorf("invalid last_buy_date %q: %w", lastBuyOverride, err)
		}
		if cum.After(rec) {
			return "", "", "", fmt.Errorf("last_buy_date %s cannot be after record_date %s", lastBuyOverride, recordDate)
		}
	} else {
		// Находим последнюю торговую сессию <= record_date, затем отступаем на 1 торговый день (T+1).
		recSession := rec
		for !IsMOEXTradingDay(recSession, extraHolidays, workingWeekends) {
			recSession = recSession.AddDate(0, 0, -1)
		}
		cum = ShiftTradingDays(recSession, -1, extraHolidays, workingWeekends)
	}
	pre := ShiftTradingDays(cum, -2, extraHolidays, workingWeekends)
	ex := ShiftTradingDays(cum, 1, extraHolidays, workingWeekends)
	return cum.Format(time.DateOnly), pre.Format(time.DateOnly), ex.Format(time.DateOnly), nil
}

type journalFile struct {
	Version         int              `json:"version"`
	UpdatedAt       string           `json:"updated_at"`
	Events          map[string]Event `json:"events"`
	RejectedSignals []RejectedSignal `json:"rejected_signals,omitempty"`
}

// JournalStore — потокобезопасное персистентное хранилище теневого журнала событий.
type JournalStore struct {
	mu       sync.RWMutex
	path     string
	events   map[string]Event
	rejected []RejectedSignal
}

// OpenJournal открывает существующий или создаёт новый теневой журнал на диске.
func OpenJournal(path string) (*JournalStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("dividend: journal path is required")
	}
	s := &JournalStore{
		path:   path,
		events: map[string]Event{},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("dividend: read journal %s: %w", path, err)
	}
	var jf journalFile
	if err := json.Unmarshal(raw, &jf); err != nil {
		return nil, fmt.Errorf("dividend: decode journal %s: %w", path, err)
	}
	if jf.Events != nil {
		s.events = jf.Events
	}
	s.rejected = jf.RejectedSignals
	return s, nil
}

// UpsertInput описывает входные данные для записи/обновления дивидендного события.
type UpsertInput struct {
	Ticker            string
	UID               string
	DividendRUB       float64
	AnnouncementDate  string
	RecordDate        string
	LastBuyDate       string // опционально; при пустом значении считается по T+1
	Status            EventStatus
	CancelDate        string
	Source            string
	SourceURL         string
	Notes             string
	BrokerVerified    bool
	BrokerDividendRUB float64
	BrokerRecordDate  string
}

// EventID формирует детерминированный идентификатор события (TICKER:RECORD_DATE).
func EventID(ticker, recordDate string) string {
	return strings.ToUpper(strings.TrimSpace(ticker)) + ":" + strings.TrimSpace(recordDate)
}

// Upsert добавляет новое событие или создаёт новую версию существующего с сохранением
// истории изменений (перенос, правка дивиденда, утверждение, отмена ГОСА).
func (s *JournalStore) Upsert(in UpsertInput, now time.Time) (Event, error) {
	ticker := strings.ToUpper(strings.TrimSpace(in.Ticker))
	if ticker == "" {
		return Event{}, errors.New("dividend: ticker is required")
	}
	if in.Status == "" {
		in.Status = StatusRecommended
	}
	switch in.Status {
	case StatusRecommended, StatusApproved, StatusModified, StatusCancelled, StatusExpired:
	default:
		return Event{}, fmt.Errorf("dividend: unsupported status %q", in.Status)
	}
	if in.Status != StatusCancelled && !(in.DividendRUB > 0) {
		return Event{}, fmt.Errorf("dividend: dividend_rub must be > 0, got %v", in.DividendRUB)
	}
	annDate := strings.TrimSpace(in.AnnouncementDate)
	if annDate == "" {
		annDate = now.UTC().Format(time.DateOnly)
	}
	if _, err := time.Parse(time.DateOnly, annDate); err != nil {
		return Event{}, fmt.Errorf("dividend: invalid announcement_date %q: %w", annDate, err)
	}
	recDate := strings.TrimSpace(in.RecordDate)
	lastBuy, preExit, exDate, err := CalculateT1Dates(recDate, in.LastBuyDate, nil, nil)
	if err != nil {
		return Event{}, err
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "manual"
	}

	var brokerMismatch string
	if in.BrokerVerified {
		if in.BrokerRecordDate != "" && in.BrokerRecordDate != recDate {
			brokerMismatch = fmt.Sprintf("record_date mismatch: journal=%s broker=%s", recDate, in.BrokerRecordDate)
		} else if in.BrokerDividendRUB > 0 && in.DividendRUB > 0 {
			diff := in.BrokerDividendRUB - in.DividendRUB
			if diff < 0 {
				diff = -diff
			}
			if diff/in.DividendRUB > 0.01 {
				brokerMismatch = fmt.Sprintf("dividend_rub mismatch: journal=%.4f broker=%.4f", in.DividendRUB, in.BrokerDividendRUB)
			}
		}
	}

	ts := now.UTC().Format(time.RFC3339)
	id := EventID(ticker, recDate)

	s.mu.Lock()
	defer s.mu.Unlock()

	ev, exists := s.events[id]
	if !exists {
		ev = Event{
			ID:               id,
			Version:          1,
			FirstSeenAt:      ts,
			AnnouncementDate: annDate,
			Ticker:           ticker,
			Issuer:           CanonicalIssuer(ticker),
		}
	} else {
		ev.Version++
		if in.AnnouncementDate != "" {
			ev.AnnouncementDate = annDate
		}
	}
	ev.UpdatedAt = ts
	if strings.TrimSpace(in.UID) != "" {
		ev.UID = strings.TrimSpace(in.UID)
	}
	if in.DividendRUB > 0 {
		ev.DividendRUB = in.DividendRUB
	}
	ev.RecordDate = recDate
	ev.LastBuyDate = lastBuy
	ev.LastBuyOfficial = strings.TrimSpace(in.LastBuyDate) != ""
	ev.PreExitDate = preExit
	ev.ExDate = exDate
	ev.Status = in.Status
	if in.Status == StatusCancelled {
		if strings.TrimSpace(in.CancelDate) != "" {
			ev.CancelDate = strings.TrimSpace(in.CancelDate)
		} else if ev.CancelDate == "" {
			ev.CancelDate = now.UTC().Format(time.DateOnly)
		}
	}
	ev.Source = source
	if strings.TrimSpace(in.SourceURL) != "" {
		ev.SourceURL = strings.TrimSpace(in.SourceURL)
	}
	if strings.TrimSpace(in.Notes) != "" {
		ev.Notes = strings.TrimSpace(in.Notes)
	}
	if in.BrokerVerified {
		ev.BrokerVerified = true
		ev.BrokerDividendRUB = in.BrokerDividendRUB
		ev.BrokerRecordDate = in.BrokerRecordDate
		ev.BrokerMismatch = brokerMismatch
	}
	ev.Revisions = append(ev.Revisions, EventRevision{
		Version:     ev.Version,
		Timestamp:   ts,
		Status:      ev.Status,
		DividendRUB: ev.DividendRUB,
		RecordDate:  ev.RecordDate,
		LastBuyDate: ev.LastBuyDate,
		Source:      ev.Source,
		SourceURL:   ev.SourceURL,
		Notes:       ev.Notes,
	})

	s.events[id] = ev
	if err := s.saveLocked(ts); err != nil {
		return Event{}, err
	}
	return ev, nil
}

// RecordRejection добавляет запись об отклонённом сигнале для контроля смещения отбора.
func (s *JournalStore) RecordRejection(rej RejectedSignal, now time.Time) error {
	if rej.Timestamp == "" {
		rej.Timestamp = now.UTC().Format(time.RFC3339)
	}
	if rej.Date == "" {
		rej.Date = now.UTC().Format(time.DateOnly)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Дедупликация одинаковых отказов в тот же день по тому же событию и правилу.
	for _, existing := range s.rejected {
		if existing.Date == rej.Date && existing.EventID == rej.EventID && existing.Rule == rej.Rule && existing.Reason == rej.Reason {
			return nil
		}
	}
	s.rejected = append(s.rejected, rej)
	if len(s.rejected) > 2000 {
		s.rejected = s.rejected[len(s.rejected)-2000:]
	}
	return s.saveLocked(now.UTC().Format(time.RFC3339))
}

// Get возвращает событие по его детерминированному ID (TICKER:RECORD_DATE).
func (s *JournalStore) Get(id string) (Event, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ev, ok := s.events[id]
	return ev, ok
}

// List возвращает отсортированную копию всех событий журнала.
func (s *JournalStore) List() []Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Event, 0, len(s.events))
	for _, ev := range s.events {
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RecordDate != out[j].RecordDate {
			return out[i].RecordDate < out[j].RecordDate
		}
		return out[i].Ticker < out[j].Ticker
	})
	return out
}

// Rejections возвращает копию последних отклонённых сигналов.
func (s *JournalStore) Rejections(limit int) []RejectedSignal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > len(s.rejected) {
		limit = len(s.rejected)
	}
	start := len(s.rejected) - limit
	out := make([]RejectedSignal, limit)
	copy(out, s.rejected[start:])
	return out
}

func (s *JournalStore) saveLocked(ts string) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(journalFile{
		Version:         1,
		UpdatedAt:       ts,
		Events:          s.events,
		RejectedSignals: s.rejected,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
