package instruments

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func fixed() []Instrument {
	return []Instrument{
		{UID: "uid-sber", Ticker: "SBER", ClassCode: "TQBR", Name: "Сбербанк", Lot: 10, Currency: "rub", Type: "share", MinPriceIncrement: 0.01},
		{UID: "uid-su26", Ticker: "SU26238", ClassCode: "TQOB", Name: "ОФЗ 26238", Lot: 1, Currency: "rub", Type: "bond", MinPriceIncrement: 0.01},
		{UID: "uid-dup1", Ticker: "DUP", ClassCode: "TQBR", Name: "Dup A", Lot: 1, Currency: "rub", Type: "share"},
		{UID: "uid-dup2", Ticker: "DUP", ClassCode: "SPBX", Name: "Dup B", Lot: 1, Currency: "usd", Type: "share"},
	}
}

func TestEnsureFetchOnceUntilTTL(t *testing.T) {
	calls := 0
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(context.Context) ([]Instrument, error) { calls++; return fixed(), nil })
	for i := 0; i < 3; i++ {
		if err := c.Ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Errorf("fetch calls: %d, want 1", calls)
	}
}

func TestTTLExpiryRefetches(t *testing.T) {
	calls := 0
	c := New(filepath.Join(t.TempDir(), "instruments.json"), time.Nanosecond,
		func(context.Context) ([]Instrument, error) { calls++; return fixed(), nil })
	c.Ensure(context.Background())
	time.Sleep(time.Millisecond)
	c.Ensure(context.Background())
	if calls != 2 {
		t.Errorf("fetch calls: %d, want 2", calls)
	}
}

func TestResolve(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(context.Context) ([]Instrument, error) { return fixed(), nil })
	c.Ensure(context.Background())

	if inst, ok := c.Resolve("uid-sber"); !ok || inst.Ticker != "SBER" || inst.Lot != 10 {
		t.Errorf("by uid: %+v ok=%v", inst, ok)
	}
	if inst, ok := c.Resolve("SBER"); !ok || inst.UID != "uid-sber" {
		t.Errorf("by ticker: %+v ok=%v", inst, ok)
	}
	if _, ok := c.Resolve("DUP"); ok {
		t.Error("ambiguous ticker must not resolve")
	}
	if _, ok := c.Resolve("nope"); ok {
		t.Error("unknown must not resolve")
	}
	if inst, ok := c.Resolve("sber"); !ok || inst.UID != "uid-sber" {
		t.Errorf("case-insensitive ticker resolve failed: %+v ok=%v", inst, ok)
	}
}

func TestFileSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instruments.json")
	calls := 0
	fetch := func(context.Context) ([]Instrument, error) { calls++; return fixed(), nil }
	New(path, 24*time.Hour, fetch).Ensure(context.Background())

	c2 := New(path, 24*time.Hour, fetch)
	if err := c2.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("fetch calls after restart: %d, want 1 (file reused)", calls)
	}
	if _, ok := c2.Resolve("SBER"); !ok {
		t.Error("resolve after file load failed")
	}
}
