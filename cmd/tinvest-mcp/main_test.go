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
