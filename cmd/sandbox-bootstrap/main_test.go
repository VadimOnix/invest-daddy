package main

import (
	"context"
	"strings"
	"testing"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newClients(t *testing.T, f *tinvesttest.Fake) *tinvest.Clients {
	t.Helper()
	conn := f.Start(t, tinvest.DialOptions("test-app")...)
	return tinvest.NewClients(conn)
}

func TestBootstrapOpensAccountAndPaysIn(t *testing.T) {
	var gotPayIn *investapi.SandboxPayInRequest
	f := &tinvesttest.Fake{
		OpenSandboxAccountFunc: func(context.Context, *investapi.OpenSandboxAccountRequest) (*investapi.OpenSandboxAccountResponse, error) {
			return &investapi.OpenSandboxAccountResponse{AccountId: "sb-1"}, nil
		},
		SandboxPayInFunc: func(_ context.Context, r *investapi.SandboxPayInRequest) (*investapi.SandboxPayInResponse, error) {
			gotPayIn = r
			return &investapi.SandboxPayInResponse{Balance: r.GetAmount()}, nil
		},
	}
	cl := newClients(t, f)

	accountID, err := bootstrap(context.Background(), cl, "sandbox-token", 100_000)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if accountID != "sb-1" {
		t.Errorf("account id = %q, want %q", accountID, "sb-1")
	}
	if gotPayIn == nil {
		t.Fatal("SandboxPayIn was not called")
	}
	if gotPayIn.GetAccountId() != "sb-1" {
		t.Errorf("pay in account id = %q, want %q", gotPayIn.GetAccountId(), "sb-1")
	}
	if got := gotPayIn.GetAmount(); got.GetCurrency() != "rub" || got.GetUnits() != 100_000 || got.GetNano() != 0 {
		t.Errorf("pay in amount = %+v, want {rub 100000 0}", got)
	}
	if got := f.Auth(); got != "Bearer sandbox-token" {
		t.Errorf("auth header = %q, want %q", got, "Bearer sandbox-token")
	}
	if f.CallCount("OpenSandboxAccount") != 1 {
		t.Errorf("OpenSandboxAccount calls = %d, want 1", f.CallCount("OpenSandboxAccount"))
	}
	if f.CallCount("SandboxPayIn") != 1 {
		t.Errorf("SandboxPayIn calls = %d, want 1", f.CallCount("SandboxPayIn"))
	}
}

func TestBootstrapOpenAccountFails(t *testing.T) {
	f := &tinvesttest.Fake{
		OpenSandboxAccountFunc: func(context.Context, *investapi.OpenSandboxAccountRequest) (*investapi.OpenSandboxAccountResponse, error) {
			return nil, status.Error(codes.Unavailable, "broker down")
		},
		SandboxPayInFunc: func(context.Context, *investapi.SandboxPayInRequest) (*investapi.SandboxPayInResponse, error) {
			t.Fatal("SandboxPayIn must not be called when OpenSandboxAccount fails")
			return nil, nil
		},
	}
	cl := newClients(t, f)

	_, err := bootstrap(context.Background(), cl, "sandbox-token", 100_000)
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if !strings.Contains(err.Error(), "open account") {
		t.Errorf("error = %q, want it to mention %q", err.Error(), "open account")
	}
	if f.CallCount("SandboxPayIn") != 0 {
		t.Errorf("SandboxPayIn calls = %d, want 0", f.CallCount("SandboxPayIn"))
	}
}

func TestBootstrapPayInFails(t *testing.T) {
	f := &tinvesttest.Fake{
		OpenSandboxAccountFunc: func(context.Context, *investapi.OpenSandboxAccountRequest) (*investapi.OpenSandboxAccountResponse, error) {
			return &investapi.OpenSandboxAccountResponse{AccountId: "sb-1"}, nil
		},
		SandboxPayInFunc: func(context.Context, *investapi.SandboxPayInRequest) (*investapi.SandboxPayInResponse, error) {
			return nil, status.Error(codes.Internal, "pay-in rejected")
		},
	}
	cl := newClients(t, f)

	accountID, err := bootstrap(context.Background(), cl, "sandbox-token", 100_000)
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if accountID != "" {
		t.Errorf("account id = %q, want empty on error", accountID)
	}
	if !strings.Contains(err.Error(), "pay in") {
		t.Errorf("error = %q, want it to mention %q", err.Error(), "pay in")
	}
}
