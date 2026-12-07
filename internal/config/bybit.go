package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	BybitMainnetURL = "https://api.bybit.com"
	BybitDemoURL    = "https://api-demo.bybit.com"
	BybitTestnetURL = "https://api-testnet.bybit.com"
)

// DefaultBybitUniverse — 14 высоколиквидных пар Bybit (Spot + Linear USDT),
// включая XAUTUSDT (токенизированное золото как защитный актив), прошедших
// 3-летний бэктест на реальных данных Bybit V5 (2024 bull / 2025 chop / 2026 bear).
var DefaultBybitUniverse = []string{
	"BTCUSDT", "ETHUSDT", "SOLUSDT", "BNBUSDT", "XRPUSDT",
	"LINKUSDT", "DOGEUSDT", "ADAUSDT", "AVAXUSDT", "SUIUSDT",
	"AAVEUSDT", "LTCUSDT", "NEARUSDT", "XAUTUSDT",
}

// BybitStrategyConfig задаёт параметры всепогодной стратегии
// (Volatility-Targeted Dual-Momentum L/S + Delta-Neutral Funding Carry Overlay).
type BybitStrategyConfig struct {
	Universe       []string
	TargetVol      float64 // целевая годовая волатильность портфеля, напр. 0.15 (15%)
	TopLong        int     // макс. число направленных лонгов
	TopShort       int     // макс. число направленных шортов
	HoldBuffer     int     // буфер рангового гистерезиса для снижения оборота
	RebalDeadband  float64 // порог игнорирования мелкого дрейфа доли (0.05 = 5%)
	ATRStopMult    float64 // множитель катастрофического стопа (4.0 * ATR14)
	BreadthRegime  bool    // адаптация к широте крипторынка (% активов > EMA50)
	CarryEnabled   bool    // оверлей дельта-нейтрального funding carry на свободную маржу
	CarryEntryAPR  float64 // минимальный 7d/3d APR фандинга для входа (0.12 = 12%)
	CarryExitAPR   float64 // порог выхода из funding carry (0.03 = 3%)
	CarryMaxAlloc  float64 // макс. доля капитала в funding carry (0.65 = 65%)
	DDThrottleFrom float64 // начало плавного снижения риска (0.03 = 3% просадки)
	DDThrottleFull float64 // полная глубина снижения риска (0.12 = 12% просадки)
	DDMinScale     float64 // минимальный множитель риска при просадке (0.35 = 35%)
}

// BybitConfig — конфигурация подключения и серверных риск-лимитов биржи Bybit V5 (UTA).
type BybitConfig struct {
	Enabled bool
	Env     string // demo | testnet | mainnet
	BaseURL string

	APIKeyRO       string
	APISecretRO    string
	APIKeyTrade    string
	APISecretTrade string

	AllowedUID     string
	TradingEnabled bool
	PaperTrading   bool
	KillSwitchFile string
	GlobalKillFile string

	Whitelist map[string]struct{}

	MaxOrderUSDT          float64
	MaxPositionShare      float64
	MaxGrossLeverage      float64
	MaxLeverage           float64
	MaxOrdersPerDay       int
	MaxTurnoverPerDayUSDT float64
	MaxPriceDeviationPct  float64
	MaxDailyLossPct       float64
	MaxDrawdownPct        float64
	AllowShorts           bool
	PaperInitialUSDT      float64

	AuditLogFile string
	CacheDir     string

	Strategy BybitStrategyConfig
}

