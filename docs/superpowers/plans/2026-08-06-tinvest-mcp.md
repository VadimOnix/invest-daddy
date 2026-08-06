# T-Invest MCP Server Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers-extended-cc:subagent-driven-development (recommended) or superpowers-extended-cc:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Go MCP-сервер (streamable-http, 127.0.0.1:8080) для T-Invest API: чтение портфелей + лимитная торговля строго на одном счёте, с серверными риск-лимитами.

**Architecture:** Один gRPC-conn к `invest-public-api.tbank.ru:443` (или sandbox-хосту), токен подставляется per-call через metadata. Слои: `config` → `tinvest` (транспорт) → `instruments` (кэш) / `risk` (лимиты+аудит) → `mcptools` (обработчики) → `server` (auth middleware + streamable HTTP). Тесты — против fake gRPC-сервера на bufconn.

**Tech Stack:** Go (toolchain ≥1.25 автоскачается), `github.com/modelcontextprotocol/go-sdk@v1.7.0`, `github.com/russianinvestments/invest-api-go-sdk/proto@v1.40.1` (пакет `investapi`), `google.golang.org/grpc`, `github.com/google/uuid`.

**User decisions (already made):** спека пользователя от 2026-08-06 (см. `docs/superpowers/specs/2026-08-06-tinvest-mcp-design.md`): два токена RO/TRADE; `ALLOWED_TRADE_ACCOUNT_ID` — проверка на входе в handler; `MCP_SECRET` в заголовке; только лимитные заявки; шорты/маржа запрещены; лимиты из раздела 5 спеки; кэш справочника JSON+TTL 24ч; `{units,nano}`→float в одном хелпере; идемпотентный `order_id`; этап 0 — песочница.

**Известный подводный камень зависимостей:** proxy.golang.org отдаёт 404 на lowercase-путь `russianinvestments` (в старых тегах модуль объявлял路径 с большой буквы). Решение: `GOPRIVATE='github.com/russianinvestments/*'` при `go get` — идёт напрямую в VCS, минуя proxy и sumdb. Проверено: `v1.40.1` ставится.

---

## File Structure

```
cmd/tinvest-mcp/main.go            — wiring, graceful shutdown
cmd/sandbox-bootstrap/main.go      — открыть+пополнить счёт в песочнице (этап 0)
internal/config/config.go|_test.go — env, валидация, kill switch, выбор токена
internal/tinvest/money.go|_test.go — {units,nano} ⇄ float64
internal/tinvest/client.go|_test.go— Dial, WithToken, retry-интерцептор, x-app-name
internal/tinvest/tinvesttest/fake.go — fake gRPC (bufconn) для всех тестов
internal/instruments/cache.go|_test.go — JSON-кэш справочника, резолвер
internal/risk/audit.go|counters.go|engine.go|*_test.go — аудит JSONL, дневные счётчики, лимиты
internal/mcptools/read.go|trade.go|*_test.go — MCP-инструменты
internal/server/middleware.go|server.go|*_test.go — auth, streamable HTTP
deploy/systemd/tinvest-mcp.service, deploy/cloudflared/config.yml
scripts/sandbox_smoke.sh, .env.example, Makefile
```

Общий принцип TDD: в каждой задаче сначала тест (RED), затем минимальная реализация (GREEN), затем коммит. Все команды из корня репозитория.

---

### Task 1: Bootstrap модуля и зависимостей

**Goal:** Компилирующийся модуль со всеми зависимостями и smoke-проверкой символов обоих SDK.

**Files:**
- Create: `go.mod`, `go.sum`, `internal/tinvest/depscheck_test.go`, `Makefile`, `.env.example`

**Acceptance Criteria:**
- [ ] `go build ./...` зелёный
- [ ] `go test ./...` зелёный (depscheck компилируется и проходит)
- [ ] в `go.mod`: mcp go-sdk v1.7.0, invest-api-go-sdk v1.40.1

**Verify:** `go test ./... && go build ./...` → ok

**Steps:**

- [ ] **Step 1: Инициализация модуля и зависимостей**

```bash
go mod init github.com/VadimOnix/invest-daddy
go get github.com/modelcontextprotocol/go-sdk@v1.7.0
GOPRIVATE='github.com/russianinvestments/*' go get github.com/russianinvestments/invest-api-go-sdk/proto@v1.40.1
go get google.golang.org/grpc@latest github.com/google/uuid@latest
```

Если второй `go get` падает на checksum — повторить с `GONOSUMDB='github.com/russianinvestments/*' GOFLAGS=-mod=mod`.

- [ ] **Step 2: Smoke-тест символов SDK**

`internal/tinvest/depscheck_test.go`:

```go
package tinvest

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

// Компилируемость ключевых символов обоих SDK. Файл удаляется в Task 4.
func TestDeps(t *testing.T) {
	_ = investapi.NewUsersServiceClient
	_ = investapi.NewOperationsServiceClient
	_ = investapi.NewInstrumentsServiceClient
	_ = investapi.NewMarketDataServiceClient
	_ = investapi.NewOrdersServiceClient
	_ = investapi.NewSandboxServiceClient
	_ = investapi.OrderType_ORDER_TYPE_LIMIT
	_ = investapi.OrderDirection_ORDER_DIRECTION_BUY
	_ = mcp.NewServer
	_ = mcp.NewStreamableHTTPHandler
	var _ *investapi.PostOrderRequest
	var _ *investapi.MoneyValue
}
```

- [ ] **Step 3: Makefile и .env.example**

`Makefile`:

```makefile
BINARY=bin/tinvest-mcp

.PHONY: build test lint clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BINARY) ./cmd/tinvest-mcp
test:
	go test ./...
lint:
	staticcheck ./... || true
clean:
	rm -rf bin
```

`.env.example`:

```bash
# --- MCP ---
MCP_SECRET=change-me-long-random-64-chars
LISTEN_ADDR=127.0.0.1:8080
# --- T-Invest tokens (НИКОГДА не коммитить реальные) ---
TINVEST_TOKEN_RO=
TINVEST_TOKEN_TRADE=
TINVEST_TOKEN_SANDBOX=
TINVEST_SANDBOX=true
# TINVEST_ENDPOINT=            # переопределение эндпоинта, обычно не нужно
# --- Trading guard ---
ALLOWED_TRADE_ACCOUNT_ID=
TRADING_ENABLED=false
KILL_SWITCH_FILE=./data/killswitch
INSTRUMENT_WHITELIST=          # запятая: uid или тикеры; пусто = торговля запрещена
MAX_ORDER_RUB=10000
MAX_POSITION_SHARE=0.10
MAX_ORDERS_PER_DAY=10
MAX_TURNOVER_PER_DAY=50000
# --- Data ---
CACHE_DIR=./data
AUDIT_LOG_FILE=./data/audit.jsonl
```

- [ ] **Step 4: Проверка и коммит**

Run: `go test ./... && go build ./...`
Expected: PASS, сборка без ошибок.

```bash
git add go.mod go.sum internal/tinvest/depscheck_test.go Makefile .env.example
git commit -m "feat: bootstrap Go module with MCP and T-Invest SDKs"
```

---

### Task 2: Конвертация денег (money helpers)

**Goal:** Единственное место конвертации `{units,nano}` ⇄ float64.

**Files:**
- Create: `internal/tinvest/money.go`
- Test: `internal/tinvest/money_test.go`

**Acceptance Criteria:**
- [ ] `MoneyToFloat`/`QuotationToFloat`: nil → 0; отрицательные значения корректны
- [ ] `FloatToQuotation` округляет до наносов и переносит 1e9 в units

**Verify:** `go test ./internal/tinvest/ -run TestMoney -v` → PASS

**Steps:**

- [ ] **Step 1: Тест (RED)**

`internal/tinvest/money_test.go`:

```go
package tinvest

import (
	"testing"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

func TestMoneyToFloat(t *testing.T) {
	cases := []struct {
		name string
		in   *investapi.MoneyValue
		want float64
	}{
		{"nil", nil, 0},
		{"plain", &investapi.MoneyValue{Currency: "rub", Units: 123, Nano: 450_000_000}, 123.45},
		{"negative", &investapi.MoneyValue{Units: -1, Nano: -500_000_000}, -1.5},
		{"nano only", &investapi.MoneyValue{Units: 0, Nano: 1}, 1e-9},
	}
	for _, c := range cases {
		if got := MoneyToFloat(c.in); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestQuotationRoundtrip(t *testing.T) {
	for _, v := range []float64{0, 123.45, -1.5, 250.7, 0.000000001} {
		q := FloatToQuotation(v)
		if got := QuotationToFloat(q); got != v {
			t.Errorf("roundtrip %v: got %v (units=%d nano=%d)", v, got, q.Units, q.Nano)
		}
	}
}

func TestFloatToQuotationCarry(t *testing.T) {
	q := FloatToQuotation(1.9999999999) // nano округлится к 1e9 → перенос
	if q.Units != 2 || q.Nano != 0 {
		t.Errorf("carry failed: units=%d nano=%d", q.Units, q.Nano)
	}
}
```

- [ ] **Step 2: Запуск — убедиться в падении**

Run: `go test ./internal/tinvest/ -run 'TestMoney|TestQuotation|TestFloatToQuotation' -v`
Expected: FAIL (undefined: MoneyToFloat)

- [ ] **Step 3: Реализация (GREEN)**

`internal/tinvest/money.go`:

```go
package tinvest

import (
	"math"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

func MoneyToFloat(m *investapi.MoneyValue) float64 {
	if m == nil {
		return 0
	}
	return float64(m.GetUnits()) + float64(m.GetNano())/1e9
}

func QuotationToFloat(q *investapi.Quotation) float64 {
	if q == nil {
		return 0
	}
	return float64(q.GetUnits()) + float64(q.GetNano())/1e9
}

func FloatToQuotation(v float64) *investapi.Quotation {
	units := math.Trunc(v)
	nano := math.Round((v - units) * 1e9)
	switch {
	case nano >= 1e9:
		units++
		nano -= 1e9
	case nano <= -1e9:
		units--
		nano += 1e9
	}
	return &investapi.Quotation{Units: int64(units), Nano: int32(nano)}
}
```

- [ ] **Step 4: Тесты зелёные, коммит**

Run: `go test ./internal/tinvest/ -v`
Expected: PASS

```bash
git add internal/tinvest/money.go internal/tinvest/money_test.go
git commit -m "feat: money conversion helpers for {units,nano}"
```

---

### Task 3: Конфигурация из env

**Goal:** Загрузка и валидация всей конфигурации; выбор токена/эндпоинта; kill switch.

**Files:**
- Create: `internal/config/config.go`
- Test: `internal/config/config_test.go`

**Acceptance Criteria:**
- [ ] обязательны: `MCP_SECRET` (≥32 симв.), RO-токен (или sandbox-токен при `TINVEST_SANDBOX=true`)
- [ ] `TRADING_ENABLED=true` требует TRADE-токен и `ALLOWED_TRADE_ACCOUNT_ID`
- [ ] пустой `INSTRUMENT_WHITELIST` ⇒ `TradingAllowed()` = false ("whitelist empty")
- [ ] существующий `KILL_SWITCH_FILE` ⇒ `TradingAllowed()` = false
- [ ] sandbox=true ⇒ endpoint `sandbox-invest-public-api.tbank.ru:443`, токены = sandbox

**Verify:** `go test ./internal/config/ -v` → PASS

**Steps:**

- [ ] **Step 1: Тест (RED)**

`internal/config/config_test.go`:

```go
package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func valid() map[string]string {
	return map[string]string{
		"MCP_SECRET":       strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO": "t.ro",
	}
}

func TestLoadMinimal(t *testing.T) {
	c, err := Load(env(valid()))
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != "127.0.0.1:8080" {
		t.Errorf("default addr: %s", c.ListenAddr)
	}
	if c.Endpoint != "invest-public-api.tbank.ru:443" {
		t.Errorf("endpoint: %s", c.Endpoint)
	}
	if c.TradingEnabled {
		t.Error("trading must default to false")
	}
	if c.ReadToken() != "t.ro" {
		t.Errorf("read token: %s", c.ReadToken())
	}
}

func TestSecretRequired(t *testing.T) {
	m := valid()
	m["MCP_SECRET"] = "short"
	if _, err := Load(env(m)); err == nil {
		t.Fatal("want error for short secret")
	}
	delete(m, "MCP_SECRET")
	if _, err := Load(env(m)); err == nil {
		t.Fatal("want error for missing secret")
	}
}

func TestSandboxSwitchesEndpointAndToken(t *testing.T) {
	m := valid()
	delete(m, "TINVEST_TOKEN_RO")
	m["TINVEST_SANDBOX"] = "true"
	m["TINVEST_TOKEN_SANDBOX"] = "t.sb"
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.Endpoint != "sandbox-invest-public-api.tbank.ru:443" {
		t.Errorf("endpoint: %s", c.Endpoint)
	}
	if c.ReadToken() != "t.sb" || c.TradeToken() != "t.sb" {
		t.Error("sandbox must use sandbox token for both")
	}
}

func TestTradingRequiresTokenAccountWhitelist(t *testing.T) {
	m := valid()
	m["TRADING_ENABLED"] = "true"
	if _, err := Load(env(m)); err == nil {
		t.Fatal("want error: no trade token / account")
	}
	m["TINVEST_TOKEN_TRADE"] = "t.trade"
	m["ALLOWED_TRADE_ACCOUNT_ID"] = "acc-1"
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	ok, reason := c.TradingAllowed()
	if ok || !strings.Contains(reason, "whitelist") {
		t.Errorf("empty whitelist must block trading, got ok=%v reason=%q", ok, reason)
	}
	m["INSTRUMENT_WHITELIST"] = "SBER, uid-123"
	c, _ = Load(env(m))
	if ok, _ := c.TradingAllowed(); !ok {
		t.Error("trading must be allowed now")
	}
	if !c.InWhitelist("SBER") || !c.InWhitelist("uid-123") || c.InWhitelist("GAZP") {
		t.Error("whitelist parsing broken")
	}
}

func TestKillSwitch(t *testing.T) {
	dir := t.TempDir()
	ks := filepath.Join(dir, "stop")
	m := valid()
	m["TRADING_ENABLED"] = "true"
	m["TINVEST_TOKEN_TRADE"] = "t"
	m["ALLOWED_TRADE_ACCOUNT_ID"] = "a"
	m["INSTRUMENT_WHITELIST"] = "SBER"
	m["KILL_SWITCH_FILE"] = ks
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.TradingAllowed(); !ok {
		t.Fatal("no file yet — trading allowed")
	}
	os.WriteFile(ks, nil, 0o644)
	if ok, reason := c.TradingAllowed(); ok || !strings.Contains(reason, "kill switch") {
		t.Errorf("kill switch must block, got ok=%v reason=%q", ok, reason)
	}
}

func TestLimitsParsing(t *testing.T) {
	m := valid()
	m["MAX_ORDER_RUB"] = "5000.5"
	m["MAX_POSITION_SHARE"] = "0.2"
	m["MAX_ORDERS_PER_DAY"] = "7"
	m["MAX_TURNOVER_PER_DAY"] = "30000"
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxOrderRUB != 5000.5 || c.MaxPositionShare != 0.2 || c.MaxOrdersPerDay != 7 || c.MaxTurnoverPerDay != 30000 {
		t.Errorf("limits: %+v", c)
	}
	m["MAX_ORDER_RUB"] = "abc"
	if _, err := Load(env(m)); err == nil {
		t.Fatal("want parse error")
	}
}
```

