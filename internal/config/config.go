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

	// Параметры интрадей-сигналов и микроструктурных фильтров.
	SignalEntryStartMSK      string
	SignalEntryEndMSK        string
	SignalEODFlattenStartMSK string
	SignalMainCloseMSK       string
	SignalEntryStartMin      int
	SignalEntryEndMin        int
	SignalEODFlattenStartMin int
	SignalMainCloseMin       int

	SignalMaxSpreadBps         float64
	SignalBrokerFeeBps         float64
	SignalMinEdgeMult          float64
	SignalRSIMin               float64
	SignalRSIMax               float64
	SignalMinVolumeRatio       float64
	SignalMinImbalance         float64
	SignalMinATRPct            float64
	SignalMaxATRPct            float64
	SignalStopATRMult          float64
	SignalTPATRMult            float64
	SignalMinStopPct           float64
	SignalMaxStopPct           float64
	SignalMinTPPct             float64
	SignalMaxTPPct             float64
	SignalPullbackEMA21Tol     float64
	SignalPullbackVWAPTol      float64
	SignalMinDepthMult         float64
	SignalStaleOrderSec        int
	SignalStaleSellOrderSec    int
	SignalStaleBuyDriftBps     float64
	SignalTimeStopMin          int
	SignalTimeStopMaxPnLPct    float64
	SignalCooldownAfterExitMin int
	SignalMaxOpenPositions     int
	SignalTargetPositionShare  float64
	SignalRiskPerTradeShare    float64
	SignalMinOrderRUB          float64
	SignalMaxDailyLossRUB      float64
	SignalMaxConsecutiveLosses int

	// Параметры автопарковки свободного кэша в фонд денежного рынка (например TMON@, SBFR, LQDT).
	CashParkingUID          string
	CashParkingBufferRUB    float64
	CashParkingMinSweepRUB  float64
	CashParkingMaxSpreadBps float64
	CashParkingFeeBps       float64

	// Параметры хеджированных фьючерсов FORTS и теневого/бумажного дивидендного движка (C4 Post / P5 Post).
	AllowHedgedFutures         bool
	HedgedFuturesMarginReserve float64
	HedgedFuturesCashCushion   float64
	HedgedFuturesMaxRatio      float64
	HedgedFuturesCommissionBps float64

	DividendMinYield      float64
	DividendMaxYield      float64
	DividendMinADVRUB     float64
	DividendMaxSlots      int
	DividendParkingUID    string
	DividendRollDays      int
	DividendMinExpiryDays int

	// Изолированный контур «Цифрового счёта» (ЦФА / смарт-контракты Атомайз, debt_dfa).
	AllowedDFAAccountID  string
	DFATradingEnabled    bool
	DFAAllowSell         bool
	DFAWhitelist         map[string]struct{}
	DFAMaxOrderRUB       float64
	DFAMaxIssuerShare    float64
	DFAMaxBBBShare       float64
	DFAMaxOrdersPerDay   int
	DFAMaxTurnoverPerDay float64
	DFACommissionBps     float64
	DFAMinSweepRUB       float64
	DFADistressBidPct    float64

	CacheDir     string
	AuditLogFile string
	AppName      string

	// Встроенный автономный 24/7 автопилот внутри tinvest-mcp (работает на NAS без Mac/Orca).
	// По умолчанию всё отключено (fail-closed).
	DividendAutopilotEnabled     bool
	DividendAutopilotIntervalSec int
	DividendAutopilotMaxSpreadBps float64
	DFAAutopilotEnabled          bool
	DFAAutopilotIntervalSec      int
	BybitAutopilotEnabled        bool
	BybitAutopilotIntervalSec    int
	AutopilotDryRun              bool
	AutopilotLogFile             string

	TInvestEnabled bool
	Bybit          BybitConfig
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
	dfaTradingEnabled, err := parseBool(getenv("DFA_TRADING_ENABLED"), "DFA_TRADING_ENABLED", false)
	if err != nil {
		return nil, err
	}
	dfaAllowSell, err := parseBool(getenv("DFA_ALLOW_SELL"), "DFA_ALLOW_SELL", false)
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
		AllowedDFAAccountID:   strings.TrimSpace(getenv("ALLOWED_DFA_ACCOUNT_ID")),
		DFATradingEnabled:     dfaTradingEnabled,
		DFAAllowSell:          dfaAllowSell,
		KillSwitchFile:        get("KILL_SWITCH_FILE", "./data/killswitch"),
		CacheDir:              get("CACHE_DIR", "./data"),
		AuditLogFile:          get("AUDIT_LOG_FILE", "./data/audit.jsonl"),
		AppName:               get("TINVEST_APP_NAME", "VadimOnix.invest-daddy"),
		Whitelist:             map[string]struct{}{},
		DFAWhitelist:          map[string]struct{}{},
	}
	c.Endpoint = get("TINVEST_ENDPOINT", map[bool]string{true: sandboxEndpoint, false: prodEndpoint}[c.Sandbox])

	if c.DividendAutopilotEnabled, err = parseBool(getenv("DIVIDEND_AUTOPILOT_ENABLED"), "DIVIDEND_AUTOPILOT_ENABLED", false); err != nil {
		return nil, err
	}
	if c.DividendAutopilotIntervalSec, err = strconv.Atoi(get("DIVIDEND_AUTOPILOT_INTERVAL_SEC", "300")); err != nil {
		return nil, fmt.Errorf("DIVIDEND_AUTOPILOT_INTERVAL_SEC: %w", err)
	}
	if c.DividendAutopilotMaxSpreadBps, err = parseFloat(get("DIVIDEND_AUTOPILOT_MAX_SPREAD_BPS", "15.0"), "DIVIDEND_AUTOPILOT_MAX_SPREAD_BPS"); err != nil {
		return nil, err
	}
	if c.DFAAutopilotEnabled, err = parseBool(getenv("DFA_AUTOPILOT_ENABLED"), "DFA_AUTOPILOT_ENABLED", false); err != nil {
		return nil, err
	}
	if c.DFAAutopilotIntervalSec, err = strconv.Atoi(get("DFA_AUTOPILOT_INTERVAL_SEC", "600")); err != nil {
		return nil, fmt.Errorf("DFA_AUTOPILOT_INTERVAL_SEC: %w", err)
	}
	if c.BybitAutopilotEnabled, err = parseBool(getenv("BYBIT_AUTOPILOT_ENABLED"), "BYBIT_AUTOPILOT_ENABLED", false); err != nil {
		return nil, err
	}
	if c.BybitAutopilotIntervalSec, err = strconv.Atoi(get("BYBIT_AUTOPILOT_INTERVAL_SEC", "900")); err != nil {
		return nil, fmt.Errorf("BYBIT_AUTOPILOT_INTERVAL_SEC: %w", err)
	}
	if c.AutopilotDryRun, err = parseBool(getenv("AUTOPILOT_DRY_RUN"), "AUTOPILOT_DRY_RUN", false); err != nil {
		return nil, err
	}
	c.AutopilotLogFile = get("AUTOPILOT_LOG_FILE", "./data/autopilot.jsonl")
	if c.DividendAutopilotIntervalSec < 30 || c.DividendAutopilotIntervalSec > 3600 {
		return nil, fmt.Errorf("DIVIDEND_AUTOPILOT_INTERVAL_SEC must be in [30, 3600], got %d", c.DividendAutopilotIntervalSec)
	}
	if !(c.DividendAutopilotMaxSpreadBps > 0 && c.DividendAutopilotMaxSpreadBps <= 200) {
		return nil, fmt.Errorf("DIVIDEND_AUTOPILOT_MAX_SPREAD_BPS must be in (0, 200], got %v", c.DividendAutopilotMaxSpreadBps)
	}
	if c.DFAAutopilotIntervalSec < 30 || c.DFAAutopilotIntervalSec > 3600 {
		return nil, fmt.Errorf("DFA_AUTOPILOT_INTERVAL_SEC must be in [30, 3600], got %d", c.DFAAutopilotIntervalSec)
	}
	if c.BybitAutopilotIntervalSec < 60 || c.BybitAutopilotIntervalSec > 7200 {
		return nil, fmt.Errorf("BYBIT_AUTOPILOT_INTERVAL_SEC must be in [60, 7200], got %d", c.BybitAutopilotIntervalSec)
	}

	for _, item := range strings.Split(getenv("INSTRUMENT_WHITELIST"), ",") {
		if s := strings.TrimSpace(item); s != "" {
			c.Whitelist[s] = struct{}{}
		}
	}
	c.CashParkingUID = strings.TrimSpace(getenv("CASH_PARKING_UID"))
	if c.CashParkingUID != "" {
		c.Whitelist[c.CashParkingUID] = struct{}{}
	}
	if c.CashParkingBufferRUB, err = parseFloat(get("CASH_PARKING_BUFFER_RUB", "200"), "CASH_PARKING_BUFFER_RUB"); err != nil {
		return nil, err
	}
	if c.CashParkingMinSweepRUB, err = parseFloat(get("CASH_PARKING_MIN_SWEEP_RUB", "1000"), "CASH_PARKING_MIN_SWEEP_RUB"); err != nil {
		return nil, err
	}
	if c.CashParkingMaxSpreadBps, err = parseFloat(get("CASH_PARKING_MAX_SPREAD_BPS", "3.0"), "CASH_PARKING_MAX_SPREAD_BPS"); err != nil {
		return nil, err
	}
	if c.CashParkingFeeBps, err = parseFloat(get("CASH_PARKING_FEE_BPS", "0"), "CASH_PARKING_FEE_BPS"); err != nil {
		return nil, err
	}
	if !(c.CashParkingBufferRUB >= 0 && c.CashParkingBufferRUB <= 500_000) {
		return nil, fmt.Errorf("CASH_PARKING_BUFFER_RUB must be in [0, 500000], got %v", c.CashParkingBufferRUB)
	}
	if !(c.CashParkingMinSweepRUB >= 0 && c.CashParkingMinSweepRUB <= 5_000_000) {
		return nil, fmt.Errorf("CASH_PARKING_MIN_SWEEP_RUB must be in [0, 5000000], got %v", c.CashParkingMinSweepRUB)
	}
	if !(c.CashParkingMaxSpreadBps > 0 && c.CashParkingMaxSpreadBps <= 100) {
		return nil, fmt.Errorf("CASH_PARKING_MAX_SPREAD_BPS must be in (0, 100], got %v", c.CashParkingMaxSpreadBps)
	}
	if !(c.CashParkingFeeBps >= 0 && c.CashParkingFeeBps <= 500) {
		return nil, fmt.Errorf("CASH_PARKING_FEE_BPS must be in [0, 500], got %v", c.CashParkingFeeBps)
	}

	for _, item := range strings.Split(getenv("DFA_WHITELIST"), ",") {
		if s := strings.TrimSpace(item); s != "" {
			c.DFAWhitelist[s] = struct{}{}
		}
	}
	if c.DFAMaxOrderRUB, err = parseFloat(get("DFA_MAX_ORDER_RUB", "35000"), "DFA_MAX_ORDER_RUB"); err != nil {
		return nil, err
	}
	if c.DFAMaxIssuerShare, err = parseFloat(get("DFA_MAX_ISSUER_SHARE", "0.25"), "DFA_MAX_ISSUER_SHARE"); err != nil {
		return nil, err
	}
	if c.DFAMaxBBBShare, err = parseFloat(get("DFA_MAX_BBB_SHARE", "0.20"), "DFA_MAX_BBB_SHARE"); err != nil {
		return nil, err
	}
	if c.DFAMaxOrdersPerDay, err = strconv.Atoi(get("DFA_MAX_ORDERS_PER_DAY", "16")); err != nil {
		return nil, fmt.Errorf("DFA_MAX_ORDERS_PER_DAY: %w", err)
	}
	if c.DFAMaxTurnoverPerDay, err = parseFloat(get("DFA_MAX_TURNOVER_PER_DAY", "180000"), "DFA_MAX_TURNOVER_PER_DAY"); err != nil {
		return nil, err
	}
	if c.DFACommissionBps, err = parseFloat(get("DFA_COMMISSION_BPS", "20"), "DFA_COMMISSION_BPS"); err != nil {
		return nil, err
	}
	if c.DFAMinSweepRUB, err = parseFloat(get("DFA_MIN_SWEEP_RUB", "2000"), "DFA_MIN_SWEEP_RUB"); err != nil {
		return nil, err
	}
	if c.DFADistressBidPct, err = parseFloat(get("DFA_DISTRESS_BID_PCT", "96.0"), "DFA_DISTRESS_BID_PCT"); err != nil {
		return nil, err
	}

	if c.AllowHedgedFutures, err = parseBool(getenv("ALLOW_HEDGED_FUTURES"), "ALLOW_HEDGED_FUTURES", false); err != nil {
		return nil, err
	}
	if c.HedgedFuturesMarginReserve, err = parseFloat(get("HEDGED_FUTURES_MARGIN_RESERVE", "0.30"), "HEDGED_FUTURES_MARGIN_RESERVE"); err != nil {
		return nil, err
	}
	if c.HedgedFuturesCashCushion, err = parseFloat(get("HEDGED_FUTURES_CASH_CUSHION", "0.05"), "HEDGED_FUTURES_CASH_CUSHION"); err != nil {
		return nil, err
	}
	if c.HedgedFuturesMaxRatio, err = parseFloat(get("HEDGED_FUTURES_MAX_RATIO", "1.10"), "HEDGED_FUTURES_MAX_RATIO"); err != nil {
		return nil, err
	}
	if c.HedgedFuturesCommissionBps, err = parseFloat(get("HEDGED_FUTURES_COMMISSION_BPS", "2.5"), "HEDGED_FUTURES_COMMISSION_BPS"); err != nil {
		return nil, err
	}
	if !(c.HedgedFuturesMarginReserve >= 0.10 && c.HedgedFuturesMarginReserve <= 1.0) {
		return nil, fmt.Errorf("HEDGED_FUTURES_MARGIN_RESERVE must be in [0.10, 1.0], got %v", c.HedgedFuturesMarginReserve)
	}
	if !(c.HedgedFuturesCashCushion >= 0 && c.HedgedFuturesCashCushion <= 0.50) {
		return nil, fmt.Errorf("HEDGED_FUTURES_CASH_CUSHION must be in [0, 0.50], got %v", c.HedgedFuturesCashCushion)
	}
	if !(c.HedgedFuturesMaxRatio >= 0.50 && c.HedgedFuturesMaxRatio <= 1.25) {
		return nil, fmt.Errorf("HEDGED_FUTURES_MAX_RATIO must be in [0.50, 1.25], got %v", c.HedgedFuturesMaxRatio)
	}
	if !(c.HedgedFuturesCommissionBps >= 0 && c.HedgedFuturesCommissionBps <= 100) {
		return nil, fmt.Errorf("HEDGED_FUTURES_COMMISSION_BPS must be in [0, 100], got %v", c.HedgedFuturesCommissionBps)
	}

	if c.DividendMinYield, err = parseFloat(get("DIVIDEND_MIN_YIELD", "0.05"), "DIVIDEND_MIN_YIELD"); err != nil {
		return nil, err
	}
	if c.DividendMaxYield, err = parseFloat(get("DIVIDEND_MAX_YIELD", "0.15"), "DIVIDEND_MAX_YIELD"); err != nil {
		return nil, err
	}
	if c.DividendMinADVRUB, err = parseFloat(get("DIVIDEND_MIN_ADV_RUB", "50000000"), "DIVIDEND_MIN_ADV_RUB"); err != nil {
		return nil, err
	}
	if c.DividendMaxSlots, err = strconv.Atoi(get("DIVIDEND_MAX_SLOTS", "5")); err != nil {
		return nil, fmt.Errorf("DIVIDEND_MAX_SLOTS: %w", err)
	}
	c.DividendParkingUID = get("DIVIDEND_PARKING_UID", "d608ce11-401c-4052-9aba-c72d61146337")
	if c.DividendRollDays, err = strconv.Atoi(get("DIVIDEND_ROLL_DAYS", "5")); err != nil {
		return nil, fmt.Errorf("DIVIDEND_ROLL_DAYS: %w", err)
	}
	if c.DividendMinExpiryDays, err = strconv.Atoi(get("DIVIDEND_MIN_EXPIRY_DAYS", "12")); err != nil {
		return nil, fmt.Errorf("DIVIDEND_MIN_EXPIRY_DAYS: %w", err)
	}
	if !(c.DividendMinYield > 0 && c.DividendMinYield < c.DividendMaxYield && c.DividendMaxYield <= 0.50) {
		return nil, fmt.Errorf("DIVIDEND_MIN_YIELD (%v) and DIVIDEND_MAX_YIELD (%v) must satisfy 0 < min < max <= 0.50", c.DividendMinYield, c.DividendMaxYield)
	}
	if !(c.DividendMinADVRUB > 0) {
		return nil, fmt.Errorf("DIVIDEND_MIN_ADV_RUB must be > 0, got %v", c.DividendMinADVRUB)
	}
	if c.DividendMaxSlots <= 0 || c.DividendMaxSlots > 20 {
		return nil, fmt.Errorf("DIVIDEND_MAX_SLOTS must be in [1, 20], got %d", c.DividendMaxSlots)
	}
	if c.DividendRollDays < 1 || c.DividendMinExpiryDays <= c.DividendRollDays {
		return nil, fmt.Errorf("DIVIDEND_MIN_EXPIRY_DAYS (%d) must be > DIVIDEND_ROLL_DAYS (%d) >= 1", c.DividendMinExpiryDays, c.DividendRollDays)
	}
	if !(c.DFAMaxOrderRUB > 0) {
		return nil, fmt.Errorf("DFA_MAX_ORDER_RUB must be > 0, got %v", c.DFAMaxOrderRUB)
	}
	if !(c.DFAMaxIssuerShare > 0 && c.DFAMaxIssuerShare <= 1) {
		return nil, fmt.Errorf("DFA_MAX_ISSUER_SHARE must be in (0, 1], got %v", c.DFAMaxIssuerShare)
	}
	if !(c.DFAMaxBBBShare >= 0 && c.DFAMaxBBBShare <= 1) {
		return nil, fmt.Errorf("DFA_MAX_BBB_SHARE must be in [0, 1], got %v", c.DFAMaxBBBShare)
	}
	if c.DFAMaxOrdersPerDay <= 0 {
		return nil, fmt.Errorf("DFA_MAX_ORDERS_PER_DAY must be > 0, got %d", c.DFAMaxOrdersPerDay)
	}
	if !(c.DFAMaxTurnoverPerDay > 0) {
		return nil, fmt.Errorf("DFA_MAX_TURNOVER_PER_DAY must be > 0, got %v", c.DFAMaxTurnoverPerDay)
	}
	if !(c.DFACommissionBps >= 0 && c.DFACommissionBps <= 1000) {
		return nil, fmt.Errorf("DFA_COMMISSION_BPS must be in [0, 1000], got %v", c.DFACommissionBps)
	}
	if !(c.DFAMinSweepRUB >= 0 && c.DFAMinSweepRUB <= 5_000_000) {
		return nil, fmt.Errorf("DFA_MIN_SWEEP_RUB must be in [0, 5000000], got %v", c.DFAMinSweepRUB)
	}
	if !(c.DFADistressBidPct >= 0 && c.DFADistressBidPct <= 100) {
		return nil, fmt.Errorf("DFA_DISTRESS_BID_PCT must be in [0, 100], got %v", c.DFADistressBidPct)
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

	c.SignalEntryStartMSK = get("SIGNAL_ENTRY_START_MSK", "10:00")
	c.SignalEntryEndMSK = get("SIGNAL_ENTRY_END_MSK", "18:00")
	c.SignalEODFlattenStartMSK = get("SIGNAL_EOD_FLATTEN_START_MSK", "18:35")
	c.SignalMainCloseMSK = get("SIGNAL_MAIN_CLOSE_MSK", "18:55")
	if c.SignalEntryStartMin, err = parseHHMM(c.SignalEntryStartMSK, "SIGNAL_ENTRY_START_MSK"); err != nil {
		return nil, err
	}
	if c.SignalEntryEndMin, err = parseHHMM(c.SignalEntryEndMSK, "SIGNAL_ENTRY_END_MSK"); err != nil {
		return nil, err
	}
	if c.SignalEODFlattenStartMin, err = parseHHMM(c.SignalEODFlattenStartMSK, "SIGNAL_EOD_FLATTEN_START_MSK"); err != nil {
		return nil, err
	}
	if c.SignalMainCloseMin, err = parseHHMM(c.SignalMainCloseMSK, "SIGNAL_MAIN_CLOSE_MSK"); err != nil {
		return nil, err
	}
	if c.SignalEntryStartMin >= c.SignalEntryEndMin {
		return nil, fmt.Errorf("SIGNAL_ENTRY_START_MSK (%s) must be before SIGNAL_ENTRY_END_MSK (%s)", c.SignalEntryStartMSK, c.SignalEntryEndMSK)
	}
	if c.SignalEntryEndMin > c.SignalEODFlattenStartMin {
		return nil, fmt.Errorf("SIGNAL_ENTRY_END_MSK (%s) must not be after SIGNAL_EOD_FLATTEN_START_MSK (%s)", c.SignalEntryEndMSK, c.SignalEODFlattenStartMSK)
	}
	if c.SignalEODFlattenStartMin >= c.SignalMainCloseMin {
		return nil, fmt.Errorf("SIGNAL_EOD_FLATTEN_START_MSK (%s) must be before SIGNAL_MAIN_CLOSE_MSK (%s)", c.SignalEODFlattenStartMSK, c.SignalMainCloseMSK)
	}

	getAlias := func(primary, alias, def string) string {
		if v := strings.TrimSpace(getenv(primary)); v != "" {
			return v
		}
		if alias != "" {
			if v := strings.TrimSpace(getenv(alias)); v != "" {
				return v
			}
		}
		return def
	}

	if c.SignalMaxSpreadBps, err = parseFloat(get("SIGNAL_MAX_SPREAD_BPS", "6.0"), "SIGNAL_MAX_SPREAD_BPS"); err != nil {
		return nil, err
	}
	if rawFee := strings.TrimSpace(getenv("SIGNAL_BROKER_FEE_BPS")); rawFee != "" {
		if c.SignalBrokerFeeBps, err = parseFloat(rawFee, "SIGNAL_BROKER_FEE_BPS"); err != nil {
			return nil, err
		}
	} else {
		// По умолчанию синхронизировано с COMMISSION_BPS тарифа счёта.
		c.SignalBrokerFeeBps = c.CommissionBps
	}
	if c.SignalMinEdgeMult, err = parseFloat(get("SIGNAL_MIN_EDGE_MULT", "3.5"), "SIGNAL_MIN_EDGE_MULT"); err != nil {
		return nil, err
	}
	if c.SignalRSIMin, err = parseFloat(get("SIGNAL_RSI_MIN", "35.0"), "SIGNAL_RSI_MIN"); err != nil {
		return nil, err
	}
	if c.SignalRSIMax, err = parseFloat(get("SIGNAL_RSI_MAX", "52.0"), "SIGNAL_RSI_MAX"); err != nil {
		return nil, err
	}
	if c.SignalMinVolumeRatio, err = parseFloat(get("SIGNAL_MIN_VOLUME_RATIO", "0.80"), "SIGNAL_MIN_VOLUME_RATIO"); err != nil {
		return nil, err
	}
	if c.SignalMinImbalance, err = parseFloat(get("SIGNAL_MIN_IMBALANCE", "-0.15"), "SIGNAL_MIN_IMBALANCE"); err != nil {
		return nil, err
	}
	if c.SignalMinATRPct, err = parseFloat(get("SIGNAL_MIN_ATR_PCT", "0.15"), "SIGNAL_MIN_ATR_PCT"); err != nil {
		return nil, err
	}
	if c.SignalMaxATRPct, err = parseFloat(get("SIGNAL_MAX_ATR_PCT", "1.20"), "SIGNAL_MAX_ATR_PCT"); err != nil {
		return nil, err
	}
	if c.SignalStopATRMult, err = parseFloat(get("SIGNAL_STOP_ATR_MULT", "1.5"), "SIGNAL_STOP_ATR_MULT"); err != nil {
		return nil, err
	}
	if c.SignalTPATRMult, err = parseFloat(get("SIGNAL_TP_ATR_MULT", "2.6"), "SIGNAL_TP_ATR_MULT"); err != nil {
		return nil, err
	}
	if c.SignalMinStopPct, err = parseFloat(get("SIGNAL_MIN_STOP_PCT", "0.25"), "SIGNAL_MIN_STOP_PCT"); err != nil {
		return nil, err
	}
	if c.SignalMaxStopPct, err = parseFloat(get("SIGNAL_MAX_STOP_PCT", "1.20"), "SIGNAL_MAX_STOP_PCT"); err != nil {
		return nil, err
	}
	if c.SignalMinTPPct, err = parseFloat(get("SIGNAL_MIN_TP_PCT", "0.40"), "SIGNAL_MIN_TP_PCT"); err != nil {
		return nil, err
	}
	if c.SignalMaxTPPct, err = parseFloat(get("SIGNAL_MAX_TP_PCT", "3.00"), "SIGNAL_MAX_TP_PCT"); err != nil {
		return nil, err
	}
	if c.SignalPullbackEMA21Tol, err = parseFloat(get("SIGNAL_PULLBACK_EMA21_TOL", "0.0015"), "SIGNAL_PULLBACK_EMA21_TOL"); err != nil {
		return nil, err
	}
	if c.SignalPullbackVWAPTol, err = parseFloat(get("SIGNAL_PULLBACK_VWAP_TOL", "0.0020"), "SIGNAL_PULLBACK_VWAP_TOL"); err != nil {
		return nil, err
	}
	if c.SignalMinDepthMult, err = parseFloat(get("SIGNAL_MIN_DEPTH_MULT", "5.0"), "SIGNAL_MIN_DEPTH_MULT"); err != nil {
		return nil, err
	}
	if c.SignalStaleOrderSec, err = strconv.Atoi(getAlias("SIGNAL_STALE_BUY_ORDER_SEC", "SIGNAL_STALE_ORDER_SEC", "180")); err != nil {
		return nil, fmt.Errorf("SIGNAL_STALE_BUY_ORDER_SEC: %w", err)
	}
	if c.SignalStaleSellOrderSec, err = strconv.Atoi(get("SIGNAL_STALE_SELL_ORDER_SEC", "60")); err != nil {
		return nil, fmt.Errorf("SIGNAL_STALE_SELL_ORDER_SEC: %w", err)
	}
	if c.SignalStaleBuyDriftBps, err = parseFloat(get("SIGNAL_STALE_BUY_DRIFT_BPS", "15.0"), "SIGNAL_STALE_BUY_DRIFT_BPS"); err != nil {
		return nil, err
	}
	if c.SignalTimeStopMin, err = strconv.Atoi(get("SIGNAL_TIME_STOP_MIN", "180")); err != nil {
		return nil, fmt.Errorf("SIGNAL_TIME_STOP_MIN: %w", err)
	}
	if c.SignalTimeStopMaxPnLPct, err = parseFloat(get("SIGNAL_TIME_STOP_MAX_PNL_PCT", "0.15"), "SIGNAL_TIME_STOP_MAX_PNL_PCT"); err != nil {
		return nil, err
	}
	if c.SignalCooldownAfterExitMin, err = strconv.Atoi(get("SIGNAL_COOLDOWN_AFTER_EXIT_MIN", "15")); err != nil {
		return nil, fmt.Errorf("SIGNAL_COOLDOWN_AFTER_EXIT_MIN: %w", err)
	}
	if c.SignalMaxOpenPositions, err = strconv.Atoi(getAlias("SIGNAL_MAX_CONCURRENT_POSITIONS", "SIGNAL_MAX_OPEN_POSITIONS", "3")); err != nil {
		return nil, fmt.Errorf("SIGNAL_MAX_CONCURRENT_POSITIONS: %w", err)
	}
	if rawTargetShare := strings.TrimSpace(getenv("SIGNAL_TARGET_POSITION_SHARE")); rawTargetShare != "" {
		if c.SignalTargetPositionShare, err = parseFloat(rawTargetShare, "SIGNAL_TARGET_POSITION_SHARE"); err != nil {
			return nil, err
		}
		if !(c.SignalTargetPositionShare > 0 && c.SignalTargetPositionShare <= 1) {
			return nil, fmt.Errorf("SIGNAL_TARGET_POSITION_SHARE must be in (0, 1], got %v", c.SignalTargetPositionShare)
		}
	} else {
		c.SignalTargetPositionShare = 0.24
	}
	if c.SignalTargetPositionShare > c.MaxPositionShare {
		c.SignalTargetPositionShare = c.MaxPositionShare
	}
	if c.SignalRiskPerTradeShare, err = parseFloat(get("SIGNAL_RISK_PER_TRADE_SHARE", "0.006"), "SIGNAL_RISK_PER_TRADE_SHARE"); err != nil {
		return nil, err
	}
	if rawMinOrd := strings.TrimSpace(getenv("SIGNAL_MIN_ORDER_RUB")); rawMinOrd != "" {
		if c.SignalMinOrderRUB, err = parseFloat(rawMinOrd, "SIGNAL_MIN_ORDER_RUB"); err != nil {
			return nil, err
		}
	} else {
		c.SignalMinOrderRUB = 3000
		if c.MaxOrderRUB < c.SignalMinOrderRUB {
			c.SignalMinOrderRUB = 0.5 * c.MaxOrderRUB
		}
	}
	if c.SignalMaxDailyLossRUB, err = parseFloat(getAlias("SIGNAL_DAILY_LOSS_LIMIT_RUB", "SIGNAL_MAX_DAILY_LOSS_RUB", "750"), "SIGNAL_DAILY_LOSS_LIMIT_RUB"); err != nil {
		return nil, err
	}
	if c.SignalMaxConsecutiveLosses, err = strconv.Atoi(getAlias("SIGNAL_MAX_CONSECUTIVE_SL", "SIGNAL_MAX_CONSECUTIVE_LOSSES", "3")); err != nil {
		return nil, fmt.Errorf("SIGNAL_MAX_CONSECUTIVE_SL: %w", err)
	}

	if !(c.SignalMaxSpreadBps > 0 && c.SignalMaxSpreadBps <= 500) {
		return nil, fmt.Errorf("SIGNAL_MAX_SPREAD_BPS must be in (0, 500], got %v", c.SignalMaxSpreadBps)
	}
	if !(c.SignalBrokerFeeBps >= 0 && c.SignalBrokerFeeBps <= 500) {
		return nil, fmt.Errorf("SIGNAL_BROKER_FEE_BPS must be in [0, 500], got %v", c.SignalBrokerFeeBps)
	}
	if !(c.SignalMinEdgeMult >= 1.0 && c.SignalMinEdgeMult <= 20.0) {
		return nil, fmt.Errorf("SIGNAL_MIN_EDGE_MULT must be in [1, 20], got %v", c.SignalMinEdgeMult)
	}
	if !(c.SignalRSIMin >= 0 && c.SignalRSIMin < c.SignalRSIMax && c.SignalRSIMax <= 100) {
		return nil, fmt.Errorf("SIGNAL_RSI_MIN/MAX must satisfy 0 <= min < max <= 100, got [%v, %v]", c.SignalRSIMin, c.SignalRSIMax)
	}
	if !(c.SignalMinVolumeRatio >= 0 && c.SignalMinVolumeRatio <= 100) {
		return nil, fmt.Errorf("SIGNAL_MIN_VOLUME_RATIO must be in [0, 100], got %v", c.SignalMinVolumeRatio)
	}
	if !(c.SignalMinImbalance >= -1 && c.SignalMinImbalance <= 1) {
		return nil, fmt.Errorf("SIGNAL_MIN_IMBALANCE must be in [-1, 1], got %v", c.SignalMinImbalance)
	}
	if !(c.SignalMinATRPct >= 0 && c.SignalMinATRPct <= c.SignalMaxATRPct && c.SignalMaxATRPct <= 50) {
		return nil, fmt.Errorf("SIGNAL_MIN_ATR_PCT/MAX must satisfy 0 <= min <= max <= 50, got [%v, %v]", c.SignalMinATRPct, c.SignalMaxATRPct)
	}
	if !(c.SignalStopATRMult > 0 && c.SignalStopATRMult <= 20) {
		return nil, fmt.Errorf("SIGNAL_STOP_ATR_MULT must be in (0, 20], got %v", c.SignalStopATRMult)
	}
	if !(c.SignalTPATRMult > 0 && c.SignalTPATRMult <= 50) {
		return nil, fmt.Errorf("SIGNAL_TP_ATR_MULT must be in (0, 50], got %v", c.SignalTPATRMult)
	}
	if !(c.SignalMinStopPct > 0 && c.SignalMinStopPct <= c.SignalMaxStopPct && c.SignalMaxStopPct <= 50) {
		return nil, fmt.Errorf("SIGNAL_MIN_STOP_PCT/MAX must satisfy 0 < min <= max <= 50, got [%v, %v]", c.SignalMinStopPct, c.SignalMaxStopPct)
	}
	if !(c.SignalMinTPPct > 0 && c.SignalMinTPPct <= c.SignalMaxTPPct && c.SignalMaxTPPct <= 100) {
		return nil, fmt.Errorf("SIGNAL_MIN_TP_PCT/MAX must satisfy 0 < min <= max <= 100, got [%v, %v]", c.SignalMinTPPct, c.SignalMaxTPPct)
	}
	if !(c.SignalPullbackEMA21Tol >= 0 && c.SignalPullbackEMA21Tol <= 0.1) {
		return nil, fmt.Errorf("SIGNAL_PULLBACK_EMA21_TOL must be in [0, 0.1], got %v", c.SignalPullbackEMA21Tol)
	}
	if !(c.SignalPullbackVWAPTol >= 0 && c.SignalPullbackVWAPTol <= 0.1) {
		return nil, fmt.Errorf("SIGNAL_PULLBACK_VWAP_TOL must be in [0, 0.1], got %v", c.SignalPullbackVWAPTol)
	}
	if !(c.SignalMinDepthMult >= 0 && c.SignalMinDepthMult <= 1000) {
		return nil, fmt.Errorf("SIGNAL_MIN_DEPTH_MULT must be in [0, 1000], got %v", c.SignalMinDepthMult)
	}
	if c.SignalStaleOrderSec <= 0 || c.SignalStaleSellOrderSec <= 0 {
		return nil, fmt.Errorf("SIGNAL_STALE_ORDER_SEC and SIGNAL_STALE_SELL_ORDER_SEC must be > 0")
	}
	if !(c.SignalStaleBuyDriftBps >= 0 && c.SignalStaleBuyDriftBps <= 1000) {
		return nil, fmt.Errorf("SIGNAL_STALE_BUY_DRIFT_BPS must be in [0, 1000], got %v", c.SignalStaleBuyDriftBps)
	}
	if c.SignalTimeStopMin < 0 {
		return nil, fmt.Errorf("SIGNAL_TIME_STOP_MIN must be >= 0, got %d", c.SignalTimeStopMin)
	}
	if c.SignalCooldownAfterExitMin < 0 {
		return nil, fmt.Errorf("SIGNAL_COOLDOWN_AFTER_EXIT_MIN must be >= 0, got %d", c.SignalCooldownAfterExitMin)
	}
	if c.SignalMaxOpenPositions <= 0 {
		return nil, fmt.Errorf("SIGNAL_MAX_CONCURRENT_POSITIONS must be > 0, got %d", c.SignalMaxOpenPositions)
	}
	if !(c.SignalRiskPerTradeShare >= 0 && c.SignalRiskPerTradeShare <= 0.5) {
		return nil, fmt.Errorf("SIGNAL_RISK_PER_TRADE_SHARE must be in [0, 0.5], got %v", c.SignalRiskPerTradeShare)
	}
	if !(c.SignalMinOrderRUB >= 0 && c.SignalMinOrderRUB <= c.MaxOrderRUB) {
		return nil, fmt.Errorf("SIGNAL_MIN_ORDER_RUB must be in [0, MAX_ORDER_RUB], got %v", c.SignalMinOrderRUB)
	}
	if !(c.SignalMaxDailyLossRUB >= 0) {
		return nil, fmt.Errorf("SIGNAL_MAX_DAILY_LOSS_RUB must be >= 0, got %v", c.SignalMaxDailyLossRUB)
	}
	if c.SignalMaxConsecutiveLosses < 0 {
		return nil, fmt.Errorf("SIGNAL_MAX_CONSECUTIVE_LOSSES must be >= 0, got %d", c.SignalMaxConsecutiveLosses)
	}

	if len(c.MCPSecret) < 32 {
		return nil, fmt.Errorf("MCP_SECRET must be set and at least 32 chars")
	}

	bc, err := loadBybitConfig(getenv, c.KillSwitchFile, c.CacheDir)
	if err != nil {
		return nil, err
	}
	c.Bybit = bc

	if c.TradingEnabled && c.PaperTrading {
		return nil, fmt.Errorf("TRADING_ENABLED and PAPER_TRADING are mutually exclusive")
	}

	hasTInvestToken := c.TokenRO != "" || c.TokenSandbox != "" || c.TokenTrade != "" || c.TradingEnabled || c.PaperTrading || c.DFATradingEnabled
	c.TInvestEnabled = !c.Bybit.Enabled || hasTInvestToken

	if c.TInvestEnabled {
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
	}
	if c.PaperTrading {
		if c.AllowedTradeAccountID == "" && c.AllowedDFAAccountID == "" {
			return nil, fmt.Errorf("PAPER_TRADING requires ALLOWED_TRADE_ACCOUNT_ID or ALLOWED_DFA_ACCOUNT_ID")
		}
	}
	if c.AllowedTradeAccountID != "" && c.AllowedDFAAccountID != "" && c.AllowedTradeAccountID == c.AllowedDFAAccountID {
		return nil, fmt.Errorf("ALLOWED_DFA_ACCOUNT_ID must be separate from ALLOWED_TRADE_ACCOUNT_ID")
	}
	if c.DFATradingEnabled {
		if c.PaperTrading {
			return nil, fmt.Errorf("DFA_TRADING_ENABLED and PAPER_TRADING are mutually exclusive")
		}
		if c.TradeToken() == "" {
			return nil, fmt.Errorf("DFA_TRADING_ENABLED requires a trade token")
		}
		if c.AllowedDFAAccountID == "" {
			return nil, fmt.Errorf("DFA_TRADING_ENABLED requires ALLOWED_DFA_ACCOUNT_ID")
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

func parseHHMM(s, name string) (int, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, fmt.Errorf("%s: want HH:MM (24h), got %q", name, s)
	}
	hh, err1 := strconv.Atoi(parts[0])
	mm, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, fmt.Errorf("%s: invalid HH:MM %q", name, s)
	}
	return hh*60 + mm, nil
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

func (c *Config) IsCashParkingUID(uid string) bool {
	if c == nil || c.CashParkingUID == "" {
		return false
	}
	return strings.EqualFold(c.CashParkingUID, strings.TrimSpace(uid))
}

func (c *Config) IsDFAAccount(accountID string) bool {
	return c != nil && c.AllowedDFAAccountID != "" && accountID == c.AllowedDFAAccountID
}

func (c *Config) InDFAWhitelist(idOrTicker string) bool {
	if c == nil || len(c.DFAWhitelist) == 0 {
		return false
	}
	if _, ok := c.DFAWhitelist[idOrTicker]; ok {
		return true
	}
	for k := range c.DFAWhitelist {
		if strings.EqualFold(k, idOrTicker) {
			return true
		}
	}
	return false
}

func (c *Config) DFATradingAllowed() (bool, string) {
	if !c.DFATradingEnabled && !c.PaperTrading {
		return false, "DFA trading disabled by DFA_TRADING_ENABLED"
	}
	if c.AllowedDFAAccountID == "" {
		return false, "ALLOWED_DFA_ACCOUNT_ID is not set"
	}
	if len(c.DFAWhitelist) == 0 {
		return false, "DFA_WHITELIST is empty"
	}
	switch _, err := os.Stat(c.KillSwitchFile); {
	case err == nil:
		return false, "kill switch active"
	case !os.IsNotExist(err):
		return false, "kill switch state unknown"
	}
	return true, ""
}

func (c *Config) TradingAllowedForAccount(accountID string) (bool, string) {
	if c.IsDFAAccount(accountID) {
		return c.DFATradingAllowed()
	}
	return c.TradingAllowed()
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
