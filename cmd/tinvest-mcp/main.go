package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybitapp"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/server"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func main() {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	h := &mcptools.Handlers{Cfg: cfg}

	if cfg.TInvestEnabled {
		cl, err := tinvest.Dial(cfg.Endpoint, cfg.AppName)
		if err != nil {
			log.Fatalf("dial %s: %v", cfg.Endpoint, err)
		}
		defer cl.Conn.Close()

		audit, err := risk.OpenAudit(cfg.AuditLogFile)
		if err != nil {
			log.Fatalf("audit: %v", err)
		}
		defer audit.Close()

		counters, err := risk.NewCounterStore(filepath.Join(cfg.CacheDir, "counters.json"))
		if err != nil {
			log.Fatalf("counters: %v", err)
		}

		h.CL = cl
		h.Cache = instruments.New(filepath.Join(cfg.CacheDir, "instruments.json"), 24*time.Hour, instruments.FetchAll(cl, cfg.ReadToken))
		h.Risk = risk.NewEngine(cfg, counters, audit)

		// Прогрев кэша инструментов T-Invest в фоне.
		go func() { _ = h.Cache.Ensure(context.Background()) }()
	}

	var bybitRT *bybitapp.Runtime
	if cfg.Bybit.Enabled {
		bybitRT, err = bybitapp.New(&cfg.Bybit)
		if err != nil {
			log.Fatalf("bybit init: %v", err)
		}
		defer bybitRT.Close()
		h.Bybit = bybitRT.Handlers
	}

	httpSrv := &http.Server{Addr: cfg.ListenAddr, Handler: server.Handler(cfg, h)}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if bybitRT != nil {
		go bybitRT.Warmup(ctx)
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()

	log.Printf("tinvest-mcp %s listening on %s (tinvest=%v sandbox=%v trading=%v | bybit=%v env=%s mode=%s)",
		server.Version, cfg.ListenAddr,
		cfg.TInvestEnabled, cfg.Sandbox, cfg.TradingEnabled,
		cfg.Bybit.Enabled, cfg.Bybit.Env, cfg.Bybit.Mode())
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-shutdownDone
}
