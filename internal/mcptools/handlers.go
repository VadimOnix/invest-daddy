// Package mcptools — обработчики MCP-инструментов.
package mcptools

import (
	"sync"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

type Handlers struct {
	Cfg   *config.Config
	CL    *tinvest.Clients
	Cache *instruments.Cache
	Risk  *risk.Engine

	// tradeMu сериализует путь "снапшот → риск-проверка → отправка брокеру →
	// фиксация/откат" для post_limit_order и cancel_order в рамках экземпляра
	// сервера (без глобального состояния между параллельными тестами).
	tradeMu sync.Mutex
}
