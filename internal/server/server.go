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

// Handler собирает полный HTTP-хендлер: /mcp, /signals/check, /dfa/check и
// /bybit/signals/check за auth-middleware + /healthz без авторизации.
func Handler(cfg *config.Config, h *mcptools.Handlers) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "tinvest-mcp", Version: Version}, nil)
	if h != nil && h.CL != nil {
		mcptools.RegisterRead(srv, h)
		mcptools.RegisterTrade(srv, h)
	}
	if h != nil && h.Bybit != nil {
		mcptools.RegisterBybit(srv, h.Bybit)
	}

	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		// Защита отключена осознанно: слушаем только 127.0.0.1, внешний периметр —
		// Cloudflare Access + Bearer-секрет (см. Auth в middleware.go). Без этого
		// SDK видит loopback-адрес TCP-соединения вместе с публичным Host-заголовком,
		// приходящим через Cloudflare Tunnel, трактует это как DNS rebinding и
		// отвечает 403 на любой (в т.ч. корректно аутентифицированный) запрос.
		DisableLocalhostProtection:   true,
		SessionTimeout:               30 * time.Minute,
		MaxRequestBodyBytes:          defaultMaxBodyBytes,
		PropagateRequestCancellation: true,
	})
	mcpProtected := Auth(cfg.MCPSecret, PostReadDeadline(30*time.Second, streamable))
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpProtected)
	mux.Handle("/mcp/", mcpProtected)
	// /signals/check, /dividend/check, /dfa/check и /bybit/signals/check — закрыты тем же
	// constant-time Bearer <MCP_SECRET>, что и /mcp (fail-closed: без валидного секрета — 401).
	mux.Handle("/signals/check", Auth(cfg.MCPSecret, signalsCheckHandler(cfg, h)))
	mux.Handle("/dividend/check", Auth(cfg.MCPSecret, dividendCheckHandler(cfg, h)))
	mux.Handle("/dfa/check", Auth(cfg.MCPSecret, dfaCheckHandler(cfg, h)))
	mux.Handle("/bybit/signals/check", Auth(cfg.MCPSecret, bybitSignalsCheckHandler(cfg, h)))
	mux.Handle("/autopilot/status", Auth(cfg.MCPSecret, autopilotStatusHandler(h)))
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
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = json.NewEncoder(w).Encode(healthzBody{Status: "ok", Version: Version})
}
