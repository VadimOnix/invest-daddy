// Package bybitapp собирает полный runtime Bybit-плагина (клиент, кэш, риск-движок,
// аудит, paper-симулятор, стратегия, исполнитель и MCP-хендлеры) для сервера и CLI.
package bybitapp

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybitrisk"
	"github.com/VadimOnix/invest-daddy/internal/bybitstrategy"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
	"github.com/VadimOnix/invest-daddy/internal/risk"
)

type Runtime struct {
	Cfg      *config.BybitConfig
	Client   *bybit.Client
	Cache    *bybit.InstrumentCache
	Audit    *risk.Audit
	Counters *risk.CounterStore
	Equity   *bybitrisk.EquityTracker
	Paper    *bybitrisk.PaperBroker
	Risk     *bybitrisk.Engine
	Scanner  *bybitstrategy.Scanner
	Executor *bybitstrategy.Executor
	Handlers *mcptools.BybitHandlers
}

func New(cfg *config.BybitConfig) (*Runtime, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, fmt.Errorf("bybitapp: BYBIT_ENABLED must be true")
	}

	cl := bybit.NewClient(
		cfg.BaseURL,
		bybit.Credentials{APIKey: cfg.APIKeyRO, APISecret: cfg.APISecretRO},
		bybit.Credentials{APIKey: cfg.APIKeyTrade, APISecret: cfg.APISecretTrade},
	)
	audit, err := risk.OpenAudit(cfg.AuditLogFile)
	if err != nil {
		return nil, fmt.Errorf("bybit audit: %w", err)
	}
	counters, err := risk.NewCounterStore(filepath.Join(cfg.CacheDir, "bybit_counters.json"))
	if err != nil {
		_ = audit.Close()
		return nil, fmt.Errorf("bybit counters: %w", err)
	}
	eq, err := bybitrisk.NewEquityTracker(filepath.Join(cfg.CacheDir, "bybit_risk_state.json"))
	if err != nil {
		_ = audit.Close()
		return nil, fmt.Errorf("bybit equity state: %w", err)
	}
	var paper *bybitrisk.PaperBroker
	if cfg.PaperTrading {
		paper, err = bybitrisk.NewPaperBroker(filepath.Join(cfg.CacheDir, "bybit_paper_state.json"), cfg.PaperInitialUSDT)
		if err != nil {
			_ = audit.Close()
			return nil, fmt.Errorf("bybit paper state: %w", err)
		}
	}

	cache := bybit.NewInstrumentCache(
		filepath.Join(cfg.CacheDir, "bybit_instruments.json"),
		12*time.Hour,
		bybit.FetchAllInstruments(cl),
	)
	riskEng := bybitrisk.NewEngine(cfg, counters, audit, eq)
	scanner := &bybitstrategy.Scanner{
		Cfg:    cfg,
		Client: cl,
		Cache:  cache,
		Risk:   riskEng,
		Paper:  paper,
	}
	handlers := &mcptools.BybitHandlers{
		Cfg:     cfg,
		Client:  cl,
		Cache:   cache,
		Risk:    riskEng,
		Paper:   paper,
		Scanner: scanner,
	}
	exec := &bybitstrategy.Executor{
		Cfg:     cfg,
		Client:  cl,
		Cache:   cache,
		Risk:    riskEng,
		Paper:   paper,
		Scanner: scanner,
		TradeMu: handlers.TradeMutex(),
	}

	return &Runtime{
		Cfg:      cfg,
		Client:   cl,
		Cache:    cache,
		Audit:    audit,
		Counters: counters,
		Equity:   eq,
		Paper:    paper,
		Risk:     riskEng,
		Scanner:  scanner,
		Executor: exec,
		Handlers: handlers,
	}, nil
}

// Warmup синхронизирует время сервера Bybit и прогревает кэш инструментов (best effort).
func (r *Runtime) Warmup(ctx context.Context) {
	wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if off, err := r.Client.SyncTime(wctx); err != nil {
		log.Printf("bybit time sync: %v", err)
	} else {
		log.Printf("bybit clock offset: %dms (%s)", off, r.Cfg.BaseURL)
	}
	if err := r.Cache.Ensure(wctx); err != nil && ctx.Err() == nil {
		log.Printf("bybit instruments warmup: %v", err)
	}
}

func (r *Runtime) Close() error {
	if r == nil || r.Audit == nil {
		return nil
	}
	return r.Audit.Close()
}
