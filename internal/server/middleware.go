package server

import (
	"crypto/subtle"
	"net/http"
	"time"
)

// Auth пускает дальше только запросы с точным Authorization: Bearer <secret>.
// Всё остальное — 401 до какой-либо маршрутизации MCP.
func Auth(secret string, next http.Handler) http.Handler {
	want := []byte("Bearer " + secret)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if len(got) != len(want) || subtle.ConstantTimeCompare(got, want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// PostReadDeadline ограничивает время чтения тела коротких HTTP-запросов (POST/DELETE),
// не затрагивая долгоживущие GET SSE-соединения MCP.
func PostReadDeadline(timeout time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
		}
		next.ServeHTTP(w, r)
	})
}
