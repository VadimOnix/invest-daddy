package bybitstrategy

import (
	"context"
	"fmt"
	"math"
	"sync"

	"github.com/VadimOnix/invest-daddy/internal/bybit"
	"github.com/VadimOnix/invest-daddy/internal/bybitrisk"
	"github.com/VadimOnix/invest-daddy/internal/config"
)

// ExecutionReport фиксирует исход каждого действия из плана стратегии.
type ExecutionReport struct {
	Action      TradeAction `json:"action"`
	Status      string      `json:"status"` // dry_run | executed | skipped | error
	OrderID     string      `json:"order_id,omitempty"`
	OrderLinkID string      `json:"order_link_id,omitempty"`
	Message     string      `json:"message,omitempty"`
}

// Executor безопасно исполняет Plan через серверный bybitrisk.Engine (сериализованно).
type Executor struct {
	Cfg     *config.BybitConfig
	Client  *bybit.Client
	Cache   *bybit.InstrumentCache
	Risk    *bybitrisk.Engine
	Paper   *bybitrisk.PaperBroker
	Scanner *Scanner
	TradeMu *sync.Mutex
}

// Execute выполняет скан и (если !dryRun) последовательно проводит действия через риск-движок.
func (e *Executor) Execute(ctx context.Context, dryRun bool) (ScanResult, []ExecutionReport, error) {
	scan, err := e.Scanner.Scan(ctx)
	if err != nil {
		return ScanResult{}, nil, err
	}
	reports := make([]ExecutionReport, 0, len(scan.Plan.Actions))
	if len(scan.Plan.Actions) == 0 {
		return scan, reports, nil
	}

	mu := e.TradeMu
	if mu == nil {
		mu = &sync.Mutex{}
	}
	mu.Lock()
	defer mu.Unlock()

	snap := scan.Account
	leverageDone := map[string]bool{}
	failedCarrySpot := map[string]bool{}

	for _, act := range scan.Plan.Actions {
		if dryRun {
			reports = append(reports, ExecutionReport{
				Action:      act,
				Status:      "dry_run",
				OrderLinkID: act.OrderLinkID,
				Message:     "dry-run: order not sent",
			})
			continue
		}

		// Защита парности Delta-Neutral Carry: если спот-нога не прошла, шорт-ногу не открываем!
		if act.Type == ActionEnterCarry && act.Category == bybit.CategoryLinear && failedCarrySpot[act.Symbol] {
			reports = append(reports, ExecutionReport{
				Action:      act,
				Status:      "skipped",
				OrderLinkID: act.OrderLinkID,
				Message:     "skipped: paired carry spot leg did not execute",
			})
			continue
		}

		// 0. Отмена устаревшей/конфликтной заявки (Priority 1)
		if act.Type == ActionCancelStaleOrder {
			if err := e.cancelOrder(ctx, act); err != nil {
				reports = append(reports, ExecutionReport{Action: act, Status: "error", OrderID: act.OrderID, Message: err.Error()})
			} else {
				reports = append(reports, ExecutionReport{Action: act, Status: "executed", OrderID: act.OrderID, Message: "cancelled stale/conflicting order"})
			}
			continue
		}

		// 1. Синхронизация биржевого StopLoss (не создаёт новый ордер и не тратит лимит заявок)
		if act.Type == ActionStopLossSync {
			if err := e.syncStopLoss(ctx, act); err != nil {
				reports = append(reports, ExecutionReport{Action: act, Status: "error", Message: err.Error()})
			} else {
				reports = append(reports, ExecutionReport{Action: act, Status: "executed", Message: "stop-loss updated to " + act.StopLossStr})
			}
			continue
		}

		// 2. Перед открытием linear-позиции выставляем безопасное плечо <= MaxLeverage
		if act.Category == bybit.CategoryLinear && !act.ReduceOnly && !leverageDone[act.Symbol] {
			targetLev := math.Min(2.0, e.Cfg.MaxLeverage)
			if err := e.Risk.CheckLeverage(act.Symbol, targetLev, snap.AccountUID); err == nil {
				if e.Cfg.PaperTrading && e.Paper != nil {
					e.Paper.SetLeverage(act.Symbol, targetLev)
				} else {
					_ = e.Client.SetLeverage(ctx, act.Symbol, targetLev)
				}
				leverageDone[act.Symbol] = true
			}
		}

		inst, ok := e.Cache.Resolve(act.Category, act.Symbol)
		if !ok {
			reports = append(reports, ExecutionReport{Action: act, Status: "error", Message: "instrument missing in cache"})
			continue
		}

		intent := bybitrisk.OrderIntent{
			Category:    act.Category,
			Symbol:      act.Symbol,
			Side:        act.Side,
			OrderType:   act.OrderType,
			TimeInForce: act.TimeInForce,
			Qty:         act.Qty,
			Price:       act.Price,
			RefPrice:    act.RefPrice,
			ReduceOnly:  act.ReduceOnly,
			StopLoss:    act.StopLoss,
			OrderLinkID: act.OrderLinkID,
		}

		res, err := e.Risk.CheckOrder(intent, inst, snap)
		if err != nil {
			if act.Type == ActionEnterCarry && act.Category == bybit.CategorySpot {
				failedCarrySpot[act.Symbol] = true
			}
			reports = append(reports, ExecutionReport{Action: act, Status: "skipped", OrderLinkID: act.OrderLinkID, Message: err.Error()})
			continue
		}

		if logErr := e.Risk.Audit().Log("bybit_order_post", intent); logErr != nil {
			_ = res.Release()
			if act.Type == ActionEnterCarry && act.Category == bybit.CategorySpot {
				failedCarrySpot[act.Symbol] = true
			}
			reports = append(reports, ExecutionReport{Action: act, Status: "error", OrderLinkID: act.OrderLinkID, Message: "audit unavailable: " + logErr.Error()})
			continue
		}

		if e.Cfg.PaperTrading && e.Paper != nil {
			ob := scan.LinearBook[act.Symbol]
			if act.Category == bybit.CategorySpot {
				ob = scan.SpotBook[act.Symbol]
			}
			ord, perr := e.Paper.PlaceOrder(intent, ob.BestBid, ob.BestAsk)
			if perr != nil {
				_ = res.Release()
				if act.Type == ActionEnterCarry && act.Category == bybit.CategorySpot {
					failedCarrySpot[act.Symbol] = true
				}
				reports = append(reports, ExecutionReport{Action: act, Status: "error", OrderLinkID: act.OrderLinkID, Message: perr.Error()})
				continue
			}
			e.Risk.AuditPosted(intent, ord.OrderID, res.NotionalUSDT, true)
			reports = append(reports, ExecutionReport{
				Action:      act,
				Status:      "executed",
				OrderID:     ord.OrderID,
				OrderLinkID: ord.OrderLinkID,
				Message:     "paper " + ord.OrderStatus,
			})
			// Обновляем локальный снапшот, чтобы последующие ордера в цикле видели актуальный баланс/позиции!
			wb := e.Paper.WalletBalance(scan.Prices)
			pos := e.Paper.Positions(scan.Prices)
			snap = BuildAccountSnapshot(snap.AccountUID, wb, pos, e.Paper.OpenOrders(bybit.CategoryLinear, ""), e.Paper.OpenOrders(bybit.CategorySpot, ""), scan.Prices)
			continue
		}

		req := bybit.PlaceOrderReq{
			Category:    act.Category,
			Symbol:      act.Symbol,
			Side:        act.Side,
			OrderType:   act.OrderType,
			Qty:         act.QtyStr,
			Price:       act.PriceStr,
			TimeInForce: act.TimeInForce,
			OrderLinkID: act.OrderLinkID,
			ReduceOnly:  act.ReduceOnly,
			StopLoss:    act.StopLossStr,
		}
		resp, err := e.Client.PlaceOrder(ctx, req)
		if err != nil {
			_ = e.Risk.Audit().Log("bybit_order_error", map[string]any{
				"order_link_id": act.OrderLinkID, "symbol": act.Symbol, "error": err.Error(),
			})
			if bybit.IsDefinitiveRejection(err) {
				_ = res.Release()
			}
			if act.Type == ActionEnterCarry && act.Category == bybit.CategorySpot {
				failedCarrySpot[act.Symbol] = true
			}
			reports = append(reports, ExecutionReport{Action: act, Status: "error", OrderLinkID: act.OrderLinkID, Message: err.Error()})
			continue
		}

		e.Risk.AuditPosted(intent, resp.OrderID, res.NotionalUSDT, false)
		reports = append(reports, ExecutionReport{
			Action:      act,
			Status:      "executed",
			OrderID:     resp.OrderID,
			OrderLinkID: resp.OrderLinkID,
			Message:     "order accepted by Bybit",
		})
		// Оптимистично обновляем OpenOrderNotionalUSDT для консервативности последующих проверок в этом же тике
		if !act.ReduceOnly {
			snap.OpenOrderNotionalUSDT += res.NotionalUSDT
		}
	}

	return scan, reports, nil
}

