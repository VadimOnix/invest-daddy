// Package server — сборка MCP-сервера и HTTP-обвязки.
package server

import (
	"net/http"
	"time"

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

	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		// Защита отключена осознанно: слушаем только 127.0.0.1, внешний периметр —
		// Cloudflare Access + Bearer-секрет (см. Auth в middleware.go). Без этого
		// SDK видит loopback-адрес TCP-соединения вместе с публичным Host-заголовком,
		// приходящим через Cloudflare Tunnel, трактует это как DNS rebinding и
		// отвечает 403 на любой (в т.ч. корректно аутентифицированный) запрос.
		DisableLocalhostProtection: true,
		// Ограничивает утечку сессий долгоживущего процесса: без TTL сессия
		// висела бы в памяти неограниченно долго после того, как клиент пропал.
		SessionTimeout: 30 * time.Minute,
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", Auth(cfg.MCPSecret, streamable))
	mux.Handle("/mcp/", Auth(cfg.MCPSecret, streamable))
	return mux
}
