package bybitrisk

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
)

const (
	paperLinearMakerFee = 0.00020 // Bybit VIP0 linear maker 2 bps
	paperLinearTakerFee = 0.00055 // Bybit VIP0 linear taker 5.5 bps
	paperSpotFee        = 0.00100 // Bybit VIP0 spot maker/taker 10 bps
)

type paperPosition struct {
	Symbol     string  `json:"symbol"`
	Side       string  `json:"side"` // Buy | Sell
	Size       float64 `json:"size"`
	AvgPrice   float64 `json:"avg_price"`
	MarkPrice  float64 `json:"mark_price"`
	Leverage   float64 `json:"leverage"`
	StopLoss   float64 `json:"stop_loss"`
	TakeProfit float64 `json:"take_profit"`
}

type paperState struct {
	CashUSDT    float64                    `json:"cash_usdt"`
	SpotCoins   map[string]float64         `json:"spot_coins"` // coin -> qty (excluding USDT)
	Positions   map[string]*paperPosition  `json:"positions"`  // linear symbol -> pos
	Leverages   map[string]float64         `json:"leverages"`
	OpenOrders  map[string]bybit.Order     `json:"open_orders"`
	Executions  []bybit.Execution          `json:"executions"`
	ClosedPnLs  []bybit.ClosedPnL          `json:"closed_pnls"`
	OrderSeq    int64                      `json:"order_seq"`
	RealisedPnL float64                    `json:"realised_pnl"`
	FeesPaid    float64                    `json:"fees_paid"`
	UpdatedAt   time.Time                  `json:"updated_at"`
}

// PaperBroker имитирует Bybit Unified Trading Account на реальных рыночных ценах
// с персистентностью состояния на диске (без отправки реальных заявок на биржу).
type PaperBroker struct {
	mu   sync.Mutex
	path string
	st   paperState
}

func NewPaperBroker(path string, initialUSDT float64) (*PaperBroker, error) {
	if initialUSDT <= 0 {
		initialUSDT = 10000
	}
	pb := &PaperBroker{
		path: path,
		st: paperState{
			CashUSDT:   initialUSDT,
			SpotCoins:  map[string]float64{},
			Positions:  map[string]*paperPosition{},
			Leverages:  map[string]float64{},
			OpenOrders: map[string]bybit.Order{},
			UpdatedAt:  time.Now().UTC(),
		},
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err == nil {
			var loaded paperState
			if err := json.Unmarshal(data, &loaded); err != nil {
				return nil, fmt.Errorf("bybitrisk: corrupt paper state %s: %w", path, err)
			}
			if loaded.SpotCoins == nil {
				loaded.SpotCoins = map[string]float64{}
			}
			if loaded.Positions == nil {
				loaded.Positions = map[string]*paperPosition{}
			}
			if loaded.Leverages == nil {
				loaded.Leverages = map[string]float64{}
			}
			if loaded.OpenOrders == nil {
				loaded.OpenOrders = map[string]bybit.Order{}
			}
			pb.st = loaded
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("bybitrisk: read paper state %s: %w", path, err)
		}
	}
	return pb, nil
}

func baseCoinOf(symbol string) string {
	s := strings.ToUpper(strings.TrimSpace(symbol))
	if strings.HasSuffix(s, "USDT") && len(s) > 4 {
		return s[:len(s)-4]
	}
	return s
}

// MarkToMarket обновляет рыночные цены, исполняет пересечённые открытые лимитки и стоп-лоссы.
func (p *PaperBroker) MarkToMarket(prices map[string]float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := false

	// 1. Проверка открытых лимиток на исполнение по текущим ценам
	for oid, ord := range p.st.OpenOrders {
		px, ok := prices[ord.Symbol]
		if !ok || px <= 0 {
			continue
		}
		filled := (ord.Side == bybit.SideBuy && px <= ord.Price) || (ord.Side == bybit.SideSell && px >= ord.Price)
		if filled {
			feeRate := paperLinearMakerFee
			if ord.Category == bybit.CategorySpot {
				feeRate = paperSpotFee
			}
			p.fillLocked(ord, ord.Price, feeRate, true)
			delete(p.st.OpenOrders, oid)
			changed = true
		}
	}

	// 2. Обновление markPrice и проверка биржевых StopLoss/TakeProfit
	for sym, pos := range p.st.Positions {
		px, ok := prices[sym]
		if !ok || px <= 0 {
			continue
		}
		pos.MarkPrice = px
		hitSL := (pos.Side == bybit.SideBuy && pos.StopLoss > 0 && px <= pos.StopLoss) ||
			(pos.Side == bybit.SideSell && pos.StopLoss > 0 && px >= pos.StopLoss)
		hitTP := (pos.Side == bybit.SideBuy && pos.TakeProfit > 0 && px >= pos.TakeProfit) ||
			(pos.Side == bybit.SideSell && pos.TakeProfit > 0 && px <= pos.TakeProfit)
		if hitSL || hitTP {
			closeSide := bybit.SideSell
			if pos.Side == bybit.SideSell {
				closeSide = bybit.SideBuy
			}
			ord := bybit.Order{
				Category:    bybit.CategoryLinear,
				OrderID:     p.nextOrderIDLocked(),
				OrderLinkID: "paper-stop-" + sym,
				Symbol:      sym,
				Side:        closeSide,
				OrderType:   bybit.OrderTypeLimit,
				Price:       px,
				Qty:         pos.Size,
				ReduceOnly:  true,
			}
			p.fillLocked(ord, px, paperLinearTakerFee, false)
			changed = true
		}
	}

	if changed {
		p.st.UpdatedAt = time.Now().UTC()
		_ = p.persistLocked()
	}
}

