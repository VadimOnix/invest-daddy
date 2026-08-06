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

	// Прогрев кэша инструментов в фоне: первый реальный запрос модели не должен
	// платить за 4 последовательных сетевых вызова (Shares/Bonds/Etfs/Currencies).
	// Ensure сам координирует конкуренцию с этим прогревом (см. internal/instruments) —
	// параллельный вызов из обработчика не запустит fetch повторно.
	go func() { _ = h.Cache.Ensure(context.Background()) }()

	httpSrv := &http.Server{Addr: cfg.ListenAddr, Handler: server.Handler(cfg, h)}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// shutdownDone закрывается только ПОСЛЕ того, как httpSrv.Shutdown реально
	// раздренировал in-flight запросы. Без join на нём main() мог бы вернуться
	// сразу, как только ListenAndServe отпускает listener (что происходит в тот
	// момент, когда Shutdown его закрывает, а не когда он закончил ждать активные
	// соединения) — это оборвало бы обработчики на середине, вплоть до
	// PostLimitOrder между отправкой брокеру и записью ответа в аудит.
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

	log.Printf("tinvest-mcp %s listening on %s (sandbox=%v, trading=%v)",
		server.Version, cfg.ListenAddr, cfg.Sandbox, cfg.TradingEnabled)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-shutdownDone
}
