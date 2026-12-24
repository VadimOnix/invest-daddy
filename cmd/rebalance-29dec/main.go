// Утилита пофазной ребалансировки портфеля на 29–30 декабря 2026 года.
//
// По умолчанию работает СТРОГО в режиме чтения (--dry-run / --execute=false):
// проверяет права токена, лимиты вывода GetWithdrawLimits, живые стаканы,
// рассчитывает точные лоты, лимитные цены, комиссии и план перевода между счетами.
//
// Для реального исполнения требуются явные флаги:
//   --execute --phase=<sell|transfer|buy-main|buy-ai|buy-iis> --confirm=YES-REBALANCE-29DEC
//
// Токен читается из ~/.config/invest-daddy/rebalance.env (TINVEST_TOKEN_REBALANCE)
// или переменной окружения TINVEST_TOKEN_REBALANCE и НИКОГДА не печатается в вывод и логи.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"

	"github.com/VadimOnix/invest-daddy/internal/tinvest"
)

const (
	defaultEndpoint   = "invest-public-api.tbank.ru:443"
	defaultRestOrigin = "https://invest-public-api.tbank.ru"
	defaultAppName    = "VadimOnix.invest-daddy.rebalance"
	confirmMagic      = "YES-REBALANCE-29DEC"

	mainAccountID = "2021027814"
	aiAccountID   = "2306508045"
	iisAccountID  = "2289015430"

	uidLQDT    = "a240edc6-a605-44b3-9801-37b9f7c3d1ff"
	uidSBFR    = "d608ce11-401c-4052-9aba-c72d61146337"
	uidTMON    = "498ec3ff-ef27-4729-9703-a5aac48d5789"
	uidSamolet = "273a8709-50cd-4016-a1a0-56f4b1e56a0a"
)

type targetSpec struct {
	UID      string
	Ticker   string
	Name     string
	Type     string // "share" | "etf" | "bond"
	Category string
}

// Явный белый список инструментов на продажу с основного счёта 2021027814.
// Заблокированные иностранные акции, дефолтная Монополия, валюта USD/CNY
// и 5 качественных рублёвых флоатеров/коротких облигаций СПЕЦИАЛЬНО отсутствуют.
var mainSellSpecs = []targetSpec{
	// 12 ликвидных акций РФ
	{UID: "8e2b0325-0292-4654-8a18-4f63ed3b0e09", Ticker: "VTBR", Name: "Банк ВТБ", Type: "share", Category: "Акция РФ"},
	{UID: "87db07bc-0e02-4e29-90bb-05e8ef791d7b", Ticker: "T", Name: "Т-Технологии", Type: "share", Category: "Акция РФ"},
	{UID: "02cfdf61-6298-4c0f-a9ca-9cabc82afaf3", Ticker: "LKOH", Name: "ЛУКОЙЛ", Type: "share", Category: "Акция РФ"},
	{UID: "a797f14a-8513-4b84-b15e-a3b98dc4cc00", Ticker: "SNGSP", Name: "Сургутнефтегаз-п", Type: "share", Category: "Акция РФ"},
	{UID: "c190ff1f-1447-4227-b543-316332699ca5", Ticker: "SBERP", Name: "Сбербанк-п", Type: "share", Category: "Акция РФ"},
	{UID: "1fbecbbc-ef32-448c-b4fe-b0037795ba01", Ticker: "SVCB", Name: "Совкомбанк", Type: "share", Category: "Акция РФ"},
	{UID: "0d53d29a-3794-41c6-ba72-556d46bacb46", Ticker: "MDMG", Name: "Мать и дитя", Type: "share", Category: "Акция РФ"},
	{UID: "2dfbc1fd-b92a-436e-b011-928c79e805f2", Ticker: "IRAO", Name: "Интер РАО", Type: "share", Category: "Акция РФ"},
	{UID: "9978b56f-782a-4a80-a4b1-a48cbecfd194", Ticker: "PHOR", Name: "ФосАгро", Type: "share", Category: "Акция РФ"},
	{UID: "7de75794-a27f-4d81-a39b-492345813822", Ticker: "YDEX", Name: "Яндекс", Type: "share", Category: "Акция РФ"},
	{UID: "0964acd0-e2cb-4810-a177-ef4ad8856ff0", Ticker: "X5", Name: "Корпоративный Центр Икс 5", Type: "share", Category: "Акция РФ"},
	{UID: "10620843-28ce-44e8-80c2-f26ceb1bd3e1", Ticker: "PLZL", Name: "Полюс", Type: "share", Category: "Акция РФ"},
	// БПИФ управляемых облигаций
	{UID: "708f5e7a-c8ff-4523-892f-f8e93a495b4e", Ticker: "AKMB", Name: "Альфа-Капитал Упр. облигации", Type: "etf", Category: "БПИФ облиг."},
	// 3 длинные ОФЗ-ПД
	{UID: "4a2018da-7e84-4c2f-b95d-1fd8f3d630e3", Ticker: "SU26239RMFS2", Name: "ОФЗ 26239", Type: "bond", Category: "Длинная ОФЗ"},
	{UID: "bb6d3bad-5f8d-4045-866f-9f543e7b63ed", Ticker: "SU26249RMFS1", Name: "ОФЗ 26249", Type: "bond", Category: "Длинная ОФЗ"},
	{UID: "3e59ccd5-f80f-42d4-951b-1a1e0d2051b8", Ticker: "SU26252RMFS5", Name: "ОФЗ 26252", Type: "bond", Category: "Длинная ОФЗ"},
	// Проблемные / повышенный риск / 2-й эшелон
	{UID: uidSamolet, Ticker: "RU000A107RZ0", Name: "ГК Самолет БО-П13", Type: "bond", Category: "Проблемная"},
	{UID: "07924bd8-91f2-4a87-8ee0-94dcb3c9a516", Ticker: "RU000A10EA08", Name: "Софтлайн 002Р-02", Type: "bond", Category: "Повыш. риск"},
	{UID: "d1590f86-8584-4706-8f6b-e97f4a046288", Ticker: "RU000A10C741", Name: "Кокс 001P-04", Type: "bond", Category: "Повыш. риск"},
	{UID: "c5f30e89-405d-4106-9ba1-c48721473e09", Ticker: "RU000A10B024", Name: "АФК Система БО 002Р-01", Type: "bond", Category: "2-й эшелон"},
	{UID: "0139de24-eadc-4678-a8aa-a1fa5380ed97", Ticker: "RU000A10DTA2", Name: "Селигдар 001Р-9", Type: "bond", Category: "2-й эшелон"},
	// Юаневая облигация (убираем валютную волатильность по выбору A1)
	{UID: "8ce73363-a7ca-4a48-aef5-166fa6a5a6ea", Ticker: "RU000A10FC62", Name: "ГМК Норникель БО-001Р-17 (CNY)", Type: "bond", Category: "Валютн. бонд"},
}

