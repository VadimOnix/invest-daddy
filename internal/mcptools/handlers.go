// Package mcptools — обработчики MCP-инструментов.
package mcptools

import (
	"context"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/dividend"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

type paperOrder struct {
	out          OrderOut
	uid          string
	direction    string
	lots         int64
	sumRUB       float64
	cashReserved float64
	createdAt    time.Time
}

type Handlers struct {
	Cfg        *config.Config
	CL         *tinvest.Clients
	Cache      *instruments.Cache
	Risk       *risk.Engine
	Bybit      *BybitHandlers
	DivJournal      *dividend.JournalStore
	DivPaper        *dividend.PaperStore
	AutopilotStatus func() any       // опциональный поставщик статуса встроенного 24/7 автопилота
	Now             func() time.Time // опциональные часы для детерминированных тестов; nil -> time.Now

	tradeOnce sync.Once
	tradeSem  chan struct{}

	paperMu       sync.RWMutex
	paperOrders   map[string]paperOrder
	paperSeenKeys map[string]struct{}
}

// lockTrade сериализует путь "снапшот → риск-проверка → отправка брокеру →
// фиксация/откат" для post_limit_order и cancel_order с поддержкой отмены
// ожидания по ctx.Done().
func (h *Handlers) lockTrade(ctx context.Context) (func(), error) {
	h.tradeOnce.Do(func() {
		h.tradeSem = make(chan struct{}, 1)
	})
	select {
	case h.tradeSem <- struct{}{}:
		return func() { <-h.tradeSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// WaitIdle ждёт завершения текущей активной торговой операции (если она есть)
// до истечения ctx — вызывается при graceful shutdown до закрытия gRPC и аудита.
func (h *Handlers) WaitIdle(ctx context.Context) {
	if unlock, err := h.lockTrade(ctx); err == nil {
		unlock()
	}
}