func loadBybitConfig(getenv func(string) string, globalKillFile, cacheDir string) (BybitConfig, error) {
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}

	enabled, err := parseBool(getenv("BYBIT_ENABLED"), "BYBIT_ENABLED", false)
	if err != nil {
		return BybitConfig{}, err
	}
	tradingEnabled, err := parseBool(getenv("BYBIT_TRADING_ENABLED"), "BYBIT_TRADING_ENABLED", false)
	if err != nil {
		return BybitConfig{}, err
	}
	paperTrading, err := parseBool(getenv("BYBIT_PAPER_TRADING"), "BYBIT_PAPER_TRADING", false)
	if err != nil {
		return BybitConfig{}, err
	}
	allowShorts, err := parseBool(getenv("BYBIT_ALLOW_SHORTS"), "BYBIT_ALLOW_SHORTS", true)
	if err != nil {
		return BybitConfig{}, err
	}
	breadthRegime, err := parseBool(getenv("BYBIT_STRATEGY_BREADTH_REGIME"), "BYBIT_STRATEGY_BREADTH_REGIME", true)
	if err != nil {
		return BybitConfig{}, err
	}
	carryEnabled, err := parseBool(getenv("BYBIT_STRATEGY_CARRY_ENABLED"), "BYBIT_STRATEGY_CARRY_ENABLED", true)
	if err != nil {
		return BybitConfig{}, err
	}

	envName := strings.ToLower(get("BYBIT_ENV", "demo"))
	var defaultBaseURL string
	switch envName {
	case "demo":
		defaultBaseURL = BybitDemoURL
	case "testnet":
		defaultBaseURL = BybitTestnetURL
	case "mainnet":
		defaultBaseURL = BybitMainnetURL
	default:
		return BybitConfig{}, fmt.Errorf("BYBIT_ENV: invalid value %q (want demo, testnet, or mainnet)", envName)
	}

	// Поддержка раздельных ключей RO / TRADE с фолбэком на единую пару BYBIT_API_KEY/SECRET.
	sharedKey := strings.TrimSpace(getenv("BYBIT_API_KEY"))
	sharedSecret := strings.TrimSpace(getenv("BYBIT_API_SECRET"))
	keyRO := strings.TrimSpace(getenv("BYBIT_API_KEY_RO"))
	secretRO := strings.TrimSpace(getenv("BYBIT_API_SECRET_RO"))
	if keyRO == "" && secretRO == "" {
		keyRO, secretRO = sharedKey, sharedSecret
	}
	keyTrade := strings.TrimSpace(getenv("BYBIT_API_KEY_TRADE"))
	secretTrade := strings.TrimSpace(getenv("BYBIT_API_SECRET_TRADE"))
	if keyTrade == "" && secretTrade == "" {
		keyTrade, secretTrade = sharedKey, sharedSecret
	}

	bc := BybitConfig{
		Enabled:        enabled,
		Env:            envName,
		BaseURL:        strings.TrimRight(get("BYBIT_BASE_URL", defaultBaseURL), "/"),
		APIKeyRO:       keyRO,
		APISecretRO:    secretRO,
		APIKeyTrade:    keyTrade,
		APISecretTrade: secretTrade,
		AllowedUID:     strings.TrimSpace(getenv("BYBIT_ALLOWED_UID")),
		TradingEnabled: tradingEnabled,
		PaperTrading:   paperTrading,
		KillSwitchFile: get("BYBIT_KILL_SWITCH_FILE", cacheDir+"/bybit_killswitch"),
		GlobalKillFile: globalKillFile,
		Whitelist:      map[string]struct{}{},
		AllowShorts:    allowShorts,
		AuditLogFile:   get("BYBIT_AUDIT_LOG_FILE", cacheDir+"/bybit_audit.jsonl"),
		CacheDir:       cacheDir,
	}

	for _, item := range strings.Split(getenv("BYBIT_SYMBOL_WHITELIST"), ",") {
		if s := strings.ToUpper(strings.TrimSpace(item)); s != "" {
			bc.Whitelist[s] = struct{}{}
		}
	}

	if bc.MaxOrderUSDT, err = parseFloat(get("BYBIT_MAX_ORDER_USDT", "500"), "BYBIT_MAX_ORDER_USDT"); err != nil {
		return BybitConfig{}, err
	}
	if bc.MaxPositionShare, err = parseFloat(get("BYBIT_MAX_POSITION_SHARE", "0.28"), "BYBIT_MAX_POSITION_SHARE"); err != nil {
		return BybitConfig{}, err
	}
	if bc.MaxGrossLeverage, err = parseFloat(get("BYBIT_MAX_GROSS_LEVERAGE", "1.35"), "BYBIT_MAX_GROSS_LEVERAGE"); err != nil {
		return BybitConfig{}, err
	}
	if bc.MaxLeverage, err = parseFloat(get("BYBIT_MAX_LEVERAGE", "2.0"), "BYBIT_MAX_LEVERAGE"); err != nil {
		return BybitConfig{}, err
	}
	if bc.MaxOrdersPerDay, err = strconv.Atoi(get("BYBIT_MAX_ORDERS_PER_DAY", "30")); err != nil {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_ORDERS_PER_DAY: %w", err)
	}
	if bc.MaxTurnoverPerDayUSDT, err = parseFloat(get("BYBIT_MAX_TURNOVER_PER_DAY_USDT", "5000"), "BYBIT_MAX_TURNOVER_PER_DAY_USDT"); err != nil {
		return BybitConfig{}, err
	}
	if bc.MaxPriceDeviationPct, err = parseFloat(get("BYBIT_MAX_PRICE_DEVIATION_PCT", "3.0"), "BYBIT_MAX_PRICE_DEVIATION_PCT"); err != nil {
		return BybitConfig{}, err
	}
	if bc.MaxDailyLossPct, err = parseFloat(get("BYBIT_MAX_DAILY_LOSS_PCT", "3.0"), "BYBIT_MAX_DAILY_LOSS_PCT"); err != nil {
		return BybitConfig{}, err
	}
	if bc.MaxDrawdownPct, err = parseFloat(get("BYBIT_MAX_DRAWDOWN_PCT", "12.0"), "BYBIT_MAX_DRAWDOWN_PCT"); err != nil {
		return BybitConfig{}, err
	}
	if bc.PaperInitialUSDT, err = parseFloat(get("BYBIT_PAPER_INITIAL_USDT", "10000"), "BYBIT_PAPER_INITIAL_USDT"); err != nil {
		return BybitConfig{}, err
	}

	// Параметры стратегии (всепогодный профиль среднего риска по умолчанию).
	st := BybitStrategyConfig{
		BreadthRegime: breadthRegime,
		CarryEnabled:  carryEnabled,
	}
	if rawUni := strings.TrimSpace(getenv("BYBIT_STRATEGY_UNIVERSE")); rawUni != "" {
		for _, item := range strings.Split(rawUni, ",") {
			if s := strings.ToUpper(strings.TrimSpace(item)); s != "" {
				st.Universe = append(st.Universe, s)
			}
		}
	} else {
		st.Universe = append([]string(nil), DefaultBybitUniverse...)
	}
	if st.TargetVol, err = parseFloat(get("BYBIT_STRATEGY_TARGET_VOL", "0.15"), "BYBIT_STRATEGY_TARGET_VOL"); err != nil {
		return BybitConfig{}, err
	}
	if st.TopLong, err = strconv.Atoi(get("BYBIT_STRATEGY_TOP_LONG", "4")); err != nil {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_TOP_LONG: %w", err)
	}
	if st.TopShort, err = strconv.Atoi(get("BYBIT_STRATEGY_TOP_SHORT", "3")); err != nil {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_TOP_SHORT: %w", err)
	}
	if st.HoldBuffer, err = strconv.Atoi(get("BYBIT_STRATEGY_HOLD_BUFFER", "2")); err != nil {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_HOLD_BUFFER: %w", err)
	}
	if st.RebalDeadband, err = parseFloat(get("BYBIT_STRATEGY_REBAL_DEADBAND", "0.05"), "BYBIT_STRATEGY_REBAL_DEADBAND"); err != nil {
		return BybitConfig{}, err
	}
	if st.ATRStopMult, err = parseFloat(get("BYBIT_STRATEGY_ATR_STOP_MULT", "4.0"), "BYBIT_STRATEGY_ATR_STOP_MULT"); err != nil {
		return BybitConfig{}, err
	}
	if st.CarryEntryAPR, err = parseFloat(get("BYBIT_STRATEGY_CARRY_ENTRY_APR", "0.12"), "BYBIT_STRATEGY_CARRY_ENTRY_APR"); err != nil {
		return BybitConfig{}, err
	}
	if st.CarryExitAPR, err = parseFloat(get("BYBIT_STRATEGY_CARRY_EXIT_APR", "0.03"), "BYBIT_STRATEGY_CARRY_EXIT_APR"); err != nil {
		return BybitConfig{}, err
	}
	if st.CarryMaxAlloc, err = parseFloat(get("BYBIT_STRATEGY_CARRY_MAX_ALLOC", "0.65"), "BYBIT_STRATEGY_CARRY_MAX_ALLOC"); err != nil {
		return BybitConfig{}, err
	}
	if st.DDThrottleFrom, err = parseFloat(get("BYBIT_STRATEGY_DD_START", "0.03"), "BYBIT_STRATEGY_DD_START"); err != nil {
		return BybitConfig{}, err
	}
	if st.DDThrottleFull, err = parseFloat(get("BYBIT_STRATEGY_DD_FULL", "0.12"), "BYBIT_STRATEGY_DD_FULL"); err != nil {
		return BybitConfig{}, err
	}
	if st.DDMinScale, err = parseFloat(get("BYBIT_STRATEGY_DD_MIN_SCALE", "0.35"), "BYBIT_STRATEGY_DD_MIN_SCALE"); err != nil {
		return BybitConfig{}, err
	}
	bc.Strategy = st

	if !bc.Enabled {
		return bc, nil
	}

	// Строгая валидация диапазонов при BYBIT_ENABLED=true (fail-fast на старте).
	if bc.MaxOrderUSDT <= 0 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_ORDER_USDT must be > 0, got %v", bc.MaxOrderUSDT)
	}
	if bc.MaxPositionShare <= 0 || bc.MaxPositionShare > 1 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_POSITION_SHARE must be in (0, 1], got %v", bc.MaxPositionShare)
	}
	if bc.MaxGrossLeverage <= 0 || bc.MaxGrossLeverage > 2.5 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_GROSS_LEVERAGE must be in (0, 2.5], got %v", bc.MaxGrossLeverage)
	}
	if bc.MaxLeverage < 1.0 || bc.MaxLeverage > 3.0 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_LEVERAGE must be in [1.0, 3.0] for medium-risk profile, got %v", bc.MaxLeverage)
	}
	if bc.MaxOrdersPerDay <= 0 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_ORDERS_PER_DAY must be > 0, got %d", bc.MaxOrdersPerDay)
	}
	if bc.MaxTurnoverPerDayUSDT <= 0 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_TURNOVER_PER_DAY_USDT must be > 0, got %v", bc.MaxTurnoverPerDayUSDT)
	}
	if bc.MaxPriceDeviationPct <= 0 || bc.MaxPriceDeviationPct > 20 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_PRICE_DEVIATION_PCT must be in (0, 20], got %v", bc.MaxPriceDeviationPct)
	}
	if bc.MaxDailyLossPct <= 0 || bc.MaxDailyLossPct > 25 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_DAILY_LOSS_PCT must be in (0, 25], got %v", bc.MaxDailyLossPct)
	}
	if bc.MaxDrawdownPct <= 0 || bc.MaxDrawdownPct > 40 {
		return BybitConfig{}, fmt.Errorf("BYBIT_MAX_DRAWDOWN_PCT must be in (0, 40], got %v", bc.MaxDrawdownPct)
	}
	if bc.PaperInitialUSDT <= 0 {
		return BybitConfig{}, fmt.Errorf("BYBIT_PAPER_INITIAL_USDT must be > 0, got %v", bc.PaperInitialUSDT)
	}
	if st.TargetVol <= 0.02 || st.TargetVol > 0.40 {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_TARGET_VOL must be in (0.02, 0.40], got %v", st.TargetVol)
	}
	if st.TopLong < 0 || st.TopShort < 0 || (st.TopLong == 0 && st.TopShort == 0) {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_TOP_LONG/SHORT invalid: %d/%d", st.TopLong, st.TopShort)
	}
	if st.HoldBuffer < 0 {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_HOLD_BUFFER must be >= 0, got %d", st.HoldBuffer)
	}
	if st.RebalDeadband < 0 || st.RebalDeadband > 0.5 {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_REBAL_DEADBAND must be in [0, 0.5], got %v", st.RebalDeadband)
	}
	if st.ATRStopMult < 0 || st.ATRStopMult > 15 {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_ATR_STOP_MULT must be in [0, 15], got %v", st.ATRStopMult)
	}
	if st.CarryExitAPR < 0 || st.CarryEntryAPR <= st.CarryExitAPR {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_CARRY_ENTRY_APR (%v) must be > CARRY_EXIT_APR (%v) >= 0", st.CarryEntryAPR, st.CarryExitAPR)
	}
	if st.CarryMaxAlloc < 0 || st.CarryMaxAlloc > 0.90 {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_CARRY_MAX_ALLOC must be in [0, 0.90], got %v", st.CarryMaxAlloc)
	}
	if st.DDThrottleFrom < 0 || st.DDThrottleFull <= st.DDThrottleFrom || st.DDMinScale <= 0 || st.DDMinScale > 1 {
		return BybitConfig{}, fmt.Errorf("BYBIT_STRATEGY_DD_* invalid: start=%v full=%v min_scale=%v", st.DDThrottleFrom, st.DDThrottleFull, st.DDMinScale)
	}
	if (bc.APIKeyRO == "") != (bc.APISecretRO == "") {
		return BybitConfig{}, fmt.Errorf("BYBIT_API_KEY_RO and BYBIT_API_SECRET_RO must both be set or both empty")
	}
	if (bc.APIKeyTrade == "") != (bc.APISecretTrade == "") {
		return BybitConfig{}, fmt.Errorf("BYBIT_API_KEY_TRADE and BYBIT_API_SECRET_TRADE must both be set or both empty")
	}
	// В paper-режиме допускается работа без приватных API-ключей (публичные рыночные данные + локальный симулятор).
	if !bc.PaperTrading && bc.APIKeyRO == "" {
		return BybitConfig{}, fmt.Errorf("BYBIT_ENABLED=true without BYBIT_PAPER_TRADING requires BYBIT_API_KEY (or BYBIT_API_KEY_RO)")
	}
	if bc.TradingEnabled && !bc.PaperTrading && (bc.APIKeyTrade == "" || bc.APISecretTrade == "") {
		return BybitConfig{}, fmt.Errorf("BYBIT_TRADING_ENABLED=true requires BYBIT_API_KEY_TRADE/SECRET_TRADE (or BYBIT_API_KEY/SECRET)")
	}
	return bc, nil
}

