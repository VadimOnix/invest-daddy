package config

import (
	"fmt"
	"math"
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
	PaperTrading          bool
	KillSwitchFile        string
	Whitelist             map[string]struct{}

	MaxOrderRUB       float64
	MaxPositionShare  float64
	MaxOrdersPerDay   int
	MaxTurnoverPerDay float64
	CommissionBps     float64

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
	sandbox, err := parseBool(getenv("TINVEST_SANDBOX"), "TINVEST_SANDBOX", false)
	if err != nil {
		return nil, err
	}
	tradingEnabled, err := parseBool(getenv("TRADING_ENABLED"), "TRADING_ENABLED", false)
	if err != nil {
		return nil, err
	}
	paperTrading, err := parseBool(getenv("PAPER_TRADING"), "PAPER_TRADING", false)
	if err != nil {
		return nil, err
	}

	c := &Config{
		ListenAddr:            get("LISTEN_ADDR", "127.0.0.1:8080"),
		MCPSecret:             strings.TrimSpace(getenv("MCP_SECRET")),
		Sandbox:               sandbox,
		TokenRO:               strings.TrimSpace(getenv("TINVEST_TOKEN_RO")),
		TokenTrade:            strings.TrimSpace(getenv("TINVEST_TOKEN_TRADE")),
		TokenSandbox:          strings.TrimSpace(getenv("TINVEST_TOKEN_SANDBOX")),
		AllowedTradeAccountID: strings.TrimSpace(getenv("ALLOWED_TRADE_ACCOUNT_ID")),
		TradingEnabled:        tradingEnabled,
		PaperTrading:          paperTrading,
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
	if c.CommissionBps, err = parseFloat(get("COMMISSION_BPS", "30"), "COMMISSION_BPS"); err != nil {
		return nil, err
	}

	if !(c.MaxOrderRUB > 0) {
		return nil, fmt.Errorf("MAX_ORDER_RUB must be > 0, got %v", c.MaxOrderRUB)
	}
	if !(c.MaxTurnoverPerDay > 0) {
		return nil, fmt.Errorf("MAX_TURNOVER_PER_DAY must be > 0, got %v", c.MaxTurnoverPerDay)
	}
	if c.MaxOrdersPerDay <= 0 {
		return nil, fmt.Errorf("MAX_ORDERS_PER_DAY must be > 0, got %d", c.MaxOrdersPerDay)
	}
	if !(c.MaxPositionShare > 0 && c.MaxPositionShare <= 1) {
		return nil, fmt.Errorf("MAX_POSITION_SHARE must be in (0, 1], got %v", c.MaxPositionShare)
	}
	if !(c.CommissionBps >= 0 && c.CommissionBps <= 1000) {
		return nil, fmt.Errorf("COMMISSION_BPS must be in [0, 1000], got %v", c.CommissionBps)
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
	if c.TradingEnabled && c.PaperTrading {
		return nil, fmt.Errorf("TRADING_ENABLED and PAPER_TRADING are mutually exclusive")
	}
	if c.TradingEnabled {
		if c.TradeToken() == "" {
			return nil, fmt.Errorf("TRADING_ENABLED requires a trade token")
		}
		if c.AllowedTradeAccountID == "" {
			return nil, fmt.Errorf("TRADING_ENABLED requires ALLOWED_TRADE_ACCOUNT_ID")
		}
	}
	if c.PaperTrading {
		if c.AllowedTradeAccountID == "" {
			return nil, fmt.Errorf("PAPER_TRADING requires ALLOWED_TRADE_ACCOUNT_ID")
		}
	}
	return c, nil
}

func parseFloat(s, name string) (float64, error) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%s: must be a finite number, got %q", name, s)
	}
	return v, nil
}

// parseBool делает строгий разбор булевых env-переменных: пустая строка —
// значение по умолчанию, иначе только валидные strconv.ParseBool-значения
// (1/t/T/TRUE/true/True/0/f/F/FALSE/false/False). Опечатка — ошибка, а не
// молчаливое false.
func parseBool(raw, name string, def bool) (bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s: invalid boolean %q", name, raw)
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
	if _, ok := c.Whitelist[idOrTicker]; ok {
		return true
	}
	for k := range c.Whitelist {
		if strings.EqualFold(k, idOrTicker) {
			return true
		}
	}
	return false
}

func (c *Config) Mode() string {
	switch {
	case c.TradingEnabled:
		return "live"
	case c.PaperTrading:
		return "paper"
	default:
		return "disabled"
	}
}

// TradingAllowed — динамические условия (вызывается на каждый торговый запрос).
func (c *Config) TradingAllowed() (bool, string) {
	if !c.TradingEnabled && !c.PaperTrading {
		return false, "trading disabled by TRADING_ENABLED"
	}
	if len(c.Whitelist) == 0 {
		return false, "instrument whitelist is empty"
	}
	switch _, err := os.Stat(c.KillSwitchFile); {
	case err == nil:
		return false, "kill switch active"
	case !os.IsNotExist(err):
		return false, "kill switch state unknown"
	}
	return true, ""
}