// PlaceOrder симулирует выставление лимитной заявки (исполняется сразу, если цена пересекает рынок
// или PostOnly на лучшей котировке, иначе встаёт в книгу открытых заявок).
func (p *PaperBroker) PlaceOrder(in OrderIntent, bestBid, bestAsk float64) (bybit.Order, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	sym := strings.ToUpper(in.Symbol)
	nowMS := time.Now().UnixMilli()
	oid := p.nextOrderIDLocked()
	ord := bybit.Order{
		Category:    in.Category,
		OrderID:     oid,
		OrderLinkID: in.OrderLinkID,
		Symbol:      sym,
		Side:        in.Side,
		OrderType:   in.OrderType,
		TimeInForce: in.TimeInForce,
		Price:       in.Price,
		Qty:         in.Qty,
		ReduceOnly:  in.ReduceOnly,
		StopLoss:    in.StopLoss,
		TakeProfit:  in.TakeProfit,
		CreatedTime: nowMS,
		UpdatedTime: nowMS,
		OrderStatus: "New",
	}

	refAsk := bestAsk
	if refAsk <= 0 {
		refAsk = in.RefPrice
	}
	refBid := bestBid
	if refBid <= 0 {
		refBid = in.RefPrice
	}

	crossesBook := (in.Side == bybit.SideBuy && in.Price >= refAsk) || (in.Side == bybit.SideSell && in.Price <= refBid)
	if in.TimeInForce == bybit.TIFPostOnly && crossesBook {
		return bybit.Order{}, &bybit.APIError{RetCode: 110003, RetMsg: "PostOnly order would immediately match", Endpoint: "/paper/order/create"}
	}

	if crossesBook {
		execPx := in.Price
		if in.Side == bybit.SideBuy && refAsk > 0 && refAsk < execPx {
			execPx = refAsk
		}
		if in.Side == bybit.SideSell && refBid > 0 && refBid > execPx {
			execPx = refBid
		}
		feeRate := paperLinearTakerFee
		if in.Category == bybit.CategorySpot {
			feeRate = paperSpotFee
		}
		p.fillLocked(ord, execPx, feeRate, false)
		ord.CumExecQty = ord.Qty
		ord.CumExecVal = ord.Qty * execPx
		ord.CumExecFee = ord.CumExecVal * feeRate
		ord.AvgPrice = execPx
		ord.OrderStatus = "Filled"
	} else if in.TimeInForce == bybit.TIFIOC {
		ord.OrderStatus = "Cancelled"
	} else {
		p.st.OpenOrders[oid] = ord
	}

	p.st.UpdatedAt = time.Now().UTC()
	_ = p.persistLocked()
	return ord, nil
}