- [ ] **Step 2: Запуск — FAIL**

Run: `go test ./internal/config/ -v`
Expected: FAIL (undefined: Load)

- [ ] **Step 3: Реализация (GREEN)**

`internal/config/config.go`:

```go
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	prodEndpoint    = "invest-public-api.tbank.ru:443"
	sandboxEndpoint = "sandbox-invest-public-api.tbank.ru:443"
)

type Config struct {
	ListenAddr string
	MCPSecret  string

	Endpoint     string
	Sandbox      bool
	TokenRO      string
	TokenTrade   string
	TokenSandbox string

	AllowedTradeAccountID string
	TradingEnabled        bool
	KillSwitchFile        string
	Whitelist             map[string]struct{}

	MaxOrderRUB       float64
	MaxPositionShare  float64
	MaxOrdersPerDay   int
	MaxTurnoverPerDay float64

	CacheDir     string
	AuditLogFile string
	AppName      string
}

// Load читает конфигурацию через getenv (инъекция для тестов: обычно os.Getenv).
func Load(getenv func(string) string) (*Config, error) {
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	c := &Config{
		ListenAddr:            get("LISTEN_ADDR", "127.0.0.1:8080"),
		MCPSecret:             strings.TrimSpace(getenv("MCP_SECRET")),
		Sandbox:               get("TINVEST_SANDBOX", "false") == "true",
		TokenRO:               strings.TrimSpace(getenv("TINVEST_TOKEN_RO")),
		TokenTrade:            strings.TrimSpace(getenv("TINVEST_TOKEN_TRADE")),
		TokenSandbox:          strings.TrimSpace(getenv("TINVEST_TOKEN_SANDBOX")),
		AllowedTradeAccountID: strings.TrimSpace(getenv("ALLOWED_TRADE_ACCOUNT_ID")),
		TradingEnabled:        get("TRADING_ENABLED", "false") == "true",
		KillSwitchFile:        get("KILL_SWITCH_FILE", "./data/killswitch"),
		CacheDir:              get("CACHE_DIR", "./data"),
		AuditLogFile:          get("AUDIT_LOG_FILE", "./data/audit.jsonl"),
		AppName:               get("TINVEST_APP_NAME", "VadimOnix.invest-daddy"),
		Whitelist:             map[string]struct{}{},
	}
	c.Endpoint = get("TINVEST_ENDPOINT", map[bool]string{true: sandboxEndpoint, false: prodEndpoint}[c.Sandbox])

	for _, item := range strings.Split(getenv("INSTRUMENT_WHITELIST"), ",") {
		if s := strings.TrimSpace(item); s != "" {
			c.Whitelist[s] = struct{}{}
		}
	}

	var err error
	if c.MaxOrderRUB, err = parseFloat(get("MAX_ORDER_RUB", "10000"), "MAX_ORDER_RUB"); err != nil {
		return nil, err
	}
	if c.MaxPositionShare, err = parseFloat(get("MAX_POSITION_SHARE", "0.10"), "MAX_POSITION_SHARE"); err != nil {
		return nil, err
	}
	if c.MaxTurnoverPerDay, err = parseFloat(get("MAX_TURNOVER_PER_DAY", "50000"), "MAX_TURNOVER_PER_DAY"); err != nil {
		return nil, err
	}
	if c.MaxOrdersPerDay, err = strconv.Atoi(get("MAX_ORDERS_PER_DAY", "10")); err != nil {
		return nil, fmt.Errorf("MAX_ORDERS_PER_DAY: %w", err)
	}

	if len(c.MCPSecret) < 32 {
		return nil, fmt.Errorf("MCP_SECRET must be set and at least 32 chars")
	}
	if c.Sandbox {
		if c.TokenSandbox == "" {
			return nil, fmt.Errorf("TINVEST_SANDBOX=true requires TINVEST_TOKEN_SANDBOX")
		}
	} else if c.TokenRO == "" {
		return nil, fmt.Errorf("TINVEST_TOKEN_RO is required")
	}
	if c.TradingEnabled {
		if c.TradeToken() == "" {
			return nil, fmt.Errorf("TRADING_ENABLED requires a trade token")
		}
		if c.AllowedTradeAccountID == "" {
			return nil, fmt.Errorf("TRADING_ENABLED requires ALLOWED_TRADE_ACCOUNT_ID")
		}
	}
	return c, nil
}

func parseFloat(s, name string) (float64, error) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

func (c *Config) ReadToken() string {
	if c.Sandbox {
		return c.TokenSandbox
	}
	return c.TokenRO
}

func (c *Config) TradeToken() string {
	if c.Sandbox {
		return c.TokenSandbox
	}
	return c.TokenTrade
}

func (c *Config) InWhitelist(idOrTicker string) bool {
	_, ok := c.Whitelist[idOrTicker]
	return ok
}

// TradingAllowed — динамические условия (вызывается на каждый торговый запрос).
func (c *Config) TradingAllowed() (bool, string) {
	if !c.TradingEnabled {
		return false, "trading disabled by TRADING_ENABLED"
	}
	if len(c.Whitelist) == 0 {
		return false, "instrument whitelist is empty"
	}
	if _, err := os.Stat(c.KillSwitchFile); err == nil {
		return false, "kill switch file present: " + c.KillSwitchFile
	}
	return true, ""
}
```

- [ ] **Step 4: Тесты зелёные, коммит**

Run: `go test ./internal/config/ -v`
Expected: PASS

```bash
git add internal/config/
git commit -m "feat: env config with validation, kill switch, token selection"
```

---

### Task 4: gRPC-клиент: Dial, WithToken, retry, fake-сервер

**Goal:** Транспортный слой: одно gRPC-соединение, токен per-call, ретраи на 429, x-app-name; переиспользуемый fake для всех последующих тестов.

**Files:**
- Create: `internal/tinvest/client.go`, `internal/tinvest/tinvesttest/fake.go`
- Delete: `internal/tinvest/depscheck_test.go`
- Test: `internal/tinvest/client_test.go`

**Acceptance Criteria:**
- [ ] `WithToken(ctx, "abc")` даёт заголовок `authorization: Bearer abc` на fake-сервере
- [ ] `x-app-name` присутствует в metadata
- [ ] `ResourceExhausted` ретраится (макс. 3 попытки) для read-методов; `PostOrder` не ретраится
- [ ] `NewClients(conn)` собирает все 6 сервисных клиентов

**Verify:** `go test ./internal/tinvest/... -v` → PASS

**Steps:**

- [ ] **Step 1: Fake gRPC-сервер (инфраструктура тестов)**

`internal/tinvest/tinvesttest/fake.go`:

```go
// Package tinvesttest — fake gRPC-бэкенд T-Invest API поверх bufconn.
package tinvesttest

import (
	"context"
	"net"
	"sync"
	"testing"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

type Fake struct {
	investapi.UnimplementedUsersServiceServer
	investapi.UnimplementedOperationsServiceServer
	investapi.UnimplementedInstrumentsServiceServer
	investapi.UnimplementedMarketDataServiceServer
	investapi.UnimplementedOrdersServiceServer
	investapi.UnimplementedSandboxServiceServer

	mu       sync.Mutex
	LastMD   metadata.MD // metadata последнего вызова
	Calls    map[string]int

	GetAccountsFunc    func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error)
	GetPortfolioFunc   func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error)
	GetPositionsFunc   func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error)
	GetOpsByCursorFunc func(context.Context, *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error)
	GetLastPricesFunc  func(context.Context, *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error)
	SharesFunc         func(context.Context, *investapi.InstrumentsRequest) (*investapi.SharesResponse, error)
	BondsFunc          func(context.Context, *investapi.InstrumentsRequest) (*investapi.BondsResponse, error)
	EtfsFunc           func(context.Context, *investapi.InstrumentsRequest) (*investapi.EtfsResponse, error)
	CurrenciesFunc     func(context.Context, *investapi.InstrumentsRequest) (*investapi.CurrenciesResponse, error)
	BondByFunc         func(context.Context, *investapi.InstrumentRequest) (*investapi.BondResponse, error)
	GetBondCouponsFunc func(context.Context, *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error)
	PostOrderFunc      func(context.Context, *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error)
	CancelOrderFunc    func(context.Context, *investapi.CancelOrderRequest) (*investapi.CancelOrderResponse, error)
	GetOrdersFunc      func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error)
	GetOrderStateFunc  func(context.Context, *investapi.GetOrderStateRequest) (*investapi.OrderState, error)
}

func (f *Fake) record(ctx context.Context, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		f.LastMD = md
	}
	if f.Calls == nil {
		f.Calls = map[string]int{}
	}
	f.Calls[name]++
}

// CallCount — потокобезопасное чтение счётчика вызовов.
func (f *Fake) CallCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Calls[name]
}

// Auth — значение authorization из последнего вызова.
func (f *Fake) Auth() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v := f.LastMD.Get("authorization"); len(v) > 0 {
		return v[0]
	}
	return ""
}

func (f *Fake) GetAccounts(ctx context.Context, r *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
	f.record(ctx, "GetAccounts")
	return f.GetAccountsFunc(ctx, r)
}
func (f *Fake) GetPortfolio(ctx context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
	f.record(ctx, "GetPortfolio")
	return f.GetPortfolioFunc(ctx, r)
}
func (f *Fake) GetPositions(ctx context.Context, r *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
	f.record(ctx, "GetPositions")
	return f.GetPositionsFunc(ctx, r)
}
func (f *Fake) GetOperationsByCursor(ctx context.Context, r *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
	f.record(ctx, "GetOperationsByCursor")
	return f.GetOpsByCursorFunc(ctx, r)
}
func (f *Fake) GetLastPrices(ctx context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
	f.record(ctx, "GetLastPrices")
	return f.GetLastPricesFunc(ctx, r)
}
func (f *Fake) Shares(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.SharesResponse, error) {
	f.record(ctx, "Shares")
	return f.SharesFunc(ctx, r)
}
func (f *Fake) Bonds(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.BondsResponse, error) {
	f.record(ctx, "Bonds")
	return f.BondsFunc(ctx, r)
}
func (f *Fake) Etfs(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.EtfsResponse, error) {
	f.record(ctx, "Etfs")
	return f.EtfsFunc(ctx, r)
}
func (f *Fake) Currencies(ctx context.Context, r *investapi.InstrumentsRequest) (*investapi.CurrenciesResponse, error) {
	f.record(ctx, "Currencies")
	return f.CurrenciesFunc(ctx, r)
}
func (f *Fake) BondBy(ctx context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
	f.record(ctx, "BondBy")
	return f.BondByFunc(ctx, r)
}
func (f *Fake) GetBondCoupons(ctx context.Context, r *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error) {
	f.record(ctx, "GetBondCoupons")
	return f.GetBondCouponsFunc(ctx, r)
}
func (f *Fake) PostOrder(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
	f.record(ctx, "PostOrder")
	return f.PostOrderFunc(ctx, r)
}
func (f *Fake) CancelOrder(ctx context.Context, r *investapi.CancelOrderRequest) (*investapi.CancelOrderResponse, error) {
	f.record(ctx, "CancelOrder")
	return f.CancelOrderFunc(ctx, r)
}
func (f *Fake) GetOrders(ctx context.Context, r *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
	f.record(ctx, "GetOrders")
	return f.GetOrdersFunc(ctx, r)
}
func (f *Fake) GetOrderState(ctx context.Context, r *investapi.GetOrderStateRequest) (*investapi.OrderState, error) {
	f.record(ctx, "GetOrderState")
	return f.GetOrderStateFunc(ctx, r)
}

// Start поднимает fake на bufconn и возвращает подключённый *grpc.ClientConn.
// dialOpts позволяет прокинуть интерцепторы боевого клиента.
func (f *Fake) Start(t *testing.T, dialOpts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	investapi.RegisterUsersServiceServer(srv, f)
	investapi.RegisterOperationsServiceServer(srv, f)
	investapi.RegisterInstrumentsServiceServer(srv, f)
	investapi.RegisterMarketDataServiceServer(srv, f)
	investapi.RegisterOrdersServiceServer(srv, f)
	investapi.RegisterSandboxServiceServer(srv, f)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	opts := append([]grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}, dialOpts...)
	conn, err := grpc.NewClient("passthrough:///bufnet", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}
```

- [ ] **Step 2: Тест клиента (RED)**

`internal/tinvest/client_test.go`:

```go
package tinvest_test

import (
	"context"
	"testing"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newClients(t *testing.T, f *tinvesttest.Fake) *tinvest.Clients {
	conn := f.Start(t, tinvest.DialOptions("test-app")...)
	return tinvest.NewClients(conn)
}

func TestWithTokenAndAppName(t *testing.T) {
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			return &investapi.GetAccountsResponse{}, nil
		},
	}
	cl := newClients(t, f)
	_, err := cl.Users.GetAccounts(tinvest.WithToken(context.Background(), "tok-1"), &investapi.GetAccountsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Auth(); got != "Bearer tok-1" {
		t.Errorf("auth header: %q", got)
	}
	if v := f.LastMD.Get("x-app-name"); len(v) == 0 || v[0] != "test-app" {
		t.Errorf("x-app-name: %v", v)
	}
}

func TestRetryOnResourceExhausted(t *testing.T) {
	n := 0
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			n++
			if n == 1 {
				return nil, status.Error(codes.ResourceExhausted, "rate limit")
			}
			return &investapi.GetAccountsResponse{}, nil
		},
	}
	cl := newClients(t, f)
	if _, err := cl.Users.GetAccounts(context.Background(), &investapi.GetAccountsRequest{}); err != nil {
		t.Fatalf("retry must succeed: %v", err)
	}
	if n != 2 {
		t.Errorf("calls: %d, want 2", n)
	}
}

func TestPostOrderNotRetried(t *testing.T) {
	f := &tinvesttest.Fake{
		PostOrderFunc: func(context.Context, *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
			return nil, status.Error(codes.ResourceExhausted, "rate limit")
		},
	}
	cl := newClients(t, f)
	_, err := cl.Orders.PostOrder(context.Background(), &investapi.PostOrderRequest{})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("want ResourceExhausted, got %v", err)
	}
	if f.CallCount("PostOrder") != 1 {
		t.Errorf("PostOrder calls: %d, want 1 (no retry)", f.CallCount("PostOrder"))
	}
}
```

- [ ] **Step 3: Запуск — FAIL**

Run: `go test ./internal/tinvest/... -v`
Expected: FAIL (undefined: DialOptions, NewClients, WithToken)

- [ ] **Step 4: Реализация (GREEN)**

`internal/tinvest/client.go`:

