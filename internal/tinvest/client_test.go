package tinvest_test

import (
	"context"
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
