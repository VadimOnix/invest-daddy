package bybitstrategy

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybitrisk"
	"github.com/VadimOnix/invest-daddy/internal/config"
)

// Scanner собирает рыночные данные Bybit и состояние счёта (реального или paper),
// затем вызывает чистый детерминированный Evaluate().
type Scanner struct {
	Cfg    *config.BybitConfig
	Client *bybit.Client
	Cache  *bybit.InstrumentCache
	Risk   *bybitrisk.Engine
	Paper  *bybitrisk.PaperBroker
	Now    func() time.Time
}

func (s *Scanner) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// ScanResult объединяет торговый план и снимок счёта для вызывающего слоя (MCP / HTTP / Runner).
type ScanResult struct {
	Mode       string                    `json:"mode"`
	Plan       Plan                      `json:"plan"`
	Account    bybitrisk.AccountSnapshot `json:"-"`
	Prices     map[string]float64        `json:"-"`
	LinearBook map[string]bybit.Orderbook `json:"-"`
	SpotBook   map[string]bybit.Orderbook `json:"-"`
}

// Scan выполняет полный скан вселенной активов и возвращает готовый план действий.
func (s *Scanner) Scan(ctx context.Context) (ScanResult, error) {
	if err := s.Cache.Ensure(ctx); err != nil {
		return ScanResult{}, fmt.Errorf("bybit instruments cache: %w", err)
	}

	// 1. Загружаем все тикеры linear и spot двумя быстрыми батч-запросами
	linTickers, err := s.Client.GetTickers(ctx, bybit.CategoryLinear, "")
	if err != nil {
		return ScanResult{}, fmt.Errorf("linear tickers: %w", err)
	}
	spotTickers, err := s.Client.GetTickers(ctx, bybit.CategorySpot, "")
	if err != nil {
		return ScanResult{}, fmt.Errorf("spot tickers: %w", err)
	}
	linTkMap := make(map[string]bybit.Ticker, len(linTickers))
	prices := make(map[string]float64, len(linTickers))
	for _, tk := range linTickers {
		linTkMap[tk.Symbol] = tk
		if tk.MarkPrice > 0 {
			prices[tk.Symbol] = tk.MarkPrice
		} else if tk.LastPrice > 0 {
			prices[tk.Symbol] = tk.LastPrice
		}
	}
	spotTkMap := make(map[string]bybit.Ticker, len(spotTickers))
	for _, tk := range spotTickers {
		spotTkMap[tk.Symbol] = tk
	}

	// 2. Получаем состояние счёта (PaperBroker либо реальный UTA по RO-ключу)
	var wb bybit.WalletBalance
	var positions []bybit.Position
	var openLinOrders, openSpotOrders []bybit.Order
	var accountUID string

	if s.Cfg.PaperTrading && s.Paper != nil {
		s.Paper.MarkToMarket(prices)
		wb = s.Paper.WalletBalance(prices)
		positions = s.Paper.Positions(prices)
		openLinOrders = s.Paper.OpenOrders(bybit.CategoryLinear, "")
		openSpotOrders = s.Paper.OpenOrders(bybit.CategorySpot, "")
		accountUID = "PAPER"
	} else if s.Client.HasROCreds() {
		wb, err = s.Client.GetWalletBalance(ctx)
		if err != nil {
			return ScanResult{}, fmt.Errorf("wallet balance: %w", err)
		}
		positions, err = s.Client.GetPositions(ctx, "")
		if err != nil {
			return ScanResult{}, fmt.Errorf("positions: %w", err)
		}
		openLinOrders, _ = s.Client.GetOpenOrders(ctx, bybit.CategoryLinear, "")
		openSpotOrders, _ = s.Client.GetOpenOrders(ctx, bybit.CategorySpot, "")
		if s.Cfg.AllowedUID != "" {
			if ki, kerr := s.Client.GetAPIKeyInfo(ctx, false); kerr == nil {
				accountUID = ki.UserID
			}
		}
	} else {
		// Read-only публичный превью без ключей (использует номинал PaperInitialUSDT для показа весов)
		wb = bybit.WalletBalance{
			AccountType:           "PUBLIC_PREVIEW",
			TotalEquity:           s.Cfg.PaperInitialUSDT,
			TotalAvailableBalance: s.Cfg.PaperInitialUSDT,
		}
	}

	// 3. Собираем дневные свечи (90d), историю фандинга (45 точек ~ 7-15д) и стаканы с ограниченной конкурентностью
	universe := s.Cfg.Strategy.Universe
	assets := make(map[string]AssetMarketInput, len(universe))
	linBooks := make(map[string]bybit.Orderbook, len(universe))
	spotBooks := make(map[string]bybit.Orderbook, len(universe))
	var mu sync.Mutex
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	now := s.now()

	for _, sym := range universe {
		sym := strings.ToUpper(strings.TrimSpace(sym))
		if sym == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			linInst, hasLin := s.Cache.Resolve(bybit.CategoryLinear, sym)
			spotInst, hasSpot := s.Cache.Resolve(bybit.CategorySpot, sym)
			if !hasLin {
				return
			}

			ks, kerr := s.Client.GetKlines(ctx, bybit.CategoryLinear, sym, "D", 90)
			if kerr != nil || len(ks) < 61 {
				return
			}
			// Отбрасываем незакрытую текущую дневную свечу (чтобы индикаторы были строго каузальными!)
			ks = dropIncompleteDailyBar(ks, now)
			if len(ks) < 61 {
				return
			}

			// 45 точек фандинга хватает с запасом и для 8h (15д), и для 4h (7.5д)
			fpts, _ := s.Client.GetFundingHistory(ctx, sym, 45)
			lOb, _ := s.Client.GetOrderbook(ctx, bybit.CategoryLinear, sym, 5)
			var sOb bybit.Orderbook
			if hasSpot {
				sOb, _ = s.Client.GetOrderbook(ctx, bybit.CategorySpot, sym, 5)
			}

			ltk := linTkMap[sym]
			stk := spotTkMap[sym]
			liveLin := ltk.MarkPrice
			if liveLin <= 0 {
				liveLin = ltk.LastPrice
			}
			liveSpot := stk.LastPrice
			fIntMin := linInst.FundingIntervalMin
			if fIntMin <= 0 && ltk.FundingIntervalHour > 0 {
				fIntMin = ltk.FundingIntervalHour * 60
			}

			met := ComputeAssetMetrics(sym, ks, fpts, fIntMin, liveLin, liveSpot, ltk.FundingRate)

			mu.Lock()
			assets[sym] = AssetMarketInput{
				Symbol:     sym,
				Metrics:    met,
				LinearInst: linInst,
				HasLinear:  hasLin,
				SpotInst:   spotInst,
				HasSpot:    hasSpot,
				LinearBook: lOb,
				SpotBook:   sOb,
			}
			linBooks[sym] = lOb
			spotBooks[sym] = sOb
			mu.Unlock()
		}()
	}
	wg.Wait()

	// 4. Формируем AccountSnapshot и Holdings
	snap := BuildAccountSnapshot(accountUID, wb, positions, openLinOrders, openSpotOrders, prices)
	holdings := map[string]CurrentHolding{}
	for _, pos := range positions {
		signed := pos.Size
		if pos.Side == bybit.SideSell {
			signed = -pos.Size
		}
		h := holdings[pos.Symbol]
		h.Symbol = pos.Symbol
		h.LinearSignedQty = signed
		h.LinearAvgPrice = pos.AvgPrice
		h.LinearStopLoss = pos.StopLoss
		holdings[pos.Symbol] = h
	}
	for _, sym := range universe {
		coin := strings.TrimSuffix(sym, "USDT")
		if bal := snap.SpotBalance[coin]; bal > 0 {
			h := holdings[sym]
			h.Symbol = sym
			h.SpotQty = bal
			holdings[sym] = h
		}
	}
	for _, oo := range append(append([]bybit.Order(nil), openLinOrders...), openSpotOrders...) {
		h := holdings[oo.Symbol]
		h.Symbol = oo.Symbol
		h.OpenOrders = append(h.OpenOrders, oo)
		holdings[oo.Symbol] = h
	}

	// 5. Обновляем трекер просадки (HWM) и оцениваем стратегию
	ddFrac, dailyRetFrac := 0.0, 0.0
	if s.Risk != nil && wb.TotalEquity > 0 {
		ddFrac, dailyRetFrac, _ = s.Risk.Equity().Observe(now.Format("2006-01-02"), wb.TotalEquity)
	}

	plan := Evaluate(*s.Cfg, EvalInput{
		Now:          now,
		EquityUSDT:   wb.TotalEquity,
		DrawdownFrac: ddFrac,
		DailyRetFrac: dailyRetFrac,
		Assets:       assets,
		Holdings:     holdings,
	})

	return ScanResult{
		Mode:       s.Cfg.Mode(),
		Plan:       plan,
		Account:    snap,
		Prices:     prices,
		LinearBook: linBooks,
		SpotBook:   spotBooks,
	}, nil
}

