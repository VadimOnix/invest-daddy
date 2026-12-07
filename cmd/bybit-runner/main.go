// Автономный 24/7 исполнитель всепогодной стратегии Bybit (0 LLM-токенов).
// Работает строго через серверный bybitrisk.Engine, audit.jsonl и kill-switch.
//
// Примеры:
//
//	./bin/bybit-runner --once --dry-run      # один прогон без выставления заявок
//	./bin/bybit-runner --once                # один реальный/paper тик
//	./bin/bybit-runner --loop 15m            # автономный цикл каждые 15 минут
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybitapp"
	"github.com/VadimOnix/invest-daddy/internal/config"
)

func main() {
	once := flag.Bool("once", false, "run a single scan/execute cycle and exit")
	loopInterval := flag.Duration("loop", 15*time.Minute, "polling interval in autonomous loop mode")
	dryRun := flag.Bool("dry-run", false, "evaluate strategy and print trade plan without placing orders")
	jsonOut := flag.Bool("json", false, "output structured JSON summary per cycle")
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rt.Warmup(ctx)
	log.Printf("bybit-runner started (env=%s, mode=%s, dry_run=%v, interval=%s)",
		cfg.Bybit.Env, cfg.Bybit.Mode(), *dryRun, *loopInterval)

	runCycle := func() {
		cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		scan, reports, err := rt.Executor.Execute(cctx, *dryRun)
		if err != nil {
			log.Printf("cycle error: %v", err)
			return
		}
		if *jsonOut {
			b, _ := json.Marshal(map[string]any{
				"mode":    scan.Mode,
				"plan":    scan.Plan,
				"reports": reports,
			})
			fmt.Println(string(b))
			return
		}
		p := scan.Plan
		log.Printf("cycle ok | regime=%s breadth=%.0f%% equity=%.2f dd=%.2f%% throttle=%.0f%% dir=%.1f%%(net %+.1f%%) carry=%.1f%% actions=%d",
			p.Regime, p.Breadth*100, p.EquityUSDT, p.DrawdownPct, p.RiskThrottleScale*100,
			p.TargetGrossDir*100, p.TargetNetDir*100, p.TargetCarryAlloc*100, len(reports))
		for _, r := range reports {
			log.Printf("  [%s] %s %s %s %s qty=%s @ %s -> %s (id=%s link=%s)",
				r.Status, r.Action.Type, r.Action.Category, r.Action.Symbol, r.Action.Side,
				r.Action.QtyStr, r.Action.PriceStr, r.Message, r.OrderID, r.OrderLinkID)
		}
	}

	runCycle()
	if *once {
		return
	}

	ticker := time.NewTicker(*loopInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("bybit-runner shutting down cleanly")
			return
		case <-ticker.C:
			runCycle()
		}
	}
}
