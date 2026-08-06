// Команда этапа 0: открыть счёт в песочнице и пополнить на 100 000 ₽.
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func main() {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if !cfg.Sandbox {
		log.Fatal("refusing: TINVEST_SANDBOX must be true for bootstrap")
	}
	cl, err := tinvest.Dial(cfg.Endpoint, cfg.AppName)
	if err != nil {
		log.Fatalf("dial: %v", err)
	}
	defer cl.Conn.Close()

	accountID, err := bootstrap(context.Background(), cl, cfg.TokenSandbox, 100_000)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	fmt.Println(accountID)
}

// bootstrap открывает счёт и зачисляет amount ₽; возвращает account_id.
func bootstrap(ctx context.Context, cl *tinvest.Clients, token string, amount float64) (string, error) {
	ctx = tinvest.WithToken(ctx, token)
	acc, err := cl.Sandbox.OpenSandboxAccount(ctx, &investapi.OpenSandboxAccountRequest{})
	if err != nil {
		return "", fmt.Errorf("open account: %w", err)
	}
	q := tinvest.FloatToQuotation(amount)
	_, err = cl.Sandbox.SandboxPayIn(ctx, &investapi.SandboxPayInRequest{
		AccountId: acc.GetAccountId(),
		Amount:    &investapi.MoneyValue{Currency: "rub", Units: q.Units, Nano: q.Nano},
	})
	if err != nil {
		return "", fmt.Errorf("pay in: %w", err)
	}
	return acc.GetAccountId(), nil
}