// Mode возвращает человекочитаемый режим работы Bybit-плагина.
func (b *BybitConfig) Mode() string {
	if !b.Enabled {
		return "disabled"
	}
	if b.PaperTrading {
		return "paper"
	}
	if !b.TradingEnabled {
		return "read_only"
	}
	return "live_" + b.Env
}

// InWhitelist проверяет допуск символа без учёта регистра.
func (b *BybitConfig) InWhitelist(symbol string) bool {
	_, ok := b.Whitelist[strings.ToUpper(strings.TrimSpace(symbol))]
	return ok
}

// TradingAllowed — динамическая проверка допуска к торговле (вызывается на каждый ордер).
// Любой kill-switch файл (общий или Bybit-специфичный) блокирует торговлю fail-closed.
func (b *BybitConfig) TradingAllowed() (bool, string) {
	if !b.Enabled {
		return false, "bybit plugin is disabled"
	}
	if !b.TradingEnabled && !b.PaperTrading {
		return false, "bybit trading disabled by BYBIT_TRADING_ENABLED"
	}
	if len(b.Whitelist) == 0 {
		return false, "bybit symbol whitelist is empty"
	}
	for _, ks := range []string{b.GlobalKillFile, b.KillSwitchFile} {
		if ks == "" {
			continue
		}
		switch _, err := os.Stat(ks); {
		case err == nil:
			return false, "kill switch file present: " + ks
		case !os.IsNotExist(err):
			return false, "kill switch state unknown: " + err.Error()
		}
	}
	return true, ""
}
