// Package dfa — паспорт смарт-контрактов ЦФА (Атомайз / Т-Инвестиции),
// расчёт встроенного НКД («грязной цены»), чистой доходности к погашению (Net YTM
// после комиссии 0.20%) и сканер возможностей для «Цифрового счёта».
package dfa

import (
	"math"
	"strings"
	"time"
)

const (
	TierIG  = "IG"  // ruAAA .. ruA- (ядро портфеля >= 80%)
	TierBBB = "BBB" // ruBBB+ / BBB.ru с повышенным купоном 20%+ (совокупно <= 20%)

	PayoutMonthly = "monthly"
	PayoutBullet  = "bullet"
)

// Spec — верифицированный кредитный и купонный паспорт выпуска ЦФА.
// В T-Invest gRPC API метод BondBy для debt_dfa возвращает NotFound (50002),
// поэтому параметры купона, группы эмитента и рейтинга хранятся в каталоге.
type Spec struct {
	UID              string
	Ticker           string
	Name             string
	IssuerKey        string  // ключ группы эмитента для лимита концентрации <= 25% (объединяет ВИС 2 и ВИС 3 и т.д.)
	Tier             string  // IG | BBB
	Rating           string  // справочный рейтинг эмитента
	NominalRUB       float64 // номинал погашения (обычно 1000 ₽)
	CouponRatePct    float64 // годовая ставка купона в %
	PayoutKind       string  // monthly | bullet
	IssueDate        string  // YYYY-MM-DD (для bullet или новых выпусков без истории отсечек)
	MaturityDate     string  // YYYY-MM-DD
	AnchorCouponDay  int     // ориентировочный день месяца выплаты купона (1..31) для monthly
	MinTargetNetYTM  float64 // минимальная чистая доходность (после 0.20% комиссии) для пассивного Bid
	SnipeTargetYTM   float64 // порог чистой доходности для немедленного выкупа Ask (SNIPE_BUY)
	AllowNewPurchase bool    // false для уже погашаемых в текущем месяце или только додерживаемых бумаг
}

