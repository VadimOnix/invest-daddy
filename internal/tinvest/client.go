package tinvest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"fmt"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

//go:embed russian_trusted_root_ca.pem
var russianTrustedRootCAPEM []byte

const (
	maxRetries         = 3
	defaultCallTimeout = 20 * time.Second
	maxRecvMsgBytes    = 16 << 20 // 16 MiB (справочник облигаций и крупные выборки операций)
)

type Clients struct {
	Conn        *grpc.ClientConn
	Users       investapi.UsersServiceClient
	Operations  investapi.OperationsServiceClient
	Instruments investapi.InstrumentsServiceClient
	MarketData  investapi.MarketDataServiceClient
	Orders      investapi.OrdersServiceClient
	Sandbox     investapi.SandboxServiceClient
}

func NewClients(conn *grpc.ClientConn) *Clients {
	return &Clients{
		Conn:        conn,
		Users:       investapi.NewUsersServiceClient(conn),
		Operations:  investapi.NewOperationsServiceClient(conn),
		Instruments: investapi.NewInstrumentsServiceClient(conn),
		MarketData:  investapi.NewMarketDataServiceClient(conn),
		Orders:      investapi.NewOrdersServiceClient(conn),
		Sandbox:     investapi.NewSandboxServiceClient(conn),
	}
}

// WithToken кладёт Bearer-токен в metadata вызова. Токен выбирает вызывающий
// слой: read-методы — RO, торговые — TRADE.
func WithToken(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

// DialOptions — интерцепторы боевого соединения (без адреса и кредов).
func DialOptions(appName string) []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxRecvMsgBytes)),
		grpc.WithChainUnaryInterceptor(
			appNameInterceptor(appName),
			defaultTimeoutInterceptor(defaultCallTimeout),
			retryInterceptor(),
		),
	}
}

// TLSConfig формирует TLS-конфигурацию клиента: системный пул корневых CA
// плюс официальный корневой сертификат НУЦ Минцифры РФ (Russian Trusted Root CA),
// которым подписаны боевой и песочный эндпоинты *.tbank.ru (отсутствует в
// базовых Linux/distroless образах).
func TLSConfig() (*tls.Config, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(russianTrustedRootCAPEM) {
		return nil, fmt.Errorf("tinvest: failed to append embedded Russian Trusted Root CA")
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}, nil
}

// Dial открывает TLS-соединение к эндпоинту T-Invest.
func Dial(endpoint, appName string) (*Clients, error) {
	tlsCfg, err := TLSConfig()
	if err != nil {
		return nil, err
	}
	opts := append(DialOptions(appName),
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	conn, err := grpc.NewClient(endpoint, opts...)
	if err != nil {
		return nil, err
	}
	return NewClients(conn), nil
}

func appNameInterceptor(appName string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = metadata.AppendToOutgoingContext(ctx, "x-app-name", appName)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// defaultTimeoutInterceptor страхует от бесконечного зависания RPC при
// полуоткрытом соединении, если вызывающая сторона не задала собственный
// дедлайн на контексте.
func defaultTimeoutInterceptor(timeout time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// retryInterceptor повторяет вызов на ResourceExhausted (429) с экспоненциальным
// бэкоффом. PostOrder не повторяется: ретрай — ответственность вызывающего с тем
// же идемпотентным order_id.
func retryInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		backoff := 500 * time.Millisecond
		for attempt := 0; ; attempt++ {
			err := invoker(ctx, method, req, reply, cc, opts...)
			if err == nil || status.Code(err) != codes.ResourceExhausted ||
				attempt >= maxRetries-1 || method == investapi.OrdersService_PostOrder_FullMethodName {
				return err
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			backoff *= 2
		}
	}
}
