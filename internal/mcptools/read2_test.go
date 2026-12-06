package mcptools

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGetPositions(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money:      []*investapi.MoneyValue{money("rub", 12345.5)},
				Securities: []*investapi.PositionsSecurities{{InstrumentUid: "uid-sber", Balance: 300, Blocked: 10}},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPositions(context.Background(), nil, GetPositionsIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Money["rub"] != 12345.5 {
		t.Errorf("money: %+v", out.Money)
	}
	if len(out.Securities) != 1 || out.Securities[0].Ticker != "SBER" || out.Securities[0].Balance != 300 || out.Securities[0].Blocked != 10 {
		t.Errorf("securities: %+v", out.Securities)
	}
	if f.Auth() != "Bearer ro" {
		t.Errorf("auth: %q", f.Auth())
	}
}

func TestGetLastPrices(t *testing.T) {
	f := &tinvesttest.Fake{
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			if len(r.GetInstrumentId()) != 1 || r.GetInstrumentId()[0] != "uid-sber" {
				t.Errorf("req ids: %v", r.GetInstrumentId())
			}
			return &investapi.GetLastPricesResponse{LastPrices: []*investapi.LastPrice{{
				InstrumentUid: "uid-sber", Price: tinvest.FloatToQuotation(255.5),
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetLastPrices(context.Background(), nil, GetLastPricesIn{InstrumentIDs: []string{"uid-sber"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Prices) != 1 || out.Prices[0].Price != 255.5 || out.Prices[0].Ticker != "SBER" {
		t.Errorf("prices: %+v", out.Prices)
	}
	if out.Prices[0].Type != "share" {
		t.Errorf("type: %+v", out.Prices[0])
	}
}

// Облигации в MarketData.GetLastPrices возвращаются в процентах номинала, а
// не в рублях: Type должен явно сигнализировать об этом потребителю (иначе
// LLM может по ошибке подставить цену в post_limit_order как рублёвую).
func TestGetLastPricesBondType(t *testing.T) {
	f := &tinvesttest.Fake{
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			return &investapi.GetLastPricesResponse{LastPrices: []*investapi.LastPrice{{
				InstrumentUid: "uid-ofz", Price: tinvest.FloatToQuotation(101.2),
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetLastPrices(context.Background(), nil, GetLastPricesIn{InstrumentIDs: []string{"uid-ofz"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Prices) != 1 || out.Prices[0].Type != "bond" {
		t.Errorf("prices: %+v", out.Prices)
	}
}

func TestGetOperationsPagination(t *testing.T) {
	f := &tinvesttest.Fake{
		GetOpsByCursorFunc: func(_ context.Context, r *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			if r.GetAccountId() != "acc-1" || r.GetCursor() != "cur-0" {
				t.Errorf("req: %s %s", r.GetAccountId(), r.GetCursor())
			}
			if r.GetFrom().AsTime().Year() != 2026 {
				t.Errorf("from: %v", r.GetFrom().AsTime())
			}
			if r.GetLimit() != 100 {
				t.Errorf("default limit: %d", r.GetLimit())
			}
			return &investapi.GetOperationsByCursorResponse{
				HasNext:    true,
				NextCursor: "cur-1",
				Items: []*investapi.OperationItem{{
					Cursor: "c1", Type: investapi.OperationType_OPERATION_TYPE_BUY,
					Payment: money("rub", -5000), Date: timestamppb.New(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)),
				}},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetOperations(context.Background(), nil, GetOperationsIn{
		AccountID: "acc-1", From: "2026-08-01", To: "2026-08-06", Cursor: "cur-0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.HasNext || out.NextCursor != "cur-1" || len(out.Operations) != 1 {
		t.Errorf("out: %+v", out)
	}
	if out.Operations[0].PaymentRUB != -5000 || out.Operations[0].Type == "" {
		t.Errorf("operation: %+v", out.Operations[0])
	}
}

func TestGetOperationsBadDates(t *testing.T) {
	h := testDeps(t, &tinvesttest.Fake{})
	if _, _, err := h.GetOperations(context.Background(), nil, GetOperationsIn{AccountID: "a", From: "not-a-date", To: "2026-08-06"}); err == nil {
		t.Error("want error for bad from")
	}
	if _, _, err := h.GetOperations(context.Background(), nil, GetOperationsIn{AccountID: "a", From: "2026-08-01", To: "nope"}); err == nil {
		t.Error("want error for bad to")
	}
}

// Дата без времени в `to` — конец периода включительно: без сдвига последний
// день диапазона отрезался бы (0:00 того же дня трактовалось бы как конец
// периода, а не его начало).
func TestGetOperationsToDateOnlyBoundary(t *testing.T) {
	want := time.Date(2026, 8, 7, 0, 0, 0, 0, time.UTC)
	f := &tinvesttest.Fake{
		GetOpsByCursorFunc: func(_ context.Context, r *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			if !r.GetTo().AsTime().Equal(want) {
				t.Errorf("to: got %v, want %v (date-only `to` must include the whole day)", r.GetTo().AsTime(), want)
			}
			return &investapi.GetOperationsByCursorResponse{}, nil
		},
	}
	h := testDeps(t, f)
	_, _, err := h.GetOperations(context.Background(), nil, GetOperationsIn{
		AccountID: "acc-1", From: "2026-08-01", To: "2026-08-06",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGetOperationsToRFC3339NotShifted(t *testing.T) {
	want := time.Date(2026, 8, 6, 15, 30, 0, 0, time.UTC)
	f := &tinvesttest.Fake{
		GetOpsByCursorFunc: func(_ context.Context, r *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			if !r.GetTo().AsTime().Equal(want) {
				t.Errorf("to: got %v, want %v (explicit RFC3339 must pass through unshifted)", r.GetTo().AsTime(), want)
			}
			return &investapi.GetOperationsByCursorResponse{}, nil
		},
	}
	h := testDeps(t, f)
	_, _, err := h.GetOperations(context.Background(), nil, GetOperationsIn{
		AccountID: "acc-1", From: "2026-08-01", To: want.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGetOperationsLimitClamp(t *testing.T) {
	f := &tinvesttest.Fake{
		GetOpsByCursorFunc: func(_ context.Context, r *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			if r.GetLimit() != 1000 {
				t.Errorf("clamped limit: %d", r.GetLimit())
			}
			return &investapi.GetOperationsByCursorResponse{}, nil
		},
	}
	h := testDeps(t, f)
	_, _, err := h.GetOperations(context.Background(), nil, GetOperationsIn{
		AccountID: "acc-1", From: "2026-08-01", To: "2026-08-06", Limit: 5000,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGetBondDetails(t *testing.T) {
	mat := time.Date(2041, 5, 15, 0, 0, 0, 0, time.UTC)
	offer := time.Date(2031, 5, 15, 0, 0, 0, 0, time.UTC)
	f := &tinvesttest.Fake{
		BondByFunc: func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
			if r.GetIdType() != investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID || r.GetId() != "uid-ofz" {
				t.Errorf("req: %v %s", r.GetIdType(), r.GetId())
			}
			return &investapi.BondResponse{Instrument: &investapi.Bond{
				Uid: "uid-ofz", Ticker: "SU26238", Name: "ОФЗ 26238",
				Nominal: money("rub", 1000), AciValue: money("rub", 12.3),
				MaturityDate: timestamppb.New(mat), CallDate: timestamppb.New(offer),
				CouponQuantityPerYear: 2,
				AmortizationFlag:      false, FloatingCouponFlag: false,
			}}, nil
		},
		GetBondCouponsFunc: func(_ context.Context, r *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error) {
			if r.GetInstrumentId() != "uid-ofz" {
				t.Errorf("coupons req: %s", r.GetInstrumentId())
			}
			return &investapi.GetBondCouponsResponse{Events: []*investapi.Coupon{{
				CouponNumber: 31, CouponDate: timestamppb.New(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)),
				PayOneBond: money("rub", 35.4),
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetBondDetails(context.Background(), nil, GetBondDetailsIn{InstrumentID: "uid-ofz"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Ticker != "SU26238" || out.NominalRUB != 1000 || out.AciRUB != 12.3 || out.MaturityDate != "2041-05-15" || out.OfferDate != "2031-05-15" {
		t.Errorf("passport: %+v", out)
	}
	if out.CouponsPerYear != 2 || out.Amortization || out.FloatingCoupon {
		t.Errorf("flags: %+v", out)
	}
	if len(out.Coupons) != 1 || out.Coupons[0].PayOneBondRUB != 35.4 || out.Coupons[0].Date != "2026-11-18" || out.Coupons[0].Number != 31 {
		t.Errorf("coupons: %+v", out.Coupons)
	}
}

// CallDate — proto3 optional (nil, если у облигации нет оферты): OfferDate
// обязан остаться пустой строкой (omitempty), а не нулевым временем
// (0001-01-01) или паникой на разыменовании nil-таймстампа.
func TestGetBondDetailsNoCallDateOmitsOfferDate(t *testing.T) {
	f := &tinvesttest.Fake{
		BondByFunc: func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
			return &investapi.BondResponse{Instrument: &investapi.Bond{
				Uid: "uid-ofz", Ticker: "SU26238", MaturityDate: timestamppb.New(time.Now().AddDate(1, 0, 0)),
			}}, nil
		},
		GetBondCouponsFunc: func(context.Context, *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error) {
			return &investapi.GetBondCouponsResponse{}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetBondDetails(context.Background(), nil, GetBondDetailsIn{InstrumentID: "uid-ofz"})
	if err != nil {
		t.Fatal(err)
	}
	if out.OfferDate != "" {
		t.Errorf("offer_date: want empty for bond without CallDate, got %q", out.OfferDate)
	}
}

// "От сегодня" — контракт включительный: купон, уже выплаченный сегодня
// (в прошлом относительно текущего момента, но не относительно суток), всё
// равно должен попасть в окно запроса. From поэтому — начало текущих суток
// UTC, а не time.Now().
func TestGetBondDetailsCouponsFromStartOfToday(t *testing.T) {
	mat := time.Now().UTC().AddDate(5, 0, 0)
	f := &tinvesttest.Fake{
		BondByFunc: func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
			return &investapi.BondResponse{Instrument: &investapi.Bond{
				Uid: "uid-ofz", Ticker: "SU26238", Name: "ОФЗ 26238",
				MaturityDate: timestamppb.New(mat),
			}}, nil
		},
		GetBondCouponsFunc: func(_ context.Context, r *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error) {
			from := r.GetFrom().AsTime()
			now := time.Now().UTC()
			if from.Hour() != 0 || from.Minute() != 0 || from.Second() != 0 || from.Nanosecond() != 0 {
				t.Errorf("from not start of day: %v", from)
			}
			if from.Year() != now.Year() || from.Month() != now.Month() || from.Day() != now.Day() {
				t.Errorf("from not today (UTC): got %v, now %v", from, now)
			}
			return &investapi.GetBondCouponsResponse{}, nil
		},
	}
	h := testDeps(t, f)
	_, _, err := h.GetBondDetails(context.Background(), nil, GetBondDetailsIn{InstrumentID: "uid-ofz"})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGetBondDetailsCouponsError(t *testing.T) {
	f := &tinvesttest.Fake{
		BondByFunc: func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
			return &investapi.BondResponse{Instrument: &investapi.Bond{
				Uid: "uid-ofz", Ticker: "SU26238", MaturityDate: timestamppb.New(time.Now().AddDate(1, 0, 0)),
			}}, nil
		},
		GetBondCouponsFunc: func(context.Context, *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error) {
			return nil, errors.New("boom")
		},
	}
	h := testDeps(t, f)
	_, _, err := h.GetBondDetails(context.Background(), nil, GetBondDetailsIn{InstrumentID: "uid-ofz"})
	if err == nil || !strings.Contains(err.Error(), "get bond coupons") {
		t.Errorf("want wrapped error containing %q, got %v", "get bond coupons", err)
	}
}

func TestGetPositionsIncludesBlockedMoneyAndLot(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money:                   []*investapi.MoneyValue{money("rub", 10000)},
				Blocked:                 []*investapi.MoneyValue{money("rub", 2500)},
				LimitsLoadingInProgress: true,
				Securities:              []*investapi.PositionsSecurities{{InstrumentUid: "uid-sber", Balance: 300, Blocked: 10}},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPositions(context.Background(), nil, GetPositionsIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.BlockedMoney["rub"] != 2500 || !out.LimitsLoadingInProgress {
		t.Errorf("blocked_money / limits_loading: %+v", out)
	}
	if out.Securities[0].Lot != 10 {
		t.Errorf("security lot: %+v", out.Securities[0])
	}
}

func TestGetLastPricesAcceptsTickerAndComputesBondPriceRUB(t *testing.T) {
	f := &tinvesttest.Fake{
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			if len(r.GetInstrumentId()) != 1 || r.GetInstrumentId()[0] != "uid-ofz" {
				t.Errorf("expected ticker resolved to uid-ofz, got %v", r.GetInstrumentId())
			}
			return &investapi.GetLastPricesResponse{LastPrices: []*investapi.LastPrice{{
				InstrumentUid: "uid-ofz", Price: tinvest.FloatToQuotation(98.5),
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetLastPrices(context.Background(), nil, GetLastPricesIn{InstrumentIDs: []string{"su26238"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Prices) != 1 || out.Prices[0].Price != 98.5 || out.Prices[0].PriceRUB != 985 {
		t.Errorf("want Price=98.5 and PriceRUB=985, got %+v", out.Prices)
	}
}

func TestGetOperationsEnrichesCurrencyAndInstrument(t *testing.T) {
	f := &tinvesttest.Fake{
		GetOpsByCursorFunc: func(_ context.Context, r *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			return &investapi.GetOperationsByCursorResponse{
				Items: []*investapi.OperationItem{
					{
						Id:            "op-usd",
						Cursor:        "c-usd",
						Type:          investapi.OperationType_OPERATION_TYPE_COUPON,
						State:         investapi.OperationState_OPERATION_STATE_EXECUTED,
						InstrumentUid: "uid-sber",
						Description:   "Выплата купона",
						Payment:       money("usd", 25.5),
						Price:         money("usd", 25.5),
						Commission:    money("usd", -0.5),
						Quantity:      10,
						Date:          timestamppb.New(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)),
					},
				},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetOperations(context.Background(), nil, GetOperationsIn{
		AccountID: "acc-1", From: "2026-08-01", To: "2026-08-06",
	})
	if err != nil {
		t.Fatal(err)
	}
	op := out.Operations[0]
	if op.Currency != "usd" || op.Payment != 25.5 || op.PaymentRUB != 0 {
		t.Errorf("USD operation must not populate PaymentRUB: %+v", op)
	}
	if op.Ticker != "SBER" || op.InstrumentUID != "uid-sber" || op.Quantity != 10 || op.Price != 25.5 || op.Commission != -0.5 {
		t.Errorf("operation enrichment missing: %+v", op)
	}
}

func TestGetBondDetailsAcceptsTickerAndHandlesForeignNominal(t *testing.T) {
	mat := time.Date(2030, 5, 15, 0, 0, 0, 0, time.UTC)
	f := &tinvesttest.Fake{
		BondByFunc: func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
			if r.GetId() != "uid-ofz" {
				t.Errorf("want resolved uid-ofz, got %q", r.GetId())
			}
			return &investapi.BondResponse{Instrument: &investapi.Bond{
				Uid: "uid-ofz", Ticker: "SU26238", Name: "Замещающая USD",
				Currency:     "rub",
				Nominal:      money("usd", 1000),
				AciValue:     money("usd", 12.5),
				MaturityDate: timestamppb.New(mat),
			}}, nil
		},
		GetBondCouponsFunc: func(_ context.Context, r *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error) {
			return &investapi.GetBondCouponsResponse{Events: []*investapi.Coupon{{
				CouponNumber: 1,
				CouponDate:   timestamppb.New(time.Date(2027, 5, 15, 0, 0, 0, 0, time.UTC)),
				PayOneBond:   money("usd", 40),
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetBondDetails(context.Background(), nil, GetBondDetailsIn{InstrumentID: "SU26238"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Nominal != 1000 || out.NominalCurrency != "usd" || out.NominalRUB != 0 {
		t.Errorf("foreign nominal bond must not populate NominalRUB: %+v", out)
	}
	if out.Aci != 12.5 || out.AciCurrency != "usd" || out.AciRUB != 0 {
		t.Errorf("foreign ACI must not populate AciRUB: %+v", out)
	}
	if len(out.Coupons) != 1 || out.Coupons[0].PayOneBond != 40 || out.Coupons[0].Currency != "usd" || out.Coupons[0].PayOneBondRUB != 0 {
		t.Errorf("foreign coupon must not populate PayOneBondRUB: %+v", out.Coupons)
	}
}

func TestSearchInstrumentsAndOrderBookAndTradingStatus(t *testing.T) {
	f := tradeFake(t)
	f.GetOrderBookFunc = func(_ context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
		if r.GetInstrumentId() != "uid-ofz" {
			t.Errorf("want uid-ofz, got %q", r.GetInstrumentId())
		}
		if r.GetDepth() != 10 {
			t.Errorf("depth 5 must snap to T-Invest bucket 10, got %d", r.GetDepth())
		}
		return &investapi.GetOrderBookResponse{
			InstrumentUid: "uid-ofz",
			Depth:         10,
			LastPrice:     tinvest.FloatToQuotation(98.5),
			Bids:          []*investapi.Order{{Price: tinvest.FloatToQuotation(98.4), Quantity: 15}},
			Asks:          []*investapi.Order{{Price: tinvest.FloatToQuotation(98.6), Quantity: 20}},
		}, nil
	}
	h, _, _ := tradeDeps(t, f)
	// Обогатим кэш номиналом ОФЗ для проверки пересчёта стакана в рубли.
	h.Cache = testDeps(t, f).Cache

	_, searchOut, err := h.SearchInstruments(context.Background(), nil, SearchInstrumentsIn{Query: "сбер"})
	if err != nil {
		t.Fatalf("SearchInstruments: %v", err)
	}
	if len(searchOut.Instruments) != 1 || searchOut.Instruments[0].Ticker != "SBER" || !searchOut.Instruments[0].Whitelisted {
		t.Errorf("unexpected search result: %+v", searchOut.Instruments)
	}

	_, obOut, err := h.GetOrderBook(context.Background(), nil, GetOrderBookIn{InstrumentID: "SU26238", Depth: 5})
	if err != nil {
		t.Fatalf("GetOrderBook: %v", err)
	}
	if len(obOut.Bids) != 1 || obOut.Bids[0].Price != 98.4 || obOut.Bids[0].PriceRUB != 984 {
		t.Errorf("unexpected orderbook bids: %+v", obOut.Bids)
	}
	if len(obOut.Asks) != 1 || obOut.Asks[0].Price != 98.6 || obOut.Asks[0].PriceRUB != 986 {
		t.Errorf("unexpected orderbook asks: %+v", obOut.Asks)
	}

	_, stOut, err := h.GetTradingStatus(context.Background(), nil, struct{}{})
	if err != nil {
		t.Fatalf("GetTradingStatus: %v", err)
	}
	if stOut.Mode != "live" || !stOut.TradingAllowed || stOut.OrdersRemainingToday != 10 {
		t.Errorf("unexpected trading status: %+v", stOut)
	}
}

func TestReadToolsEdgeCasesEmptyAccountsPerpetualBondAndOrderRange(t *testing.T) {
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			return &investapi.GetAccountsResponse{}, nil
		},
		BondByFunc: func(context.Context, *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
			return &investapi.BondResponse{Instrument: &investapi.Bond{
				Uid: "uid-perp", Ticker: "PERP", Name: "Вечная облигация",
				Currency: "rub", Nominal: money("rub", 1000), AciValue: money("rub", 0),
				PerpetualFlag: true, // MaturityDate == nil
			}}, nil
		},
		GetOrderBookFunc: func(context.Context, *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
			return &investapi.GetOrderBookResponse{
				InstrumentUid: "uid-ofz",
				Depth:         1,
				LimitUp:       tinvest.FloatToQuotation(105.0),
				LimitDown:     tinvest.FloatToQuotation(95.0),
			}, nil
		},
	}
	h := testDeps(t, f)

	// 1. Пустой список счетов должен быть [] (не nil).
	_, accs, err := h.ListAccounts(context.Background(), nil, struct{}{})
	if err != nil || accs.Accounts == nil {
		t.Fatalf("ListAccounts must return non-nil empty slice: out=%+v err=%v", accs, err)
	}

	// 2. Вечная облигация без MaturityDate не должна ходить в GetBondCoupons и падать.
	_, perp, err := h.GetBondDetails(context.Background(), nil, GetBondDetailsIn{InstrumentID: "uid-perp"})
	if err != nil {
		t.Fatalf("perpetual bond GetBondDetails failed: %v", err)
	}
	if len(perp.Coupons) != 0 || f.CallCount("GetBondCoupons") != 0 {
		t.Errorf("perpetual bond must skip GetBondCoupons: coupons=%+v calls=%d", perp.Coupons, f.CallCount("GetBondCoupons"))
	}

	// 3. GetOperations отклоняет from > to до сетевого вызова.
	if _, _, err := h.GetOperations(context.Background(), nil, GetOperationsIn{
		AccountID: "acc-1", From: "2026-08-10", To: "2026-08-01",
	}); err == nil {
		t.Fatal("expected error when from > to in GetOperations")
	}

	// 4. GetOrderBook для рублёвой облигации отдаёт limit_up_rub, limit_down_rub и min_price_increment_rub.
	_, ob, err := h.GetOrderBook(context.Background(), nil, GetOrderBookIn{InstrumentID: "SU26238", Depth: 1})
	if err != nil {
		t.Fatal(err)
	}
	if ob.LimitUpRUB != 1050 || ob.LimitDownRUB != 950 || ob.MinPriceIncrementRUB != 0.1 {
		t.Errorf("expected LimitUpRUB=1050 LimitDownRUB=950 MinPriceIncrementRUB=0.1, got %+v", ob)
	}
}

func TestSearchInstrumentsAmbiguousTickerNotMarkedWhitelistedWithoutUID(t *testing.T) {
	f := &tinvesttest.Fake{}
	h, _, _ := tradeDepsWithEnv(t, f, map[string]string{"INSTRUMENT_WHITELIST": "DUP"})
	h.Cache = instruments.New(filepath.Join(t.TempDir(), "dup.json"), 24*time.Hour,
		func(context.Context) ([]instruments.Instrument, error) {
			return []instruments.Instrument{
				{UID: "uid-dup1", Ticker: "DUP", Name: "Dup 1", Lot: 1, Currency: "rub", Type: "share"},
				{UID: "uid-dup2", Ticker: "DUP", Name: "Dup 2", Lot: 1, Currency: "rub", Type: "share"},
			}, nil
		})

	_, res, err := h.SearchInstruments(context.Background(), nil, SearchInstrumentsIn{Query: "DUP", WhitelistedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Instruments) != 0 {
		t.Errorf("ambiguous ticker whitelisted only by ticker name must not report whitelisted=true: %+v", res.Instruments)
	}
}
