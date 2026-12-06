package server

import (
	"crypto/subtle"
	"net/http"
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

// MaxBodyBytes ограничивает максимальный размер входящего HTTP-тела для защиты
// от исчерпания памяти большими JSON-RPC запросами.
func MaxBodyBytes(limit int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}