func (p *PaperBroker) fillLocked(ord bybit.Order, execPx, feeRate float64, isMaker bool) {
	notional := ord.Qty * execPx
	fee := notional * feeRate
	p.st.CashUSDT -= fee
	p.st.FeesPaid += fee

	if ord.Category == bybit.CategorySpot {
		coin := baseCoinOf(ord.Symbol)
		if ord.Side == bybit.SideBuy {
			p.st.CashUSDT -= notional
			p.st.SpotCoins[coin] += ord.Qty
		} else {
			p.st.CashUSDT += notional
			p.st.SpotCoins[coin] -= ord.Qty
			if p.st.SpotCoins[coin] < 1e-10 {
				delete(p.st.SpotCoins, coin)
			}
		}
	} else {
		pos := p.st.Positions[ord.Symbol]
		lev := p.st.Leverages[ord.Symbol]
		if lev < 1 {
			lev = 1
		}
		if pos == nil {
			p.st.Positions[ord.Symbol] = &paperPosition{
				Symbol:     ord.Symbol,
				Side:       ord.Side,
				Size:       ord.Qty,
				AvgPrice:   execPx,
				MarkPrice:  execPx,
				Leverage:   lev,
				StopLoss:   ord.StopLoss,
				TakeProfit: ord.TakeProfit,
			}
		} else if pos.Side == ord.Side {
			totalQty := pos.Size + ord.Qty
			pos.AvgPrice = (pos.AvgPrice*pos.Size + execPx*ord.Qty) / totalQty
			pos.Size = totalQty
			pos.MarkPrice = execPx
			if ord.StopLoss > 0 {
				pos.StopLoss = ord.StopLoss
			}
			if ord.TakeProfit > 0 {
				pos.TakeProfit = ord.TakeProfit
			}
		} else {
			// Закрытие (полное, частичное или переворот)
			closeQty := math.Min(pos.Size, ord.Qty)
			var pnl float64
			if pos.Side == bybit.SideBuy {
				pnl = (execPx - pos.AvgPrice) * closeQty
			} else {
				pnl = (pos.AvgPrice - execPx) * closeQty
			}
			p.st.CashUSDT += pnl
			p.st.RealisedPnL += pnl
			p.st.ClosedPnLs = append(p.st.ClosedPnLs, bybit.ClosedPnL{
				Symbol:        ord.Symbol,
				Side:          pos.Side,
				Qty:           closeQty,
				AvgEntryPrice: pos.AvgPrice,
				AvgExitPrice:  execPx,
				ClosedPnl:     pnl,
				UpdatedTimeMS: time.Now().UnixMilli(),
			})
			if len(p.st.ClosedPnLs) > 200 {
				p.st.ClosedPnLs = p.st.ClosedPnLs[len(p.st.ClosedPnLs)-200:]
			}

			rem := pos.Size - closeQty
			excess := ord.Qty - closeQty
			if rem > 1e-10 {
				pos.Size = rem
				pos.MarkPrice = execPx
			} else if excess > 1e-10 {
				pos.Side = ord.Side
				pos.Size = excess
				pos.AvgPrice = execPx
				pos.MarkPrice = execPx
				pos.StopLoss = ord.StopLoss
				pos.TakeProfit = ord.TakeProfit
			} else {
				delete(p.st.Positions, ord.Symbol)
			}
		}
	}

	p.st.Executions = append(p.st.Executions, bybit.Execution{
		Symbol:      ord.Symbol,
		OrderID:     ord.OrderID,
		OrderLinkID: ord.OrderLinkID,
		Side:        ord.Side,
		ExecPrice:   execPx,
		ExecQty:     ord.Qty,
		ExecValue:   notional,
		ExecFee:     fee,
		ExecType:    "Trade",
		IsMaker:     isMaker,
		ExecTimeMS:  time.Now().UnixMilli(),
	})
	if len(p.st.Executions) > 300 {
		p.st.Executions = p.st.Executions[len(p.st.Executions)-300:]
	}
}

func (p *PaperBroker) CancelOrder(orderID, orderLinkID string) (bybit.PlaceOrderResp, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, ord := range p.st.OpenOrders {
		if (orderID != "" && id == orderID) || (orderLinkID != "" && ord.OrderLinkID == orderLinkID) {
			delete(p.st.OpenOrders, id)
			p.st.UpdatedAt = time.Now().UTC()
			_ = p.persistLocked()
			return bybit.PlaceOrderResp{OrderID: id, OrderLinkID: ord.OrderLinkID}, nil
		}
	}
	return bybit.PlaceOrderResp{}, &bybit.APIError{RetCode: 110001, RetMsg: "paper order not found", Endpoint: "/paper/order/cancel"}
}

func (p *PaperBroker) SetLeverage(symbol string, lev float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sym := strings.ToUpper(symbol)
	p.st.Leverages[sym] = lev
	if pos, ok := p.st.Positions[sym]; ok {
		pos.Leverage = lev
	}
	_ = p.persistLocked()
}

func (p *PaperBroker) SetTradingStop(symbol string, sl, tp float64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sym := strings.ToUpper(symbol)
	pos, ok := p.st.Positions[sym]
	if !ok {
		return &bybit.APIError{RetCode: 110006, RetMsg: "no open paper position for " + sym, Endpoint: "/paper/position/trading-stop"}
	}
	if sl > 0 {
		pos.StopLoss = sl
	}
	if tp > 0 {
		pos.TakeProfit = tp
	}
	_ = p.persistLocked()
	return nil
}

