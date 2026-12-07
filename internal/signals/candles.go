package signals

import (
	"context"
	"fmt"
	"strings"
	"time"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/VadimOnix/invest-daddy/internal/instruments"
	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

// ParseInterval преобразует строковый интервал ("1m"|"5m"|"15m"|"1h"|"1d") в
// proto-интервал T-Invest и безопасное окно прогрева индикаторов (в пределах
// лимита одного вызова MarketDataService.GetCandles и всегда покрывающее начало
// текущих суток Europe/Moscow для точного сессионного VWAP).
func ParseInterval(raw string) (investapi.CandleInterval, time.Duration, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1m":
		return investapi.CandleInterval_CANDLE_INTERVAL_1_MIN, 23*time.Hour + 50*time.Minute, nil
	case "5m":
		return investapi.CandleInterval_CANDLE_INTERVAL_5_MIN, 5 * 24 * time.Hour, nil
	case "15m":
		return investapi.CandleInterval_CANDLE_INTERVAL_15_MIN, 14 * 24 * time.Hour, nil
	case "1h":
		return investapi.CandleInterval_CANDLE_INTERVAL_HOUR, 45 * 24 * time.Hour, nil
	case "1d":
		return investapi.CandleInterval_CANDLE_INTERVAL_DAY, 400 * 24 * time.Hour, nil
	default:
		return investapi.CandleInterval_CANDLE_INTERVAL_UNSPECIFIED, 0,
			fmt.Errorf("unsupported interval %q: want one of 1m, 5m, 15m, 1h, 1d", raw)
	}
}

// FetchCandles загружает свечи инструмента за окно прогрева до now, рассчитывает
// индикаторы по полной серии (включая полный сессионный VWAP с 00:00 МСК и
// прогретые EMA50/RSI14/ATR14) и возвращает последние count свечей (если count > 0).
func FetchCandles(
	ctx context.Context,
	md investapi.MarketDataServiceClient,
	inst instruments.Instrument,
	interval string,
	count int,
	now time.Time,
) ([]Candle, Indicators, error) {
	pbInterval, lookback, err := ParseInterval(interval)
	if err != nil {
		return nil, Indicators{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	from := now.Add(-lookback)

	resp, err := md.GetCandles(ctx, &investapi.GetCandlesRequest{
		InstrumentId: proto.String(inst.UID),
		From:         timestamppb.New(from.UTC()),
		To:           timestamppb.New(now.UTC()),
		Interval:     pbInterval,
	})
	if err != nil {
		return nil, Indicators{}, fmt.Errorf("get candles (%s, %s): %w", inst.Ticker, interval, err)
	}

	raw := resp.GetCandles()
	candles := make([]Candle, 0, len(raw))
	for _, hc := range raw {
		var ts time.Time
		if hc.GetTime() != nil {
			ts = hc.GetTime().AsTime()
		}
		c := Candle{
			Time:       ts,
			Open:       instPriceRUB(tinvest.QuotationToFloat(hc.GetOpen()), inst),
			High:       instPriceRUB(tinvest.QuotationToFloat(hc.GetHigh()), inst),
			Low:        instPriceRUB(tinvest.QuotationToFloat(hc.GetLow()), inst),
			Close:      instPriceRUB(tinvest.QuotationToFloat(hc.GetClose()), inst),
			Volume:     hc.GetVolume(),
			IsComplete: hc.GetIsComplete(),
		}
		if validCandle(c) {
			candles = append(candles, c)
		}
	}
	candles = sortedValidCandles(candles)
	ind := ComputeIndicatorsAt(candles, now)

	if count > 0 && len(candles) > count {
		candles = candles[len(candles)-count:]
	}
	return candles, ind, nil
}
