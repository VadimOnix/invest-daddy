// Package tinvesttest — fake gRPC-бэкенд T-Invest API поверх bufconn.
package tinvesttest

import (
	"context"
	"net"
	"sync"
	"testing"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type Fake struct {
	investapi.UnimplementedUsersServiceServer
	investapi.UnimplementedOperationsServiceServer
	investapi.UnimplementedInstrumentsServiceServer
	investapi.UnimplementedMarketDataServiceServer
	investapi.UnimplementedOrdersServiceServer
	investapi.UnimplementedSandboxServiceServer

	mu     sync.Mutex
	LastMD metadata.MD // metadata последнего вызова
	Calls  map[string]int

	GetAccountsFunc         func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error)
	GetMarginAttributesFunc func(context.Context, *investapi.GetMarginAttributesRequest) (*investapi.GetMarginAttributesResponse, error)
	GetPortfolioFunc        func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error)
	GetPositionsFunc        func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error)
	GetOpsByCursorFunc      func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error)
	GetLastPricesFunc       func(context.Context, *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error)
	GetOrderBookFunc        func(context.Context, *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error)
	GetCandlesFunc          func(context.Context, *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error)
	GetTradingStatusFunc    func(context.Context, *investapi.GetTradingStatusRequest) (*investapi.GetTradingStatusResponse, error)
	GetTradingStatusesFunc  func(context.Context, *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error)
	SharesFunc              func(context.Context, *investapi.InstrumentsRequest) (*investapi.SharesResponse, error)
	BondsFunc               func(context.Context, *investapi.InstrumentsRequest) (*investapi.BondsResponse, error)
	EtfsFunc                func(context.Context, *investapi.InstrumentsRequest) (*investapi.EtfsResponse, error)
	CurrenciesFunc          func(context.Context, *investapi.InstrumentsRequest) (*investapi.CurrenciesResponse, error)
	FuturesFunc             func(context.Context, *investapi.InstrumentsRequest) (*investapi.FuturesResponse, error)
	FutureByFunc            func(context.Context, *investapi.InstrumentRequest) (*investapi.FutureResponse, error)
	GetFuturesMarginFunc    func(context.Context, *investapi.GetFuturesMarginRequest) (*investapi.GetFuturesMarginResponse, error)
	GetDividendsFunc        func(context.Context, *investapi.GetDividendsRequest) (*investapi.GetDividendsResponse, error)
	BondByFunc              func(context.Context, *investapi.InstrumentRequest) (*investapi.BondResponse, error)
	GetInstrumentByFunc     func(context.Context, *investapi.InstrumentRequest) (*investapi.InstrumentResponse, error)
	FindInstrumentFunc      func(context.Context, *investapi.FindInstrumentRequest) (*investapi.FindInstrumentResponse, error)
	GetBondCouponsFunc      func(context.Context, *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error)
	PostOrderFunc           func(context.Context, *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error)
	CancelOrderFunc         func(context.Context, *investapi.CancelOrderRequest) (*investapi.CancelOrderResponse, error)
	GetOrdersFunc           func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error)
	GetOrderStateFunc       func(context.Context, *investapi.GetOrderStateRequest) (*investapi.OrderState, error)

	OpenSandboxAccountFunc func(context.Context, *investapi.OpenSandboxAccountRequest) (*investapi.OpenSandboxAccountResponse, error)
	SandboxPayInFunc       func(context.Context, *investapi.SandboxPayInRequest) (*investapi.SandboxPayInResponse, error)
}

func (f *Fake) record(ctx context.Context, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		f.LastMD = md
	}
	if f.Calls == nil {
		f.Calls = map[string]int{}
	}
	f.Calls[name]++
}

// CallCount — потокобезопасное чтение счётчика вызовов.
func (f *Fake) CallCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Calls[name]
}

// Auth — значение authorization из последнего вызова.
func (f *Fake) Auth() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v := f.LastMD.Get("authorization"); len(v) > 0 {
		return v[0]
	}
	return ""
}

