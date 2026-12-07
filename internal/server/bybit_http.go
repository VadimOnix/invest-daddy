package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
)

const bybitSignalsTimeout = 30 * time.Second

type bybitErrorBody struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

func bybitSignalsCheckHandler(cfg *config.Config, h *mcptools.Handlers) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")

		if h == nil || h.Bybit == nil {
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_ = json.NewEncoder(w).Encode(bybitErrorBody{OK: false, Error: "bybit plugin is not enabled"})
			}
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), bybitSignalsTimeout)
		defer cancel()

		res, err := h.Bybit.CheckBybitSignals(ctx)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			if r.Method != http.MethodHead {
				_ = json.NewEncoder(w).Encode(bybitErrorBody{
					OK:    false,
					Error: redactSecrets(err.Error(), cfg),
				})
			}
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	})
}

func redactSecrets(msg string, cfg *config.Config) string {
	if cfg == nil || msg == "" {
		return msg
	}
	secrets := []string{
		cfg.MCPSecret, cfg.TokenRO, cfg.TokenTrade, cfg.TokenSandbox,
		cfg.Bybit.APIKeyRO, cfg.Bybit.APISecretRO,
		cfg.Bybit.APIKeyTrade, cfg.Bybit.APISecretTrade,
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(msg, s) {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		}
	}
	return msg
}
