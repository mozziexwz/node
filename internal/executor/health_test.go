package executor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckExecutorHealth(t *testing.T) {
	dir := t.TempDir()
	inv := "0123456789abcdef0123456789abcdef"
	origin := "https://panel.example.test"
	path := filepath.Join(dir, executorHealthFile)

	if err := CheckExecutorHealth(dir, inv, origin); err == nil {
		t.Fatal("expected error when health file is missing")
	}
	if err := CheckExecutorHealth(dir, "short", origin); err == nil {
		t.Fatal("expected error for invalid invocation id")
	}

	now := time.Now().UnixMilli()
	if err := writeExecutorHealth(path, ExecutorHealth{
		InvocationID: inv,
		ServerURL:    origin,
		Version:      "v2.20.0",
		Status:       "online",
		ObservedAt:   now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := CheckExecutorHealth(dir, inv, origin); err != nil {
		t.Fatalf("expected valid health check, got %v", err)
	}

	// Wrong invocation must fail.
	if err := CheckExecutorHealth(dir, "fedcba9876543210fedcba9876543210", origin); err == nil {
		t.Fatal("expected error for mismatched invocation")
	}
	// Wrong origin must fail.
	if err := CheckExecutorHealth(dir, inv, "https://other.example.test"); err == nil {
		t.Fatal("expected error for mismatched server origin")
	}
	// Stale observation must fail.
	if err := writeExecutorHealth(path, ExecutorHealth{
		InvocationID: inv,
		ServerURL:    origin,
		Version:      "v2.20.0",
		Status:       "online",
		ObservedAt:   now - 30000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := CheckExecutorHealth(dir, inv, origin); err == nil {
		t.Fatal("expected error for stale health checkpoint")
	}
	// Auth failure reports clear Chinese guidance.
	if err := writeExecutorHealth(path, ExecutorHealth{
		InvocationID: inv,
		ServerURL:    origin,
		Version:      "v2.20.0",
		Status:       "auth_error",
		ObservedAt:   now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := CheckExecutorHealth(dir, inv, origin); err == nil || !strings.Contains(err.Error(), "认证失败") {
		t.Fatalf("expected auth_error message, got %v", err)
	}
	// Unknown JSON field rejected.
	if err := os.WriteFile(path, []byte(`{"invocationId":"`+inv+`","serverUrl":"`+origin+`","version":"v2.20.0","status":"online","observedAt":`+strings.TrimSpace(string(rune('0')))+`,"extra":true}`), 0600); err == nil {
		if err := CheckExecutorHealth(dir, inv, origin); err == nil {
			t.Fatal("expected error for malformed/unknown JSON")
		}
	}
}