func (f *Fake) GetAccounts(ctx context.Context, r *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
	f.record(ctx, "GetAccounts")
	if f.GetAccountsFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetAccountsFunc not set")
	}
	return f.GetAccountsFunc(ctx, r)
}
func (f *Fake) GetMarginAttributes(ctx context.Context, r *investapi.GetMarginAttributesRequest) (*investapi.GetMarginAttributesResponse, error) {
	f.record(ctx, "GetMarginAttributes")
	if f.GetMarginAttributesFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetMarginAttributesFunc not set")
	}
	return f.GetMarginAttributesFunc(ctx, r)
}
func (f *Fake) GetPortfolio(ctx context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
	f.record(ctx, "GetPortfolio")
	if f.GetPortfolioFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetPortfolioFunc not set")
	}
	return f.GetPortfolioFunc(ctx, r)
}
func (f *Fake) GetPositions(ctx context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
	f.record(ctx, "GetPositions")
	if f.GetPositionsFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetPositionsFunc not set")
	}
	return f.GetPositionsFunc(ctx, r)
}
func (f *Fake) GetOperationsByCursor(ctx context.Context, r *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
	f.record(ctx, "GetOperationsByCursor")
	if f.GetOpsByCursorFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetOpsByCursorFunc not set")
	}
	return f.GetOpsByCursorFunc(ctx, r)
}
func (f *Fake) GetLastPrices(ctx context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
	f.record(ctx, "GetLastPrices")
	if f.GetLastPricesFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetLastPricesFunc not set")
	}
	return f.GetLastPricesFunc(ctx, r)
}
func (f *Fake) GetOrderBook(ctx context.Context, r *investapi.GetOrderBookRequest) (*investapi.GetOrderBookResponse, error) {
	f.record(ctx, "GetOrderBook")
	if f.GetOrderBookFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetOrderBookFunc not set")
	}
	return f.GetOrderBookFunc(ctx, r)
}
func (f *Fake) GetCandles(ctx context.Context, r *investapi.GetCandlesRequest) (*investapi.GetCandlesResponse, error) {
	f.record(ctx, "GetCandles")
	if f.GetCandlesFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetCandlesFunc not set")
	}
	return f.GetCandlesFunc(ctx, r)
}
func (f *Fake) GetTradingStatus(ctx context.Context, r *investapi.GetTradingStatusRequest) (*investapi.GetTradingStatusResponse, error) {
	f.record(ctx, "GetTradingStatus")
	if f.GetTradingStatusFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetTradingStatusFunc not set")
	}
	return f.GetTradingStatusFunc(ctx, r)
}
func (f *Fake) GetTradingStatuses(ctx context.Context, r *investapi.GetTradingStatusesRequest) (*investapi.GetTradingStatusesResponse, error) {
	f.record(ctx, "GetTradingStatuses")
	if f.GetTradingStatusesFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetTradingStatusesFunc not set")
	}
	return f.GetTradingStatusesFunc(ctx, r)
}
func (f *Fake) Shares(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.SharesResponse, error) {
	f.record(ctx, "Shares")
	if f.SharesFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: SharesFunc not set")
	}
	return f.SharesFunc(ctx, r)
}
func (f *Fake) Bonds(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.BondsResponse, error) {
	f.record(ctx, "Bonds")
	if f.BondsFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: BondsFunc not set")
	}
	return f.BondsFunc(ctx, r)
}
func (f *Fake) Etfs(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.EtfsResponse, error) {
	f.record(ctx, "Etfs")
	if f.EtfsFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: EtfsFunc not set")
	}
	return f.EtfsFunc(ctx, r)
}
func (f *Fake) Currencies(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.CurrenciesResponse, error) {
	f.record(ctx, "Currencies")
	if f.CurrenciesFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: CurrenciesFunc not set")
	}
	return f.CurrenciesFunc(ctx, r)
}
func (f *Fake) Futures(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.FuturesResponse, error) {
	f.record(ctx, "Futures")
	if f.FuturesFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: FuturesFunc not set")
	}
	return f.FuturesFunc(ctx, r)
}
func (f *Fake) FutureBy(ctx context.Context, r *investapi.InstrumentRequest) (*investapi.FutureResponse, error) {
	f.record(ctx, "FutureBy")
	if f.FutureByFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: FutureByFunc not set")
	}
	return f.FutureByFunc(ctx, r)
}
func (f *Fake) GetFuturesMargin(ctx context.Context, r *investapi.GetFuturesMarginRequest) (*investapi.GetFuturesMarginResponse, error) {
	f.record(ctx, "GetFuturesMargin")
	if f.GetFuturesMarginFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetFuturesMarginFunc not set")
	}
	return f.GetFuturesMarginFunc(ctx, r)
}
func (f *Fake) GetDividends(ctx context.Context, r *investapi.GetDividendsRequest) (*investapi.GetDividendsResponse, error) {
	f.record(ctx, "GetDividends")
	if f.GetDividendsFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetDividendsFunc not set")
	}
	return f.GetDividendsFunc(ctx, r)
}
func (f *Fake) BondBy(ctx context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
	f.record(ctx, "BondBy")
	if f.BondByFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: BondByFunc not set")
	}
	return f.BondByFunc(ctx, r)
}
func (f *Fake) GetInstrumentBy(ctx context.Context, r *investapi.InstrumentRequest) (*investapi.InstrumentResponse, error) {
	f.record(ctx, "GetInstrumentBy")
	if f.GetInstrumentByFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetInstrumentByFunc not set")
	}
	return f.GetInstrumentByFunc(ctx, r)
}
func (f *Fake) FindInstrument(ctx context.Context, r *investapi.FindInstrumentRequest) (*investapi.FindInstrumentResponse, error) {
	f.record(ctx, "FindInstrument")
	if f.FindInstrumentFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: FindInstrumentFunc not set")
	}
	return f.FindInstrumentFunc(ctx, r)
}
func (f *Fake) GetBondCoupons(ctx context.Context, r *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error) {
	f.record(ctx, "GetBondCoupons")
	if f.GetBondCouponsFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetBondCouponsFunc not set")
	}
	return f.GetBondCouponsFunc(ctx, r)
}
func (f *Fake) PostOrder(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
	f.record(ctx, "PostOrder")
	if f.PostOrderFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: PostOrderFunc not set")
	}
	return f.PostOrderFunc(ctx, r)
}
func (f *Fake) CancelOrder(ctx context.Context, r *investapi.CancelOrderRequest) (*investapi.CancelOrderResponse, error) {
	f.record(ctx, "CancelOrder")
	if f.CancelOrderFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: CancelOrderFunc not set")
	}
	return f.CancelOrderFunc(ctx, r)
}
func (f *Fake) GetOrders(ctx context.Context, r *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
	f.record(ctx, "GetOrders")
	if f.GetOrdersFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetOrdersFunc not set")
	}
	return f.GetOrdersFunc(ctx, r)
}
func (f *Fake) GetOrderState(ctx context.Context, r *investapi.GetOrderStateRequest) (*investapi.OrderState, error) {
	f.record(ctx, "GetOrderState")
	if f.GetOrderStateFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: GetOrderStateFunc not set")
	}
	return f.GetOrderStateFunc(ctx, r)
}

