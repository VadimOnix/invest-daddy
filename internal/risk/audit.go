package risk

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// ErrAuditUnavailable — истинный сбой аудит-лога: ни основную запись, ни
// текстовый фолбэк записать не удалось (файл закрыт/недоступен/диск
// переполнен). Отличать от "данные не сериализовались, но фолбэк-строка
// на диске есть" — второе Log тоже возвращает ошибкой (см. Log), но НЕ
// оборачивает в ErrAuditUnavailable, потому что аудит-след по факту
// существует, просто в урезанном формате.
var ErrAuditUnavailable = errors.New("risk: audit log unavailable")

// Audit — JSONL-лог: одна строка на событие, полные тела запросов/ответов.
type Audit struct {
	mu     sync.Mutex
	path   string
	f      *os.File
	closed bool
}

func OpenAudit(path string) (*Audit, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &Audit{path: path, f: f}, nil
}

// Reopen атомарно переоткрывает файл аудита по тому же пути (для ротации
// внешним logrotate по сигналу SIGHUP без потери строк в старый inode).
// Вызов после Close() запрещён и возвращает ErrAuditUnavailable.
func (a *Audit) Reopen() error {
	if a == nil {
		return fmt.Errorf("%w: audit is nil", ErrAuditUnavailable)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return fmt.Errorf("%w: audit log is closed", ErrAuditUnavailable)
	}
	if err := os.MkdirAll(filepath.Dir(a.path), 0o755); err != nil {
		return fmt.Errorf("%w: mkdir: %v", ErrAuditUnavailable, err)
	}
	nf, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("%w: open: %v", ErrAuditUnavailable, err)
	}
	old := a.f
	a.f = nf
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// Log пишет одну JSON-строку {ts, event, data}. Если data не сериализуется
// (например, math.Inf/NaN во float-полях — типично для аудита ИМЕННО
// отклонённой из-за таких значений заявки), пишется фолбэк-строка
// {ts, event, marshal_error, data_fmt} — data_fmt получает %+v данных как
// обычная JSON-строка, экранирование берёт на себя json.Marshal, так что
// фолбэк гарантированно валиден.
//
// Log возвращает ошибку в обоих деградированных случаях, но они РАЗНЫЕ по
// смыслу и НЕ равнозначны для вызывающей стороны:
//   - фолбэк успешно записан на диск (data не сериализовалась, запись
//     деградировала, но аудит-след есть) — возвращается обычная ошибка;
//   - записать не удалось вообще ничего (диск, права, закрытый файл) —
//     возвращается ошибка, оборачивающая ErrAuditUnavailable.
//
// Это разделение принципиально для CheckOrder: он обязан отказывать в
// торговле только при истинной недоступности аудита (errors.Is(...,
// ErrAuditUnavailable)), а не всякий раз, когда сами отклоняемые данные
// (например, NaN в цене невалидной заявки) не влезли в JSON как есть —
// иначе причина отказа заявки подменялась бы нерелевантной "аудит
// недоступен" вместо настоящей (ErrInvalidOrder и т.п.).
func (a *Audit) Log(event string, data any) error {
	if a == nil {
		return fmt.Errorf("%w: audit is nil", ErrAuditUnavailable)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.f == nil {
		return fmt.Errorf("%w: audit log is closed", ErrAuditUnavailable)
	}

	payload := data
	if pm, ok := data.(proto.Message); ok && pm != nil {
		if pbJSON, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(pm); err == nil {
			payload = json.RawMessage(pbJSON)
		}
	}

	ts := time.Now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(map[string]any{
		"ts":    ts,
		"event": event,
		"data":  payload,
	})
	var marshalErr error
	if err != nil {
		marshalErr = err
		line, err = json.Marshal(map[string]any{
			"ts":            ts,
			"event":         event,
			"marshal_error": marshalErr.Error(),
			"data_fmt":      fmt.Sprintf("%+v", data),
		})
		if err != nil {
			// Даже фолбэк не сериализуется — крайне маловероятно (там только
			// строки), но это уже настоящая недоступность аудита.
			return fmt.Errorf("%w: fallback marshal failed: %v", ErrAuditUnavailable, err)
		}
	}
	if _, err := a.f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("%w: write: %v", ErrAuditUnavailable, err)
	}
	if err := a.f.Sync(); err != nil {
		return fmt.Errorf("%w: sync: %v", ErrAuditUnavailable, err)
	}
	if marshalErr != nil {
		return fmt.Errorf("risk: audit data not serializable, wrote fallback: %w", marshalErr)
	}
	return nil
}

// Close nil-safe: закрытие уже отсутствующего/неоткрытого журнала — не
// паника, а no-op (удобно для defer/Cleanup на путях, где Audit мог не
// успеть создаться).
func (a *Audit) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	if a.f == nil {
		return nil
	}
	err := a.f.Close()
	a.f = nil
	return err
}