var defaultSpecs = []Spec{
	// --- Уже удерживаемые на счёте 2303902779 выпуски (для точного учёта лимитов эмитента и корзины BBB) ---
	{
		UID:              "a5c36a00-ed94-494f-9b45-250e44c3862d",
		Ticker:           "NDM_VIS-PP-FIXPRCNT-12.26",
		Name:             "ВИС 2",
		IssuerKey:        "VIS",
		Tier:             TierIG,
		Rating:           "A+(RU)",
		NominalRUB:       1000,
		CouponRatePct:    18.50,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2025-12-26",
		MaturityDate:     "2026-12-24",
		AnchorCouponDay:  23,
		MinTargetNetYTM:  17.0,
		SnipeTargetYTM:   19.0,
		AllowNewPurchase: false, // гасится в декабре 2026, уже 61% счёта
	},
	{
		UID:              "1789194e-3b45-47a1-9515-d052f2656bc9",
		Ticker:           "NDM_GLRX-PP-FIXPRCNT-06.27",
		Name:             "Глоракс 3",
		IssuerKey:        "GLRX",
		Tier:             TierBBB,
		Rating:           "BBB+",
		NominalRUB:       1000,
		CouponRatePct:    18.50,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-06-15",
		MaturityDate:     "2027-06-15",
		AnchorCouponDay:  15,
		MinTargetNetYTM:  20.0,
		SnipeTargetYTM:   22.0,
		AllowNewPurchase: false, // девелопер уже занимает ~12.3% счёта, додерживаем без докупки
	},

	// --- Ядро IG (ruAAA .. ruA-, >= 80% счёта, <= 25% на эмитента) ---
	{
		UID:              "a3d724b1-c070-4ebb-ae34-65eeea48feaf",
		Ticker:           "NDM_ZNCP-PP-FIXPRCNT-01.27",
		Name:             "Зарубежнефть",
		IssuerKey:        "ZNCP",
		Tier:             TierIG,
		Rating:           "ruAAA",
		NominalRUB:       1000,
		CouponRatePct:    14.50,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-09-25",
		MaturityDate:     "2027-01-12",
		AnchorCouponDay:  25,
		MinTargetNetYTM:  15.0,
		SnipeTargetYTM:   16.8,
		AllowNewPurchase: true,
	},
	{
		UID:              "fe994505-df8d-48c5-9b9a-c0cfa138da45",
		Ticker:           "NDM_ZNCP-PP-FIXPRCNT-03.27",
		Name:             "Зарубежнефть 2",
		IssuerKey:        "ZNCP",
		Tier:             TierIG,
		Rating:           "ruAAA",
		NominalRUB:       1000,
		CouponRatePct:    14.70,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-09-25",
		MaturityDate:     "2027-03-25",
		AnchorCouponDay:  25,
		MinTargetNetYTM:  15.0,
		SnipeTargetYTM:   16.8,
		AllowNewPurchase: true,
	},
	{
		UID:              "3b75d54d-5098-4c36-9c6e-cc102d7600df",
		Ticker:           "NDM_YNML-PP-FIXPRCNT-03.27-1",
		Name:             "Яндекс Финтех 2",
		IssuerKey:        "YNML",
		Tier:             TierIG,
		Rating:           "AAA/AA+",
		NominalRUB:       1000,
		CouponRatePct:    15.75,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-09-10",
		MaturityDate:     "2027-03-22",
		AnchorCouponDay:  22,
		MinTargetNetYTM:  15.3,
		SnipeTargetYTM:   17.0,
		AllowNewPurchase: true,
	},
	{
		UID:              "3a97deec-9b75-42ec-b801-4a7d024c800a",
		Ticker:           "NDM_YNML-PP-FIXPRCNT-04.27",
		Name:             "Яндекс Финтех",
		IssuerKey:        "YNML",
		Tier:             TierIG,
		Rating:           "AAA/AA+",
		NominalRUB:       1000,
		CouponRatePct:    15.75,
		PayoutKind:       PayoutBullet,
		IssueDate:        "2026-09-30",
		MaturityDate:     "2027-04-02",
		AnchorCouponDay:  30,
		MinTargetNetYTM:  15.3,
		SnipeTargetYTM:   17.0,
		AllowNewPurchase: true,
	},
	{
		UID:              "64cde557-3986-4a36-857f-96988e32c0b7",
		Ticker:           "NDM_ASTR-PP-FIXPRCNT-04.27",
		Name:             "Группа Астра",
		IssuerKey:        "ASTR",
		Tier:             TierIG,
		Rating:           "ruAA",
		NominalRUB:       1000,
		CouponRatePct:    15.00,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-07-16",
		MaturityDate:     "2027-04-19",
		AnchorCouponDay:  3,
		MinTargetNetYTM:  15.2,
		SnipeTargetYTM:   16.8,
		AllowNewPurchase: true,
	},
	{
		UID:              "fb6a254b-c602-44e2-9874-7f66c13f00d7",
		Ticker:           "NDM_VIS-PP-FIXPRCNT-03.27",
		Name:             "ВИС 3",
		IssuerKey:        "VIS", // общий лимит эмитента с ВИС 2: автоматически откроется после погашения ВИС 2 в декабре
		Tier:             TierIG,
		Rating:           "A+(RU)",
		NominalRUB:       1000,
		CouponRatePct:    18.50,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-06-25",
		MaturityDate:     "2027-03-25",
		AnchorCouponDay:  25,
		MinTargetNetYTM:  16.8,
		SnipeTargetYTM:   18.3,
		AllowNewPurchase: true,
	},
	{
		UID:              "8795bf14-9ee4-4878-9092-977bc22abd0a",
		Ticker:           "NDM_MDSN-PP-FIXPRCNT-04.27",
		Name:             "Медскан 4",
		IssuerKey:        "MDSN",
		Tier:             TierIG,
		Rating:           "ruA",
		NominalRUB:       1000,
		CouponRatePct:    17.50,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-10-26",
		MaturityDate:     "2027-04-26",
		AnchorCouponDay:  11,
		MinTargetNetYTM:  16.2,
		SnipeTargetYTM:   17.8,
		AllowNewPurchase: true,
	},
	{
		UID:              "fd6da192-a299-43dc-a6c6-ba99be6079d2",
		Ticker:           "NDM_BNFR-PP-FIXPRCNT-03.27",
		Name:             "Binnopharm group",
		IssuerKey:        "BNFR",
		Tier:             TierIG,
		Rating:           "ruA",
		NominalRUB:       1000,
		CouponRatePct:    17.00,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-06-27",
		MaturityDate:     "2027-03-27",
		AnchorCouponDay:  27,
		MinTargetNetYTM:  16.0,
		SnipeTargetYTM:   17.6,
		AllowNewPurchase: true,
	},
	{
		UID:              "53ce3edd-688f-4770-a537-d8778b563f72",
		Ticker:           "NDM_YUZH-PP-FIXPRCNT-08.27",
		Name:             "ГК ДОБРОФЛОТ",
		IssuerKey:        "YUZH",
		Tier:             TierIG,
		Rating:           "ruA",
		NominalRUB:       1000,
		CouponRatePct:    17.50,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-08-17",
		MaturityDate:     "2027-08-20",
		AnchorCouponDay:  23,
		MinTargetNetYTM:  16.0,
		SnipeTargetYTM:   17.5,
		AllowNewPurchase: true,
	},
	{
		UID:              "8d2453c2-41ff-4f5c-aec2-a0a68c07f92c",
		Ticker:           "NDM_REST-PP-FIXPRCNT-02.27",
		Name:             "restore:",
		IssuerKey:        "REST",
		Tier:             TierIG,
		Rating:           "ruA-",
		NominalRUB:       1000,
		CouponRatePct:    17.00,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-08-17",
		MaturityDate:     "2027-02-17",
		AnchorCouponDay:  17,
		MinTargetNetYTM:  15.8,
		SnipeTargetYTM:   17.4,
		AllowNewPurchase: true,
	},

	// --- Отборная корзина BBB+ с купоном 20%+ (совокупно <= 20% счёта вместе с Глоракс 3) ---
	{
		UID:              "42811250-1c6c-4feb-a42a-a9a4b8b6de8b",
		Ticker:           "NDM_EKNS-PP-FIXPRCNT-05.27",
		Name:             "ЭкоНиваСибирь",
		IssuerKey:        "EKNS",
		Tier:             TierBBB,
		Rating:           "ruBBB+",
		NominalRUB:       1000,
		CouponRatePct:    20.00,
		PayoutKind:       PayoutBullet,
		IssueDate:        "2026-10-05",
		MaturityDate:     "2027-05-15",
		AnchorCouponDay:  15,
		MinTargetNetYTM:  18.8,
		SnipeTargetYTM:   20.3,
		AllowNewPurchase: true,
	},
	{
		UID:              "fb5238da-4eb6-4fb4-98d9-4c1a52b3aa78",
		Ticker:           "NDM_TLVN-PP-FIXPRCNT-08.27",
		Name:             "COLDY 2",
		IssuerKey:        "TLVN",
		Tier:             TierBBB,
		Rating:           "BBB.ru",
		NominalRUB:       1000,
		CouponRatePct:    24.00,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-12-01",
		MaturityDate:     "2027-08-31",
		AnchorCouponDay:  1,
		MinTargetNetYTM:  20.5,
		SnipeTargetYTM:   22.2,
		AllowNewPurchase: true,
	},
	{
		UID:              "13d15c17-c498-45fb-97a7-66b7a6345fc8",
		Ticker:           "NDM_MKSM-PP-FIXPRCNT-10.27-1",
		Name:             "Застрахованная задолженность Конфеста",
		IssuerKey:        "MKSM",
		Tier:             TierBBB,
		Rating:           "BBB+ (застрах.)",
		NominalRUB:       1000,
		CouponRatePct:    21.00,
		PayoutKind:       PayoutMonthly,
		IssueDate:        "2026-10-25",
		MaturityDate:     "2027-10-25",
		AnchorCouponDay:  25,
		MinTargetNetYTM:  19.2,
		SnipeTargetYTM:   20.8,
		AllowNewPurchase: true,
	},
}