// 5 качественных рублёвых флоатеров/коротких облигаций — оставляем на 2021027814.
var mainKeepBondUIDs = map[string]string{
	"ad0441f0-5cd2-427a-82b2-f565c3d076da": "Ростелеком 001P-16R (пог. 12.04.27)",
	"f88b0427-77c2-41b2-8f04-9624c0b18314": "Селектел 001P-05R (флоатер, пог. 23.05.27)",
	"85dd7189-075f-4e36-b6ba-6aa23b69735b": "РЖД БО 001P-28R (флоатер AAA)",
	"bab4dc30-f24f-46ae-942e-1a90e812312c": "ГМК Норникель БО-09 (флоатер AAA)",
	"c0a19d6f-d71f-4c5a-a6b0-ef5189f3a2c3": "ГТЛК БО 002P-10 (флоатер AA-)",
}

type options struct {
	envFile            string
	auditFile          string
	phase              string
	execute            bool
	confirm            string
	includeSamolet     bool
	sellAITMON         bool
	aiTransferRUB      float64
	iisReserveRUB      float64
	cashBufferRUB      float64
	commissionBps      float64
	mainLQDTShare      float64
	iisLQDTShare       float64
	maxSpreadShareBps  float64
	maxSpreadBondBps   float64
	maxSlippageShareBp float64
	maxSlippageBondBp  float64
	orderDelayMS       int
}

type plannedOrder struct {
	AccountID    string
	UID          string
	Ticker       string
	Name         string
	InstType     string
	Direction    investapi.OrderDirection
	PriceType    investapi.PriceType
	Lots         int64
	LotSize      int64
	LimitPriceQ  *investapi.Quotation
	LimitPrice   float64
	BestBid      float64
	BestAsk      float64
	SpreadBps    float64
	SlippageBps  float64
	EstNotional  float64
	EstFeeRUB    float64
	SkipReason   string
}

func main() {
	home, _ := os.UserHomeDir()
	defaultEnv := filepath.Join(home, ".config", "invest-daddy", "rebalance.env")
	defaultAudit := filepath.Join(home, ".config", "invest-daddy", "rebalance-audit.jsonl")

	var opt options
	flag.StringVar(&opt.envFile, "env-file", defaultEnv, "путь к env-файлу с TINVEST_TOKEN_REBALANCE (chmod 600)")
	flag.StringVar(&opt.auditFile, "audit-file", defaultAudit, "путь к локальному JSONL-логу аудита")
	flag.StringVar(&opt.phase, "phase", "check", "фаза: check | sell | transfer | buy-main | buy-ai | buy-iis")
	flag.BoolVar(&opt.execute, "execute", false, "выполнить реальные заявки/перевод (по умолчанию строго dry-run!)")
	flag.StringVar(&opt.confirm, "confirm", "", "подтверждение для --execute: должно быть равно YES-REBALANCE-29DEC")
	flag.BoolVar(&opt.includeSamolet, "include-samolet", true, "включить продажу ГК Самолет БО-П13 в фазу sell")
	flag.BoolVar(&opt.sellAITMON, "sell-ai-tmon", true, "продать TMON@ на 2306508045 в фазе sell для перекладки в SBFR")
	flag.Float64Var(&opt.aiTransferRUB, "ai-transfer-rub", 550000, "сумма перевода с 2021027814 на 2306508045 (₽)")
	flag.Float64Var(&opt.iisReserveRUB, "iis-reserve-rub", 268600, "резерв свободных рублей на 2021027814 под ручное пополнение ИИС до 400 000 ₽")
	flag.Float64Var(&opt.cashBufferRUB, "cash-buffer-rub", 500, "неприкосновенный рублёвый буфер на каждом счёте при покупках БПИФ (₽)")
	flag.Float64Var(&opt.commissionBps, "commission-bps", 4.0, "комиссия тарифа в б.п. (Премиум = 4 б.п. = 0.04%)")
	flag.Float64Var(&opt.mainLQDTShare, "main-lqdt-share", 0.60, "доля LQDT на основном счёте (остаток — SBFR)")
	flag.Float64Var(&opt.iisLQDTShare, "iis-lqdt-share", 0.25, "доля LQDT при инвестировании кэша на ИИС (остаток 75% — SBFR для повышенной доходности с низким риском и регулярного пополнения)")
	flag.Float64Var(&opt.maxSpreadShareBps, "max-spread-share-bps", 60.0, "макс. допустимый спред стакана для акций/БПИФ (б.п.)")
	flag.Float64Var(&opt.maxSpreadBondBps, "max-spread-bond-bps", 250.0, "макс. допустимый спред стакана для облигаций (б.п.)")
	flag.Float64Var(&opt.maxSlippageShareBp, "max-slippage-share-bps", 40.0, "макс. проскальзывание по глубине стакана для акций/БПИФ (б.п.)")
	flag.Float64Var(&opt.maxSlippageBondBp, "max-slippage-bond-bps", 150.0, "макс. проскальзывание по глубине стакана для облигаций (б.п.)")
	flag.IntVar(&opt.orderDelayMS, "order-delay-ms", 350, "пауза между заявками в --execute (мс)")
	flag.Parse()

	if err := run(opt); err != nil {
		fmt.Fprintf(os.Stderr, "ОШИБКА: %v\n", err)
		os.Exit(1)
	}
}

