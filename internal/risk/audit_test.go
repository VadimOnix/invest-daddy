package risk

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	investapi "github.com/russianinvestments/invest-api-go-sdk/proto"
)

func TestAuditWritesJSONLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Log("some_event", map[string]any{"x": 1}); err != nil {
		t.Fatalf("Log: %v", err)
	}
	a.Close()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"event":"some_event"`) || !strings.Contains(string(data), `"ts"`) {
		t.Errorf("audit content: %s", data)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data[:len(data)-1], &parsed); err != nil { // drop trailing \n
		t.Errorf("line is not valid JSON: %v", err)
	}
}

// data содержит math.Inf, который encoding/json принципиально не умеет
// сериализовать ("json: unsupported value: +Inf") — Log обязан не потерять
// событие молча, а записать фолбэк-строку и сообщить об этом вызывающей
// стороне через возвращённую ошибку.
func TestAuditMarshalFailureWritesFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	logErr := a.Log("weird_event", map[string]any{"bad": math.Inf(1)})
	if logErr == nil {
		t.Fatal("want error surfaced when data cannot be marshaled")
	}

	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("want exactly one fallback line, got %d: %s", len(lines), data)
	}
	if !strings.Contains(lines[0], `"event":"weird_event"`) || !strings.Contains(lines[0], `"marshal_error"`) {
		t.Errorf("fallback line missing expected fields: %s", lines[0])
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &parsed); err != nil {
		t.Errorf("fallback line is not valid JSON: %v", err)
	}
	if _, ok := parsed["data_fmt"]; !ok {
		t.Errorf("fallback line missing data_fmt: %s", lines[0])
	}
}

func TestAuditLogFailsAfterClose(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Log("after_close", map[string]any{"x": 1}); err == nil {
		t.Fatal("want error writing to a closed audit log")
	}
}

func TestAuditCloseNilSafe(t *testing.T) {
	var a *Audit
	if err := a.Close(); err != nil {
		t.Errorf("nil Audit.Close must be a no-op, got %v", err)
	}
}

func TestAuditReopenWritesToNewFileAfterRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if err := a.Log("before_rotate", map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	rotated := path + ".1"
	if err := os.Rename(path, rotated); err != nil {
		t.Fatal(err)
	}
	if err := a.Reopen(); err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	if err := a.Log("after_rotate", map[string]any{"n": 2}); err != nil {
		t.Fatal(err)
	}

	oldBytes, _ := os.ReadFile(rotated)
	newBytes, _ := os.ReadFile(path)
	if !strings.Contains(string(oldBytes), "before_rotate") || strings.Contains(string(oldBytes), "after_rotate") {
		t.Errorf("unexpected rotated file content: %s", oldBytes)
	}
	if !strings.Contains(string(newBytes), "after_rotate") {
		t.Errorf("expected new file to receive post-reopen events, got: %s", newBytes)
	}
}

func TestAuditClosedRejectsReopenAndNilLogIsSafe(t *testing.T) {
	var nilAudit *Audit
	if err := nilAudit.Log("evt", map[string]any{"a": 1}); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("nil Audit.Log must return ErrAuditUnavailable, got %v", err)
	}

	dir := t.TempDir()
	a, err := OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Reopen(); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("Reopen after Close must fail with ErrAuditUnavailable, got %v", err)
	}
	if err := a.Log("after_reopen_attempt", map[string]any{"a": 1}); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("Log after failed Reopen on closed Audit must still fail, got %v", err)
	}
}

func TestAuditProtoMessageUsesSymbolicEnumNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	req := &investapi.PostOrderRequest{
		AccountId: "acc-1",
		Direction: investapi.OrderDirection_ORDER_DIRECTION_BUY,
		PriceType: investapi.PriceType_PRICE_TYPE_CURRENCY,
	}
	if err := a.Log("order_post", req); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "ORDER_DIRECTION_BUY") || !strings.Contains(string(raw), "PRICE_TYPE_CURRENCY") {
		t.Errorf("expected symbolic protobuf enum names in audit JSONL, got: %s", raw)
	}
}
