package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProbeHealthzAndWildcardNormalization(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer okSrv.Close()

	_, port, err := net.SplitHostPort(okSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// В контейнере LISTEN_ADDR обычно 0.0.0.0:<port>; пробник обязан сам
	// заменить wildcard-хост на 127.0.0.1:<port>.
	if err := probeHealthz("0.0.0.0:"+port, 2*time.Second); err != nil {
		t.Fatalf("probeHealthz with wildcard host failed: %v", err)
	}

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer badSrv.Close()

	if err := probeHealthz(badSrv.Listener.Addr().String(), 2*time.Second); err == nil {
		t.Fatal("expected error for 503 response")
	}
}

func TestProbeHealthzIPv6WildcardAndBypassesHTTPProxy(t *testing.T) {
	if got := normalizeProbeHost("::"); got != "::1" {
		t.Errorf("normalizeProbeHost(\"::\") = %q, want \"::1\"", got)
	}
	// Даже если на хосте задан HTTP_PROXY (например, для маршрутизации к брокеру),
	// локальный пробник не должен уходить во внешний прокси.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()

	if err := probeHealthz(okSrv.Listener.Addr().String(), 2*time.Second); err != nil {
		t.Fatalf("probeHealthz must bypass HTTP_PROXY, got: %v", err)
	}
}
