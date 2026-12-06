package instruments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestEnsureEmptyFileThenFetchErrorReturnsError покрывает баг: пустой (но
// валидный) файл на диске не должен считаться "загруженным" кэшем. Если
// после него fetch падает, Ensure обязан вернуть ошибку, а не молча отдать
// nil на пустых данных.
func TestEnsureEmptyFileThenFetchErrorReturnsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instruments.json")
	data, err := json.Marshal(fileFormat{FetchedAt: time.Now(), Instruments: []Instrument{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	wantErr := errors.New("api down")
	calls := 0
	c := New(path, 24*time.Hour, func(context.Context) ([]Instrument, error) { calls++; return nil, wantErr })

	if err := c.Ensure(context.Background()); err == nil {
		t.Error("want error: empty file on disk must not count as loaded, so a failing fetch must surface")
	}
	if calls != 1 {
		t.Errorf("fetch calls: %d, want 1", calls)
	}
}

// TestEnsureSaveFailureServesFromMemory покрывает баг: ошибка записи файла
// (диск/права) не должна валить Ensure, если fetch и индексация в памяти
// прошли успешно. Персистентность на диске — best-effort.
func TestEnsureSaveFailureServesFromMemory(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "f")
	if err := os.WriteFile(blocker, []byte("regular file, not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	// path лежит "внутри" обычного файла — MkdirAll(filepath.Dir(path)) обязан упасть.
	path := filepath.Join(blocker, "x.json")

	c := New(path, 24*time.Hour, func(context.Context) ([]Instrument, error) { return fixed(), nil })

	if err := c.Ensure(context.Background()); err != nil {
		t.Fatalf("save failure must not fail Ensure: %v", err)
	}
	if inst, ok := c.Resolve("SBER"); !ok || inst.UID != "uid-sber" {
		t.Errorf("resolve must work from memory despite save failure: %+v ok=%v", inst, ok)
	}
}

// TestEnsureStaleServedOnFetchError — headline case: однажды загруженный
// кэш переживает последующую сетевую ошибку. Ensure возвращает nil, Resolve
// продолжает отдавать старые данные.
func TestEnsureStaleServedOnFetchError(t *testing.T) {
	calls := 0
	wantErr := errors.New("api down")
	c := New(filepath.Join(t.TempDir(), "instruments.json"), time.Nanosecond,
		func(context.Context) ([]Instrument, error) {
			calls++
			if calls == 1 {
				return fixed(), nil
			}
			return nil, wantErr
		})

	if err := c.Ensure(context.Background()); err != nil {
		t.Fatalf("first Ensure (successful fetch): %v", err)
	}
	time.Sleep(time.Millisecond) // истечь TTL (1ns), чтобы второй Ensure полез обновляться

	if err := c.Ensure(context.Background()); err != nil {
		t.Errorf("stale cache on fetch error must return nil, got %v", err)
	}
	if inst, ok := c.Resolve("SBER"); !ok || inst.Ticker != "SBER" {
		t.Errorf("Resolve after failed refetch must still serve stale data: %+v ok=%v", inst, ok)
	}
	if calls != 2 {
		t.Errorf("fetch calls: %d, want 2 (one success, one failed refetch attempt)", calls)
	}
}

// TestEnsureCorruptFileTriggersRefetch — синтаксически битый файл не должен
// зависать как "загруженный": Ensure обязан проигнорировать его и уйти в fetch.
func TestEnsureCorruptFileTriggersRefetch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instruments.json")
	if err := os.WriteFile(path, []byte("{not valid json"), 0o644); err != nil {
		t.Fatal(err)
	}
	calls := 0
	c := New(path, 24*time.Hour, func(context.Context) ([]Instrument, error) { calls++; return fixed(), nil })

	if err := c.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("fetch calls: %d, want 1 (corrupt file must be ignored, triggering fetch)", calls)
	}
	if _, ok := c.Resolve("SBER"); !ok {
		t.Error("resolve after refetch from corrupt file failed")
	}
}

// TestEnsureFailureCooldownSkipsRefetch — после неудачного fetch повторный
// Ensure в пределах cooldown-окна не должен снова бить по сети.
func TestEnsureFailureCooldownSkipsRefetch(t *testing.T) {
	calls := 0
	wantErr := errors.New("api down")
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(context.Context) ([]Instrument, error) { calls++; return nil, wantErr })

	if err := c.Ensure(context.Background()); err == nil {
		t.Fatal("want error on first failing fetch, got nil")
	}
	if err := c.Ensure(context.Background()); err == nil {
		t.Error("want error within cooldown window, got nil")
	}
	if calls != 1 {
		t.Errorf("fetch calls: %d, want 1 (second Ensure must hit cooldown, not refetch)", calls)
	}
}

// TestEnsureConcurrentSingleFetch — 10 конкурентных Ensure+Resolve на холодном
// кэше со медленным fetch (50ms) должны схлопнуться в ровно один сетевой
// вызов, без гонок по данным (-race).
func TestEnsureConcurrentSingleFetch(t *testing.T) {
	var calls int32
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(context.Context) ([]Instrument, error) {
			atomic.AddInt32(&calls, 1)
			time.Sleep(50 * time.Millisecond)
			return fixed(), nil
		})

	const n = 10
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := c.Ensure(context.Background()); err != nil {
				errs[i] = fmt.Errorf("Ensure: %w", err)
				return
			}
			if _, ok := c.Resolve("SBER"); !ok {
				errs[i] = errors.New("resolve failed after Ensure")
			}
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("fetch calls: %d, want 1", got)
	}
}

