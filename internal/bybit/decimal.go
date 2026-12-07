package bybit

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// StepDecimals возвращает число знаков после запятой для строкового шага
// (например "0.01" -> 2, "0.0010" -> 3, "1" -> 0).
func StepDecimals(stepStr string) int {
	s := strings.TrimSpace(stepStr)
	if s == "" {
		return 8
	}
	// Поддержка научной нотации вроде "1e-6"
	if strings.ContainsAny(s, "eE") {
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			s = strconv.FormatFloat(f, 'f', -1, 64)
		}
	}
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return 0
	}
	frac := strings.TrimRight(s[dot+1:], "0")
	return len(frac)
}

// RoundToStep округляет val к ближайшему кратному step.
func RoundToStep(val, step float64) float64 {
	if step <= 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return val
	}
	units := math.Round(val / step)
	return units * step
}

// FloorToStep округляет val вниз к ближайшему кратному step с защитой от
// погрешности IEEE-754 (например 0.3 / 0.1 = 2.9999999999999996 -> 3).
func FloorToStep(val, step float64) float64 {
	if step <= 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return val
	}
	const eps = 1e-9
	units := math.Floor(val/step + eps)
	if units < 0 {
		units = 0
	}
	return units * step
}

// CeilToStep округляет val вверх к ближайшему кратному step с защитой от float-дрейфа.
func CeilToStep(val, step float64) float64 {
	if step <= 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return val
	}
	const eps = 1e-9
	units := math.Ceil(val/step - eps)
	if units < 0 {
		units = 0
	}
	return units * step
}

// IsMultipleOfStep проверяет кратность val шагу step с допуском на IEEE-754.
func IsMultipleOfStep(val, step float64) bool {
	if step <= 0 {
		return true
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return false
	}
	ratio := val / step
	diff := math.Abs(ratio - math.Round(ratio))
	return diff <= 1e-5
}

// FormatWithStep форматирует число в строку с точностью шага stepStr (без лишних нулей/научной нотации).
func FormatWithStep(val float64, stepStr string) string {
	dec := StepDecimals(stepStr)
	s := strconv.FormatFloat(val, 'f', dec, 64)
	if dec == 0 {
		if s == "-0" {
			return "0"
		}
		return s
	}
	if s == "-0."+strings.Repeat("0", dec) {
		return "0." + strings.Repeat("0", dec)
	}
	return s
}

// QuantizePrice округляет цену по тику инструмента и возвращает и float64, и точную строку для Bybit API.
func QuantizePrice(price float64, inst Instrument) (float64, string, error) {
	if !(price > 0) || math.IsInf(price, 0) {
		return 0, "", fmt.Errorf("invalid price %v", price)
	}
	if inst.TickSize <= 0 {
		return price, strconv.FormatFloat(price, 'f', -1, 64), nil
	}
	q := RoundToStep(price, inst.TickSize)
	if q <= 0 {
		q = inst.TickSize
	}
	stepStr := inst.TickSizeStr
	if stepStr == "" {
		stepStr = strconv.FormatFloat(inst.TickSize, 'f', -1, 64)
	}
	formatted := FormatWithStep(q, stepStr)
	parsed, _ := strconv.ParseFloat(formatted, 64)
	return parsed, formatted, nil
}

// QuantizeQty округляет количество вниз по qtyStep инструмента.
func QuantizeQty(qty float64, inst Instrument) (float64, string, error) {
	if !(qty > 0) || math.IsInf(qty, 0) {
		return 0, "", fmt.Errorf("invalid qty %v", qty)
	}
	if inst.QtyStep <= 0 {
		return qty, strconv.FormatFloat(qty, 'f', -1, 64), nil
	}
	q := FloorToStep(qty, inst.QtyStep)
	stepStr := inst.QtyStepStr
	if stepStr == "" {
		stepStr = strconv.FormatFloat(inst.QtyStep, 'f', -1, 64)
	}
	formatted := FormatWithStep(q, stepStr)
	parsed, _ := strconv.ParseFloat(formatted, 64)
	return parsed, formatted, nil
}
