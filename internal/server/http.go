package server

import (
	"context"
	"encoding/json"
	"net/http"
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

		if h == nil || h.CL == nil {
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_ = json.NewEncoder(w).Encode(signalsErrorBody{OK: false, Error: "tinvest plugin is not enabled"})
			}
			return
		}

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

		if h == nil || h.CL == nil {
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_ = json.NewEncoder(w).Encode(signalsErrorBody{OK: false, Error: "tinvest plugin is not enabled"})
			}
			return
		}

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

func dividendCheckHandler(cfg *config.Config, h *mcptools.Handlers) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")

		if h == nil || h.CL == nil {
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_ = json.NewEncoder(w).Encode(signalsErrorBody{OK: false, Error: "tinvest plugin is not enabled"})
			}
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), signalsCheckTimeout)
		defer cancel()

		res, err := h.CheckDividendSignals(ctx)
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

func autopilotStatusHandler(h *mcptools.Handlers) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if h == nil || h.AutopilotStatus == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":               true,
				"dividend_enabled": false,
				"dfa_enabled":      false,
				"bybit_enabled":    false,
				"alerts":           []any{},
				"recent_events":    []any{},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(h.AutopilotStatus())
	})
}