var catalogByUID map[string]Spec

func init() {
	catalogByUID = make(map[string]Spec, len(defaultSpecs))
	for _, sp := range defaultSpecs {
		catalogByUID[strings.ToLower(strings.TrimSpace(sp.UID))] = sp
	}
}

// Lookup возвращает паспорт ЦФА по UID.
func Lookup(uid string) (Spec, bool) {
	sp, ok := catalogByUID[strings.ToLower(strings.TrimSpace(uid))]
	return sp, ok
}

// AllSpecs возвращает копию встроенного каталога паспортов ЦФА.
func AllSpecs() []Spec {
	out := make([]Spec, len(defaultSpecs))
	copy(out, defaultSpecs)
	return out
}

// DefaultTradableUIDs возвращает список UID всех допущенных к новым покупкам выпусков каталога.
func DefaultTradableUIDs() []string {
	var out []string
	for _, sp := range defaultSpecs {
		if sp.AllowNewPurchase {
			out = append(out, sp.UID)
		}
	}
	return out
}

// IssuerKeyFor возвращает ключ группы эмитента по UID (или тикеру вида NDM_<ISSUER>-... для неизвестных ЦФА).
func IssuerKeyFor(uid, ticker string) string {
	if sp, ok := Lookup(uid); ok && sp.IssuerKey != "" {
		return sp.IssuerKey
	}
	t := strings.ToUpper(strings.TrimSpace(ticker))
	if strings.HasPrefix(t, "NDM_") {
		rest := t[4:]
		if idx := strings.IndexByte(rest, '-'); idx > 0 {
			return rest[:idx]
		}
	}
	if uid != "" {
		return strings.ToLower(strings.TrimSpace(uid))
	}
	return t
}

