package risk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Audit — JSONL-лог: одна строка на событие, полные тела запросов/ответов.
type Audit struct {
	mu sync.Mutex
	f  *os.File
}

func OpenAudit(path string) (*Audit, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &Audit{f: f}, nil
}

func (a *Audit) Log(event string, data any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	line, err := json.Marshal(map[string]any{
		"ts":    time.Now().UTC().Format(time.RFC3339Nano),
		"event": event,
		"data":  data,
	})
	if err != nil {
		return
	}
	a.f.Write(append(line, '\n'))
}

func (a *Audit) Close() error { return a.f.Close() }
