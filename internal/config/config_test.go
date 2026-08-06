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