// TierFor возвращает кредитную корзину ("IG" или "BBB"). Неизвестные ЦФА консервативно относятся к "BBB".
func TierFor(uid string) string {
	if sp, ok := Lookup(uid); ok && sp.Tier != "" {
		return sp.Tier
	}
	return TierBBB
}

// Valuation — расчёт справедливой грязной цены и доходности смарт-контракта на момент now.
type Valuation struct {
	DaysAccrued           int     `json:"days_accrued"`
	DaysToMaturity        int     `json:"days_to_maturity"`
	AccruedCouponRUB      float64 `json:"accrued_coupon_rub"`
	FairDirtyPriceRUB     float64 `json:"fair_dirty_price_rub"`
	FutureInterestRUB     float64 `json:"future_interest_rub"`
	TotalRemainingCashRUB float64 `json:"total_remaining_cash_rub"`
}

// EvaluateAccrual вычисляет накопленный доход, справедливую грязную цену (Nominal + Accrued)
// и полный оставшийся денежный поток до погашения. Если observedResetDate не нулевая (обнаружена
// купонная отсечка на дневных свечах), используется фактическая дата отсечки.
func EvaluateAccrual(sp Spec, now time.Time, observedResetDate time.Time) (Valuation, bool) {
	nom := sp.NominalRUB
	if nom <= 0 {
		nom = 1000
	}
	mat, err := time.Parse("2006-01-02", sp.MaturityDate)
	if err != nil {
		return Valuation{}, false
	}
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	daysToMat := int(math.Round(mat.Sub(today).Hours() / 24.0))
	if daysToMat <= 0 {
		return Valuation{}, false
	}

	var daysAccrued int
	if sp.PayoutKind == PayoutBullet {
		if iss, ierr := time.Parse("2006-01-02", sp.IssueDate); ierr == nil && today.After(iss) {
			daysAccrued = int(math.Round(today.Sub(iss).Hours() / 24.0))
		}
	} else {
		if !observedResetDate.IsZero() {
			rst := time.Date(observedResetDate.UTC().Year(), observedResetDate.UTC().Month(), observedResetDate.UTC().Day(), 0, 0, 0, 0, time.UTC)
			if !today.Before(rst) {
				d := int(math.Round(today.Sub(rst).Hours() / 24.0))
				if d <= 36 {
					daysAccrued = d
				}
			}
		}
		if daysAccrued == 0 && sp.AnchorCouponDay >= 1 && sp.AnchorCouponDay <= 31 {
			anchor := clampAnchorDate(today.Year(), today.Month(), sp.AnchorCouponDay)
			if anchor.After(today) {
				prevMonth := today.AddDate(0, -1, 0)
				anchor = clampAnchorDate(prevMonth.Year(), prevMonth.Month(), sp.AnchorCouponDay)
			}
			if iss, ierr := time.Parse("2006-01-02", sp.IssueDate); ierr == nil && anchor.Before(iss) {
				anchor = iss
			}
			if !today.Before(anchor) {
				daysAccrued = int(math.Round(today.Sub(anchor).Hours() / 24.0))
			}
		}
		if daysAccrued > 35 {
			daysAccrued = 35
		}
	}

	r := sp.CouponRatePct / 100.0
	accrued := nom * r * float64(daysAccrued) / 365.0
	fairDirty := nom + accrued
	futureInt := nom * r * float64(daysToMat) / 365.0
	totalCash := fairDirty + futureInt

	return Valuation{
		DaysAccrued:           daysAccrued,
		DaysToMaturity:        daysToMat,
		AccruedCouponRUB:      round2(accrued),
		FairDirtyPriceRUB:     round2(fairDirty),
		FutureInterestRUB:     round2(futureInt),
		TotalRemainingCashRUB: round2(totalCash),
	}, true
}

