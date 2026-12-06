package risk

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
