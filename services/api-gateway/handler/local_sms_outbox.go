package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// localSMSOutbox stands in for the SMS provider on a developer machine. Each
// code is appended to a file as one JSON line instead of being texted, so a
// local journey (and the Driver E2E tests) can complete phone verification.
// It is switched on only by LOCAL_SMS_OUTBOX_FILE and NewLocalSMSOutbox
// refuses it anywhere but local development.
type localSMSOutbox struct {
	mu   sync.Mutex
	path string
}

// NewLocalSMSOutbox returns the stand-in sender, or an error when it must not
// run: any ENV other than development/local/test, or on Cloud Run (K_SERVICE).
func NewLocalSMSOutbox(path, environment string) (SMSSender, error) {
	switch environment {
	case "development", "local", "test":
	default:
		return nil, fmt.Errorf("LOCAL_SMS_OUTBOX_FILE is for local development only, not ENV=%q", environment)
	}
	if os.Getenv("K_SERVICE") != "" {
		return nil, fmt.Errorf("LOCAL_SMS_OUTBOX_FILE is not allowed on Cloud Run")
	}
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("LOCAL_SMS_OUTBOX_FILE is empty")
	}
	return &localSMSOutbox{path: path}, nil
}

// SendOTP accepts the same numbers as the real provider (Nigerian +234).
func (s *localSMSOutbox) SendOTP(_ context.Context, phone, code string) error {
	normalized, ok := normalizePhone(phone)
	if !ok || !strings.HasPrefix(normalized, "+234") || len(normalized) != 14 {
		return fmt.Errorf("Nigerian +234 phone number required")
	}
	line, err := json.Marshal(map[string]string{
		"phone": normalized, "code": code, "sentAt": time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}