// NetYTMPct считает чистую годовую доходность к погашению (простую и эффективную с ежемесячным
// реинвестированием купонов) при покупке по грязной цене dirtyPrice с комиссией feeBps.
func NetYTMPct(sp Spec, val Valuation, dirtyPrice float64, feeBps float64) (simplePct float64, effectivePct float64) {
	if dirtyPrice <= 0 || val.DaysToMaturity <= 0 {
		return 0, 0
	}
	feeRate := math.Max(0, feeBps) / 10_000.0
	cost := dirtyPrice * (1.0 + feeRate)
	if cost <= 0 {
		return 0, 0
	}
	netProfit := val.TotalRemainingCashRUB - cost
	simple := (netProfit / cost) * (365.0 / float64(val.DaysToMaturity)) * 100.0
	eff := simple
	if sp.PayoutKind == PayoutMonthly && simple > -50 && simple < 200 {
		rMonthly := (simple / 100.0) / 12.0
		eff = (math.Pow(1.0+rMonthly, 12.0) - 1.0) * 100.0
	}
	return round2(simple), round2(eff)
}

// MaxBuyPriceForNetYTM возвращает максимальную грязную цену покупки (с округлением вниз до step),
// при которой простая чистая доходность к погашению (после комиссии feeBps) >= targetSimpleNetYTMPct.
func MaxBuyPriceForNetYTM(val Valuation, targetSimpleNetYTMPct float64, feeBps float64, step float64) float64 {
	if val.DaysToMaturity <= 0 || val.TotalRemainingCashRUB <= 0 {
		return 0
	}
	feeRate := math.Max(0, feeBps) / 10_000.0
	denom := (1.0 + feeRate) * (1.0 + (targetSimpleNetYTMPct/100.0)*(float64(val.DaysToMaturity)/365.0))
	if denom <= 0 {
		return 0
	}
	raw := val.TotalRemainingCashRUB / denom
	if step > 0 {
		return math.Floor((raw+1e-9)/step) * step
	}
	return round2(raw)
}

func clampAnchorDate(year int, month time.Month, day int) time.Time {
	lastDay := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > lastDay {
		day = lastDay
	}
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

func round2(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}
