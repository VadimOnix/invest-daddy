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

const signalsCheckTimeout = 25 * time.Second

type signalsErrorBody struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

func signalsCheckHandler(cfg *config.Config, h *mcptools.Handlers) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")

		ctx, cancel := context.WithTimeout(r.Context(), signalsCheckTimeout)
		defer cancel()

		res, err := h.CheckIntradaySignals(ctx)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			if r.Method != http.MethodHead {
				_ = json.NewEncoder(w).Encode(signalsErrorBody{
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

func dfaCheckHandler(cfg *config.Config, h *mcptools.Handlers) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")

		ctx, cancel := context.WithTimeout(r.Context(), signalsCheckTimeout)
		defer cancel()

		res, err := h.CheckDFASignals(ctx)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			if r.Method != http.MethodHead {
				_ = json.NewEncoder(w).Encode(signalsErrorBody{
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
	for _, s := range []string{cfg.MCPSecret, cfg.TokenRO, cfg.TokenTrade, cfg.TokenSandbox} {
		if s != "" && strings.Contains(msg, s) {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		}
	}
	return msg
}