func (e *Executor) cancelOrder(ctx context.Context, act TradeAction) error {
	if ok, reason := e.Cfg.TradingAllowed(); !ok {
		return fmt.Errorf("%w: %s", bybitrisk.ErrTradingDisabled, reason)
	}
	if logErr := e.Risk.Audit().Log("bybit_order_cancel", act); logErr != nil {
		return fmt.Errorf("audit unavailable: %w", logErr)
	}
	if e.Cfg.PaperTrading && e.Paper != nil {
		_, err := e.Paper.CancelOrder(act.OrderID, act.OrderLinkID)
		return err
	}
	_, err := e.Client.CancelOrder(ctx, bybit.CancelOrderReq{
		Category:    act.Category,
		Symbol:      act.Symbol,
		OrderID:     act.OrderID,
		OrderLinkID: act.OrderLinkID,
	})
	return err
}

func (e *Executor) syncStopLoss(ctx context.Context, act TradeAction) error {
	if ok, reason := e.Cfg.TradingAllowed(); !ok {
		return fmt.Errorf("%w: %s", bybitrisk.ErrTradingDisabled, reason)
	}
	if logErr := e.Risk.Audit().Log("bybit_trading_stop", act); logErr != nil {
		return fmt.Errorf("audit unavailable: %w", logErr)
	}
	if e.Cfg.PaperTrading && e.Paper != nil {
		return e.Paper.SetTradingStop(act.Symbol, act.StopLoss, 0)
	}
	return e.Client.SetTradingStop(ctx, bybit.SetTradingStopReq{
		Category: bybit.CategoryLinear,
		Symbol:   act.Symbol,
		StopLoss: act.StopLossStr,
	})
}
