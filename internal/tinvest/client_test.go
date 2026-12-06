package tinvest_test

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"testing"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newClients(t *testing.T, f *tinvesttest.Fake) *tinvest.Clients {
	conn := f.Start(t, tinvest.DialOptions("test-app")...)
	return tinvest.NewClients(conn)
}

func TestWithTokenAndAppName(t *testing.T) {
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			return &investapi.GetAccountsResponse{}, nil
		},
	}
	cl := newClients(t, f)
	_, err := cl.Users.GetAccounts(tinvest.WithToken(context.Background(), "tok-1"), &investapi.GetAccountsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Auth(); got != "Bearer tok-1" {
		t.Errorf("auth header: %q", got)
	}
	if v := f.LastMD.Get("x-app-name"); len(v) == 0 || v[0] != "test-app" {
		t.Errorf("x-app-name: %v", v)
	}
}

func TestRetryOnResourceExhausted(t *testing.T) {
	n := 0
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			n++
			if n == 1 {
				return nil, status.Error(codes.ResourceExhausted, "rate limit")
			}
			return &investapi.GetAccountsResponse{}, nil
		},
	}
	cl := newClients(t, f)
	if _, err := cl.Users.GetAccounts(context.Background(), &investapi.GetAccountsRequest{}); err != nil {
		t.Fatalf("retry must succeed: %v", err)
	}
	if n != 2 {
		t.Errorf("calls: %d, want 2", n)
	}
}

func TestRetryExhausted(t *testing.T) {
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			return nil, status.Error(codes.ResourceExhausted, "rate limit")
		},
	}
	cl := newClients(t, f)
	_, err := cl.Users.GetAccounts(context.Background(), &investapi.GetAccountsRequest{})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("want ResourceExhausted, got %v", err)
	}
	if f.CallCount("GetAccounts") != 3 {
		t.Errorf("calls: %d, want 3 (initial + 2 retries, then give up)", f.CallCount("GetAccounts"))
	}
}

func TestNonRetryableNotRetried(t *testing.T) {
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			return nil, status.Error(codes.Unavailable, "down")
		},
	}
	cl := newClients(t, f)
	_, err := cl.Users.GetAccounts(context.Background(), &investapi.GetAccountsRequest{})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("want Unavailable, got %v", err)
	}
	if f.CallCount("GetAccounts") != 1 {
		t.Errorf("calls: %d, want 1 (non-retryable code must not be retried)", f.CallCount("GetAccounts"))
	}
}

func TestRetryCtxCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			cancel()
			return nil, status.Error(codes.ResourceExhausted, "rate limit")
		},
	}
	cl := newClients(t, f)
	_, err := cl.Users.GetAccounts(ctx, &investapi.GetAccountsRequest{})
	if err == nil {
		t.Fatal("want error after context cancellation, got nil")
	}
	if !errors.Is(err, context.Canceled) && status.Code(err) != codes.Canceled {
		t.Fatalf("want a context-canceled error, got %v", err)
	}
	if f.CallCount("GetAccounts") != 1 {
		t.Errorf("calls: %d, want 1 (must not retry after ctx cancel)", f.CallCount("GetAccounts"))
	}
}

func TestPostOrderNotRetried(t *testing.T) {
	f := &tinvesttest.Fake{
		PostOrderFunc: func(context.Context, *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
			return nil, status.Error(codes.ResourceExhausted, "rate limit")
		},
	}
	cl := newClients(t, f)
	_, err := cl.Orders.PostOrder(context.Background(), &investapi.PostOrderRequest{})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("want ResourceExhausted, got %v", err)
	}
	if f.CallCount("PostOrder") != 1 {
		t.Errorf("PostOrder calls: %d, want 1 (no retry)", f.CallCount("PostOrder"))
	}
}

func TestDefaultCallDeadlineInjectedWhenMissing(t *testing.T) {
	sawDeadline := false
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(ctx context.Context, _ *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			_, sawDeadline = ctx.Deadline()
			return &investapi.GetAccountsResponse{}, nil
		},
	}
	cl := newClients(t, f)
	if _, err := cl.Users.GetAccounts(context.Background(), &investapi.GetAccountsRequest{}); err != nil {
		t.Fatal(err)
	}
	if !sawDeadline {
		t.Error("expected DialOptions to inject a default per-RPC deadline when caller ctx has none")
	}
}

func TestTLSConfigTrustsRussianTrustedRootCA(t *testing.T) {
	tlsCfg, err := tinvest.TLSConfig()
	if err != nil {
		t.Fatalf("TLSConfig: %v", err)
	}
	if tlsCfg.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify must never be enabled")
	}
	if tlsCfg.RootCAs == nil {
		t.Fatal("expected non-nil RootCAs pool")
	}

	pemBytes, err := os.ReadFile("russian_trusted_root_ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("failed to decode russian_trusted_root_ca.pem")
	}
	rootCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rootCert.Verify(x509.VerifyOptions{Roots: tlsCfg.RootCAs}); err != nil {
		t.Fatalf("TLSConfig.RootCAs must verify Russian Trusted Root CA: %v", err)
	}
}
