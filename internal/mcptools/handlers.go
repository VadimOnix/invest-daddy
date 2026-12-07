// Package mcptools — обработчики MCP-инструментов.
package mcptools

import (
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
	Bybit *BybitHandlers
}