```go
package tinvest

import (
	"context"
	"crypto/tls"
	"strings"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const maxRetries = 3

type Clients struct {
	Conn        *grpc.ClientConn
	Users       investapi.UsersServiceClient
	Operations  investapi.OperationsServiceClient
	Instruments investapi.InstrumentsServiceClient
	MarketData  investapi.MarketDataServiceClient
	Orders      investapi.OrdersServiceClient
	Sandbox     investapi.SandboxServiceClient
}

func NewClients(conn *grpc.ClientConn) *Clients {
	return &Clients{
		Conn:        conn,
		Users:       investapi.NewUsersServiceClient(conn),
		Operations:  investapi.NewOperationsServiceClient(conn),
		Instruments: investapi.NewInstrumentsServiceClient(conn),
		MarketData:  investapi.NewMarketDataServiceClient(conn),
		Orders:      investapi.NewOrdersServiceClient(conn),
		Sandbox:     investapi.NewSandboxServiceClient(conn),
	}
}

// WithToken кладёт Bearer-токен в metadata вызова. Токен выбирает вызывающий
// слой: read-методы — RO, торговые — TRADE.
func WithToken(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

// DialOptions — интерцепторы и креды боевого соединения (без адреса).
func DialOptions(appName string) []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(appNameInterceptor(appName), retryInterceptor()),
	}
}

// Dial открывает TLS-соединение к эндпоинту T-Invest.
func Dial(endpoint, appName string) (*Clients, error) {
	opts := append(DialOptions(appName),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})))
	conn, err := grpc.NewClient(endpoint, opts...)
	if err != nil {
		return nil, err
	}
	return NewClients(conn), nil
}

func appNameInterceptor(appName string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = metadata.AppendToOutgoingContext(ctx, "x-app-name", appName)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// retryInterceptor повторяет вызов на ResourceExhausted (429) с экспоненциальным
// бэкоффом. PostOrder не повторяется: ретрай — ответственность вызывающего с тем
// же идемпотентным order_id.
func retryInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		backoff := 500 * time.Millisecond
		for attempt := 0; ; attempt++ {
			err := invoker(ctx, method, req, reply, cc, opts...)
			if err == nil || status.Code(err) != codes.ResourceExhausted ||
				attempt >= maxRetries-1 || strings.HasSuffix(method, "OrdersService/PostOrder") {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}
	}
}
```

Удалить `internal/tinvest/depscheck_test.go` (символы теперь используются кодом).

Примечание для тестов: bufconn в `Fake.Start` использует `insecure.NewCredentials()`, поэтому backoff в ретрай-тесте занимает ~0.5с — это ок.

- [ ] **Step 5: Тесты зелёные, коммит**

Run: `go test ./internal/tinvest/... -v`
Expected: PASS (3 теста)

```bash
git rm internal/tinvest/depscheck_test.go
git add internal/tinvest/
git commit -m "feat: gRPC client layer with per-call token, retry and fake server"
```

---

### Task 5: Кэш справочника инструментов

**Goal:** JSON-кэш инструментов (акции/облигации/фонды/валюты) с TTL 24ч и резолвером uid/тикер → тикер, название, лотность, валюта.

**Files:**
- Create: `internal/instruments/cache.go`
- Test: `internal/instruments/cache_test.go`

**Acceptance Criteria:**
- [ ] `Ensure` при пустом кэше делает fetch и пишет файл; повторный `Ensure` до TTL не вызывает fetch
- [ ] после истечения TTL — повторный fetch
- [ ] `Resolve` находит по uid и по уникальному тикеру; неоднозначный тикер → not found
- [ ] файл переживает рестарт (новый Cache читает файл, fetch не зовёт)

**Verify:** `go test ./internal/instruments/ -v` → PASS

**Steps:**

- [ ] **Step 1: Тест (RED)**

`internal/instruments/cache_test.go`:

```go
package instruments

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func fixed() []Instrument {
	return []Instrument{
		{UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Name: "Сбербанк", Lot: 10, Currency: "rub", Type: "share", MinPriceIncrement: 0.01},
		{UID: "uid-su26", Ticker: "SU26238", ClassCode: "TQOB", Name: "ОФЗ 26238", Lot: 1, Currency: "rub", Type: "bond", MinPriceIncrement: 0.01},
		{UID: "uid-dup1", Ticker: "DUP", ClassCode: "TQBR", Name: "Dup A", Lot: 1, Currency: "rub", Type: "share"},
		{UID: "uid-dup2", Ticker: "DUP", ClassCode: "SPBX", Name: "Dup B", Lot: 1, Currency: "usd", Type: "share"},
	}
}

func TestEnsureFetchOnceUntilTTL(t *testing.T) {
	calls := 0
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(context.Context) ([]Instrument, error) { calls++; return fixed(), nil })
	for i := 0; i < 3; i++ {
		if err := c.Ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Errorf("fetch calls: %d, want 1", calls)
	}
}

func TestTTLExpiryRefetches(t *testing.T) {
	calls := 0
	c := New(filepath.Join(t.TempDir(), "instruments.json"), time.Nanosecond,
		func(context.Context) ([]Instrument, error) { calls++; return fixed(), nil })
	c.Ensure(context.Background())
	time.Sleep(time.Millisecond)
	c.Ensure(context.Background())
	if calls != 2 {
		t.Errorf("fetch calls: %d, want 2", calls)
	}
}

func TestResolve(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(context.Context) ([]Instrument, error) { return fixed(), nil })
	c.Ensure(context.Background())

	if inst, ok := c.Resolve("uid-sber"); !ok || inst.Ticker != "SBER" || inst.Lot != 10 {
		t.Errorf("by uid: %+v ok=%v", inst, ok)
	}
	if inst, ok := c.Resolve("SBER"); !ok || inst.UID != "uid-sber" {
		t.Errorf("by ticker: %+v ok=%v", inst, ok)
	}
	if _, ok := c.Resolve("DUP"); ok {
		t.Error("ambiguous ticker must not resolve")
	}
	if _, ok := c.Resolve("nope"); ok {
		t.Error("unknown must not resolve")
	}
}

func TestFileSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instruments.json")
	calls := 0
	fetch := func(context.Context) ([]Instrument, error) { calls++; return fixed(), nil }
	New(path, 24*time.Hour, fetch).Ensure(context.Background())

	c2 := New(path, 24*time.Hour, fetch)
	if err := c2.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("fetch calls after restart: %d, want 1 (file reused)", calls)
	}
	if _, ok := c2.Resolve("SBER"); !ok {
		t.Error("resolve after file load failed")
	}
}
```

- [ ] **Step 2: Запуск — FAIL**

Run: `go test ./internal/instruments/ -v`
Expected: FAIL (undefined: New, Instrument)

- [ ] **Step 3: Реализация (GREEN)**

`internal/instruments/cache.go`:

```go
// Package instruments — суточный JSON-кэш справочника инструментов.
package instruments

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

type Instrument struct {
	UID               string  `json:"uid"`
	FIGI              string  `json:"figi"`
	Ticker            string  `json:"ticker"`
	ClassCode         string  `json:"class_code"`
	Name              string  `json:"name"`
	Currency          string  `json:"currency"`
	Type              string  `json:"type"` // share|bond|etf|currency
	Lot               int32   `json:"lot"`
	MinPriceIncrement float64 `json:"min_price_increment"`
}

type FetchFunc func(ctx context.Context) ([]Instrument, error)

type fileFormat struct {
	FetchedAt   time.Time    `json:"fetched_at"`
	Instruments []Instrument `json:"instruments"`
}

type Cache struct {
	mu        sync.Mutex
	path      string
	ttl       time.Duration
	fetch     FetchFunc
	fetchedAt time.Time
	byUID     map[string]Instrument
	byTicker  map[string][]Instrument
}

func New(path string, ttl time.Duration, fetch FetchFunc) *Cache {
	return &Cache{path: path, ttl: ttl, fetch: fetch}
}

// Ensure гарантирует свежий кэш: память → файл → fetch (в этом порядке).
func (c *Cache) Ensure(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byUID != nil && time.Since(c.fetchedAt) < c.ttl {
		return nil
	}
	if c.loadFileLocked() && time.Since(c.fetchedAt) < c.ttl {
		return nil
	}
	list, err := c.fetch(ctx)
	if err != nil {
		if c.byUID != nil {
			return nil // API недоступен — работаем на устаревшем кэше
		}
		return fmt.Errorf("instruments fetch: %w", err)
	}
	c.index(list, time.Now())
	return c.saveFileLocked(list)
}

func (c *Cache) loadFileLocked() bool {
	data, err := os.ReadFile(c.path)
	if err != nil {
		return false
	}
	var f fileFormat
	if json.Unmarshal(data, &f) != nil {
		return false
	}
	c.index(f.Instruments, f.FetchedAt)
	return true
}

func (c *Cache) saveFileLocked(list []Instrument) error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(fileFormat{FetchedAt: c.fetchedAt, Instruments: list})
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

func (c *Cache) index(list []Instrument, at time.Time) {
	c.byUID = make(map[string]Instrument, len(list))
	c.byTicker = make(map[string][]Instrument)
	for _, in := range list {
		c.byUID[in.UID] = in
		c.byTicker[in.Ticker] = append(c.byTicker[in.Ticker], in)
	}
	c.fetchedAt = at
}

// Resolve — по uid, затем по уникальному тикеру.
func (c *Cache) Resolve(idOrTicker string) (Instrument, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if in, ok := c.byUID[idOrTicker]; ok {
		return in, true
	}
	if list := c.byTicker[idOrTicker]; len(list) == 1 {
		return list[0], true
	}
	return Instrument{}, false
}

// FetchAll — боевой FetchFunc поверх InstrumentsService (базовые ликвидные бумаги).
func FetchAll(cl *tinvest.Clients, token func() string) FetchFunc {
	return func(ctx context.Context) ([]Instrument, error) {
		ctx = tinvest.WithToken(ctx, token())
		req := &investapi.InstrumentsRequest{InstrumentStatus: investapi.InstrumentStatus_INSTRUMENT_STATUS_BASE}
		var out []Instrument

		shares, err := cl.Instruments.Shares(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, s := range shares.GetInstruments() {
			out = append(out, Instrument{UID: s.GetUid(), FIGI: s.GetFigi(), Ticker: s.GetTicker(),
				ClassCode: s.GetClassCode(), Name: s.GetName(), Currency: s.GetCurrency(), Type: "share",
				Lot: s.GetLot(), MinPriceIncrement: tinvest.QuotationToFloat(s.GetMinPriceIncrement())})
		}
		bonds, err := cl.Instruments.Bonds(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, b := range bonds.GetInstruments() {
			out = append(out, Instrument{UID: b.GetUid(), FIGI: b.GetFigi(), Ticker: b.GetTicker(),
				ClassCode: b.GetClassCode(), Name: b.GetName(), Currency: b.GetCurrency(), Type: "bond",
				Lot: b.GetLot(), MinPriceIncrement: tinvest.QuotationToFloat(b.GetMinPriceIncrement())})
		}
		etfs, err := cl.Instruments.Etfs(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, e := range etfs.GetInstruments() {
			out = append(out, Instrument{UID: e.GetUid(), FIGI: e.GetFigi(), Ticker: e.GetTicker(),
				ClassCode: e.GetClassCode(), Name: e.GetName(), Currency: e.GetCurrency(), Type: "etf",
				Lot: e.GetLot(), MinPriceIncrement: tinvest.QuotationToFloat(e.GetMinPriceIncrement())})
		}
		curs, err := cl.Instruments.Currencies(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, cu := range curs.GetInstruments() {
			out = append(out, Instrument{UID: cu.GetUid(), FIGI: cu.GetFigi(), Ticker: cu.GetTicker(),
				ClassCode: cu.GetClassCode(), Name: cu.GetName(), Currency: cu.GetCurrency(), Type: "currency",
				Lot: cu.GetLot(), MinPriceIncrement: tinvest.QuotationToFloat(cu.GetMinPriceIncrement())})
		}
		return out, nil
	}
}
```

- [ ] **Step 4: Тесты зелёные, коммит**

Run: `go test ./internal/instruments/ -v`
Expected: PASS (4 теста)

```bash
git add internal/instruments/
git commit -m "feat: instruments cache with 24h TTL and uid/ticker resolver"
```

---

### Task 6: Риск-движок: аудит, счётчики, лимиты

**Goal:** Все серверные риск-проверки из раздела 5 спеки; каждая — отдельная ошибка; аудит-лог JSONL; персистентные дневные счётчики.

**Files:**
- Create: `internal/risk/audit.go`, `internal/risk/counters.go`, `internal/risk/engine.go`
- Test: `internal/risk/engine_test.go`, `internal/risk/counters_test.go`

**Acceptance Criteria:**
- [ ] каждый лимит отклоняется своей ошибкой (см. таблицу проверок в engine.go)
- [ ] счётчики переживают рестарт и сбрасываются на новую дату
- [ ] аудит-лог — по JSON-объекту на строку, с ts и event
- [ ] happy-path заявка внутри всех лимитов проходит

**Verify:** `go test ./internal/risk/ -v` → PASS

**Steps:**

- [ ] **Step 1: Тест счётчиков (RED)**

`internal/risk/counters_test.go`:

```go
package risk

import (
	"path/filepath"
	"testing"
)

func TestCountersPersistAndRollover(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counters.json")
	s := NewCounterStore(path)
	if err := s.Add("2026-08-06", 1, 5000); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("2026-08-06", 1, 2500); err != nil {
		t.Fatal(err)
	}
	orders, turnover := s.Get("2026-08-06")
	if orders != 2 || turnover != 7500 {
		t.Errorf("got %d/%v", orders, turnover)
	}

	s2 := NewCounterStore(path) // рестарт
	orders, turnover = s2.Get("2026-08-06")
	if orders != 2 || turnover != 7500 {
		t.Errorf("after restart: %d/%v", orders, turnover)
	}
	orders, turnover = s2.Get("2026-08-07") // новая дата
	if orders != 0 || turnover != 0 {
		t.Errorf("new day must be zero: %d/%v", orders, turnover)
	}
}
```

- [ ] **Step 2: Тест движка (RED)**

`internal/risk/engine_test.go`:

```go
package risk

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"MCP_SECRET":               strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":         "ro",
		"TINVEST_TOKEN_TRADE":      "trade",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": "acc-exp",
		"INSTRUMENT_WHITELIST":     "uid-sber,SU26238",
		"KILL_SWITCH_FILE":         filepath.Join(dir, "ks"),
		"MAX_ORDER_RUB":            "10000",
		"MAX_POSITION_SHARE":       "0.5",
		"MAX_ORDERS_PER_DAY":       "2",
		"MAX_TURNOVER_PER_DAY":     "15000",
	}
	c, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testEngine(t *testing.T, cfg *config.Config) *Engine {
	t.Helper()
	dir := t.TempDir()
	audit, err := OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	return NewEngine(cfg, NewCounterStore(filepath.Join(dir, "counters.json")), audit)
}

var sber = instruments.Instrument{UID: "uid-sber", Ticker: "SBER", Lot: 10, Currency: "rub", Type: "share"}

func snap() Snapshot {
	return Snapshot{
		TotalRUB: 100000, FreeRUB: 50000,
		PositionValueRUB: map[string]float64{"uid-sber": 10000},
		PositionLots:     map[string]int64{"uid-sber": 4},
	}
}

// intent: 2 лота * 10 акций * 250 ₽ = 5000 ₽
func intent() OrderIntent {
	return OrderIntent{AccountID: "acc-exp", InstrumentID: "uid-sber", Lots: 2, Price: 250, Direction: "buy"}
}

func TestHappyPath(t *testing.T) {
	e := testEngine(t, testConfig(t))
	if err := e.CheckOrder(intent(), sber, snap()); err != nil {
		t.Fatalf("must pass: %v", err)
	}
}

func TestWrongAccount(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.AccountID = "acc-main"
	if err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrAccountForbidden) {
		t.Fatalf("want ErrAccountForbidden, got %v", err)
	}
}

func TestTradingDisabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.TradingEnabled = false
	if err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("want ErrTradingDisabled, got %v", err)
	}
}

func TestKillSwitchBlocks(t *testing.T) {
	cfg := testConfig(t)
	os.WriteFile(cfg.KillSwitchFile, nil, 0o644)
	if err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("want ErrTradingDisabled, got %v", err)
	}
}

func TestWhitelist(t *testing.T) {
	e := testEngine(t, testConfig(t))
	other := instruments.Instrument{UID: "uid-x", Ticker: "GAZP", Lot: 10, Currency: "rub"}
	i := intent()
	i.InstrumentID = "uid-x"
	if err := e.CheckOrder(i, other, snap()); !errors.Is(err, ErrNotWhitelisted) {
		t.Fatalf("want ErrNotWhitelisted, got %v", err)
	}
}

func TestNonRubRejected(t *testing.T) {
	cfg := testConfig(t)
	cfg.Whitelist["uid-usd"] = struct{}{}
	usd := instruments.Instrument{UID: "uid-usd", Ticker: "AAPL", Lot: 1, Currency: "usd"}
	i := intent()
	i.InstrumentID = "uid-usd"
	if err := testEngine(t, cfg).CheckOrder(i, usd, snap()); !errors.Is(err, ErrUnsupportedCurrency) {
		t.Fatalf("want ErrUnsupportedCurrency, got %v", err)
	}
}

func TestOrderTooBig(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.Lots = 5 // 5*10*250 = 12500 > 10000
	if err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrOrderTooBig) {
		t.Fatalf("want ErrOrderTooBig, got %v", err)
	}
}

func TestDailyOrderCount(t *testing.T) {
	e := testEngine(t, testConfig(t))
	e.RegisterPosted(intent(), 5000)
	e.RegisterPosted(intent(), 5000)
	if err := e.CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTooManyOrders) {
		t.Fatalf("want ErrTooManyOrders, got %v", err)
	}
}

func TestDailyTurnover(t *testing.T) {
	e := testEngine(t, testConfig(t))
	e.RegisterPosted(intent(), 12000) // осталось 3000 из 15000
	if err := e.CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrTurnoverLimit) {
		t.Fatalf("want ErrTurnoverLimit, got %v", err)
	}
}

func TestShortForbidden(t *testing.T) {
	e := testEngine(t, testConfig(t))
	i := intent()
	i.Direction = "sell"
	i.Lots = 5 // позиция всего 4 лота
	if err := e.CheckOrder(i, sber, snap()); !errors.Is(err, ErrShortForbidden) {
		t.Fatalf("want ErrShortForbidden, got %v", err)
	}
}

func TestInsufficientCash(t *testing.T) {
	e := testEngine(t, testConfig(t))
	s := snap()
	s.FreeRUB = 1000
	if err := e.CheckOrder(intent(), sber, s); !errors.Is(err, ErrInsufficientCash) {
		t.Fatalf("want ErrInsufficientCash, got %v", err)
	}
}

func TestPositionShare(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxPositionShare = 0.10 // позиция 10000 из 100000 уже на границе
	if err := testEngine(t, cfg).CheckOrder(intent(), sber, snap()); !errors.Is(err, ErrPositionShare) {
		t.Fatalf("want ErrPositionShare, got %v", err)
	}
}

func TestSellSkipsCashAndShare(t *testing.T) {
	e := testEngine(t, testConfig(t))
	s := snap()
	s.FreeRUB = 0
	i := intent()
	i.Direction = "sell"
	i.Lots = 2
	if err := e.CheckOrder(i, sber, s); err != nil {
		t.Fatalf("sell within position must pass: %v", err)
	}
}

func TestAuditWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	audit, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(testConfig(t), NewCounterStore(filepath.Join(dir, "c.json")), audit)
	e.CheckOrder(intent(), sber, snap())
	audit.Close()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"event":"order_check"`) || !strings.Contains(string(data), `"ts"`) {
		t.Errorf("audit content: %s", data)
	}
}
```

- [ ] **Step 3: Запуск — FAIL**

Run: `go test ./internal/risk/ -v`
Expected: FAIL (undefined types)

- [ ] **Step 4: Реализация (GREEN)**

`internal/risk/audit.go`:

```go
package risk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Audit — JSONL-лог: одна строка на событие, полные тела запросов/ответов.
type Audit struct {
	mu sync.Mutex
	f  *os.File
}

func OpenAudit(path string) (*Audit, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &Audit{f: f}, nil
}

func (a *Audit) Log(event string, data any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	line, err := json.Marshal(map[string]any{
		"ts":    time.Now().UTC().Format(time.RFC3339Nano),
		"event": event,
		"data":  data,
	})
	if err != nil {
		return
	}
	a.f.Write(append(line, '\n'))
}

func (a *Audit) Close() error { return a.f.Close() }
```

`internal/risk/counters.go`:

```go
package risk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

type dayCounters struct {
	Date     string  `json:"date"`
	Orders   int     `json:"orders"`
	Turnover float64 `json:"turnover"`
}

// CounterStore — дневные счётчики заявок/оборота с персистентностью в JSON.
type CounterStore struct {
	mu   sync.Mutex
	path string
	cur  dayCounters
}

func NewCounterStore(path string) *CounterStore {
	s := &CounterStore{path: path}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &s.cur)
	}
	return s
}

func (s *CounterStore) Get(date string) (orders int, turnover float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Date != date {
		return 0, 0
	}
	return s.cur.Orders, s.cur.Turnover
}

