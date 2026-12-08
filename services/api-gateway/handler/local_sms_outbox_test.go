package handler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalSMSOutboxOnlyRunsInDevelopment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sms.jsonl")
	for _, environment := range []string{"production", "staging", ""} {
		if _, err := NewLocalSMSOutbox(path, environment); err == nil {
			t.Fatalf("ENV=%q must refuse the local outbox", environment)
		}
	}
	t.Setenv("K_SERVICE", "api-gateway")
	if _, err := NewLocalSMSOutbox(path, "development"); err == nil {
		t.Fatal("Cloud Run must refuse the local outbox")
	}
}

func TestLocalSMSOutboxWritesOneLinePerCode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sms.jsonl")
	sender, err := NewLocalSMSOutbox(path, "development")
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.SendOTP(context.Background(), "08012345678", "123456"); err != nil {
		t.Fatal(err)
	}
	if err := sender.SendOTP(context.Background(), "+15551234567", "654321"); err == nil {
		t.Fatal("non-Nigerian numbers are rejected, as by the real provider")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one line, got %q", raw)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatal(err)
	}
	if got["phone"] != "+2348012345678" || got["code"] != "123456" {
		t.Fatalf("unexpected entry %v", got)
	}
}
