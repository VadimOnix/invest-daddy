package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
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
	healthcheck := flag.Bool("healthcheck", false, "run HTTP /healthz probe against LISTEN_ADDR and exit")
	flag.Parse()
	if *healthcheck {
		addr := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
		if addr == "" {
			addr = "127.0.0.1:8080"
		}
		if err := probeHealthz(addr, 3*time.Second); err != nil {
			log.Fatalf("healthcheck: %v", err)
		}
		return
	}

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

	// Прогрев кэша инструментов в фоне с конечным таймаутом: первый запрос
	// модели не платит за 4 последовательных сетевых вызова.
	go func() {
		warmupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := h.Cache.Ensure(warmupCtx); err != nil {
			log.Printf("instruments warmup: %v", err)
		}
	}()

	// Ротация audit.jsonl внешним logrotate: SIGHUP переоткрывает файл по пути.
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	go func() {
		for range hupCh {
			if err := audit.Reopen(); err != nil {
				log.Printf("audit reopen on SIGHUP failed: %v", err)
			} else {
				log.Printf("audit reopened on SIGHUP: %s", cfg.AuditLogFile)
			}
		}
	}()

	httpSrv := server.NewHTTPServer(cfg, h)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// shutdownDone закрывается только ПОСЛЕ того, как httpSrv.Shutdown реально
	// раздренировал in-flight запросы.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		signal.Stop(hupCh)
		close(hupCh)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()

	log.Printf("tinvest-mcp %s listening on %s (sandbox=%v, mode=%s)",
		server.Version, cfg.ListenAddr, cfg.Sandbox, cfg.Mode())
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-shutdownDone
}

// probeHealthz выполняет локальный HTTP-пробник /healthz (используется флагом
// -healthcheck внутри distroless-контейнера, где нет curl/wget/sh).
func probeHealthz(listenAddr string, timeout time.Duration) error {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("invalid listen addr %q: %w", listenAddr, err)
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	target := "http://" + net.JoinHostPort(host, port) + "/healthz"
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d from %s", resp.StatusCode, target)
	}
	return nil
}
