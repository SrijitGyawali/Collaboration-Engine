package platform

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestEnv(t *testing.T) {
	t.Setenv("COLLAB_TEST_SET", "value")
	t.Setenv("COLLAB_TEST_EMPTY", "")

	if got := Env("COLLAB_TEST_SET", "def"); got != "value" {
		t.Errorf("set variable: got %q, want %q", got, "value")
	}
	if got := Env("COLLAB_TEST_EMPTY", "def"); got != "def" {
		t.Errorf("empty variable: got %q, want %q", got, "def")
	}
	if got := Env("COLLAB_TEST_UNSET", "def"); got != "def" {
		t.Errorf("unset variable: got %q, want %q", got, "def")
	}
}

func TestRegisterHealth(t *testing.T) {
	mux := http.NewServeMux()
	RegisterHealth(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", http.NoBody))

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ok" {
		t.Errorf("body: got %q, want %q", body, "ok")
	}
}

func TestNewLoggerReadsLogLevel(t *testing.T) {
	for value, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn,
		"error": slog.LevelError, "WARN": slog.LevelWarn, "loud": slog.LevelInfo, "": slog.LevelInfo,
	} {
		t.Setenv("LOG_LEVEL", value)
		h := NewLogger("test").Handler()
		if !h.Enabled(context.Background(), want) || (want > slog.LevelDebug && h.Enabled(context.Background(), want-1)) {
			t.Errorf("LOG_LEVEL=%q: want %v", value, want)
		}
	}
}

func TestList(t *testing.T) {
	for in, want := range map[string][]string{
		"a:9092":                 {"a:9092"},
		"a:9092, b:9092,":        {"a:9092", "b:9092"},
		" localhost:3000 ,, x  ": {"localhost:3000", "x"},
		"":                       nil,
		" , ":                    nil,
	} {
		if got := List(in); !slices.Equal(got, want) {
			t.Errorf("List(%q) = %q, want %q", in, got, want)
		}
	}
}
