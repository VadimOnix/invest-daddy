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

	h := &mcptools.Handlers{
		Cfg:   cfg,
		CL:    cl,
		Cache: instruments.New(filepath.Join(cfg.CacheDir, "instruments.json"), 24*time.Hour, instruments.FetchAll(cl, cfg.ReadToken)),
		Risk:  risk.NewEngine(cfg, counters, audit),
	}

	httpSrv := &http.Server{Addr: cfg.ListenAddr, Handler: server.Handler(cfg, h)}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpSrv.Shutdown(shutdownCtx)
	}()

	log.Printf("tinvest-mcp %s listening on %s (sandbox=%v, trading=%v)",
		server.Version, cfg.ListenAddr, cfg.Sandbox, cfg.TradingEnabled)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
