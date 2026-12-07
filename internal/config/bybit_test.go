package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func bybitOnlyValid() map[string]string {
	return map[string]string{
		"MCP_SECRET":       strings.Repeat("s", 40),
		"BYBIT_ENABLED":    "true",
		"BYBIT_API_KEY":    "k-demo",
		"BYBIT_API_SECRET": "sec-demo",
	}
}

func TestBybitOnlyModeDoesNotRequireTInvest(t *testing.T) {
	c, err := Load(env(bybitOnlyValid()))
	if err != nil {
		t.Fatal(err)
	}
	if c.TInvestEnabled {
		t.Error("want TInvestEnabled=false in bybit-only mode")
	}
	if !c.Bybit.Enabled {
		t.Error("want Bybit.Enabled=true")
	}
	if c.Bybit.Env != "demo" || c.Bybit.BaseURL != BybitDemoURL {
		t.Errorf("default env/url: %s / %s", c.Bybit.Env, c.Bybit.BaseURL)
	}
	if c.Bybit.Mode() != "read_only" {
		t.Errorf("mode=%s, want read_only", c.Bybit.Mode())
	}
	if len(c.Bybit.Strategy.Universe) != len(DefaultBybitUniverse) {
		t.Errorf("universe len=%d, want %d", len(c.Bybit.Strategy.Universe), len(DefaultBybitUniverse))
	}
}

func TestBybitPaperModeAllowsNoAPIKeys(t *testing.T) {
	m := map[string]string{
		"MCP_SECRET":             strings.Repeat("s", 40),
		"BYBIT_ENABLED":          "true",
		"BYBIT_PAPER_TRADING":    "true",
		"BYBIT_SYMBOL_WHITELIST": "btcusdt, XAUTUSDT",
	}
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.Bybit.Mode() != "paper" {
		t.Errorf("mode=%s, want paper", c.Bybit.Mode())
	}
	if !c.Bybit.InWhitelist("BTCUSDT") || !c.Bybit.InWhitelist("xautusdt") || c.Bybit.InWhitelist("ETHUSDT") {
		t.Error("case-insensitive whitelist failed")
	}
	if ok, reason := c.Bybit.TradingAllowed(); !ok {
		t.Errorf("paper mode with whitelist should be allowed, got reason=%q", reason)
	}
}

func TestBybitEnvironmentsAndKeys(t *testing.T) {
	for envName, wantURL := range map[string]string{
		"demo":    BybitDemoURL,
		"testnet": BybitTestnetURL,
		"mainnet": BybitMainnetURL,
	} {
		m := bybitOnlyValid()
		m["BYBIT_ENV"] = envName
		c, err := Load(env(m))
		if err != nil {
			t.Fatalf("env %s: %v", envName, err)
		}
		if c.Bybit.BaseURL != wantURL {
			t.Errorf("env %s: url=%s want %s", envName, c.Bybit.BaseURL, wantURL)
		}
	}

	m := bybitOnlyValid()
	m["BYBIT_ENV"] = "bogus"
	if _, err := Load(env(m)); err == nil {
		t.Fatal("want error for invalid BYBIT_ENV")
	}

	// Раздельные RO и TRADE ключи
	m = map[string]string{
		"MCP_SECRET":             strings.Repeat("s", 40),
		"BYBIT_ENABLED":          "true",
		"BYBIT_API_KEY_RO":       "ro-k",
		"BYBIT_API_SECRET_RO":    "ro-s",
		"BYBIT_TRADING_ENABLED":  "true",
		"BYBIT_SYMBOL_WHITELIST": "BTCUSDT",
	}
	if _, err := Load(env(m)); err == nil {
		t.Fatal("want error: trading enabled without trade keys")
	}
	m["BYBIT_API_KEY_TRADE"] = "tr-k"
	m["BYBIT_API_SECRET_TRADE"] = "tr-s"
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.Bybit.APIKeyRO != "ro-k" || c.Bybit.APIKeyTrade != "tr-k" {
		t.Errorf("keys mismatch: ro=%q trade=%q", c.Bybit.APIKeyRO, c.Bybit.APIKeyTrade)
	}
}

func TestBybitDualModeWithTInvest(t *testing.T) {
	m := valid()
	m["BYBIT_ENABLED"] = "true"
	m["BYBIT_API_KEY"] = "k"
	m["BYBIT_API_SECRET"] = "s"
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if !c.TInvestEnabled || !c.Bybit.Enabled {
		t.Errorf("want both enabled: tinvest=%v bybit=%v", c.TInvestEnabled, c.Bybit.Enabled)
	}
}

func TestBybitKillSwitchesAndLimits(t *testing.T) {
	dir := t.TempDir()
	globalKS := filepath.Join(dir, "global_ks")
	bybitKS := filepath.Join(dir, "bybit_ks")

	m := bybitOnlyValid()
	m["BYBIT_TRADING_ENABLED"] = "true"
	m["BYBIT_SYMBOL_WHITELIST"] = "BTCUSDT"
	m["KILL_SWITCH_FILE"] = globalKS
	m["BYBIT_KILL_SWITCH_FILE"] = bybitKS

	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.Bybit.TradingAllowed(); !ok {
		t.Fatal("expected trading allowed")
	}

	// Global kill switch blocks Bybit too
	_ = os.WriteFile(globalKS, nil, 0o600)
	if ok, reason := c.Bybit.TradingAllowed(); ok || !strings.Contains(reason, "kill switch") {
		t.Errorf("global kill switch must block bybit, got ok=%v reason=%q", ok, reason)
	}
	_ = os.Remove(globalKS)

	// Bybit-specific kill switch blocks Bybit
	_ = os.WriteFile(bybitKS, nil, 0o600)
	if ok, reason := c.Bybit.TradingAllowed(); ok || !strings.Contains(reason, "kill switch") {
		t.Errorf("bybit kill switch must block bybit, got ok=%v reason=%q", ok, reason)
	}

	// Invalid leverage > 3.0 rejected for medium-risk profile
	m2 := bybitOnlyValid()
	m2["BYBIT_MAX_LEVERAGE"] = "10"
	if _, err := Load(env(m2)); err == nil {
		t.Fatal("want error for BYBIT_MAX_LEVERAGE=10")
	}
	m2 = bybitOnlyValid()
	m2["BYBIT_MAX_GROSS_LEVERAGE"] = "5"
	if _, err := Load(env(m2)); err == nil {
		t.Fatal("want error for BYBIT_MAX_GROSS_LEVERAGE=5")
	}
}
