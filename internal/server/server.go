// Package server — сборка MCP-сервера и HTTP-обвязки.
package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
)

// Version переопределяется при сборке через -ldflags "-X .../server.Version=...".
var Version = "0.1.0"

const defaultMaxBodyBytes = 1 << 20 // 1 MiB

// NewHTTPServer создаёт http.Server с безопасными таймаутами заголовков и idle
// соединений (без WriteTimeout, чтобы не рвать долгоживущие MCP SSE-стримы).
func NewHTTPServer(cfg *config.Config, h *mcptools.Handlers) *http.Server {
	return &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           Handler(cfg, h),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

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
	mcpProtected := Auth(cfg.MCPSecret, MaxBodyBytes(defaultMaxBodyBytes, streamable))
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpProtected)
	mux.Handle("/mcp/", mcpProtected)
	// /healthz — намеренно БЕЗ Auth: контейнерные healthcheck'и (Docker/Coolify)
	// не имеют доступа к MCP_SECRET. Тело ответа не должно нести ничего из cfg.
	mux.HandleFunc("/healthz", healthz)
	return mux
}

type healthzBody struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

// healthz — неаутентифицированный liveness-пробник. Отвечает только статикой
// (статус + версия сборки), никаких данных из config.Config.
func healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(healthzBody{Status: "ok", Version: Version})
}
