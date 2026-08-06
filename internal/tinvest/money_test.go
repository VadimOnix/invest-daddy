package tinvest

import (
	"testing"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

func TestMoneyToFloat(t *testing.T) {
	cases := []struct {
		name string
		in   *investapi.MoneyValue
		want float64
	}{
		{"nil", nil, 0},
		{"plain", &investapi.MoneyValue{Currency: "rub", Units: 123, Nano: 450_000_000}, 123.45},
		{"negative", &investapi.MoneyValue{Units: -1, Nano: -500_000_000}, -1.5},
		{"nano only", &investapi.MoneyValue{Units: 0, Nano: 1}, 1e-9},
	}
	for _, c := range cases {
		if got := MoneyToFloat(c.in); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestQuotationRoundtrip(t *testing.T) {
	for _, v := range []float64{0, 123.45, -1.5, 250.7, 0.000000001} {
		q := FloatToQuotation(v)
		if got := QuotationToFloat(q); got != v {
			t.Errorf("roundtrip %v: got %v (units=%d nano=%d)", v, got, q.Units, q.Nano)
		}
	}
}

func TestFloatToQuotationCarry(t *testing.T) {
	q := FloatToQuotation(1.9999999999) // nano округлится к 1e9 → перенос
	if q.Units != 2 || q.Nano != 0 {
		t.Errorf("carry failed: units=%d nano=%d", q.Units, q.Nano)
	}
}
