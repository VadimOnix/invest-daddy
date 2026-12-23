//go:build ignore

// Read-only broker quotes for the 2026 audit. Run explicitly with go run.
// No account or order calls. The research cache only receives daily closes.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
	api "github.com/russianinvestments/invest-api-go-sdk/proto"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func main() {
	token, dir := os.Getenv("TINVEST_TOKEN_RO"), os.Getenv("DIV_DATA_DIR")
	if token == "" || dir == "" {
		log.Fatal("TINVEST_TOKEN_RO and DIV_DATA_DIR required")
	}
	cl, err := tinvest.Dial("invest-public-api.tbank.ru:443", "VadimOnix.invest-daddy")
	if err != nil {
		log.Fatal("client unavailable")
	}
	defer cl.Conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	ctx = tinvest.WithToken(ctx, token)
	for ticker, uid := range map[string]string{
		"TMON": "498ec3ff-ef27-4729-9703-a5aac48d5789",
		"LQDT": "a240edc6-a605-44b3-9801-37b9f7c3d1ff",
		"SBFR": "d608ce11-401c-4052-9aba-c72d61146337",
	} {
		prices := map[string]float64{}
		for year := 2024; year <= 2026; year++ {
			start := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
			end := start.AddDate(1, 0, 0).Add(-time.Second)
			if year == 2026 {
				end = time.Date(2026, 12, 22, 23, 59, 59, 0, time.UTC)
			}
			r, err := cl.MarketData.GetCandles(ctx, &api.GetCandlesRequest{
				InstrumentId: proto.String(uid), From: timestamppb.New(start), To: timestamppb.New(end), Interval: api.CandleInterval_CANDLE_INTERVAL_DAY,
			})
			if err != nil {
				log.Fatal(ticker, year, status.Code(err))
			}
			for _, c := range r.GetCandles() {
				d := c.GetTime().AsTime().UTC().Format(time.DateOnly)
				if d <= "2026-12-22" && c.GetIsComplete() && c.GetVolume() > 0 {
					prices[d] = tinvest.QuotationToFloat(c.GetClose())
				}
			}
		}
		if len(prices) == 0 {
			log.Fatal("no daily bars for ", ticker)
		}
		data, err := json.Marshal(prices)
		if err != nil {
			log.Fatal(err)
		}
		dest := filepath.Join(dir, "audit", "broker_"+ticker+".json")
		if err = os.WriteFile(dest, data, 0600); err != nil {
			log.Fatal(err)
		}
		fmt.Println(ticker, len(prices))
	}
}
