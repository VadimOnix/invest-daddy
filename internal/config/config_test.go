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

func TestBoolParsing(t *testing.T) {
	m := valid()
	delete(m, "TINVEST_TOKEN_RO")
	m["TINVEST_SANDBOX"] = "1"
	m["TINVEST_TOKEN_SANDBOX"] = "t"
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Sandbox {
		t.Error("TINVEST_SANDBOX=1 must parse as Sandbox=true")
	}

	m["TINVEST_SANDBOX"] = "TRUE"
	c, err = Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Sandbox {
		t.Error("TINVEST_SANDBOX=TRUE must parse as Sandbox=true")
	}

	m["TINVEST_SANDBOX"] = "bogus"
	if _, err := Load(env(m)); err == nil || !strings.Contains(err.Error(), "TINVEST_SANDBOX") {
		t.Errorf("want Load error mentioning TINVEST_SANDBOX, got %v", err)
	}

	m2 := valid()
	m2["TRADING_ENABLED"] = "bogus"
	if _, err := Load(env(m2)); err == nil || !strings.Contains(err.Error(), "TRADING_ENABLED") {
		t.Errorf("want Load error mentioning TRADING_ENABLED, got %v", err)
	}
}

func TestKillSwitchFailClosed(t *testing.T) {
	m := valid()
	m["TRADING_ENABLED"] = "true"
	m["TINVEST_TOKEN_TRADE"] = "t"
	m["ALLOWED_TRADE_ACCOUNT_ID"] = "a"
	m["INSTRUMENT_WHITELIST"] = "SBER"
	// Путь с NUL-байтом: os.Stat вернёт ошибку, отличную от "не существует"
	// (EINVAL), на всех поддерживаемых платформах (darwin/linux).
	m["KILL_SWITCH_FILE"] = "\x00bad"
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	ok, reason := c.TradingAllowed()
	if ok || !strings.Contains(reason, "kill switch state unknown") {
		t.Errorf("stat error must fail closed, got ok=%v reason=%q", ok, reason)
	}
}

