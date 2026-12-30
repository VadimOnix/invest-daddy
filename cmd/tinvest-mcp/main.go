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
	"sync"
	"syscall"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/autopilot"
	"github.com/VadimOnix/invest-daddy/internal/bybitapp"
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/dividend"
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

	h := &mcptools.Handlers{Cfg: cfg}
	var audit *risk.Audit

	if cfg.TInvestEnabled {
		cl, err := tinvest.Dial(cfg.Endpoint, cfg.AppName)
		if err != nil {
			log.Fatalf("dial %s: %v", cfg.Endpoint, err)
		}
		defer cl.Conn.Close()

		audit, err = risk.OpenAudit(cfg.AuditLogFile)
		if err != nil {
			log.Fatalf("audit: %v", err)
		}
		defer audit.Close()

		counters, err := risk.NewCounterStore(filepath.Join(cfg.CacheDir, "counters.json"))
		if err != nil {
			log.Fatalf("counters: %v", err)
		}
		dfaCounters, err := risk.NewCounterStore(filepath.Join(cfg.CacheDir, "dfa_counters.json"))
		if err != nil {
			log.Fatalf("dfa_counters: %v", err)
		}
		riskEng := risk.NewEngine(cfg, counters, audit)
		riskEng.AttachDFACounters(dfaCounters)

		h.CL = cl
		h.Cache = instruments.New(filepath.Join(cfg.CacheDir, "instruments.json"), 24*time.Hour, instruments.FetchAll(cl, cfg.ReadToken))
		h.Risk = riskEng
		divJournal, err := dividend.OpenJournal(filepath.Join(cfg.CacheDir, "dividend_journal.json"))
		if err != nil {
			log.Fatalf("dividend journal: %v", err)
		}
		divPaper, err := dividend.OpenPaperStore(filepath.Join(cfg.CacheDir, "dividend_paper.json"))
		if err != nil {
			log.Fatalf("dividend paper store: %v", err)
		}
		h.DivJournal = divJournal
		h.DivPaper = divPaper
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var bgWG sync.WaitGroup

	if h.Cache != nil {
		// Прогрев кэша инструментов T-Invest в фоне с конечным таймаутом и отменой при SIGTERM.
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			warmupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := h.Cache.Ensure(warmupCtx); err != nil && ctx.Err() == nil {
				log.Printf("instruments warmup: %v", err)
			}
		}()
	}

	if bybitRT != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			bybitRT.Warmup(ctx)
		}()
	}

	ap := autopilot.New(cfg, h, bybitRT)
	h.AutopilotStatus = func() any { return ap.Status() }
	if ap.Enabled() {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			ap.Run(ctx)
		}()
	}

	// Ротация audit.jsonl внешним logrotate: SIGHUP переоткрывает файл по пути.
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for range hupCh {
			if audit == nil {
				continue
			}
			if err := audit.Reopen(); err != nil {
				log.Printf("audit reopen on SIGHUP failed: %v", err)
			} else {
				log.Printf("audit reopened on SIGHUP: %s", cfg.AuditLogFile)
			}
		}
	}()

	httpSrv := server.NewHTTPServer(cfg, h)

	// shutdownDone закрывается только ПОСЛЕ того, как httpSrv.Shutdown и
	// активная торговая секция (WaitIdle) завершились — чтобы defer cl.Conn.Close(),
	// defer audit.Close() и defer bybitRT.Close() никогда не оборвали ордер посередине.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		signal.Stop(hupCh)
		close(hupCh)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
		h.WaitIdle(shutdownCtx)
	}()

	log.Printf("tinvest-mcp %s listening on %s (tinvest=%v sandbox=%v mode=%s dfa=%v | bybit=%v env=%s mode=%s | autopilot=div:%v,dfa:%v,bybit:%v,dry:%v)",
		server.Version, cfg.ListenAddr,
		cfg.TInvestEnabled, cfg.Sandbox, cfg.Mode(), cfg.DFATradingEnabled,
		cfg.Bybit.Enabled, cfg.Bybit.Env, cfg.Bybit.Mode(),
		cfg.DividendAutopilotEnabled, cfg.DFAAutopilotEnabled, cfg.BybitAutopilotEnabled, cfg.AutopilotDryRun)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-shutdownDone
	bgWG.Wait()
}

func normalizeProbeHost(host string) string {
	switch host {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::":
		return "::1"
	default:
		return host
	}
}

// probeHealthz выполняет локальный HTTP-пробник /healthz (используется флагом
// -healthcheck внутри distroless-контейнера, где нет curl/wget/sh), в обход
// любых переменных HTTP_PROXY окружения.
func probeHealthz(listenAddr string, timeout time.Duration) error {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("invalid listen addr %q: %w", listenAddr, err)
	}
	host = normalizeProbeHost(host)
	target := "http://" + net.JoinHostPort(host, port) + "/healthz"
	client := &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: nil},
	}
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