func run(opt options) error {
	if err := validateOptions(opt); err != nil {
		return err
	}
	token, permWarn, err := loadToken(opt.envFile)
	if err != nil {
		return err
	}
	if permWarn != "" {
		fmt.Printf("⚠️  ПРЕДУПРЕЖДЕНИЕ БЕЗОПАСНОСТИ: %s\n", permWarn)
	}

	cl, err := tinvest.Dial(defaultEndpoint, defaultAppName)
	if err != nil {
		return fmt.Errorf("подключение к T-Invest API: %w", err)
	}
	defer cl.Conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	authCtx := tinvest.WithToken(ctx, token)

	modeStr := "DRY-RUN (только чтение, заявок и переводов НЕТ)"
	if opt.execute {
		modeStr = "LIVE EXECUTE (реальные заявки/перевод!)"
	}
	fmt.Printf("========================================================================\n")
	fmt.Printf("rebalance-29dec | фаза=%s | режим=%s\n", opt.phase, modeStr)
	fmt.Printf("Время (МСК): %s\n", time.Now().In(mskLocation()).Format("2006-01-02 15:04:05 MST"))
	fmt.Printf("========================================================================\n\n")

	// 1. Всегда проверяем счета и права токена.
	accs, err := cl.Users.GetAccounts(authCtx, &investapi.GetAccountsRequest{})
	if err != nil {
		return fmt.Errorf("GetAccounts: %w", err)
	}
	accByID := map[string]*investapi.Account{}
	fmt.Println("=== 1. СЧЕТА И ПРАВА ТОКЕНА ===")
	for _, a := range accs.GetAccounts() {
		accByID[a.GetId()] = a
		if a.GetId() == mainAccountID || a.GetId() == aiAccountID || a.GetId() == iisAccountID {
			fmt.Printf("  %-12s %-20s status=%-20s access=%s\n",
				a.GetId(), a.GetName(), a.GetStatus().String(), a.GetAccessLevel().String())
		}
	}
	for _, reqID := range []string{mainAccountID, aiAccountID, iisAccountID} {
		a, ok := accByID[reqID]
		if !ok {
			return fmt.Errorf("счёт %s не найден в ответе GetAccounts", reqID)
		}
		if opt.execute && a.GetAccessLevel() != investapi.AccessLevel_ACCOUNT_ACCESS_LEVEL_FULL_ACCESS {
			return fmt.Errorf("счёт %s имеет права %s, для --execute требуется FULL_ACCESS", reqID, a.GetAccessLevel())
		}
	}

	// 2. Лимиты вывода и активные заявки.
	fmt.Println("\n=== 2. СВОБОДНЫЙ КЭШ, ЛИМИТЫ ВЫВОДА И АКТИВНЫЕ ЗАЯВКИ ===")
	mainFree, mainWithdraw, mainOrders, err := inspectAccountCashAndOrders(authCtx, cl, mainAccountID, "Основной БС")
	if err != nil {
		return err
	}
	aiFree, aiWithdraw, aiOrders, err := inspectAccountCashAndOrders(authCtx, cl, aiAccountID, "ИИ Торговля")
	if err != nil {
		return err
	}
	iisFree, _, iisOrders, err := inspectAccountCashAndOrders(authCtx, cl, iisAccountID, "ИИС Вадимычу")
	if err != nil {
		return err
	}
	_ = aiWithdraw

	// Проверяем, нет ли открытых акций на ИИ Торговле (признак работающего интрадей-бота!).
	aiPf, err := cl.Operations.GetPortfolio(authCtx, &investapi.PortfolioRequest{
		AccountId: aiAccountID, Currency: investapi.PortfolioRequest_RUB.Enum(),
	})
	if err != nil {
		return fmt.Errorf("GetPortfolio(%s): %w", aiAccountID, err)
	}
	aiOpenShares := 0
	for _, p := range aiPf.GetPositions() {
		if strings.EqualFold(p.GetInstrumentType(), "share") && tinvest.QuotationToFloat(p.GetQuantity()) > 0 {
			aiOpenShares++
			fmt.Printf("  ⚠️  НА %s ОТКРЫТА АКЦИЯ: %s (qty=%.0f) — интрадей-бот ещё активен!\n",
				aiAccountID, p.GetTicker(), tinvest.QuotationToFloat(p.GetQuantity()))
		}
	}
	if len(aiOrders) > 0 || aiOpenShares > 0 {
		fmt.Printf("  ⚠️  ПЕРЕД ПЕРЕВОДОМ 550 000 ₽ на %s остановите live-бота на NAS asustore (touch /volume1/Docker/invest-daddy/data/killswitch)!\n", aiAccountID)
	}

	// 3. Планирование и исполнение по выбранной фазе.
	switch opt.phase {
	case "check":
		sellPlan, estSellNet, err := buildSellPlan(authCtx, cl, opt)
		if err != nil {
			return err
		}
		printPlanTable("3. ПЛАН ПРОДАЖ (ФАЗА sell)", sellPlan)
		projectedMainCash := mainFree + estSellNet
		fmt.Printf("\n  Текущий кэш 2021027814:            %12.2f ₽\n", mainFree)
		fmt.Printf("  Ожидаемая выручка от продаж (net): %12.2f ₽\n", estSellNet)
		fmt.Printf("  Ожидаемый кэш после продаж:        %12.2f ₽\n", projectedMainCash)
		fmt.Printf("  - Перевод на ИИ Торговлю (2306508045): -%9.2f ₽  (доступно сейчас к выводу T+0: %.2f ₽)\n", opt.aiTransferRUB, mainWithdraw)
		fmt.Printf("  - Резерв под ИИС (ручной перевод 30.12):-%9.2f ₽\n", opt.iisReserveRUB)
		projMainBuyBudget := math.Max(0, projectedMainCash-opt.aiTransferRUB-opt.iisReserveRUB-opt.cashBufferRUB)
		fmt.Printf("  = Бюджет на LQDT/SBFR на 2021027814:   %10.2f ₽\n", projMainBuyBudget)

		mainBuyPlan, err := buildBuyETFPlan(authCtx, cl, mainAccountID, projMainBuyBudget, opt.mainLQDTShare, opt)
		if err != nil {
			return err
		}
		printPlanTable("4. ПЛАН ПОКУПОК ОСНОВНОГО СЧЁТА (ФАЗА buy-main, расчётный)", mainBuyPlan)

		// Прогноз кэша на AI после продажи TMON@ + перевода 550 000 ₽
		aiTMONVal := 0.0
		for _, p := range aiPf.GetPositions() {
			if p.GetInstrumentUid() == uidTMON {
				aiTMONVal = tinvest.QuotationToFloat(p.GetQuantity()) * tinvest.MoneyToFloat(p.GetCurrentPrice())
			}
		}
		projAIBudget := math.Max(0, aiFree+aiTMONVal+opt.aiTransferRUB-opt.cashBufferRUB)
		aiBuyPlan, err := buildBuyETFPlan(authCtx, cl, aiAccountID, projAIBudget, 0.0, opt)
		if err != nil {
			return err
		}
		printPlanTable("5. ПЛАН ПАРКОВКИ ИИ ТОРГОВЛИ В 100% SBFR (ФАЗА buy-ai, расчётный)", aiBuyPlan)

		iisCurBudget := math.Max(0, iisFree-opt.cashBufferRUB)
		iisCurPlan, err := buildBuyETFPlan(authCtx, cl, iisAccountID, iisCurBudget, opt.iisLQDTShare, opt)
		if err != nil {
			return err
		}
		printPlanTable("6A. ПЛАН ПОКУПОК НА ИИС ИЗ ТЕКУЩЕГО КЭША (28.9k ₽)", iisCurPlan)

		iisFullBudget := math.Max(0, iisFree+opt.iisReserveRUB-opt.cashBufferRUB)
		iisFullPlan, err := buildBuyETFPlan(authCtx, cl, iisAccountID, iisFullBudget, opt.iisLQDTShare, opt)
		if err != nil {
			return err
		}
		printPlanTable("6B. ПЛАН ПОКУПОК НА ИИС ПОСЛЕ ПОПОЛНЕНИЯ +268 600 ₽ (30.12)", iisFullPlan)
		return nil

	case "sell":
		if len(mainOrders) > 0 {
			return fmt.Errorf("на %s есть %d активных заявок — отмените их перед фазой sell", mainAccountID, len(mainOrders))
		}
		if opt.sellAITMON && (len(aiOrders) > 0 || aiOpenShares > 0) {
			return fmt.Errorf("на %s активны заявки (%d) или открыты акции (%d) — сначала остановите интрадей-бота", aiAccountID, len(aiOrders), aiOpenShares)
		}
		sellPlan, _, err := buildSellPlan(authCtx, cl, opt)
		if err != nil {
			return err
		}
		printPlanTable("ФАЗА sell", sellPlan)
		return executeOrders(authCtx, cl, opt, sellPlan)

	case "transfer":
		if opt.aiTransferRUB <= 0 {
			return fmt.Errorf("ai-transfer-rub должен быть > 0")
		}
		fmt.Printf("\n=== ФАЗА transfer: %s -> %s на %.2f ₽ ===\n", mainAccountID, aiAccountID, opt.aiTransferRUB)
		fmt.Printf("  Доступно к выводу/переводу на %s (GetWithdrawLimits): %.2f ₽\n", mainAccountID, mainWithdraw)
		if mainWithdraw+1e-6 < opt.aiTransferRUB {
			return fmt.Errorf("недостаточно доступного лимита вывода/перевода T+0: доступно %.2f ₽ < требуется %.2f ₽ (повторите утром 30.12 после расчётов T+1)", mainWithdraw, opt.aiTransferRUB)
		}
		txID := uuid.NewString()
		if !opt.execute {
			fmt.Printf("  [DRY-RUN] CurrencyTransfer: from=%s to=%s amount=%.2f RUB transactionId=%s\n",
				mainAccountID, aiAccountID, opt.aiTransferRUB, txID)
			return nil
		}
		if err := appendAudit(opt.auditFile, map[string]any{
			"ts": time.Now().UTC().Format(time.RFC3339), "event": "currency_transfer_request",
			"from_account_id": mainAccountID, "to_account_id": aiAccountID,
			"amount_rub": opt.aiTransferRUB, "transaction_id": txID,
		}); err != nil {
			return fmt.Errorf("аудит-лог недоступен, перевод отменён: %w", err)
		}
		if err := callCurrencyTransfer(ctx, defaultRestOrigin, token, mainAccountID, aiAccountID, opt.aiTransferRUB, txID); err != nil {
			_ = appendAudit(opt.auditFile, map[string]any{
				"ts": time.Now().UTC().Format(time.RFC3339), "event": "currency_transfer_error",
				"transaction_id": txID, "error": err.Error(),
			})
			return err
		}
		_ = appendAudit(opt.auditFile, map[string]any{
			"ts": time.Now().UTC().Format(time.RFC3339), "event": "currency_transfer_ok",
			"transaction_id": txID, "amount_rub": opt.aiTransferRUB,
		})
		fmt.Printf("  ✅ Перевод выполнен: %.2f ₽ (%s -> %s), transactionId=%s\n", opt.aiTransferRUB, mainAccountID, aiAccountID, txID)
		return nil

	case "buy-main":
		if len(mainOrders) > 0 {
			return fmt.Errorf("на %s есть %d активных заявок — дождитесь исполнения/отмените их перед buy-main", mainAccountID, len(mainOrders))
		}
		budget := mainFree - opt.iisReserveRUB - opt.cashBufferRUB
		if budget < 1000 {
			return fmt.Errorf("после вычета резерва под ИИС (%.2f ₽) и буфера (%.2f ₽) на %s осталось %.2f ₽ (< 1000 ₽)",
				opt.iisReserveRUB, opt.cashBufferRUB, mainAccountID, budget)
		}
		plan, err := buildBuyETFPlan(authCtx, cl, mainAccountID, budget, opt.mainLQDTShare, opt)
		if err != nil {
			return err
		}
		printPlanTable("ФАЗА buy-main (основной счёт 2021027814)", plan)
		return executeOrders(authCtx, cl, opt, plan)

	case "buy-ai":
		if len(aiOrders) > 0 || aiOpenShares > 0 {
			return fmt.Errorf("на %s активны заявки (%d) или акции (%d) — убедитесь, что интрадей-бот остановлен", aiAccountID, len(aiOrders), aiOpenShares)
		}
		budget := aiFree - opt.cashBufferRUB
		if budget < 1000 {
			return fmt.Errorf("на %s недостаточно свободных рублей (%.2f ₽) — сначала выполните transfer и продажу TMON@", aiAccountID, aiFree)
		}
		plan, err := buildBuyETFPlan(authCtx, cl, aiAccountID, budget, 0.0, opt)
		if err != nil {
			return err
		}
		printPlanTable("ФАЗА buy-ai (ИИ Торговля 2306508045 → 100% SBFR)", plan)
		return executeOrders(authCtx, cl, opt, plan)

	case "buy-iis":
		if len(iisOrders) > 0 {
			return fmt.Errorf("на %s есть %d активных заявок", iisAccountID, len(iisOrders))
		}
		budget := iisFree - opt.cashBufferRUB
		if budget < 1000 {
			return fmt.Errorf("на %s недостаточно свободных рублей (%.2f ₽)", iisAccountID, iisFree)
		}
		plan, err := buildBuyETFPlan(authCtx, cl, iisAccountID, budget, opt.iisLQDTShare, opt)
		if err != nil {
			return err
		}
		printPlanTable("ФАЗА buy-iis (ИИС 2289015430 → LQDT/SBFR)", plan)
		return executeOrders(authCtx, cl, opt, plan)

	default:
		return fmt.Errorf("неизвестная фаза %q", opt.phase)
	}
}