func TestLimitsRange(t *testing.T) {
	m := valid()
	m["MAX_POSITION_SHARE"] = "10"
	if _, err := Load(env(m)); err == nil {
		t.Error("want error for MAX_POSITION_SHARE=10 (>1)")
	}

	m = valid()
	m["MAX_POSITION_SHARE"] = "0"
	if _, err := Load(env(m)); err == nil {
		t.Error("want error for MAX_POSITION_SHARE=0")
	}

	m = valid()
	m["MAX_ORDER_RUB"] = "-5"
	if _, err := Load(env(m)); err == nil {
		t.Error("want error for MAX_ORDER_RUB=-5")
	}

	m = valid()
	m["MAX_ORDERS_PER_DAY"] = "0"
	if _, err := Load(env(m)); err == nil {
		t.Error("want error for MAX_ORDERS_PER_DAY=0")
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

func TestCommissionBpsParsingAndBounds(t *testing.T) {
	c, err := Load(env(valid()))
	if err != nil {
		t.Fatal(err)
	}
	if c.CommissionBps != 30 {
		t.Errorf("default CommissionBps = %v, want 30", c.CommissionBps)
	}

	m := valid()
	m["COMMISSION_BPS"] = "0"
	c, err = Load(env(m))
	if err != nil || c.CommissionBps != 0 {
		t.Fatalf("COMMISSION_BPS=0 must be allowed, got c=%+v err=%v", c, err)
	}

	m["COMMISSION_BPS"] = "-1"
	if _, err := Load(env(m)); err == nil {
		t.Error("want error for negative COMMISSION_BPS")
	}

	m["COMMISSION_BPS"] = "1001"
	if _, err := Load(env(m)); err == nil {
		t.Error("want error for excessive COMMISSION_BPS > 1000")
	}
}

func TestWhitelistCaseInsensitive(t *testing.T) {
	m := valid()
	m["INSTRUMENT_WHITELIST"] = "sber, UID-AbC"
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if !c.InWhitelist("SBER") || !c.InWhitelist("sber") || !c.InWhitelist("uid-abc") {
		t.Errorf("expected case-insensitive whitelist match")
	}
}

func TestPaperTradingConfig(t *testing.T) {
	m := valid()
	m["PAPER_TRADING"] = "true"
	if _, err := Load(env(m)); err == nil {
		t.Fatal("PAPER_TRADING without ALLOWED_TRADE_ACCOUNT_ID must fail")
	}

	m["ALLOWED_TRADE_ACCOUNT_ID"] = "acc-exp"
	m["INSTRUMENT_WHITELIST"] = "SBER"
	c, err := Load(env(m))
	if err != nil {
		t.Fatalf("PAPER_TRADING with RO token + account must pass without trade token: %v", err)
	}
	if !c.PaperTrading || c.TradingEnabled {
		t.Errorf("unexpected mode flags: %+v", c)
	}
	if ok, reason := c.TradingAllowed(); !ok {
		t.Errorf("paper trading with whitelist must be allowed, got reason=%q", reason)
	}

	m["TRADING_ENABLED"] = "true"
	m["TINVEST_TOKEN_TRADE"] = "t.trade"
	if _, err := Load(env(m)); err == nil {
		t.Error("TRADING_ENABLED and PAPER_TRADING together must fail as mutually exclusive")
	}
}

func TestConfigRejectsNaNAndInfFloatsAndHidesKillSwitchPath(t *testing.T) {
	for _, field := range []string{"MAX_ORDER_RUB", "MAX_POSITION_SHARE", "MAX_TURNOVER_PER_DAY", "COMMISSION_BPS"} {
		for _, bad := range []string{"NaN", "nan", "Inf", "+Inf", "-Inf", "Infinity"} {
			m := valid()
			m[field] = bad
			if _, err := Load(env(m)); err == nil {
				t.Errorf("%s=%q must be rejected by config.Load", field, bad)
			}
		}
	}

	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret-internal-path-ks")
	_ = os.WriteFile(secretPath, nil, 0o600)
	m := valid()
	m["PAPER_TRADING"] = "true"
	m["ALLOWED_TRADE_ACCOUNT_ID"] = "acc-1"
	m["INSTRUMENT_WHITELIST"] = "SBER"
	m["KILL_SWITCH_FILE"] = secretPath
	c, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	ok, reason := c.TradingAllowed()
	if ok || !strings.Contains(reason, "kill switch") {
		t.Fatalf("expected kill switch block, got ok=%v reason=%q", ok, reason)
	}
	if strings.Contains(reason, secretPath) {
		t.Errorf("TradingAllowed reason must not leak filesystem path %q: got %q", secretPath, reason)
	}
}

func TestSignalConfigDefaultsAndValidation(t *testing.T) {
	c, err := Load(env(valid()))
	if err != nil {
		t.Fatal(err)
	}
	if c.SignalEntryStartMSK != "10:00" || c.SignalEntryEndMSK != "18:00" || c.SignalEODFlattenStartMSK != "18:35" || c.SignalMainCloseMSK != "18:55" {
		t.Errorf("unexpected time defaults: start=%q end=%q eod=%q close=%q", c.SignalEntryStartMSK, c.SignalEntryEndMSK, c.SignalEODFlattenStartMSK, c.SignalMainCloseMSK)
	}
	if c.SignalMaxSpreadBps <= 0 || c.SignalStopATRMult <= 0 || c.SignalTPATRMult <= 0 || c.SignalStaleOrderSec <= 0 {
		t.Errorf("unexpected numeric defaults: %+v", c)
	}

	m := valid()
	m["SIGNAL_ENTRY_START_MSK"] = "10:15"
	m["SIGNAL_ENTRY_END_MSK"] = "18:00"
	m["SIGNAL_EOD_FLATTEN_START_MSK"] = "18:25"
	m["SIGNAL_MAX_SPREAD_BPS"] = "6.5"
	m["SIGNAL_BROKER_FEE_BPS"] = "4"
	m["SIGNAL_MIN_EDGE_MULT"] = "3.0"
	m["SIGNAL_RSI_MIN"] = "38"
	m["SIGNAL_RSI_MAX"] = "65"
	m["SIGNAL_MIN_VOLUME_RATIO"] = "1.1"
	m["SIGNAL_MIN_IMBALANCE"] = "0.05"
	m["SIGNAL_MIN_ATR_PCT"] = "0.15"
	m["SIGNAL_STOP_ATR_MULT"] = "1.5"
	m["SIGNAL_TP_ATR_MULT"] = "2.8"
	m["SIGNAL_MIN_STOP_PCT"] = "0.30"
	m["SIGNAL_MAX_STOP_PCT"] = "1.20"
	m["SIGNAL_MIN_TP_PCT"] = "0.50"
	m["SIGNAL_MAX_TP_PCT"] = "2.50"
	m["SIGNAL_STALE_ORDER_SEC"] = "180"
	m["SIGNAL_MAX_DAILY_LOSS_RUB"] = "600"
	c, err = Load(env(m))
	if err != nil {
		t.Fatalf("valid custom signal config failed: %v", err)
	}
	if c.SignalMaxSpreadBps != 6.5 || c.SignalBrokerFeeBps != 4 || c.SignalStaleOrderSec != 180 || c.SignalMaxDailyLossRUB != 600 {
		t.Errorf("parsed signal config mismatch: %+v", c)
	}

	// Проверка каноничных имён переменных .env из спецификации (#11 разд. 6) и
	// наследования SignalBrokerFeeBps от COMMISSION_BPS по умолчанию.
	mCanon := valid()
	mCanon["COMMISSION_BPS"] = "4"
	mCanon["MAX_POSITION_SHARE"] = "0.25"
	mCanon["SIGNAL_MAX_CONCURRENT_POSITIONS"] = "2"
	mCanon["SIGNAL_TARGET_POSITION_SHARE"] = "0.24"
	mCanon["SIGNAL_DAILY_LOSS_LIMIT_RUB"] = "750"
	mCanon["SIGNAL_MAX_CONSECUTIVE_SL"] = "3"
	mCanon["SIGNAL_STALE_BUY_ORDER_SEC"] = "150"
	cCanon, err := Load(env(mCanon))
	if err != nil {
		t.Fatalf("canonical .env config failed: %v", err)
	}
	if cCanon.SignalBrokerFeeBps != 4 || cCanon.SignalMaxOpenPositions != 2 ||
		cCanon.SignalTargetPositionShare != 0.24 || cCanon.SignalMaxDailyLossRUB != 750 ||
		cCanon.SignalMaxConsecutiveLosses != 3 || cCanon.SignalStaleOrderSec != 150 {
		t.Errorf("canonical .env mapping broken: %+v", cCanon)
	}

	// Если COMMISSION_BPS поменялся на 30 (потеря тарифа Премиум), SignalBrokerFeeBps обязан унаследовать 30.
	mInvestor := valid()
	mInvestor["COMMISSION_BPS"] = "30"
	cInv, err := Load(env(mInvestor))
	if err != nil || cInv.SignalBrokerFeeBps != 30 {
		t.Errorf("expected SignalBrokerFeeBps to inherit COMMISSION_BPS=30, got %v (err=%v)", cInv.SignalBrokerFeeBps, err)
	}

	// Некорректные значения обязаны отклоняться при старте (fail closed).
	badCases := []map[string]string{
		{"SIGNAL_ENTRY_START_MSK": "25:00"},
		{"SIGNAL_ENTRY_START_MSK": "18:20", "SIGNAL_ENTRY_END_MSK": "10:10"},
		{"SIGNAL_ENTRY_END_MSK": "18:30", "SIGNAL_EOD_FLATTEN_START_MSK": "18:20"},
		{"SIGNAL_MAX_SPREAD_BPS": "0"},
		{"SIGNAL_MAX_SPREAD_BPS": "NaN"},
		{"SIGNAL_RSI_MIN": "70", "SIGNAL_RSI_MAX": "60"},
		{"SIGNAL_MIN_IMBALANCE": "-1.5"},
		{"SIGNAL_STOP_ATR_MULT": "0"},
		{"SIGNAL_TP_ATR_MULT": "-1"},
		{"SIGNAL_MIN_STOP_PCT": "2.0", "SIGNAL_MAX_STOP_PCT": "1.0"},
		{"SIGNAL_STALE_ORDER_SEC": "0"},
		{"SIGNAL_MAX_DAILY_LOSS_RUB": "-10"},
	}
	for i, overrides := range badCases {
		tc := valid()
		for k, v := range overrides {
			tc[k] = v
		}
		if _, err := Load(env(tc)); err == nil {
			t.Errorf("bad case #%d (%v): expected validation error, got nil", i, overrides)
		}
	}
}