func (s *CounterStore) Add(date string, orders int, turnover float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Date != date {
		s.cur = dayCounters{Date: date}
	}
	s.cur.Orders += orders
	s.cur.Turnover += turnover
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(s.cur)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
```

`internal/risk/engine.go`:

```go
// Package risk — серверные риск-лимиты. Модель может обойти промпт,
// но не эти проверки: каждая выполняется до обращения к API брокера.
package risk

import (
	"errors"
	"fmt"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
)

var (
	ErrAccountForbidden    = errors.New("account is not the allowed trade account")
	ErrTradingDisabled     = errors.New("trading is disabled")
	ErrNotWhitelisted      = errors.New("instrument is not in whitelist")
	ErrUnsupportedCurrency = errors.New("only RUB instruments are tradable")
	ErrInvalidOrder        = errors.New("lots and price must be positive")
	ErrOrderTooBig         = errors.New("order exceeds MAX_ORDER_RUB")
	ErrTooManyOrders       = errors.New("MAX_ORDERS_PER_DAY reached")
	ErrTurnoverLimit       = errors.New("MAX_TURNOVER_PER_DAY exceeded")
	ErrShortForbidden      = errors.New("sell exceeds current position (shorts forbidden)")
	ErrInsufficientCash    = errors.New("not enough free RUB (margin forbidden)")
	ErrPositionShare       = errors.New("position would exceed MAX_POSITION_SHARE")
)

type OrderIntent struct {
	AccountID    string  `json:"account_id"`
	InstrumentID string  `json:"instrument_id"`
	Lots         int64   `json:"lots"`
	Price        float64 `json:"price"`
	Direction    string  `json:"direction"` // buy|sell
}

// Snapshot — состояние счёта на момент проверки (в рублях).
type Snapshot struct {
	TotalRUB         float64
	FreeRUB          float64
	PositionValueRUB map[string]float64 // uid → текущая стоимость позиции
	PositionLots     map[string]int64   // uid → лоты в наличии
}

type Engine struct {
	cfg      *config.Config
	counters *CounterStore
	audit    *Audit
	today    func() string
}

func NewEngine(cfg *config.Config, counters *CounterStore, audit *Audit) *Engine {
	return &Engine{cfg: cfg, counters: counters, audit: audit,
		today: func() string { return time.Now().UTC().Format("2006-01-02") }}
}

// CheckOrder прогоняет заявку через все лимиты. Порядок фиксирован:
// счёт → вкл/kill switch → whitelist → валюта → размер → счётчики → шорт/маржа → доля.
func (e *Engine) CheckOrder(in OrderIntent, inst instruments.Instrument, snap Snapshot) error {
	err := e.check(in, inst, snap)
	verdict := "allowed"
	if err != nil {
		verdict = err.Error()
	}
	e.audit.Log("order_check", map[string]any{"intent": in, "verdict": verdict})
	return err
}

func (e *Engine) check(in OrderIntent, inst instruments.Instrument, snap Snapshot) error {
	if in.AccountID != e.cfg.AllowedTradeAccountID {
		return fmt.Errorf("%w: %q", ErrAccountForbidden, in.AccountID)
	}
	if ok, reason := e.cfg.TradingAllowed(); !ok {
		return fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
	}
	if !e.cfg.InWhitelist(inst.UID) && !e.cfg.InWhitelist(inst.Ticker) {
		return fmt.Errorf("%w: %s (%s)", ErrNotWhitelisted, inst.Ticker, inst.UID)
	}
	if inst.Currency != "rub" {
		return fmt.Errorf("%w: %s is %s", ErrUnsupportedCurrency, inst.Ticker, inst.Currency)
	}
	if in.Lots <= 0 || in.Price <= 0 {
		return ErrInvalidOrder
	}
	sum := float64(in.Lots) * float64(inst.Lot) * in.Price
	if sum > e.cfg.MaxOrderRUB {
		return fmt.Errorf("%w: %.2f > %.2f", ErrOrderTooBig, sum, e.cfg.MaxOrderRUB)
	}
	orders, turnover := e.counters.Get(e.today())
	if orders+1 > e.cfg.MaxOrdersPerDay {
		return fmt.Errorf("%w: %d today", ErrTooManyOrders, orders)
	}
	if turnover+sum > e.cfg.MaxTurnoverPerDay {
		return fmt.Errorf("%w: %.2f + %.2f > %.2f", ErrTurnoverLimit, turnover, sum, e.cfg.MaxTurnoverPerDay)
	}
	switch in.Direction {
	case "sell":
		if snap.PositionLots[inst.UID] < in.Lots {
			return fmt.Errorf("%w: have %d lots, selling %d", ErrShortForbidden, snap.PositionLots[inst.UID], in.Lots)
		}
	case "buy":
		if snap.FreeRUB < sum {
			return fmt.Errorf("%w: free %.2f < %.2f", ErrInsufficientCash, snap.FreeRUB, sum)
		}
		// Доля считается к пост-трейд объёму портфеля.
		newPos := snap.PositionValueRUB[inst.UID] + sum
		if total := snap.TotalRUB + sum; total > 0 && newPos/total > e.cfg.MaxPositionShare {
			return fmt.Errorf("%w: %.4f > %.4f", ErrPositionShare, newPos/total, e.cfg.MaxPositionShare)
		}
	default:
		return fmt.Errorf("%w: direction %q", ErrInvalidOrder, in.Direction)
	}
	return nil
}

// RegisterPosted фиксирует успешно выставленную заявку в дневных счётчиках.
func (e *Engine) RegisterPosted(in OrderIntent, sumRUB float64) {
	if err := e.counters.Add(e.today(), 1, sumRUB); err != nil {
		e.audit.Log("counter_error", map[string]any{"error": err.Error()})
	}
	e.audit.Log("order_posted_counter", map[string]any{"intent": in, "sum": sumRUB})
}
```

- [ ] **Step 5: Тесты зелёные, коммит**

Run: `go test ./internal/risk/ -v`
Expected: PASS (все лимит-тесты)

```bash
git add internal/risk/
git commit -m "feat: risk engine with server-side limits, daily counters, audit log"
```

---

### Task 7: MCP read-инструменты: list_accounts, get_portfolio

**Goal:** Первые два read-инструмента с обогащением через кэш и агрегацией по классам активов.

**Files:**
- Create: `internal/mcptools/handlers.go`, `internal/mcptools/read.go`
- Test: `internal/mcptools/read_test.go`

**Acceptance Criteria:**
- [ ] `list_accounts` возвращает id/имя/тип/статус/access_level строками
- [ ] `get_portfolio` возвращает позиции с тикером и названием из кэша, стоимостью и долей
- [ ] агрегаты по классам (shares/bonds/etf/currencies/…) с долями, сумма ≈ 1
- [ ] все вызовы уходят с RO-токеном (`Bearer ro` виден на fake)

**Verify:** `go test ./internal/mcptools/ -v` → PASS

**Steps:**

- [ ] **Step 1: Тест (RED)**

`internal/mcptools/read_test.go`:

```go
package mcptools

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

func testDeps(t *testing.T, f *tinvesttest.Fake) *Handlers {
	t.Helper()
	m := map[string]string{
		"MCP_SECRET":       strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO": "ro",
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	cache := instruments.New(filepath.Join(t.TempDir(), "i.json"), 24*time.Hour,
		func(context.Context) ([]instruments.Instrument, error) {
			return []instruments.Instrument{
				{UID: "uid-sber", Ticker: "SBER", Name: "Сбербанк", Lot: 10, Currency: "rub", Type: "share"},
				{UID: "uid-ofz", Ticker: "SU26238", Name: "ОФЗ 26238", Lot: 1, Currency: "rub", Type: "bond"},
			}, nil
		})
	return &Handlers{Cfg: cfg, CL: tinvest.NewClients(conn), Cache: cache}
}

func TestListAccounts(t *testing.T) {
	f := &tinvesttest.Fake{
		GetAccountsFunc: func(context.Context, *investapi.GetAccountsRequest) (*investapi.GetAccountsResponse, error) {
			return &investapi.GetAccountsResponse{Accounts: []*investapi.Account{{
				Id: "acc-1", Name: "Брокерский",
				Type:        investapi.AccountType_ACCOUNT_TYPE_TINKOFF,
				Status:      investapi.AccountStatus_ACCOUNT_STATUS_OPEN,
				AccessLevel: investapi.AccessLevel_ACCOUNT_ACCESS_LEVEL_FULL_ACCESS,
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.ListAccounts(context.Background(), nil, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Accounts) != 1 || out.Accounts[0].ID != "acc-1" || out.Accounts[0].Name != "Брокерский" {
		t.Errorf("out: %+v", out)
	}
	if f.Auth() != "Bearer ro" {
		t.Errorf("auth: %q", f.Auth())
	}
}

func money(cur string, v float64) *investapi.MoneyValue {
	q := tinvest.FloatToQuotation(v)
	return &investapi.MoneyValue{Currency: cur, Units: q.Units, Nano: q.Nano}
}

func TestGetPortfolio(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(_ context.Context, r *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			if r.GetAccountId() != "acc-1" {
				t.Errorf("account: %s", r.GetAccountId())
			}
			return &investapi.PortfolioResponse{
				TotalAmountShares:     money("rub", 75000),
				TotalAmountBonds:      money("rub", 20000),
				TotalAmountCurrencies: money("rub", 5000),
				Positions: []*investapi.PortfolioPosition{{
					InstrumentUid:        "uid-sber",
					InstrumentType:       "share",
					Quantity:             tinvest.FloatToQuotation(300),
					AveragePositionPrice: money("rub", 240),
					CurrentPrice:         money("rub", 250),
				}},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPortfolio(context.Background(), nil, GetPortfolioIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalRUB != 100000 {
		t.Errorf("total: %v", out.TotalRUB)
	}
	p := out.Positions[0]
	if p.Ticker != "SBER" || p.Name != "Сбербанк" || p.ValueRUB != 75000 || p.Quantity != 300 {
		t.Errorf("position: %+v", p)
	}
	var sum float64
	for _, a := range out.Aggregates {
		sum += a.Share
	}
	if math.Abs(sum-1) > 1e-9 {
		t.Errorf("aggregate shares sum: %v", sum)
	}
}
```

- [ ] **Step 2: Запуск — FAIL**

Run: `go test ./internal/mcptools/ -v`
Expected: FAIL (undefined: Handlers)

- [ ] **Step 3: Реализация (GREEN)**

`internal/mcptools/handlers.go`:

```go
// Package mcptools — обработчики MCP-инструментов.
package mcptools

import (
	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

type Handlers struct {
	Cfg   *config.Config
	CL    *tinvest.Clients
	Cache *instruments.Cache
	Risk  *risk.Engine
}
```

`internal/mcptools/read.go`:

```go
package mcptools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func (h *Handlers) roCtx(ctx context.Context) context.Context {
	return tinvest.WithToken(ctx, h.Cfg.ReadToken())
}

type AccountOut struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	AccessLevel string `json:"access_level"`
}

type ListAccountsOut struct {
	Accounts []AccountOut `json:"accounts"`
}

func (h *Handlers) ListAccounts(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ListAccountsOut, error) {
	resp, err := h.CL.Users.GetAccounts(h.roCtx(ctx), &investapi.GetAccountsRequest{})
	if err != nil {
		return nil, ListAccountsOut{}, err
	}
	out := ListAccountsOut{}
	for _, a := range resp.GetAccounts() {
		out.Accounts = append(out.Accounts, AccountOut{
			ID: a.GetId(), Name: a.GetName(),
			Type: a.GetType().String(), Status: a.GetStatus().String(),
			AccessLevel: a.GetAccessLevel().String(),
		})
	}
	return nil, out, nil
}

type GetPortfolioIn struct {
	AccountID string `json:"account_id" jsonschema:"идентификатор счёта из list_accounts"`
}

type PositionOut struct {
	UID          string  `json:"uid"`
	Ticker       string  `json:"ticker,omitempty"`
	Name         string  `json:"name,omitempty"`
	Type         string  `json:"type"`
	Quantity     float64 `json:"quantity"`
	AvgPrice     float64 `json:"avg_price"`
	CurrentPrice float64 `json:"current_price"`
	ValueRUB     float64 `json:"value_rub"`
	Share        float64 `json:"share_of_portfolio"`
}

type AggregateOut struct {
	ValueRUB float64 `json:"value_rub"`
	Share    float64 `json:"share"`
}

type GetPortfolioOut struct {
	AccountID  string                  `json:"account_id"`
	TotalRUB   float64                 `json:"total_rub"`
	Aggregates map[string]AggregateOut `json:"aggregates"`
	Positions  []PositionOut           `json:"positions"`
}

func (h *Handlers) GetPortfolio(ctx context.Context, _ *mcp.CallToolRequest, in GetPortfolioIn) (*mcp.CallToolResult, GetPortfolioOut, error) {
	resp, err := h.CL.Operations.GetPortfolio(h.roCtx(ctx), &investapi.PortfolioRequest{AccountId: in.AccountID})
	if err != nil {
		return nil, GetPortfolioOut{}, err
	}
	_ = h.Cache.Ensure(ctx) // деградация без кэша: позиции без тикеров

	classes := map[string]*investapi.MoneyValue{
		"shares": resp.GetTotalAmountShares(), "bonds": resp.GetTotalAmountBonds(),
		"etf": resp.GetTotalAmountEtf(), "currencies": resp.GetTotalAmountCurrencies(),
		"futures": resp.GetTotalAmountFutures(), "options": resp.GetTotalAmountOptions(),
		"sp": resp.GetTotalAmountSp(),
	}
	out := GetPortfolioOut{AccountID: in.AccountID, Aggregates: map[string]AggregateOut{}}
	for _, m := range classes {
		out.TotalRUB += tinvest.MoneyToFloat(m)
	}
	for name, m := range classes {
		v := tinvest.MoneyToFloat(m)
		if v == 0 {
			continue
		}
		agg := AggregateOut{ValueRUB: v}
		if out.TotalRUB > 0 {
			agg.Share = v / out.TotalRUB
		}
		out.Aggregates[name] = agg
	}
	for _, p := range resp.GetPositions() {
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		cur := tinvest.MoneyToFloat(p.GetCurrentPrice())
		pos := PositionOut{
			UID: p.GetInstrumentUid(), Type: p.GetInstrumentType(),
			Quantity: qty, AvgPrice: tinvest.MoneyToFloat(p.GetAveragePositionPrice()),
			CurrentPrice: cur, ValueRUB: qty * cur,
		}
		if inst, ok := h.Cache.Resolve(p.GetInstrumentUid()); ok {
			pos.Ticker, pos.Name = inst.Ticker, inst.Name
		}
		if out.TotalRUB > 0 {
			pos.Share = pos.ValueRUB / out.TotalRUB
		}
		out.Positions = append(out.Positions, pos)
	}
	return nil, out, nil
}

// RegisterRead вешает read-инструменты на MCP-сервер (RO-токен).
func RegisterRead(s *mcp.Server, h *Handlers) {
	mcp.AddTool(s, &mcp.Tool{Name: "list_accounts",
		Description: "Список счетов владельца токена: id, название, тип, статус, уровень доступа."}, h.ListAccounts)
	mcp.AddTool(s, &mcp.Tool{Name: "get_portfolio",
		Description: "Портфель по счёту: позиции с тикерами и названиями, стоимость, доли, агрегация по классам активов."}, h.GetPortfolio)
}
```

- [ ] **Step 4: Тесты зелёные, коммит**

Run: `go test ./internal/mcptools/ -v`
Expected: PASS

```bash
git add internal/mcptools/
git commit -m "feat: MCP read tools list_accounts and get_portfolio"
```

---

### Task 8: MCP read-инструменты: positions, prices, operations, bond details

**Goal:** Оставшиеся четыре read-инструмента.

**Files:**
- Modify: `internal/mcptools/read.go` (добавить обработчики и регистрацию)
- Test: `internal/mcptools/read2_test.go`

**Acceptance Criteria:**
- [ ] `get_positions`: деньги по валютам + бумаги (balance/blocked) с тикерами
- [ ] `get_last_prices` принимает список uid, возвращает цены float
- [ ] `get_operations` отдаёт страницу + `has_next`/`next_cursor`; from/to принимает `YYYY-MM-DD` и RFC3339
- [ ] `get_bond_details`: паспорт облигации + купоны (дата, сумма на бумагу)

**Verify:** `go test ./internal/mcptools/ -run 'TestGetPositions|TestGetLastPrices|TestGetOperations|TestGetBondDetails' -v` → PASS

**Steps:**

- [ ] **Step 1: Тест (RED)**

`internal/mcptools/read2_test.go`:

```go
package mcptools

import (
	"context"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGetPositions(t *testing.T) {
	f := &tinvesttest.Fake{
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{
				Money:      []*investapi.MoneyValue{money("rub", 12345.5)},
				Securities: []*investapi.PositionsSecurities{{InstrumentUid: "uid-sber", Balance: 300, Blocked: 10}},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetPositions(context.Background(), nil, GetPositionsIn{AccountID: "acc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Money["rub"] != 12345.5 {
		t.Errorf("money: %+v", out.Money)
	}
	if len(out.Securities) != 1 || out.Securities[0].Ticker != "SBER" || out.Securities[0].Balance != 300 {
		t.Errorf("securities: %+v", out.Securities)
	}
}

func TestGetLastPrices(t *testing.T) {
	f := &tinvesttest.Fake{
		GetLastPricesFunc: func(_ context.Context, r *investapi.GetLastPricesRequest) (*investapi.GetLastPricesResponse, error) {
			if len(r.GetInstrumentId()) != 1 || r.GetInstrumentId()[0] != "uid-sber" {
				t.Errorf("req ids: %v", r.GetInstrumentId())
			}
			return &investapi.GetLastPricesResponse{LastPrices: []*investapi.LastPrice{{
				InstrumentUid: "uid-sber", Price: tinvest.FloatToQuotation(255.5),
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetLastPrices(context.Background(), nil, GetLastPricesIn{InstrumentIDs: []string{"uid-sber"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Prices[0].Price != 255.5 || out.Prices[0].Ticker != "SBER" {
		t.Errorf("prices: %+v", out.Prices)
	}
}

func TestGetOperationsPagination(t *testing.T) {
	f := &tinvesttest.Fake{
		GetOpsByCursorFunc: func(_ context.Context, r *investapi.GetOperationsByCursorRequest) (*investapi.GetOperationsByCursorResponse, error) {
			if r.GetAccountId() != "acc-1" || r.GetCursor() != "cur-0" {
				t.Errorf("req: %s %s", r.GetAccountId(), r.GetCursor())
			}
			if r.GetFrom().AsTime().Year() != 2026 {
				t.Errorf("from: %v", r.GetFrom().AsTime())
			}
			return &investapi.GetOperationsByCursorResponse{
				HasNext:    true,
				NextCursor: "cur-1",
				Items: []*investapi.OperationItem{{
					Cursor: "c1", Type: investapi.OperationType_OPERATION_TYPE_BUY,
					Payment: money("rub", -5000), Date: timestamppb.New(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)),
				}},
			}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetOperations(context.Background(), nil, GetOperationsIn{
		AccountID: "acc-1", From: "2026-08-01", To: "2026-08-06", Cursor: "cur-0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.HasNext || out.NextCursor != "cur-1" || len(out.Operations) != 1 {
		t.Errorf("out: %+v", out)
	}
	if out.Operations[0].PaymentRUB != -5000 {
		t.Errorf("payment: %v", out.Operations[0].PaymentRUB)
	}
}

func TestGetBondDetails(t *testing.T) {
	mat := time.Date(2041, 5, 15, 0, 0, 0, 0, time.UTC)
	f := &tinvesttest.Fake{
		BondByFunc: func(_ context.Context, r *investapi.InstrumentRequest) (*investapi.BondResponse, error) {
			if r.GetIdType() != investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID || r.GetId() != "uid-ofz" {
				t.Errorf("req: %v %s", r.GetIdType(), r.GetId())
			}
			return &investapi.BondResponse{Instrument: &investapi.Bond{
				Uid: "uid-ofz", Ticker: "SU26238", Name: "ОФЗ 26238",
				Nominal: money("rub", 1000), AciValue: money("rub", 12.3),
				MaturityDate: timestamppb.New(mat), CouponQuantityPerYear: 2,
				AmortizationFlag: false, FloatingCouponFlag: false,
			}}, nil
		},
		GetBondCouponsFunc: func(context.Context, *investapi.GetBondCouponsRequest) (*investapi.GetBondCouponsResponse, error) {
			return &investapi.GetBondCouponsResponse{Events: []*investapi.Coupon{{
				CouponNumber: 31, CouponDate: timestamppb.New(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)),
				PayOneBond: money("rub", 35.4),
			}}}, nil
		},
	}
	h := testDeps(t, f)
	_, out, err := h.GetBondDetails(context.Background(), nil, GetBondDetailsIn{InstrumentID: "uid-ofz"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Ticker != "SU26238" || out.NominalRUB != 1000 || out.MaturityDate != "2041-05-15" {
		t.Errorf("passport: %+v", out)
	}
	if len(out.Coupons) != 1 || out.Coupons[0].PayOneBondRUB != 35.4 {
		t.Errorf("coupons: %+v", out.Coupons)
	}
}
```

- [ ] **Step 2: Запуск — FAIL**

Run: `go test ./internal/mcptools/ -v`
Expected: FAIL (undefined: GetPositionsIn и т.д.)

- [ ] **Step 3: Реализация (GREEN) — добавить в `internal/mcptools/read.go`**

```go
type GetPositionsIn struct {
	AccountID string `json:"account_id"`
}

type SecurityPositionOut struct {
	UID     string `json:"uid"`
	Ticker  string `json:"ticker,omitempty"`
	Name    string `json:"name,omitempty"`
	Balance int64  `json:"balance"`
	Blocked int64  `json:"blocked"`
}

type GetPositionsOut struct {
	Money      map[string]float64    `json:"money"` // валюта → свободный остаток
	Securities []SecurityPositionOut `json:"securities"`
}

func (h *Handlers) GetPositions(ctx context.Context, _ *mcp.CallToolRequest, in GetPositionsIn) (*mcp.CallToolResult, GetPositionsOut, error) {
	resp, err := h.CL.Operations.GetPositions(h.roCtx(ctx), &investapi.PositionsRequest{AccountId: in.AccountID})
	if err != nil {
		return nil, GetPositionsOut{}, err
	}
	_ = h.Cache.Ensure(ctx)
	out := GetPositionsOut{Money: map[string]float64{}}
	for _, m := range resp.GetMoney() {
		out.Money[m.GetCurrency()] += tinvest.MoneyToFloat(m)
	}
	for _, s := range resp.GetSecurities() {
		sec := SecurityPositionOut{UID: s.GetInstrumentUid(), Balance: s.GetBalance(), Blocked: s.GetBlocked()}
		if inst, ok := h.Cache.Resolve(s.GetInstrumentUid()); ok {
			sec.Ticker, sec.Name = inst.Ticker, inst.Name
		}
		out.Securities = append(out.Securities, sec)
	}
	return nil, out, nil
}

type GetLastPricesIn struct {
	InstrumentIDs []string `json:"instrument_ids" jsonschema:"список uid инструментов"`
}

type LastPriceOut struct {
	UID    string  `json:"uid"`
	Ticker string  `json:"ticker,omitempty"`
	Price  float64 `json:"price"`
}

type GetLastPricesOut struct {
	Prices []LastPriceOut `json:"prices"`
}

func (h *Handlers) GetLastPrices(ctx context.Context, _ *mcp.CallToolRequest, in GetLastPricesIn) (*mcp.CallToolResult, GetLastPricesOut, error) {
	resp, err := h.CL.MarketData.GetLastPrices(h.roCtx(ctx), &investapi.GetLastPricesRequest{InstrumentId: in.InstrumentIDs})
	if err != nil {
		return nil, GetLastPricesOut{}, err
	}
	_ = h.Cache.Ensure(ctx)
	out := GetLastPricesOut{}
	for _, p := range resp.GetLastPrices() {
		lp := LastPriceOut{UID: p.GetInstrumentUid(), Price: tinvest.QuotationToFloat(p.GetPrice())}
		if inst, ok := h.Cache.Resolve(p.GetInstrumentUid()); ok {
			lp.Ticker = inst.Ticker
		}
		out.Prices = append(out.Prices, lp)
	}
	return nil, out, nil
}

type GetOperationsIn struct {
	AccountID string `json:"account_id"`
	From      string `json:"from" jsonschema:"начало периода, YYYY-MM-DD или RFC3339"`
	To        string `json:"to" jsonschema:"конец периода, YYYY-MM-DD или RFC3339"`
	Cursor    string `json:"cursor,omitempty" jsonschema:"курсор из предыдущего ответа"`
	Limit     int32  `json:"limit,omitempty" jsonschema:"размер страницы, по умолчанию 100"`
}

type OperationOut struct {
	Cursor     string  `json:"cursor"`
	Date       string  `json:"date"`
	Type       string  `json:"type"`
	PaymentRUB float64 `json:"payment_rub"`
}

type GetOperationsOut struct {
	Operations []OperationOut `json:"operations"`
	HasNext    bool           `json:"has_next"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

func parseDate(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", s)
}

func (h *Handlers) GetOperations(ctx context.Context, _ *mcp.CallToolRequest, in GetOperationsIn) (*mcp.CallToolResult, GetOperationsOut, error) {
	from, err := parseDate(in.From)
	if err != nil {
		return nil, GetOperationsOut{}, fmt.Errorf("from: %w", err)
	}
	to, err := parseDate(in.To)
	if err != nil {
		return nil, GetOperationsOut{}, fmt.Errorf("to: %w", err)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 100
	}
	resp, err := h.CL.Operations.GetOperationsByCursor(h.roCtx(ctx), &investapi.GetOperationsByCursorRequest{
		AccountId: in.AccountID, From: timestamppb.New(from), To: timestamppb.New(to),
		Cursor: in.Cursor, Limit: limit,
	})
	if err != nil {
		return nil, GetOperationsOut{}, err
	}
	out := GetOperationsOut{HasNext: resp.GetHasNext(), NextCursor: resp.GetNextCursor()}
	for _, op := range resp.GetItems() {
		out.Operations = append(out.Operations, OperationOut{
			Cursor: op.GetCursor(), Date: op.GetDate().AsTime().Format(time.RFC3339),
			Type: op.GetType().String(), PaymentRUB: tinvest.MoneyToFloat(op.GetPayment()),
		})
	}
	return nil, out, nil
}

type GetBondDetailsIn struct {
	InstrumentID string `json:"instrument_id" jsonschema:"uid облигации"`
}

type CouponOut struct {
	Number        int64   `json:"number"`
	Date          string  `json:"date"`
	PayOneBondRUB float64 `json:"pay_one_bond_rub"`
}

type GetBondDetailsOut struct {
	UID                   string      `json:"uid"`
	Ticker                string      `json:"ticker"`
	Name                  string      `json:"name"`
	NominalRUB            float64     `json:"nominal_rub"`
	AciRUB                float64     `json:"aci_rub"` // накопленный купонный доход
	MaturityDate          string      `json:"maturity_date"`
	CouponsPerYear        int32       `json:"coupons_per_year"`
	Amortization          bool        `json:"amortization"`
	FloatingCoupon        bool        `json:"floating_coupon"`
	Coupons               []CouponOut `json:"coupons"` // от сегодня до погашения
}

func (h *Handlers) GetBondDetails(ctx context.Context, _ *mcp.CallToolRequest, in GetBondDetailsIn) (*mcp.CallToolResult, GetBondDetailsOut, error) {
	rctx := h.roCtx(ctx)
	resp, err := h.CL.Instruments.BondBy(rctx, &investapi.InstrumentRequest{
		IdType: investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID, Id: in.InstrumentID,
	})
	if err != nil {
		return nil, GetBondDetailsOut{}, err
	}
	b := resp.GetInstrument()
	out := GetBondDetailsOut{
		UID: b.GetUid(), Ticker: b.GetTicker(), Name: b.GetName(),
		NominalRUB: tinvest.MoneyToFloat(b.GetNominal()), AciRUB: tinvest.MoneyToFloat(b.GetAciValue()),
		MaturityDate:   b.GetMaturityDate().AsTime().Format("2006-01-02"),
		CouponsPerYear: b.GetCouponQuantityPerYear(),
		Amortization:   b.GetAmortizationFlag(), FloatingCoupon: b.GetFloatingCouponFlag(),
	}
	coupons, err := h.CL.Instruments.GetBondCoupons(rctx, &investapi.GetBondCouponsRequest{
		InstrumentId: in.InstrumentID,
		From:         timestamppb.New(time.Now()),
		To:           b.GetMaturityDate(),
	})
	if err != nil {
		return nil, GetBondDetailsOut{}, err
	}
	for _, c := range coupons.GetEvents() {
		out.Coupons = append(out.Coupons, CouponOut{
			Number: c.GetCouponNumber(), Date: c.GetCouponDate().AsTime().Format("2006-01-02"),
			PayOneBondRUB: tinvest.MoneyToFloat(c.GetPayOneBond()),
		})
	}
	return nil, out, nil
}
```

Дополнить импорты `read.go`: `"fmt"`, `"time"`, `"google.golang.org/protobuf/types/known/timestamppb"`.

Дополнить `RegisterRead`:

```go
	mcp.AddTool(s, &mcp.Tool{Name: "get_positions",
		Description: "Остатки по счёту: свободные деньги по валютам и бумаги (balance/blocked)."}, h.GetPositions)
	mcp.AddTool(s, &mcp.Tool{Name: "get_last_prices",
		Description: "Последние цены по списку uid инструментов."}, h.GetLastPrices)
	mcp.AddTool(s, &mcp.Tool{Name: "get_operations",
		Description: "Операции по счёту за период с курсорной пагинацией (has_next/next_cursor)."}, h.GetOperations)
	mcp.AddTool(s, &mcp.Tool{Name: "get_bond_details",
		Description: "Паспорт облигации: номинал, НКД, погашение, амортизация, будущие купоны."}, h.GetBondDetails)
```

- [ ] **Step 4: Тесты зелёные, коммит**

Run: `go test ./internal/mcptools/ -v`
Expected: PASS

```bash
git add internal/mcptools/
git commit -m "feat: MCP read tools positions, prices, operations, bond details"
```

---

### Task 9: MCP trade-инструменты с guard и идемпотентностью

**Goal:** `post_limit_order`, `cancel_order`, `get_orders`, `get_order_state`: проверка счёта первой строкой, риск-цепочка до API, идемпотентный UUID, аудит запрос+ответ.

**Files:**
- Create: `internal/mcptools/trade.go`
- Modify: `internal/risk/engine.go` (добавить геттер `Audit()`)
- Test: `internal/mcptools/trade_test.go`

**Acceptance Criteria:**
- [ ] чужой `account_id` отклоняется до любого вызова API (fake fixture: 0 вызовов)
- [ ] отказ риск-движка (например, `MAX_ORDER_RUB`) — PostOrder не вызывается
- [ ] kill switch файл — отказ, read-методы продолжают работать
- [ ] `PostOrderRequest`: `Quantity` = лоты, `OrderId` = переданный `idempotency_key`, тип LIMIT
- [ ] торговые вызовы уходят с TRADE-токеном, снапшот портфеля — с RO
- [ ] успешная заявка попадает в счётчики и аудит (`order_post` + `order_response`)

**Verify:** `go test ./internal/... -v` → PASS

**Steps:**

- [ ] **Step 1: Тест (RED)**

`internal/mcptools/trade_test.go`:

```go
package mcptools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

func tradeDeps(t *testing.T, f *tinvesttest.Fake) (*Handlers, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"MCP_SECRET":               strings.Repeat("s", 40),
		"TINVEST_TOKEN_RO":         "ro",
		"TINVEST_TOKEN_TRADE":      "trade",
		"TRADING_ENABLED":          "true",
		"ALLOWED_TRADE_ACCOUNT_ID": "acc-exp",
		"INSTRUMENT_WHITELIST":     "uid-sber",
		"KILL_SWITCH_FILE":         filepath.Join(dir, "ks"),
		"MAX_ORDER_RUB":            "10000",
		"MAX_POSITION_SHARE":       "0.9",
		"MAX_ORDERS_PER_DAY":       "10",
		"MAX_TURNOVER_PER_DAY":     "50000",
	}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	audit, err := risk.OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	conn := f.Start(t, tinvest.DialOptions("test")...)
	cache := instruments.New(filepath.Join(dir, "i.json"), 24*time.Hour,
		func(context.Context) ([]instruments.Instrument, error) {
			return []instruments.Instrument{
				{UID: "uid-sber", Ticker: "SBER", Name: "Сбербанк", Lot: 10, Currency: "rub", Type: "share"},
			}, nil
		})
	h := &Handlers{Cfg: cfg, CL: tinvest.NewClients(conn), Cache: cache,
		Risk: risk.NewEngine(cfg, risk.NewCounterStore(filepath.Join(dir, "counters.json")), audit)}
	return h, cfg
}

// fake с портфелем 100k (50k денег, 50k SBER) и успешным PostOrder.
func tradeFake(t *testing.T) *tinvesttest.Fake {
	f := &tinvesttest.Fake{
		GetPortfolioFunc: func(context.Context, *investapi.PortfolioRequest) (*investapi.PortfolioResponse, error) {
			return &investapi.PortfolioResponse{
				TotalAmountShares:     money("rub", 50000),
				TotalAmountCurrencies: money("rub", 50000),
				Positions: []*investapi.PortfolioPosition{{
					InstrumentUid: "uid-sber", InstrumentType: "share",
					Quantity: tinvest.FloatToQuotation(200), CurrentPrice: money("rub", 250),
				}},
			}, nil
		},
		GetPositionsFunc: func(context.Context, *investapi.PositionsRequest) (*investapi.PositionsResponse, error) {
			return &investapi.PositionsResponse{Money: []*investapi.MoneyValue{money("rub", 50000)}}, nil
		},
	}
	f.PostOrderFunc = func(_ context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		return &investapi.PostOrderResponse{
			OrderId:               r.GetOrderId(),
			ExecutionReportStatus: investapi.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_NEW,
		}, nil
	}
	return f
}

func TestPostOrderHappyPath(t *testing.T) {
	f := tradeFake(t)
	var got *investapi.PostOrderRequest
	inner := f.PostOrderFunc
	f.PostOrderFunc = func(ctx context.Context, r *investapi.PostOrderRequest) (*investapi.PostOrderResponse, error) {
		got = r
		return inner(ctx, r)
	}
	h, _ := tradeDeps(t, f)
	_, out, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID: "acc-exp", InstrumentID: "uid-sber", Lots: 2, Price: 250,
		Direction: "buy", IdempotencyKey: "11111111-2222-3333-4444-555555555555",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetQuantity() != 2 || got.GetOrderId() != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("req: quantity=%d order_id=%s", got.GetQuantity(), got.GetOrderId())
	}
	if got.GetOrderType() != investapi.OrderType_ORDER_TYPE_LIMIT || got.GetAccountId() != "acc-exp" {
		t.Errorf("req: %+v", got)
	}
	if tinvest.QuotationToFloat(got.GetPrice()) != 250 {
		t.Errorf("price: %v", got.GetPrice())
	}
	if out.OrderID != "11111111-2222-3333-4444-555555555555" || out.IdempotencyKey == "" {
		t.Errorf("out: %+v", out)
	}
	if f.Auth() != "Bearer trade" {
		t.Errorf("trade token expected, got %q", f.Auth())
	}
}

func TestPostOrderGeneratesKey(t *testing.T) {
	h, _ := tradeDeps(t, tradeFake(t))
	_, out, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID: "acc-exp", InstrumentID: "uid-sber", Lots: 1, Price: 100, Direction: "buy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.IdempotencyKey) != 36 {
		t.Errorf("uuid expected, got %q", out.IdempotencyKey)
	}
}

func TestPostOrderWrongAccountNoAPICall(t *testing.T) {
	f := tradeFake(t)
	h, _ := tradeDeps(t, f)
	_, _, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID: "acc-main", InstrumentID: "uid-sber", Lots: 1, Price: 100, Direction: "buy",
	})
	if err == nil {
		t.Fatal("want error")
	}
	if f.CallCount("PostOrder")+f.CallCount("GetPortfolio")+f.CallCount("GetPositions") != 0 {
		t.Error("no API calls allowed for foreign account")
	}
}

func TestPostOrderRiskRejectNoAPICall(t *testing.T) {
	f := tradeFake(t)
	h, _ := tradeDeps(t, f)
	_, _, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID: "acc-exp", InstrumentID: "uid-sber", Lots: 10, Price: 250, Direction: "buy", // 25000 > 10000
	})
	if err == nil {
		t.Fatal("want risk error")
	}
	if f.CallCount("PostOrder") != 0 {
		t.Error("PostOrder must not be called after risk reject")
	}
}

func TestKillSwitchBlocksTrade(t *testing.T) {
	f := tradeFake(t)
	h, cfg := tradeDeps(t, f)
	os.WriteFile(cfg.KillSwitchFile, nil, 0o644)
	_, _, err := h.PostLimitOrder(context.Background(), nil, PostLimitOrderIn{
		AccountID: "acc-exp", InstrumentID: "uid-sber", Lots: 1, Price: 100, Direction: "buy",
	})
	if err == nil || !strings.Contains(err.Error(), "kill switch") {
		t.Fatalf("want kill switch error, got %v", err)
	}
}

func TestCancelGetOrdersGuard(t *testing.T) {
	f := &tinvesttest.Fake{
		CancelOrderFunc: func(context.Context, *investapi.CancelOrderRequest) (*investapi.CancelOrderResponse, error) {
			return &investapi.CancelOrderResponse{}, nil
		},
		GetOrdersFunc: func(context.Context, *investapi.GetOrdersRequest) (*investapi.GetOrdersResponse, error) {
			return &investapi.GetOrdersResponse{Orders: []*investapi.OrderState{{OrderId: "o-1"}}}, nil
		},
		GetOrderStateFunc: func(context.Context, *investapi.GetOrderStateRequest) (*investapi.OrderState, error) {
			return &investapi.OrderState{OrderId: "o-1"}, nil
		},
	}
	h, _ := tradeDeps(t, f)
	if _, _, err := h.CancelOrder(context.Background(), nil, CancelOrderIn{AccountID: "other", OrderID: "o-1"}); err == nil {
		t.Error("cancel: want guard error")
	}
	if _, _, err := h.GetOrders(context.Background(), nil, GetOrdersIn{AccountID: "other"}); err == nil {
		t.Error("get_orders: want guard error")
	}
	if _, out, err := h.GetOrders(context.Background(), nil, GetOrdersIn{AccountID: "acc-exp"}); err != nil || len(out.Orders) != 1 {
		t.Errorf("get_orders happy: %v %+v", err, out)
	}
	if _, out, err := h.GetOrderState(context.Background(), nil, GetOrderStateIn{AccountID: "acc-exp", OrderID: "o-1"}); err != nil || out.OrderID != "o-1" {
		t.Errorf("get_order_state: %v %+v", err, out)
	}
}
```

- [ ] **Step 2: Запуск — FAIL**

Run: `go test ./internal/mcptools/ -v`
Expected: FAIL (undefined: PostLimitOrderIn)

- [ ] **Step 3: Реализация (GREEN)**

`internal/mcptools/trade.go`:

```go
package mcptools

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"

	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

// guardAccount — первая проверка каждого торгового вызова, до обращения к API.
func (h *Handlers) guardAccount(accountID string) error {
	if accountID != h.Cfg.AllowedTradeAccountID || accountID == "" {
		return fmt.Errorf("%w: %q", risk.ErrAccountForbidden, accountID)
	}
	return nil
}

func (h *Handlers) tradeCtx(ctx context.Context) context.Context {
	return tinvest.WithToken(ctx, h.Cfg.TradeToken())
}

// snapshot собирает состояние торгового счёта для риск-проверок (RO-токен).
func (h *Handlers) snapshot(ctx context.Context) (risk.Snapshot, error) {
	rctx := h.roCtx(ctx)
	snap := risk.Snapshot{PositionValueRUB: map[string]float64{}, PositionLots: map[string]int64{}}
	pf, err := h.CL.Operations.GetPortfolio(rctx, &investapi.PortfolioRequest{AccountId: h.Cfg.AllowedTradeAccountID})
	if err != nil {
		return snap, fmt.Errorf("portfolio snapshot: %w", err)
	}
	for _, m := range []*investapi.MoneyValue{
		pf.GetTotalAmountShares(), pf.GetTotalAmountBonds(), pf.GetTotalAmountEtf(),
		pf.GetTotalAmountCurrencies(), pf.GetTotalAmountFutures(), pf.GetTotalAmountOptions(), pf.GetTotalAmountSp(),
	} {
		snap.TotalRUB += tinvest.MoneyToFloat(m)
	}
	for _, p := range pf.GetPositions() {
		qty := tinvest.QuotationToFloat(p.GetQuantity())
		snap.PositionValueRUB[p.GetInstrumentUid()] = qty * tinvest.MoneyToFloat(p.GetCurrentPrice())
		if inst, ok := h.Cache.Resolve(p.GetInstrumentUid()); ok && inst.Lot > 0 {
			snap.PositionLots[p.GetInstrumentUid()] = int64(qty) / int64(inst.Lot)
		}
	}
	pos, err := h.CL.Operations.GetPositions(rctx, &investapi.PositionsRequest{AccountId: h.Cfg.AllowedTradeAccountID})
	if err != nil {
		return snap, fmt.Errorf("positions snapshot: %w", err)
	}
	for _, m := range pos.GetMoney() {
		if m.GetCurrency() == "rub" {
			snap.FreeRUB += tinvest.MoneyToFloat(m)
		}
	}
	return snap, nil
}

type PostLimitOrderIn struct {
	AccountID      string  `json:"account_id" jsonschema:"должен совпадать с ALLOWED_TRADE_ACCOUNT_ID"`
	InstrumentID   string  `json:"instrument_id" jsonschema:"uid или уникальный тикер из whitelist"`
	Lots           int64   `json:"lots" jsonschema:"количество ЛОТОВ (не штук!)"`
	Price          float64 `json:"price" jsonschema:"лимитная цена за 1 инструмент"`
	Direction      string  `json:"direction" jsonschema:"buy или sell"`
	IdempotencyKey string  `json:"idempotency_key,omitempty" jsonschema:"UUID; при ретрае передать тот же"`
}

type PostLimitOrderOut struct {
	OrderID        string `json:"order_id"`
	IdempotencyKey string `json:"idempotency_key"`
	Status         string `json:"status"`
	Message        string `json:"message,omitempty"`
}

func (h *Handlers) PostLimitOrder(ctx context.Context, _ *mcp.CallToolRequest, in PostLimitOrderIn) (*mcp.CallToolResult, PostLimitOrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, PostLimitOrderOut{}, err
	}
	if err := h.Cache.Ensure(ctx); err != nil {
		return nil, PostLimitOrderOut{}, err
	}
	inst, ok := h.Cache.Resolve(in.InstrumentID)
	if !ok {
		return nil, PostLimitOrderOut{}, fmt.Errorf("unknown instrument: %q", in.InstrumentID)
	}
	snap, err := h.snapshot(ctx)
	if err != nil {
		return nil, PostLimitOrderOut{}, err
	}
	intent := risk.OrderIntent{AccountID: in.AccountID, InstrumentID: inst.UID,
		Lots: in.Lots, Price: in.Price, Direction: in.Direction}
	if err := h.Risk.CheckOrder(intent, inst, snap); err != nil {
		return nil, PostLimitOrderOut{}, err
	}

	key := in.IdempotencyKey
	if key == "" {
		key = uuid.NewString()
	}
	if len(key) > 36 {
		return nil, PostLimitOrderOut{}, fmt.Errorf("idempotency_key longer than 36 chars")
	}
	direction := investapi.OrderDirection_ORDER_DIRECTION_BUY
	if in.Direction == "sell" {
		direction = investapi.OrderDirection_ORDER_DIRECTION_SELL
	}
	req := &investapi.PostOrderRequest{
		AccountId:    in.AccountID,
		InstrumentId: inst.UID,
		Quantity:     in.Lots, // ЛОТЫ: API принимает лоты, штуки = лоты × inst.Lot
		Price:        tinvest.FloatToQuotation(in.Price),
		Direction:    direction,
		OrderType:    investapi.OrderType_ORDER_TYPE_LIMIT,
		OrderId:      key,
	}
	h.Risk.Audit().Log("order_post", map[string]any{"request": req})
	resp, err := h.CL.Orders.PostOrder(h.tradeCtx(ctx), req)
	if err != nil {
		h.Risk.Audit().Log("order_error", map[string]any{"order_id": key, "error": err.Error()})
		return nil, PostLimitOrderOut{}, fmt.Errorf("post order (idempotency_key=%s, safe to retry with it): %w", key, err)
	}
	h.Risk.Audit().Log("order_response", map[string]any{"response": resp})
	h.Risk.RegisterPosted(intent, float64(in.Lots)*float64(inst.Lot)*in.Price)
	return nil, PostLimitOrderOut{
		OrderID: resp.GetOrderId(), IdempotencyKey: key,
		Status: resp.GetExecutionReportStatus().String(), Message: resp.GetMessage(),
	}, nil
}

type CancelOrderIn struct {
	AccountID string `json:"account_id"`
	OrderID   string `json:"order_id"`
}

type CancelOrderOut struct {
	CancelledAt string `json:"cancelled_at,omitempty"`
}

func (h *Handlers) CancelOrder(ctx context.Context, _ *mcp.CallToolRequest, in CancelOrderIn) (*mcp.CallToolResult, CancelOrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, CancelOrderOut{}, err
	}
	h.Risk.Audit().Log("order_cancel", map[string]any{"account_id": in.AccountID, "order_id": in.OrderID})
	resp, err := h.CL.Orders.CancelOrder(h.tradeCtx(ctx), &investapi.CancelOrderRequest{
		AccountId: in.AccountID, OrderId: in.OrderID,
	})
	if err != nil {
		return nil, CancelOrderOut{}, err
	}
	out := CancelOrderOut{}
	if resp.GetTime() != nil {
		out.CancelledAt = resp.GetTime().AsTime().Format(time.RFC3339)
	}
	return nil, out, nil
}

type GetOrdersIn struct {
	AccountID string `json:"account_id"`
}

type OrderOut struct {
	OrderID       string  `json:"order_id"`
	InstrumentUID string  `json:"instrument_uid"`
	Ticker        string  `json:"ticker,omitempty"`
	Direction     string  `json:"direction"`
	Status        string  `json:"status"`
	LotsRequested int64   `json:"lots_requested"`
	LotsExecuted  int64   `json:"lots_executed"`
	InitialPrice  float64 `json:"initial_price"`
}

type GetOrdersOut struct {
	Orders []OrderOut `json:"orders"`
}

func (h *Handlers) orderOut(o *investapi.OrderState) OrderOut {
	out := OrderOut{
		OrderID: o.GetOrderId(), InstrumentUID: o.GetInstrumentUid(),
		Direction: o.GetDirection().String(), Status: o.GetExecutionReportStatus().String(),
		LotsRequested: o.GetLotsRequested(), LotsExecuted: o.GetLotsExecuted(),
		InitialPrice: tinvest.MoneyToFloat(o.GetInitialSecurityPrice()),
	}
	if inst, ok := h.Cache.Resolve(o.GetInstrumentUid()); ok {
		out.Ticker = inst.Ticker
	}
	return out
}

func (h *Handlers) GetOrders(ctx context.Context, _ *mcp.CallToolRequest, in GetOrdersIn) (*mcp.CallToolResult, GetOrdersOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, GetOrdersOut{}, err
	}
	_ = h.Cache.Ensure(ctx)
	resp, err := h.CL.Orders.GetOrders(h.tradeCtx(ctx), &investapi.GetOrdersRequest{AccountId: in.AccountID})
	if err != nil {
		return nil, GetOrdersOut{}, err
	}
	out := GetOrdersOut{}
	for _, o := range resp.GetOrders() {
		out.Orders = append(out.Orders, h.orderOut(o))
	}
	return nil, out, nil
}

type GetOrderStateIn struct {
	AccountID string `json:"account_id"`
	OrderID   string `json:"order_id"`
}

func (h *Handlers) GetOrderState(ctx context.Context, _ *mcp.CallToolRequest, in GetOrderStateIn) (*mcp.CallToolResult, OrderOut, error) {
	if err := h.guardAccount(in.AccountID); err != nil {
		return nil, OrderOut{}, err
	}
	_ = h.Cache.Ensure(ctx)
	o, err := h.CL.Orders.GetOrderState(h.tradeCtx(ctx), &investapi.GetOrderStateRequest{
		AccountId: in.AccountID, OrderId: in.OrderID,
	})
	if err != nil {
		return nil, OrderOut{}, err
	}
	return nil, h.orderOut(o), nil
}

// RegisterTrade вешает торговые инструменты (TRADE-токен, только ALLOWED_TRADE_ACCOUNT_ID).
func RegisterTrade(s *mcp.Server, h *Handlers) {
	mcp.AddTool(s, &mcp.Tool{Name: "post_limit_order",
		Description: "Выставить ЛИМИТНУЮ заявку на экспериментальном счёте. lots — лоты, не штуки. Все риск-лимиты проверяются на сервере. idempotency_key возвращается в ответе; при ретрае передать его же."}, h.PostLimitOrder)
	mcp.AddTool(s, &mcp.Tool{Name: "cancel_order",
		Description: "Отменить активную заявку на экспериментальном счёте."}, h.CancelOrder)
	mcp.AddTool(s, &mcp.Tool{Name: "get_orders",
		Description: "Активные заявки экспериментального счёта."}, h.GetOrders)
	mcp.AddTool(s, &mcp.Tool{Name: "get_order_state",
		Description: "Статус конкретной заявки экспериментального счёта."}, h.GetOrderState)
}
```

Импорт `"time"` добавить в trade.go. В `internal/risk/engine.go` добавить геттер (нужен для аудита из mcptools):

```go
func (e *Engine) Audit() *Audit { return e.audit }
```

- [ ] **Step 4: Тесты зелёные, коммит**

Run: `go test ./internal/... -v`
Expected: PASS (все пакеты)

```bash
git add internal/
git commit -m "feat: MCP trade tools with account guard, risk chain, idempotent order id"
```

---

### Task 10: HTTP-сервер: auth middleware, streamable MCP, main

**Goal:** Собранный бинарник: 401 без секрета, MCP initialize с секретом, graceful shutdown.

**Files:**
- Create: `internal/server/middleware.go`, `internal/server/server.go`, `cmd/tinvest-mcp/main.go`
- Test: `internal/server/server_test.go`

**Acceptance Criteria:**
- [ ] запрос без/с неверным `Authorization` → 401 до маршрутизации MCP
- [ ] `Authorization: Bearer <secret>` → initialize отвечает 200, в ответе `tinvest-mcp`
- [ ] сравнение секрета constant-time
- [ ] `go build ./cmd/tinvest-mcp` собирает бинарник

**Verify:** `go test ./internal/server/ -v && go build ./cmd/tinvest-mcp` → PASS

**Steps:**

- [ ] **Step 1: Тест (RED)**

`internal/server/server_test.go`:

```go
package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	"github.com/VadimOnix/invest-daddy/internal/tinvest/tinvesttest"
)

const secret = "0123456789abcdef0123456789abcdef"

func testHandler(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{"MCP_SECRET": secret, "TINVEST_TOKEN_RO": "ro"}
	cfg, err := config.Load(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	f := &tinvesttest.Fake{}
	conn := f.Start(t, tinvest.DialOptions("test")...)
	audit, err := risk.OpenAudit(filepath.Join(dir, "a.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	h := &mcptools.Handlers{Cfg: cfg, CL: tinvest.NewClients(conn),
		Cache: instruments.New(filepath.Join(dir, "i.json"), 24*time.Hour,
			func(context.Context) ([]instruments.Instrument, error) { return nil, nil }),
		Risk: risk.NewEngine(cfg, risk.NewCounterStore(filepath.Join(dir, "c.json")), audit)}
	return Handler(cfg, h)
}

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func post(t *testing.T, url, auth string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestAuthRequired(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	for _, auth := range []string{"", "Bearer wrong", "Basic abc", "Bearer " + secret + "x"} {
		resp := post(t, ts.URL+"/mcp", auth)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q: status %d, want 401", auth, resp.StatusCode)
		}
	}
}

func TestInitializeWithAuth(t *testing.T) {
	ts := httptest.NewServer(testHandler(t))
	defer ts.Close()

	resp := post(t, ts.URL+"/mcp", "Bearer "+secret)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "tinvest-mcp") {
		t.Errorf("body: %s", body)
	}
}
```

- [ ] **Step 2: Запуск — FAIL**

Run: `go test ./internal/server/ -v`
Expected: FAIL (undefined: Handler)

- [ ] **Step 3: Реализация (GREEN)**

`internal/server/middleware.go`:

```go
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
```

`internal/server/server.go`:

```go
// Package server — сборка MCP-сервера и HTTP-обвязки.
package server

import (
	"net/http"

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

	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", Auth(cfg.MCPSecret, streamable))
	mux.Handle("/mcp/", Auth(cfg.MCPSecret, streamable))
	return mux
}
```

`cmd/tinvest-mcp/main.go`:

```go
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/mcptools"
	"github.com/VadimOnix/invest-daddy/internal/risk"
	"github.com/VadimOnix/invest-daddy/internal/server"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func main() {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	cl, err := tinvest.Dial(cfg.Endpoint, cfg.AppName)
	if err != nil {
		log.Fatalf("dial %s: %v", cfg.Endpoint, err)
	}
	defer cl.Conn.Close()

	audit, err := risk.OpenAudit(cfg.AuditLogFile)
	if err != nil {
		log.Fatalf("audit: %v", err)
	}
	defer audit.Close()

	h := &mcptools.Handlers{
		Cfg:   cfg,
		CL:    cl,
		Cache: instruments.New(filepath.Join(cfg.CacheDir, "instruments.json"), 24*time.Hour, instruments.FetchAll(cl, cfg.ReadToken)),
		Risk:  risk.NewEngine(cfg, risk.NewCounterStore(filepath.Join(cfg.CacheDir, "counters.json")), audit),
	}

	httpSrv := &http.Server{Addr: cfg.ListenAddr, Handler: server.Handler(cfg, h)}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpSrv.Shutdown(shutdownCtx)
	}()

	log.Printf("tinvest-mcp %s listening on %s (sandbox=%v, trading=%v)",
		server.Version, cfg.ListenAddr, cfg.Sandbox, cfg.TradingEnabled)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
```

- [ ] **Step 4: Тесты зелёные, сборка, коммит**

Run: `go test ./... && go build ./cmd/tinvest-mcp`
Expected: PASS, бинарник собран

```bash
git add internal/server/ cmd/
git commit -m "feat: HTTP server with auth middleware and streamable MCP endpoint"
```

---

### Task 11: Деплой-артефакты и README

**Goal:** systemd-юнит, конфиг cloudflared, README с запуском; статическая сборка проверена.

**Files:**
- Create: `deploy/systemd/tinvest-mcp.service`, `deploy/cloudflared/config.yml`
- Modify: `README.md`

**Acceptance Criteria:**
- [ ] `CGO_ENABLED=0 make build` собирает статический бинарник
- [ ] юнит использует `EnvironmentFile=/etc/tinvest-mcp.env`, hardening-директивы присутствуют
- [ ] cloudflared-конфиг проксирует hostname → `http://127.0.0.1:8080`
- [ ] README описывает env, запуск, kill switch, этапы 0–3

**Verify:** `make build && file bin/tinvest-mcp` → статический ELF/Mach-O; `staticcheck ./...` без ошибок

**Steps:**

- [ ] **Step 1: systemd-юнит**

`deploy/systemd/tinvest-mcp.service`:

```ini
[Unit]
Description=T-Invest MCP server
After=network-online.target
Wants=network-online.target

[Service]
User=tinvest
Group=tinvest
EnvironmentFile=/etc/tinvest-mcp.env
ExecStart=/usr/local/bin/tinvest-mcp
WorkingDirectory=/var/lib/tinvest-mcp
Restart=on-failure
RestartSec=3

NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=/var/lib/tinvest-mcp

[Install]
WantedBy=multi-user.target
```

Права: `chmod 600 /etc/tinvest-mcp.env`, владелец root. Данные (кэш, аудит, kill switch) — в `/var/lib/tinvest-mcp`, env: `CACHE_DIR=/var/lib/tinvest-mcp`, `AUDIT_LOG_FILE=/var/lib/tinvest-mcp/audit.jsonl`, `KILL_SWITCH_FILE=/var/lib/tinvest-mcp/killswitch`.

- [ ] **Step 2: cloudflared**

`deploy/cloudflared/config.yml`:

```yaml
# Cloudflare Tunnel: входящие порты на VPS не открываются вообще.
# Setup: cloudflared tunnel create tinvest-mcp && cloudflared tunnel route dns tinvest-mcp mcp.example.com
tunnel: tinvest-mcp
credentials-file: /etc/cloudflared/tinvest-mcp.json

ingress:
  - hostname: mcp.example.com   # заменить на свой поддомен
    service: http://127.0.0.1:8080
  - service: http_status:404
```

Плюс Cloudflare Access: политика Service Token на hostname — второй слой поверх `MCP_SECRET`.

- [ ] **Step 3: README**

Заменить `README.md`:

```markdown
# invest-daddy

MCP-сервер для T-Invest API: чтение портфелей + лимитная торговля строго на одном
экспериментальном счёте. Все риск-лимиты — в коде сервера, не в промпте.

## Запуск

    cp .env.example .env        # заполнить токены и MCP_SECRET
    set -a; source .env; set +a
    make build && ./bin/tinvest-mcp

MCP-эндпоинт: `http://127.0.0.1:8080/mcp`, заголовок `Authorization: Bearer $MCP_SECRET`.

## Инструменты

Чтение (RO-токен): list_accounts, get_portfolio, get_positions, get_operations,
get_last_prices, get_bond_details.
Торговля (TRADE-токен, только `ALLOWED_TRADE_ACCOUNT_ID`): post_limit_order (лимитки,
lots = лоты), cancel_order, get_orders, get_order_state.

## Риск-лимиты (серверные)

MAX_ORDER_RUB, MAX_POSITION_SHARE, MAX_ORDERS_PER_DAY, MAX_TURNOVER_PER_DAY,
INSTRUMENT_WHITELIST (пусто = торговля запрещена), запрет шортов и маржи,
только RUB-инструменты. Аудит: `AUDIT_LOG_FILE` (JSONL).

Kill switch: `touch $KILL_SWITCH_FILE` — торговля мгновенно отключается, чтение работает.

## Этапы

0. Песочница: `TINVEST_SANDBOX=true`, `TINVEST_TOKEN_SANDBOX`; `cmd/sandbox-bootstrap` создаёт счёт.
1. Боевой счёт, `TRADING_ENABLED=false` — только чтение.
2. Paper-режим: решения логируются, не исполняются.
3. Живая торговля: `MAX_ORDER_RUB` 5000–10000.

Деплой: `deploy/systemd/`, `deploy/cloudflared/`.
```

- [ ] **Step 4: Проверка и коммит**

Run: `make build && make lint && go test ./...`
Expected: сборка ок, staticcheck чистый, тесты PASS

```bash
git add deploy/ README.md
git commit -m "feat: systemd unit, cloudflared config, README"
```

---

### Task 12: Этап 0 — прогон в песочнице (USER GATE)

**Goal:** Полный цикл на реальной песочнице: счёт создан и пополнен, все read-инструменты отвечают, лимитная заявка выставлена и отменена, риск-лимиты отбивают нарушения.

**USER-ORDERED GATE — NON-SKIPPABLE.** This task was requested by the user in the current conversation. It MUST NOT be closed by walking around it, by declaring it "verified inline", or by substituting a cheaper check. Close only after every item in `acceptanceCriteria` has been re-validated independently, with output captured.

**Files:**
- Create: `cmd/sandbox-bootstrap/main.go`, `scripts/sandbox_smoke.sh`

**Acceptance Criteria:**
- [ ] `sandbox-bootstrap` открывает счёт в песочнице и зачисляет 100 000 ₽ (вывод: account_id)
- [ ] `scripts/sandbox_smoke.sh` проходит: initialize → tools/list (10 инструментов) → list_accounts → get_portfolio → post_limit_order (внутри лимитов) → get_order_state → cancel_order — каждый шаг HTTP 200 без `isError`
- [ ] заявка сверх `MAX_ORDER_RUB` отклонена с ошибкой `MAX_ORDER_RUB` (лимит сработал)
- [ ] вывод обоих прогонов сохранён в задаче/логе

**Verify:** `TINVEST_SANDBOX=true ./scripts/sandbox_smoke.sh` → `SMOKE OK` (требует `TINVEST_TOKEN_SANDBOX` от пользователя)

**Steps:**

- [ ] **Step 1: sandbox-bootstrap**

`cmd/sandbox-bootstrap/main.go`:

```go
// Команда этапа 0: открыть счёт в песочнице и пополнить на 100 000 ₽.
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"

	"github.com/VadimOnix/invest-daddy/internal/config"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

func main() {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if !cfg.Sandbox {
		log.Fatal("refusing: TINVEST_SANDBOX must be true for bootstrap")
	}
	cl, err := tinvest.Dial(cfg.Endpoint, cfg.AppName)
	if err != nil {
		log.Fatalf("dial: %v", err)
	}
	defer cl.Conn.Close()
	ctx := tinvest.WithToken(context.Background(), cfg.TokenSandbox)

	acc, err := cl.Sandbox.OpenSandboxAccount(ctx, &investapi.OpenSandboxAccountRequest{})
	if err != nil {
		log.Fatalf("open account: %v", err)
	}
	q := tinvest.FloatToQuotation(100_000)
	_, err = cl.Sandbox.SandboxPayIn(ctx, &investapi.SandboxPayInRequest{
		AccountId: acc.GetAccountId(),
		Amount:    &investapi.MoneyValue{Currency: "rub", Units: q.Units, Nano: q.Nano},
	})
	if err != nil {
		log.Fatalf("pay in: %v", err)
	}
	fmt.Println(acc.GetAccountId())
}
```

- [ ] **Step 2: smoke-скрипт**

`scripts/sandbox_smoke.sh`:

```bash
#!/usr/bin/env bash
# Этап 0: полный цикл против песочницы через MCP HTTP.
# Требует: .env с TINVEST_SANDBOX=true, TINVEST_TOKEN_SANDBOX, MCP_SECRET,
# ALLOWED_TRADE_ACCOUNT_ID (из sandbox-bootstrap), TRADING_ENABLED=true,
# INSTRUMENT_WHITELIST с ликвидной бумагой (например SBER).
set -euo pipefail
URL="http://127.0.0.1:8080/mcp"
AUTH="Authorization: Bearer ${MCP_SECRET}"
CT="Content-Type: application/json"
ACC="${ALLOWED_TRADE_ACCOUNT_ID}"

call() { # call <name> <json-rpc body>; падает при isError/error
  local out
  out=$(curl -sS -X POST "$URL" -H "$AUTH" -H "$CT" -H "Accept: application/json, text/event-stream" -d "$2")
  echo "--- $1: $out" | head -c 2000; echo
  echo "$out" | grep -q '"error"' && { echo "FAIL at $1"; exit 1; }
  echo "$out" | grep -q '"isError":true' && { echo "FAIL at $1"; exit 1; }
  return 0
}

tool() { # tool <name> <arguments-json>
  call "$1" "{\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2}}"
}

call initialize '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}}'
call tools/list '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
tool list_accounts '{}'
tool get_portfolio "{\"account_id\":\"$ACC\"}"
tool get_positions "{\"account_id\":\"$ACC\"}"

# Лимитка глубоко ниже рынка (не исполнится), внутри MAX_ORDER_RUB.
tool post_limit_order "{\"account_id\":\"$ACC\",\"instrument_id\":\"SBER\",\"lots\":1,\"price\":100,\"direction\":\"buy\"}"
echo "ORDER POSTED — проверьте order_id выше, затем:"
# get_order_state/cancel_order выполняются вручную с order_id из вывода,
# либо через get_orders:
tool get_orders "{\"account_id\":\"$ACC\"}"

# Нарушение лимита: должно быть ОТКЛОНЕНО риск-движком (isError с MAX_ORDER_RUB).
out=$(curl -sS -X POST "$URL" -H "$AUTH" -H "$CT" -H "Accept: application/json, text/event-stream" \
  -d "{\"jsonrpc\":\"2.0\",\"id\":10,\"method\":\"tools/call\",\"params\":{\"name\":\"post_limit_order\",\"arguments\":{\"account_id\":\"$ACC\",\"instrument_id\":\"SBER\",\"lots\":1000,\"price\":300,\"direction\":\"buy\"}}}")
echo "--- over-limit: $out" | head -c 1000; echo
echo "$out" | grep -q 'MAX_ORDER_RUB' || { echo "FAIL: limit did not trigger"; exit 1; }

echo "SMOKE OK"
```

`chmod +x scripts/sandbox_smoke.sh`.

- [ ] **Step 3: Прогон (требует пользователя)**

Пользователь кладёт `TINVEST_TOKEN_SANDBOX` в `.env`. Затем:

```bash
set -a; source .env; set +a
go run ./cmd/sandbox-bootstrap        # → account_id, вписать в ALLOWED_TRADE_ACCOUNT_ID
./bin/tinvest-mcp &                   # или systemd/foreground
./scripts/sandbox_smoke.sh
```

Expected: `SMOKE OK`; в выводе — успешная заявка (order-posted) и отклонение сверхлимитной (limit-rejected). Вывод сохранить в комментарий задачи.

- [ ] **Step 4: Коммит**

```bash
git add cmd/sandbox-bootstrap/ scripts/
git commit -m "feat: sandbox bootstrap and stage-0 smoke script"
```

---

## Изменение после ревью Task 6 (2026-08-06)

Адверсариальное ревью риск-движка потребовало редизайн: **reserve-then-commit** вместо check-then-register (конкурентные вызовы пробивали дневные лимиты). Актуальный контракт `internal/risk`:

- `Engine.CheckOrder(in, inst, snap) (*Reservation, error)` — атомарно резервирует дневные счётчики при успехе. `Reservation.Release()` — идемпотентный откат: вызывать ТОЛЬКО при однозначном отказе брокера; при таймауте/неоднозначности резерв сохраняется (fail-closed).
- `NewCounterStore(path) (*CounterStore, error)` — битый файл счётчиков = ошибка старта, не тихий сброс лимитов.
- `Audit.Log(...) error`; отказ записи аудита в order_check = отказ заявки.
- `Snapshot.PositionLots` — ДОСТУПНЫЕ лоты: строить из `GetPositions().Securities[].Balance` **делённого на `inst.Lot`** (Balance — в штуках! брокер сам блокирует штуки открытых селлов), НЕ из quantity портфеля.
- Task 9: всю локальную валидацию (`idempotency_key` и т.п.) выполнять ДО `CheckOrder` — иначе ранний return после резервации сжигает слот дневного лимита. `Release()` — на каждом пути однозначного отказа.
- Доля позиции: `(pos+sum)/TotalRUB` (покупка не меняет объём портфеля), fail-closed при TotalRUB ≤ 0.
- Жёсткая валидация входа: lot > 0, price конечна и > 0, InstrumentID == inst.UID, тип инструмента из allowlist.

Task 9 обязан следовать этому контракту (код Task 9 в плане ниже — устаревший в части CheckOrder/RegisterPosted/snapshot; сигнатуры брать из фактического internal/risk).

## Примечания для исполнителя

1. **Дрейф API SDK.** Код плана написан против проверенных сигнатур `invest-api-go-sdk v1.40.1` и `go-sdk v1.7.0`. Если поле/метод не компилируется — смотреть `go doc <pkg> <Symbol>` и править механически, не меняя поведение. Известные проверенные факты: `PostOrderRequest.Quantity` — лоты; `OrderId` — идемпотентный ключ ≤36 симв.; пакет `investapi` импортируется путём `.../invest-api-go-sdk/proto`.
2. **Прокси Go.** `proxy.golang.org` может отдавать 404 на этот модуль — использовать `GOPRIVATE='github.com/russianinvestments/*'`.
3. **Toolchain.** go-sdk требует Go ≥1.25 — локальный go 1.23 сам скачает toolchain (не отключать GOTOOLCHAIN).
4. **Секреты.** Реальные токены никогда не попадают в git: только `.env` (в .gitignore) и `/etc/tinvest-mcp.env`.
5. **Sandbox-эндпоинт** `sandbox-invest-public-api.tbank.ru:443` — если Task 12 получает connection error, свериться с developer.tbank.ru/invest/api и поправить константу в `internal/config/config.go`.



