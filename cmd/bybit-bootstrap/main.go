// Команда этапа 0 для Bybit: проверка подключения, синхронизация часов,
// верификация UTA-аккаунта и прав API-ключей, пополнение Demo Trading счёта
// виртуальными USDT и предварительный скан стратегии.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybitapp"
	"github.com/VadimOnix/invest-daddy/internal/config"
)

func main() {
	demoTopUp := flag.String("demo-usdt", "10000", "amount of virtual USDT to request on Bybit Demo Trading (0 to skip)")
	skipScan := flag.Bool("skip-scan", false, "skip live strategy preview scan")
	flag.Parse()

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if !cfg.Bybit.Enabled {
		log.Fatal("refusing: set BYBIT_ENABLED=true")
	}

	rt, err := bybitapp.New(&cfg.Bybit)
	if err != nil {
		log.Fatalf("bybit init: %v", err)
	}
	defer rt.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// 1. Синхронизация часов с сервером Bybit
	offset, err := rt.Client.SyncTime(ctx)
	if err != nil {
		log.Fatalf("Bybit connectivity/time sync failed (%s): %v", cfg.Bybit.BaseURL, err)
	}
	fmt.Printf("[OK] Bybit API reachable (%s, env=%s, mode=%s, clock_offset=%dms)\n",
		cfg.Bybit.BaseURL, cfg.Bybit.Env, cfg.Bybit.Mode(), offset)

	// 2. Проверка API-ключей и UTA-аккаунта (если не безключевой paper-режим)
	if rt.Client.HasROCreds() {
		ki, err := rt.Client.GetAPIKeyInfo(ctx, false)
		if err != nil {
			log.Fatalf("API key check (/v5/user/query-api) failed: %v", err)
		}
		fmt.Printf("[OK] API Key verified: userID=%s readOnly=%d note=%q\n", ki.UserID, ki.ReadOnly, ki.Note)
		if cfg.Bybit.AllowedUID != "" && ki.UserID != cfg.Bybit.AllowedUID {
			log.Fatalf("UID mismatch: key belongs to %s, but BYBIT_ALLOWED_UID=%s", ki.UserID, cfg.Bybit.AllowedUID)
		}

		ai, err := rt.Client.GetAccountInfo(ctx)
		if err != nil {
			log.Printf("[WARN] account info unavailable: %v", err)
		} else {
			fmt.Printf("[OK] Account mode: unifiedMarginStatus=%d marginMode=%s\n", ai.UnifiedMarginStatus, ai.MarginMode)
			if ai.UnifiedMarginStatus < 3 {
				log.Printf("[WARN] Account does not appear to be Unified Trading Account (UTA)! Strategy requires UTA.")
			}
		}

		// 3. Пополнение виртуального баланса в режиме Demo Trading (только при BYBIT_ENV=demo)
		if cfg.Bybit.Env == "demo" && rt.Client.HasTradeCreds() && strings.TrimSpace(*demoTopUp) != "" && strings.TrimSpace(*demoTopUp) != "0" {
			if err := rt.Client.RequestDemoFunds(ctx, "USDT", strings.TrimSpace(*demoTopUp)); err != nil {
				log.Printf("[WARN] demo-apply-money (%s USDT): %v", *demoTopUp, err)
			} else {
				fmt.Printf("[OK] Requested +%s virtual USDT on Bybit Demo Trading\n", *demoTopUp)
			}
		}

		wb, err := rt.Client.GetWalletBalance(ctx)
		if err != nil {
			log.Fatalf("wallet balance failed: %v", err)
		}
		fmt.Printf("[OK] UTA Balance: totalEquity=%.2f USDT | availableMargin=%.2f USDT | perpUPL=%+.2f USDT\n",
			wb.TotalEquity, wb.TotalAvailableBalance, wb.TotalPerpUPL)
	} else {
		fmt.Printf("[OK] Running keyless Paper Preview mode (virtual equity=%.2f USDT)\n", cfg.Bybit.PaperInitialUSDT)
	}

	// 4. Загрузка и проверка справочника инструментов по вселенной стратегии
	if err := rt.Cache.Ensure(ctx); err != nil {
		log.Fatalf("instruments cache failed: %v", err)
	}
	linOK, spotOK := 0, 0
	for _, sym := range cfg.Bybit.Strategy.Universe {
		if inst, ok := rt.Cache.Resolve(bybit.CategoryLinear, sym); ok && inst.Status == "Trading" {
			linOK++
		}
		if inst, ok := rt.Cache.Resolve(bybit.CategorySpot, sym); ok && inst.Status == "Trading" {
			spotOK++
		}
	}
	fmt.Printf("[OK] Strategy universe verified: %d/%d Linear active, %d/%d Spot active\n",
		linOK, len(cfg.Bybit.Strategy.Universe), spotOK, len(cfg.Bybit.Strategy.Universe))

	// 5. Предварительный скан стратегии (без отправки заявок)
	if !*skipScan {
		scan, err := rt.Scanner.Scan(ctx)
		if err != nil {
			log.Fatalf("strategy scan failed: %v", err)
		}
		p := scan.Plan
		fmt.Printf("\n=== LIVE STRATEGY SNAPSHOT ===\n")
		fmt.Printf("Regime: %s (Breadth: %d/%d = %.0f%% > EMA50) | Equity: %.2f USDT | DD: %.2f%% (Throttle: %.0f%%)\n",
			p.Regime, p.BreadthAboveEMA50, p.BreadthTotal, p.Breadth*100, p.EquityUSDT, p.DrawdownPct, p.RiskThrottleScale*100)
		fmt.Printf("Target Gross Directional: %.1f%% (Net: %+.1f%%) | Target Funding Carry: %.1f%% | Planned Actions: %d\n",
			p.TargetGrossDir*100, p.TargetNetDir*100, p.TargetCarryAlloc*100, len(p.Actions))
		for _, a := range p.Actions {
			fmt.Printf("  [P%d %-8s] %-22s %-6s %-9s %-4s qty=%-8s @ %-10s (notional=%.2f USDT) %s\n",
				a.Priority, a.Urgency, a.Type, a.Category, a.Symbol, a.Side, a.QtyStr, a.PriceStr, a.NotionalUSDT, a.Reason)
		}
	}
}
