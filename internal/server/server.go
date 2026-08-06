// Package server — сборка MCP-сервера и HTTP-обвязки.
package server

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
)

const Version = "0.1.0"

// Handler собирает полный HTTP-хендлер: /mcp за auth-middleware.
func Handler(cfg *config.Config, h *mcptools.Handlers) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "tinvest-mcp", Version: Version}, nil)
	mcptools.RegisterRead(srv, h)
	mcptools.RegisterTrade(srv, h)

	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", Auth(cfg.MCPSecret, streamable))
	mux.Handle("/mcp/", Auth(cfg.MCPSecret, streamable))
	return mux
}