// dropIncompleteDailyBar удаляет последнюю свечу, если текущее UTC-время находится внутри её 24-часового окна.
func dropIncompleteDailyBar(ks []bybit.Kline, now time.Time) []bybit.Kline {
	if len(ks) == 0 {
		return ks
	}
	lastStart := time.UnixMilli(ks[len(ks)-1].StartTimeMS).UTC()
	if now.Before(lastStart.Add(24 * time.Hour)) {
		return ks[:len(ks)-1]
	}
	return ks
}

// BuildAccountSnapshot собирает единый AccountSnapshot из UTA-баланса, позиций и открытых заявок.
func BuildAccountSnapshot(
	accountUID string,
	wb bybit.WalletBalance,
	positions []bybit.Position,
	openLin, openSpot []bybit.Order,
	prices map[string]float64,
) bybitrisk.AccountSnapshot {
	snap := bybitrisk.AccountSnapshot{
		AccountUID:          accountUID,
		TotalEquityUSDT:     wb.TotalEquity,
		AvailableMarginUSDT: wb.TotalAvailableBalance,
		LinearSignedQty:     map[string]float64{},
		LinearValueUSDT:     map[string]float64{},
		SpotBalance:         map[string]float64{},
		SpotValueUSDT:       map[string]float64{},
	}
	for _, cn := range wb.Coins {
		coin := strings.ToUpper(cn.Coin)
		if coin == "USDT" {
			free := cn.AvailableToWithdraw
			if free <= 0 && cn.WalletBalance > cn.Locked {
				free = cn.WalletBalance - cn.Locked
			}
			snap.FreeUSDT = free
			if snap.AvailableMarginUSDT <= 0 {
				snap.AvailableMarginUSDT = free
			}
			continue
		}
		qty := cn.WalletBalance - cn.Locked
		if qty < 0 {
			qty = 0
		}
		if qty > 0 {
			snap.SpotBalance[coin] = qty
			sym := coin + "USDT"
			val := cn.UsdValue
			if val <= 0 && prices[sym] > 0 {
				val = qty * prices[sym]
			}
			snap.SpotValueUSDT[sym] = val
		}
	}
	for _, pos := range positions {
		signed := pos.Size
		if pos.Side == bybit.SideSell {
			signed = -pos.Size
		}
		snap.LinearSignedQty[pos.Symbol] = signed
		val := pos.PositionValue
		if val <= 0 {
			px := pos.MarkPrice
			if px <= 0 {
				px = prices[pos.Symbol]
			}
			val = pos.Size * px
		}
		snap.LinearValueUSDT[pos.Symbol] = val
	}
	for _, o := range append(append([]bybit.Order(nil), openLin...), openSpot...) {
		if o.ReduceOnly {
			continue
		}
		rem := o.Qty - o.CumExecQty
		if rem > 0 && o.Price > 0 {
			snap.OpenOrderNotionalUSDT += rem * o.Price
		}
	}
	return snap
}