// TestEnsureFetchPanicRecovers покрывает баг: паника внутри FetchFunc не
// должна разворачивать горутину Ensure мимо relock'а. Без safeFetch
// fetchInFlight остался бы true навсегда — конкурентные/последующие Ensure
// либо зависли бы в cond.Wait() (холодный кэш), либо молча никогда не
// обновлялись бы (тёплый). Каждый вызов Ensure идёт под 2-секундным
// таймаутом через буферизованный канал, чтобы тест падал быстро и чисто, а
// не зависал, если фикс сломан — горутина не может утечь, т.к. её отправка
// в errCh (cap=1) никогда не блокируется, независимо от того, дождался ли
// её читатель.
func TestEnsureFetchPanicRecovers(t *testing.T) {
	calls := 0
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(context.Context) ([]Instrument, error) {
			calls++
			if calls == 1 {
				panic("boom")
			}
			return fixed(), nil
		})
	c.failureCooldown = time.Millisecond // не ждать реальные 30s cooldown

	ensureWithTimeout := func() (err error, done bool) {
		errCh := make(chan error, 1)
		go func() { errCh <- c.Ensure(context.Background()) }()
		select {
		case err := <-errCh:
			return err, true
		case <-time.After(2 * time.Second):
			return nil, false
		}
	}

	err, done := ensureWithTimeout()
	if !done {
		t.Fatal("first Ensure hung after fetch panic (fetchInFlight never cleared / cond never broadcast)")
	}
	if err == nil || !strings.Contains(err.Error(), "panic") {
		t.Errorf("want error containing %q, got %v", "panic", err)
	}

	time.Sleep(2 * time.Millisecond) // переждать cooldown

	err, done = ensureWithTimeout()
	if !done {
		t.Fatal("second Ensure hung: fetchInFlight was not cleared after the panic")
	}
	if err != nil {
		t.Fatalf("second Ensure (post-cooldown refetch): %v", err)
	}
	if calls != 2 {
		t.Errorf("fetch calls: %d, want 2 (fetchInFlight must be cleared after panic, allowing refetch)", calls)
	}
	if _, ok := c.Resolve("SBER"); !ok {
		t.Error("resolve after recovered panic + successful refetch failed")
	}
}

func TestEnsureColdWaitHonorsContextWithoutPoisoningSharedFetch(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(ctx context.Context) ([]Instrument, error) {
			select {
			case <-time.After(80 * time.Millisecond):
				return fixed(), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})

	shortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()

	var wg sync.WaitGroup
	var caller2Err error
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		caller2Err = c.Ensure(context.Background())
	}()

	start := time.Now()
	err1 := c.Ensure(shortCtx)
	elapsed := time.Since(start)
	if !errors.Is(err1, context.DeadlineExceeded) {
		t.Fatalf("caller 1 with short deadline: want DeadlineExceeded, got %v", err1)
	}
	if elapsed > 60*time.Millisecond {
		t.Errorf("caller 1 waited %v despite 15ms context deadline", elapsed)
	}

	wg.Wait()
	if caller2Err != nil {
		t.Fatalf("caller 2 must succeed (short caller 1 must not poison shared fetch): %v", caller2Err)
	}
	if _, ok := c.Resolve("SBER"); !ok {
		t.Error("expected cache populated after shared fetch completed")
	}
}

func TestEnsureEmptySliceFromFetchFailsClosedAndTriggersCooldown(t *testing.T) {
	calls := 0
	c := New(filepath.Join(t.TempDir(), "instruments.json"), 24*time.Hour,
		func(context.Context) ([]Instrument, error) {
			calls++
			return []Instrument{}, nil
		})
	if err := c.Ensure(context.Background()); err == nil {
		t.Fatal("cold Ensure with empty fetch result must return error, got nil")
	}
	if err := c.Ensure(context.Background()); err == nil {
		t.Fatal("second Ensure within cooldown must still fail")
	}
	if calls != 1 {
		t.Errorf("empty fetch must trigger failureCooldown (want 1 call, got %d)", calls)
	}
}

func TestEnsureWarmCacheShortCtxServesStale(t *testing.T) {
	calls := int32(0)
	c := New(filepath.Join(t.TempDir(), "instruments.json"), time.Nanosecond,
		func(ctx context.Context) ([]Instrument, error) {
			if atomic.AddInt32(&calls, 1) == 1 {
				return fixed(), nil
			}
			time.Sleep(80 * time.Millisecond)
			return fixed(), nil
		})
	if err := c.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond) // истечь TTL

	shortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := c.Ensure(shortCtx); err != nil {
		t.Fatalf("warm cache with expired TTL must serve stale on short ctx instead of failing: %v", err)
	}
}
