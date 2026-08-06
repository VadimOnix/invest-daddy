// Package tinvest содержит клиент и вспомогательные функции для работы с
// T-Invest API.
//
// money.go — единственное место конвертации {units,nano} ⇄ float64. Все
// денежные величины (MoneyValue, Quotation) в проекте должны проходить
// через эти функции, а не конвертироваться вручную.
package tinvest

import (
	"math"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

// MoneyToFloat конвертирует MoneyValue в float64. nil трактуется как 0.
func MoneyToFloat(m *investapi.MoneyValue) float64 {
	if m == nil {
		return 0
	}
	return float64(m.GetUnits()) + float64(m.GetNano())/1e9
}

// QuotationToFloat конвертирует Quotation в float64. nil трактуется как 0.
func QuotationToFloat(q *investapi.Quotation) float64 {
	if q == nil {
		return 0
	}
	return float64(q.GetUnits()) + float64(q.GetNano())/1e9
}

// FloatToQuotation конвертирует float64 в Quotation, округляя дробную часть
// до наносов (1e-9) и перенося переполнение ±1e9 наносов в units.
func FloatToQuotation(v float64) *investapi.Quotation {
	units := math.Trunc(v)
	nano := math.Round((v - units) * 1e9)
	switch {
	case nano >= 1e9:
		units++
		nano -= 1e9
	case nano <= -1e9:
		units--
		nano += 1e9
	}
	return &investapi.Quotation{Units: int64(units), Nano: int32(nano)}
}