func validateOptions(opt options) error {
	switch opt.phase {
	case "check", "sell", "transfer", "buy-main", "buy-ai", "buy-iis":
	default:
		return fmt.Errorf("недопустимая фаза %q (нужно: check|sell|transfer|buy-main|buy-ai|buy-iis)", opt.phase)
	}
	if opt.execute {
		if opt.phase == "check" {
			return errors.New("фаза check всегда работает только в режиме чтения (уберите --execute)")
		}
		if opt.confirm != confirmMagic {
			return fmt.Errorf("для --execute обязательно укажите --confirm=%s", confirmMagic)
		}
	}
	if opt.mainLQDTShare < 0 || opt.mainLQDTShare > 1 || opt.iisLQDTShare < 0 || opt.iisLQDTShare > 1 {
		return errors.New("доли LQDT должны быть в диапазоне [0, 1]")
	}
	if opt.aiTransferRUB < 0 || opt.iisReserveRUB < 0 || opt.cashBufferRUB < 0 {
		return errors.New("суммы не могут быть отрицательными")
	}
	return nil
}

// loadToken читает TINVEST_TOKEN_REBALANCE из env-файла (или из окружения),
// не печатая значение секрета. Возвращает предупреждение, если права файла шире 0600.
func loadToken(envFile string) (string, string, error) {
	if v := strings.TrimSpace(os.Getenv("TINVEST_TOKEN_REBALANCE")); v != "" {
		return v, "", nil
	}
	fi, err := os.Stat(envFile)
	if err != nil {
		return "", "", fmt.Errorf("не найден файл с токеном %s (или переменная TINVEST_TOKEN_REBALANCE): %w", envFile, err)
	}
	var warn string
	if fi.Mode().Perm()&0o077 != 0 {
		warn = fmt.Sprintf("файл %s имеет права %o (рекомендуется chmod 600)", envFile, fi.Mode().Perm())
	}
	f, err := os.Open(envFile)
	if err != nil {
		return "", warn, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == "TINVEST_TOKEN_REBALANCE" {
			v = strings.TrimSpace(v)
			if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
				v = v[1 : len(v)-1]
			}
			if v != "" {
				return v, warn, nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		return "", warn, err
	}
	return "", warn, fmt.Errorf("переменная TINVEST_TOKEN_REBALANCE не найдена в %s", envFile)
}

func inspectAccountCashAndOrders(ctx context.Context, cl *tinvest.Clients, accountID, label string) (float64, float64, []*investapi.OrderState, error) {
	pos, err := cl.Operations.GetPositions(ctx, &investapi.PositionsRequest{AccountId: accountID})
	if err != nil {
		return 0, 0, nil, fmt.Errorf("GetPositions(%s): %w", accountID, err)
	}
	var freeRUB, blockedRUB float64
	for _, m := range pos.GetMoney() {
		if strings.EqualFold(m.GetCurrency(), "rub") {
			freeRUB += tinvest.MoneyToFloat(m)
		}
	}
	for _, m := range pos.GetBlocked() {
		if strings.EqualFold(m.GetCurrency(), "rub") {
			blockedRUB += tinvest.MoneyToFloat(m)
		}
	}
	availRUB := math.Max(0, freeRUB-blockedRUB)

	wl, err := cl.Operations.GetWithdrawLimits(ctx, &investapi.WithdrawLimitsRequest{AccountId: accountID})
	var withdrawRUB float64
	if err == nil {
		var wMoney, wBlocked float64
		for _, m := range wl.GetMoney() {
			if strings.EqualFold(m.GetCurrency(), "rub") {
				wMoney += tinvest.MoneyToFloat(m)
			}
		}
		for _, m := range wl.GetBlocked() {
			if strings.EqualFold(m.GetCurrency(), "rub") {
				wBlocked += tinvest.MoneyToFloat(m)
			}
		}
		withdrawRUB = math.Max(0, wMoney-wBlocked)
	}

	ords, err := cl.Orders.GetOrders(ctx, &investapi.GetOrdersRequest{AccountId: accountID})
	if err != nil {
		return 0, 0, nil, fmt.Errorf("GetOrders(%s): %w", accountID, err)
	}
	fmt.Printf("  %-14s (%s): свободные RUB=%11.2f ₽ | к выводу T+0=%11.2f ₽ | активных заявок=%d\n",
		label, accountID, availRUB, withdrawRUB, len(ords.GetOrders()))
	return availRUB, withdrawRUB, ords.GetOrders(), nil
}

func buildSellPlan(ctx context.Context, cl *tinvest.Clients, opt options) ([]plannedOrder, float64, error) {
	mainPf, err := cl.Operations.GetPortfolio(ctx, &investapi.PortfolioRequest{
		AccountId: mainAccountID, Currency: investapi.PortfolioRequest_RUB.Enum(),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("GetPortfolio(%s): %w", mainAccountID, err)
	}
	mainPos, err := cl.Operations.GetPositions(ctx, &investapi.PositionsRequest{AccountId: mainAccountID})
	if err != nil {
		return nil, 0, fmt.Errorf("GetPositions(%s): %w", mainAccountID, err)
	}
	pfByUID := map[string]*investapi.PortfolioPosition{}
	for _, p := range mainPf.GetPositions() {
		pfByUID[p.GetInstrumentUid()] = p
	}
	balByUID := map[string]int64{}
	for _, s := range mainPos.GetSecurities() {
		balByUID[s.GetInstrumentUid()] = s.GetBalance()
	}

	var plan []plannedOrder
	var estMainNet float64
	feeRate := opt.commissionBps / 10000.0

	for _, sp := range mainSellSpecs {
		if sp.UID == uidSamolet && !opt.includeSamolet {
			continue
		}
		if _, isKept := mainKeepBondUIDs[sp.UID]; isKept {
			return nil, 0, fmt.Errorf("внутренняя ошибка безопасности: %s находится в списке удержания", sp.UID)
		}
		bal := balByUID[sp.UID]
		if bal <= 0 {
			continue
		}
		po, err := planSellFromBook(ctx, cl, mainAccountID, sp, bal, pfByUID[sp.UID], feeRate, opt)
		if err != nil {
			return nil, 0, err
		}
		plan = append(plan, po)
		if po.SkipReason == "" {
			estMainNet += po.EstNotional - po.EstFeeRUB
		}
	}

	if opt.sellAITMON {
		aiPf, err := cl.Operations.GetPortfolio(ctx, &investapi.PortfolioRequest{
			AccountId: aiAccountID, Currency: investapi.PortfolioRequest_RUB.Enum(),
		})
		if err != nil {
			return nil, 0, fmt.Errorf("GetPortfolio(%s): %w", aiAccountID, err)
		}
		aiPos, err := cl.Operations.GetPositions(ctx, &investapi.PositionsRequest{AccountId: aiAccountID})
		if err != nil {
			return nil, 0, fmt.Errorf("GetPositions(%s): %w", aiAccountID, err)
		}
		var tmonBal int64
		for _, s := range aiPos.GetSecurities() {
			if s.GetInstrumentUid() == uidTMON {
				tmonBal = s.GetBalance()
			}
		}
		var tmonPP *investapi.PortfolioPosition
		for _, p := range aiPf.GetPositions() {
			if p.GetInstrumentUid() == uidTMON {
				tmonPP = p
			}
		}
		if tmonBal > 0 {
			sp := targetSpec{UID: uidTMON, Ticker: "TMON@", Name: "Денежный рынок (ИИ Торговля)", Type: "etf", Category: "Перекладка в SBFR"}
			// TMON@ на Т-Инвестициях имеет комиссию 0%.
			po, err := planSellFromBook(ctx, cl, aiAccountID, sp, tmonBal, tmonPP, 0.0, opt)
			if err != nil {
				return nil, 0, err
			}
			plan = append(plan, po)
		}
	}

	sort.SliceStable(plan, func(i, j int) bool {
		if plan[i].AccountID != plan[j].AccountID {
			return plan[i].AccountID < plan[j].AccountID
		}
		return plan[i].EstNotional > plan[j].EstNotional
	})
	return plan, estMainNet, nil
}

func planSellFromBook(
	ctx context.Context,
	cl *tinvest.Clients,
	accountID string,
	sp targetSpec,
	balancePieces int64,
	pfPos *investapi.PortfolioPosition,
	feeRate float64,
	opt options,
) (plannedOrder, error) {
	meta, err := cl.Instruments.GetInstrumentBy(ctx, &investapi.InstrumentRequest{
		IdType: investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID,
		Id:     sp.UID,
	})
	if err != nil {
		return plannedOrder{}, fmt.Errorf("GetInstrumentBy(%s): %w", sp.Ticker, err)
	}
	inst := meta.GetInstrument()
	lotSize := int64(inst.GetLot())
	if lotSize <= 0 {
		lotSize = 1
	}
	lots := balancePieces / lotSize
	po := plannedOrder{
		AccountID: accountID,
		UID:       sp.UID,
		Ticker:    sp.Ticker,
		Name:      sp.Name,
		InstType:  sp.Type,
		Direction: investapi.OrderDirection_ORDER_DIRECTION_SELL,
		PriceType: investapi.PriceType_PRICE_TYPE_CURRENCY,
		Lots:      lots,
		LotSize:   lotSize,
	}
	if sp.Type == "bond" {
		// Для облигаций (включая юаневый Норникель RU000A10FC62!) стакан котируется в % номинала:
		// отправка сырого Quotation из стакана с PRICE_TYPE_POINT исключает ошибки пересчёта.
		po.PriceType = investapi.PriceType_PRICE_TYPE_POINT
	}
	if lots <= 0 {
		po.SkipReason = fmt.Sprintf("баланс %d шт < 1 лота (%d)", balancePieces, lotSize)
		return po, nil
	}
	if !inst.GetApiTradeAvailableFlag() || !inst.GetSellAvailableFlag() {
		po.SkipReason = "торги через API недоступны"
		return po, nil
	}

	uid := sp.UID
	ob, err := cl.MarketData.GetOrderBook(ctx, &investapi.GetOrderBookRequest{
		InstrumentId: &uid,
		Depth:        20,
	})
	if err != nil {
		return plannedOrder{}, fmt.Errorf("GetOrderBook(%s): %w", sp.Ticker, err)
	}
	limitQ, bestBid, bestAsk, spreadBps, slipBps, walkErr := walkBookForSell(ob.GetBids(), ob.GetAsks(), lots)
	po.BestBid = bestBid
	po.BestAsk = bestAsk
	po.SpreadBps = spreadBps
	po.SlippageBps = slipBps
	if walkErr != nil {
		po.SkipReason = walkErr.Error()
		return po, nil
	}
	po.LimitPriceQ = limitQ
	po.LimitPrice = tinvest.QuotationToFloat(limitQ)

	maxSpread := opt.maxSpreadShareBps
	maxSlip := opt.maxSlippageShareBp
	if sp.Type == "bond" {
		maxSpread = opt.maxSpreadBondBps
		maxSlip = opt.maxSlippageBondBp
	}
	if spreadBps > maxSpread {
		po.SkipReason = fmt.Sprintf("спред %.1f б.п. > лимита %.1f б.п.", spreadBps, maxSpread)
	} else if slipBps > maxSlip {
		po.SkipReason = fmt.Sprintf("проскальзывание по стакану %.1f б.п. > лимита %.1f б.п.", slipBps, maxSlip)
	}

	// Оцениваем рублёвую выручку: для акций/БПИФ — точно по limitPrice;
	// для облигаций (в т.ч. CNY-номинал) — масштабируем текущую рублёвую цену+НКД портфеля.
	if sp.Type == "bond" && pfPos != nil {
		curRUB := tinvest.MoneyToFloat(pfPos.GetCurrentPrice())
		nkdRUB := tinvest.MoneyToFloat(pfPos.GetCurrentNkd())
		lastPt := tinvest.QuotationToFloat(ob.GetLastPrice())
		scale := 1.0
		if lastPt > 0 && po.LimitPrice > 0 {
			scale = po.LimitPrice / lastPt
		}
		po.EstNotional = float64(lots*lotSize) * (curRUB*scale + nkdRUB)
	} else {
		po.EstNotional = float64(lots*lotSize) * po.LimitPrice
	}
	po.EstFeeRUB = po.EstNotional * feeRate
	return po, nil
}

func buildBuyETFPlan(ctx context.Context, cl *tinvest.Clients, accountID string, budgetRUB, lqdtShare float64, opt options) ([]plannedOrder, error) {
	if budgetRUB <= 0 {
		return nil, nil
	}
	type leg struct {
		uid    string
		ticker string
		name   string
		share  float64
	}
	legs := []leg{
		{uid: uidLQDT, ticker: "LQDT", name: "ВИМ — Ликвидность (РЕПО)", share: lqdtShare},
		{uid: uidSBFR, ticker: "SBFR", name: "Первая — Облигации с перем. купоном", share: 1.0 - lqdtShare},
	}
	feeRate := opt.commissionBps / 10000.0
	var out []plannedOrder
	for _, lg := range legs {
		if lg.share <= 1e-6 {
			continue
		}
		allocRUB := budgetRUB * lg.share
		if allocRUB < 100 {
			continue
		}
		meta, err := cl.Instruments.GetInstrumentBy(ctx, &investapi.InstrumentRequest{
			IdType: investapi.InstrumentIdType_INSTRUMENT_ID_TYPE_UID,
			Id:     lg.uid,
		})
		if err != nil {
			return nil, fmt.Errorf("GetInstrumentBy(%s): %w", lg.ticker, err)
		}
		lotSize := int64(meta.GetInstrument().GetLot())
		if lotSize <= 0 {
			lotSize = 1
		}
		lgUID := lg.uid
		ob, err := cl.MarketData.GetOrderBook(ctx, &investapi.GetOrderBookRequest{
			InstrumentId: &lgUID,
			Depth:        10,
		})
		if err != nil {
			return nil, fmt.Errorf("GetOrderBook(%s): %w", lg.ticker, err)
		}
		if len(ob.GetAsks()) == 0 || len(ob.GetBids()) == 0 {
			out = append(out, plannedOrder{
				AccountID: accountID, UID: lg.uid, Ticker: lg.ticker, Name: lg.name, InstType: "etf",
				Direction: investapi.OrderDirection_ORDER_DIRECTION_BUY, PriceType: investapi.PriceType_PRICE_TYPE_CURRENCY,
				SkipReason: "пустой стакан (биржа закрыта?)",
			})
			continue
		}
		bestAsk := tinvest.QuotationToFloat(ob.GetAsks()[0].GetPrice())
		estLots := int64(math.Floor(allocRUB / (bestAsk * float64(lotSize) * (1.0 + feeRate))))
		limitQ, bestBid, _, spreadBps, slipBps, walkErr := walkBookForBuy(ob.GetBids(), ob.GetAsks(), estLots)
		po := plannedOrder{
			AccountID:   accountID,
			UID:         lg.uid,
			Ticker:      lg.ticker,
			Name:        lg.name,
			InstType:    "etf",
			Direction:   investapi.OrderDirection_ORDER_DIRECTION_BUY,
			PriceType:   investapi.PriceType_PRICE_TYPE_CURRENCY,
			LotSize:     lotSize,
			BestBid:     bestBid,
			BestAsk:     bestAsk,
			SpreadBps:   spreadBps,
			SlippageBps: slipBps,
		}
		if walkErr != nil {
			po.SkipReason = walkErr.Error()
			out = append(out, po)
			continue
		}
		limitPx := tinvest.QuotationToFloat(limitQ)
		finalLots := int64(math.Floor(allocRUB / (limitPx * float64(lotSize) * (1.0 + feeRate))))
		po.Lots = finalLots
		po.LimitPriceQ = limitQ
		po.LimitPrice = limitPx
		po.EstNotional = float64(finalLots*lotSize) * limitPx
		po.EstFeeRUB = po.EstNotional * feeRate
		if finalLots <= 0 {
			po.SkipReason = "суммы недостаточно даже на 1 лот"
		} else if spreadBps > opt.maxSpreadShareBps {
			po.SkipReason = fmt.Sprintf("спред %.1f б.п. > лимита %.1f б.п.", spreadBps, opt.maxSpreadShareBps)
		}
		out = append(out, po)
	}
	return out, nil
}

// walkBookForSell подбирает лимитную цену из стакана Bids так, чтобы хватило объёма на lots.
func walkBookForSell(bids, asks []*investapi.Order, lots int64) (*investapi.Quotation, float64, float64, float64, float64, error) {
	if len(bids) == 0 || len(asks) == 0 {
		return nil, 0, 0, 0, 0, errors.New("пустой стакан (биржа закрыта или нет ликвидности)")
	}
	bestBid := tinvest.QuotationToFloat(bids[0].GetPrice())
	bestAsk := tinvest.QuotationToFloat(asks[0].GetPrice())
	if bestBid <= 0 || bestAsk <= 0 {
		return nil, bestBid, bestAsk, 0, 0, errors.New("нулевые котировки в стакане")
	}
	mid := 0.5 * (bestBid + bestAsk)
	spreadBps := (bestAsk - bestBid) / mid * 10000.0

	var cum int64
	chosen := bids[len(bids)-1].GetPrice()
	for _, b := range bids {
		cum += b.GetQuantity()
		chosen = b.GetPrice()
		if cum >= lots {
			break
		}
	}
	if cum < lots {
		return chosen, bestBid, bestAsk, spreadBps, 0, fmt.Errorf("в стакане Bids всего %d лотов (< %d)", cum, lots)
	}
	chosenPx := tinvest.QuotationToFloat(chosen)
	slipBps := (bestBid - chosenPx) / bestBid * 10000.0
	if slipBps < 0 {
		slipBps = 0
	}
	return chosen, bestBid, bestAsk, spreadBps, slipBps, nil
}

// walkBookForBuy подбирает лимитную цену из стакана Asks так, чтобы хватило объёма на lots.
func walkBookForBuy(bids, asks []*investapi.Order, lots int64) (*investapi.Quotation, float64, float64, float64, float64, error) {
	if len(bids) == 0 || len(asks) == 0 {
		return nil, 0, 0, 0, 0, errors.New("пустой стакан (биржа закрыта или нет ликвидности)")
	}
	bestBid := tinvest.QuotationToFloat(bids[0].GetPrice())
	bestAsk := tinvest.QuotationToFloat(asks[0].GetPrice())
	if bestBid <= 0 || bestAsk <= 0 {
		return nil, bestBid, bestAsk, 0, 0, errors.New("нулевые котировки в стакане")
	}
	mid := 0.5 * (bestBid + bestAsk)
	spreadBps := (bestAsk - bestBid) / mid * 10000.0

	var cum int64
	chosen := asks[len(asks)-1].GetPrice()
	for _, a := range asks {
		cum += a.GetQuantity()
		chosen = a.GetPrice()
		if cum >= lots {
			break
		}
	}
	if cum < lots {
		return chosen, bestBid, bestAsk, spreadBps, 0, fmt.Errorf("в стакане Asks всего %d лотов (< %d)", cum, lots)
	}
	chosenPx := tinvest.QuotationToFloat(chosen)
	slipBps := (chosenPx - bestAsk) / bestAsk * 10000.0
	if slipBps < 0 {
		slipBps = 0
	}
	return chosen, bestBid, bestAsk, spreadBps, slipBps, nil
}

func printPlanTable(title string, plan []plannedOrder) {
	fmt.Printf("\n=== %s ===\n", title)
	if len(plan) == 0 {
		fmt.Println("  (нет заявок)")
		return
	}
	fmt.Printf("  %-10s %-4s %-13s %8s %11s %7s %7s %12s %8s  %s\n",
		"Счёт", "Сторона", "Тикер", "Лоты", "Лимит", "Спред", "Глуб.", "Сумма ₽", "Комис.", "Статус")
	var totNotional, totFee float64
	var readyCnt, skipCnt int
	for _, p := range plan {
		side := "BUY"
		if p.Direction == investapi.OrderDirection_ORDER_DIRECTION_SELL {
			side = "SELL"
		}
		st := "OK"
		if p.SkipReason != "" {
			st = "SKIP: " + p.SkipReason
			skipCnt++
		} else {
			totNotional += p.EstNotional
			totFee += p.EstFeeRUB
			readyCnt++
		}
		fmt.Printf("  %-10s %-4s %-13s %8d %11.4f %5.1fbp %5.1fbp %12.2f %8.2f  %s\n",
			p.AccountID, side, p.Ticker, p.Lots, p.LimitPrice, p.SpreadBps, p.SlippageBps, p.EstNotional, p.EstFeeRUB, st)
	}
	fmt.Printf("  ИТОГО готово: %d заявок (пропущено: %d) | оборот ~%.2f ₽ | комиссия ~%.2f ₽\n",
		readyCnt, skipCnt, totNotional, totFee)
}

func executeOrders(ctx context.Context, cl *tinvest.Clients, opt options, plan []plannedOrder) error {
	if !opt.execute {
		fmt.Println("\n[DRY-RUN] Заявки НЕ отправлены. Для боевого запуска добавьте --execute --confirm=" + confirmMagic)
		return nil
	}
	for _, p := range plan {
		if p.SkipReason != "" {
			return fmt.Errorf("прерывание перед отправкой: позиция %s (%s) не прошла проверку: %s", p.Ticker, p.AccountID, p.SkipReason)
		}
	}
	var sent, failed int
	for i, p := range plan {
		key := uuid.NewString()
		req := &investapi.PostOrderRequest{
			AccountId:    p.AccountID,
			InstrumentId: p.UID,
			Quantity:     p.Lots,
			Price:        p.LimitPriceQ,
			Direction:    p.Direction,
			OrderType:    investapi.OrderType_ORDER_TYPE_LIMIT,
			OrderId:      key,
			PriceType:    p.PriceType,
		}
		if err := appendAudit(opt.auditFile, map[string]any{
			"ts": time.Now().UTC().Format(time.RFC3339), "event": "order_post",
			"account_id": p.AccountID, "uid": p.UID, "ticker": p.Ticker,
			"direction": p.Direction.String(), "lots": p.Lots,
			"limit_price": p.LimitPrice, "price_type": p.PriceType.String(),
			"idempotency_key": key,
		}); err != nil {
			return fmt.Errorf("аудит-лог недоступен, остановка до отправки %s: %w", p.Ticker, err)
		}
		resp, err := cl.Orders.PostOrder(ctx, req)
		if err != nil {
			failed++
			_ = appendAudit(opt.auditFile, map[string]any{
				"ts": time.Now().UTC().Format(time.RFC3339), "event": "order_error",
				"ticker": p.Ticker, "idempotency_key": key, "error": err.Error(),
			})
			fmt.Printf("  ❌ [%d/%d] %s (%s): ошибка %v\n", i+1, len(plan), p.Ticker, p.AccountID, err)
		} else {
			sent++
			_ = appendAudit(opt.auditFile, map[string]any{
				"ts": time.Now().UTC().Format(time.RFC3339), "event": "order_response",
				"ticker": p.Ticker, "order_id": resp.GetOrderId(),
				"status":        resp.GetExecutionReportStatus().String(),
				"lots_executed": resp.GetLotsExecuted(),
				"total_rub":     tinvest.MoneyToFloat(resp.GetTotalOrderAmount()),
			})
			fmt.Printf("  ✅ [%d/%d] %s (%s): order_id=%s status=%s exec=%d/%d total=%.2f ₽\n",
				i+1, len(plan), p.Ticker, p.AccountID, resp.GetOrderId(),
				resp.GetExecutionReportStatus().String(), resp.GetLotsExecuted(), resp.GetLotsRequested(),
				tinvest.MoneyToFloat(resp.GetTotalOrderAmount()))
		}
		if i+1 < len(plan) && opt.orderDelayMS > 0 {
			time.Sleep(time.Duration(opt.orderDelayMS) * time.Millisecond)
		}
	}
	if failed > 0 {
		return fmt.Errorf("отправлено %d, ошибок %d — проверьте статус заявок и %s", sent, failed, opt.auditFile)
	}
	fmt.Printf("\n✅ Фаза %s завершена: отправлено %d заявок (аудит: %s)\n", opt.phase, sent, opt.auditFile)
	return nil
}

type currencyTransferReq struct {
	FromAccountID string            `json:"fromAccountId"`
	ToAccountID   string            `json:"toAccountId"`
	Amount        currencyMoneyBody `json:"amount"`
	TransactionID string            `json:"transactionId"`
}

type currencyMoneyBody struct {
	Currency string `json:"currency"`
	Units    string `json:"units"`
	Nano     int32  `json:"nano"`
}

func buildCurrencyTransferPayload(fromID, toID string, amountRUB float64, txID string) ([]byte, error) {
	if fromID == "" || toID == "" || fromID == toID {
		return nil, errors.New("некорректные счета перевода")
	}
	if amountRUB <= 0 {
		return nil, errors.New("сумма перевода должна быть > 0")
	}
	q := tinvest.FloatToQuotation(amountRUB)
	req := currencyTransferReq{
		FromAccountID: fromID,
		ToAccountID:   toID,
		Amount: currencyMoneyBody{
			Currency: "rub",
			Units:    strconv.FormatInt(q.GetUnits(), 10),
			Nano:     q.GetNano(),
		},
		TransactionID: txID,
	}
	return json.Marshal(req)
}

func callCurrencyTransfer(ctx context.Context, restOrigin, token, fromID, toID string, amountRUB float64, txID string) error {
	body, err := buildCurrencyTransferPayload(fromID, toID, amountRUB, txID)
	if err != nil {
		return err
	}
	tlsCfg, err := tinvest.TLSConfig()
	if err != nil {
		return err
	}
	httpClient := &http.Client{
		Timeout:   25 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}
	endpoint := strings.TrimRight(restOrigin, "/") + "/rest/tinkoff.public.invest.api.contract.v1.UsersService/CurrencyTransfer"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-app-name", defaultAppName)

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("HTTP CurrencyTransfer: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("CurrencyTransfer HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func appendAudit(path string, rec map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		return err
	}
	return f.Sync()
}

func mskLocation() *time.Location {
	loc, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		return time.FixedZone("MSK", 3*3600)
	}
	return loc
}