func (p *PaperBroker) WalletBalance(prices map[string]float64) bybit.WalletBalance {
	p.mu.Lock()
	defer p.mu.Unlock()

	var spotTotalUSD, perpUPL, totalIM float64
	coins := []bybit.CoinBalance{}

	for coin, qty := range p.st.SpotCoins {
		if qty <= 0 {
			continue
		}
		px := prices[coin+"USDT"]
		val := qty * px
		spotTotalUSD += val
		coins = append(coins, bybit.CoinBalance{
			Coin:                coin,
			Equity:              qty,
			WalletBalance:       qty,
			AvailableToWithdraw: qty,
			UsdValue:            val,
			CollateralSwitch:    true,
			MarginCollateral:    true,
		})
	}
	for _, pos := range p.st.Positions {
		mk := pos.MarkPrice
		if px := prices[pos.Symbol]; px > 0 {
			mk = px
		}
		if pos.Side == bybit.SideBuy {
			perpUPL += (mk - pos.AvgPrice) * pos.Size
		} else {
			perpUPL += (pos.AvgPrice - mk) * pos.Size
		}
		lev := pos.Leverage
		if lev < 1 {
			lev = 1
		}
		totalIM += (pos.Size * mk) / lev
	}

	totalEq := p.st.CashUSDT + spotTotalUSD + perpUPL
	avail := totalEq - totalIM
	if avail < 0 {
		avail = 0
	}
	coins = append([]bybit.CoinBalance{{
		Coin:                "USDT",
		Equity:              p.st.CashUSDT + perpUPL,
		WalletBalance:       p.st.CashUSDT,
		AvailableToWithdraw: math.Max(0, p.st.CashUSDT-totalIM),
		UsdValue:            p.st.CashUSDT + perpUPL,
		UnrealisedPnl:       perpUPL,
		CollateralSwitch:    true,
		MarginCollateral:    true,
	}}, coins...)

	imRate := 0.0
	if totalEq > 0 {
		imRate = totalIM / totalEq
	}
	return bybit.WalletBalance{
		AccountType:           "UNIFIED_PAPER",
		TotalEquity:           totalEq,
		TotalWalletBalance:    p.st.CashUSDT + spotTotalUSD,
		TotalMarginBalance:    totalEq,
		TotalAvailableBalance: avail,
		TotalPerpUPL:          perpUPL,
		TotalInitialMargin:    totalIM,
		AccountIMRate:         imRate,
		Coins:                 coins,
	}
}

func (p *PaperBroker) Positions(prices map[string]float64) []bybit.Position {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]bybit.Position, 0, len(p.st.Positions))
	for _, pos := range p.st.Positions {
		mk := pos.MarkPrice
		if px := prices[pos.Symbol]; px > 0 {
			mk = px
		}
		var upl float64
		if pos.Side == bybit.SideBuy {
			upl = (mk - pos.AvgPrice) * pos.Size
		} else {
			upl = (pos.AvgPrice - mk) * pos.Size
		}
		lev := pos.Leverage
		if lev < 1 {
			lev = 1
		}
		val := pos.Size * mk
		out = append(out, bybit.Position{
			Symbol:        pos.Symbol,
			Side:          pos.Side,
			Size:          pos.Size,
			AvgPrice:      pos.AvgPrice,
			MarkPrice:     mk,
			PositionValue: val,
			Leverage:      lev,
			UnrealisedPnl: upl,
			StopLoss:      pos.StopLoss,
			TakeProfit:    pos.TakeProfit,
			PositionIM:    val / lev,
		})
	}
	return out
}

func (p *PaperBroker) OpenOrders(category, symbol string) []bybit.Order {
	p.mu.Lock()
	defer p.mu.Unlock()
	sym := strings.ToUpper(symbol)
	out := make([]bybit.Order, 0, len(p.st.OpenOrders))
	for _, o := range p.st.OpenOrders {
		if category != "" && o.Category != category {
			continue
		}
		if sym != "" && o.Symbol != sym {
			continue
		}
		out = append(out, o)
	}
	return out
}

func (p *PaperBroker) Executions() []bybit.Execution {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]bybit.Execution(nil), p.st.Executions...)
}

func (p *PaperBroker) ClosedPnLs() []bybit.ClosedPnL {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]bybit.ClosedPnL(nil), p.st.ClosedPnLs...)
}

func (p *PaperBroker) nextOrderIDLocked() string {
	p.st.OrderSeq++
	return fmt.Sprintf("paper-%d", p.st.OrderSeq)
}

func (p *PaperBroker) persistLocked() error {
	if p.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(p.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, p.path)
}