func (f *Fake) OpenSandboxAccount(ctx context.Context, r *investapi.OpenSandboxAccountRequest) (*investapi.OpenSandboxAccountResponse, error) {
	f.record(ctx, "OpenSandboxAccount")
	if f.OpenSandboxAccountFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: OpenSandboxAccountFunc not set")
	}
	return f.OpenSandboxAccountFunc(ctx, r)
}
func (f *Fake) SandboxPayIn(ctx context.Context, r *investapi.SandboxPayInRequest) (*investapi.SandboxPayInResponse, error) {
	f.record(ctx, "SandboxPayIn")
	if f.SandboxPayInFunc == nil {
		return nil, status.Errorf(codes.Unimplemented, "tinvesttest: SandboxPayInFunc not set")
	}
	return f.SandboxPayInFunc(ctx, r)
}

// Start поднимает fake на bufconn и возвращает подключённый *grpc.ClientConn.
// dialOpts позволяет прокинуть интерцепторы боевого клиента.
func (f *Fake) Start(t *testing.T, dialOpts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	investapi.RegisterUsersServiceServer(srv, f)
	investapi.RegisterOperationsServiceServer(srv, f)
	investapi.RegisterInstrumentsServiceServer(srv, f)
	investapi.RegisterMarketDataServiceServer(srv, f)
	investapi.RegisterOrdersServiceServer(srv, f)
	investapi.RegisterSandboxServiceServer(srv, f)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	opts := append([]grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}, dialOpts...)
	conn, err := grpc.NewClient("passthrough:///bufnet", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}
