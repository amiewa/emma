package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/notify"
	"github.com/amiewa/emma/internal/provider"
	"github.com/robfig/cron/v3"
)

func TestSetupEmailRequiredCrons_RegistersOnlyMisskeyTargetsWithEmailRequired(t *testing.T) {
	cfg := &config.Config{
		Targets: []config.Target{
			{Name: "misskey-with", Type: provider.TypeMisskey, URL: "https://a.test", TokenEnv: "A_TOKEN",
				EmailRequired: &config.EmailRequired{OnCron: "0 22 * * *", OffCron: "0 8 * * *"}},
			{Name: "misskey-without", Type: provider.TypeMisskey, URL: "https://b.test", TokenEnv: "B_TOKEN"},
			{Name: "mastodon-1", Type: provider.TypeMastodon, URL: "https://c.test", TokenEnv: "C_TOKEN"},
		},
		Sources: []config.Source{{Type: "file", Path: writeSourceFile(t, "example.com")}},
	}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{})

	c := cron.New()
	if err := s.SetupEmailRequiredCrons(c); err != nil {
		t.Fatalf("SetupEmailRequiredCrons() error = %v", err)
	}

	entries := c.Entries()
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2 (on_cron + off_cron for the single eligible target)", len(entries))
	}
}

func TestSetupEmailRequiredCrons_InvalidCronExpressionReturnsError(t *testing.T) {
	cfg := &config.Config{
		Targets: []config.Target{
			{Name: "misskey-1", Type: provider.TypeMisskey, URL: "https://a.test", TokenEnv: "A_TOKEN",
				EmailRequired: &config.EmailRequired{OnCron: "not-a-valid-cron", OffCron: "0 8 * * *"}},
		},
		Sources: []config.Source{{Type: "file", Path: writeSourceFile(t, "example.com")}},
	}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{})

	c := cron.New()
	if err := s.SetupEmailRequiredCrons(c); err == nil {
		t.Fatal("SetupEmailRequiredCrons() error = nil, want error for invalid cron expression")
	}
}

func TestSetEmailRequired_Success(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/update-meta" {
			t.Errorf("path = %q, want /api/admin/update-meta", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("EMAIL_TOKEN", "test-token")
	target := config.Target{Name: "t1", Type: provider.TypeMisskey, URL: srv.URL, TokenEnv: "EMAIL_TOKEN"}

	cfg := &config.Config{Targets: []config.Target{target}, Sources: []config.Source{{Type: "file", Path: writeSourceFile(t, "example.com")}}}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{})

	s.setEmailRequired(context.Background(), target, true)

	if gotBody["i"] != "test-token" {
		t.Errorf("body[i] = %v, want test-token", gotBody["i"])
	}
	if gotBody["emailRequiredForSignup"] != true {
		t.Errorf("body[emailRequiredForSignup] = %v, want true", gotBody["emailRequiredForSignup"])
	}
}

func TestSetEmailRequired_MissingTokenDoesNotSend(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	os.Unsetenv("MISSING_EMAIL_TOKEN")
	target := config.Target{Name: "t1", Type: provider.TypeMisskey, URL: srv.URL, TokenEnv: "MISSING_EMAIL_TOKEN"}
	cfg := &config.Config{Targets: []config.Target{target}, Sources: []config.Source{{Type: "file", Path: writeSourceFile(t, "example.com")}}}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{})

	s.setEmailRequired(context.Background(), target, true)

	if called {
		t.Error("HTTP request was sent despite missing token")
	}
}

func TestSetEmailRequired_FailureNotifies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	t.Setenv("EMAIL_TOKEN2", "test-token")
	target := config.Target{Name: "t1", Type: provider.TypeMisskey, URL: srv.URL, TokenEnv: "EMAIL_TOKEN2"}
	cfg := &config.Config{Targets: []config.Target{target}, Sources: []config.Source{{Type: "file", Path: writeSourceFile(t, "example.com")}}}
	spy := &spyNotifier{}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{}, spy)

	s.setEmailRequired(context.Background(), target, false)

	found := false
	for _, ev := range spy.eventTypes() {
		if ev == notify.EventSourceError {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a %q notification on failure, got events=%v", notify.EventSourceError, spy.eventTypes())
	}
}
