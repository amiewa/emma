package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/amiewa/emma/internal/httpclient"
)

func testClient() *httpclient.Client {
	return httpclient.New(httpclient.WithMaxRetries(0))
}

func TestDiscordNotifier_Success(t *testing.T) {
	var gotContent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		gotContent = body["content"]
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	n := NewDiscordNotifier(srv.URL, testClient())
	ev := Event{TargetName: "misskey-1", EventType: EventFailing, Timestamp: time.Now()}
	if err := n.Notify(context.Background(), ev); err != nil {
		t.Fatalf("Notify() error = %v", err)
	}
	if !strings.Contains(gotContent, "misskey-1") || !strings.Contains(gotContent, EventFailing) {
		t.Errorf("content = %q, want to contain target/event", gotContent)
	}
}

func TestDiscordNotifier_ContentTruncated(t *testing.T) {
	var gotContent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotContent = body["content"]
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := NewDiscordNotifier(srv.URL, testClient())
	ev := Event{TargetName: "t", EventType: EventAnomaly, Message: strings.Repeat("x", 3000), Timestamp: time.Now()}
	if err := n.Notify(context.Background(), ev); err != nil {
		t.Fatalf("Notify() error = %v", err)
	}
	if len(gotContent) != discordContentLimit {
		t.Errorf("len(content) = %d, want %d", len(gotContent), discordContentLimit)
	}
}

func TestDiscordNotifier_ContentTruncatedMultibyte(t *testing.T) {
	var gotContent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotContent = body["content"]
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := NewDiscordNotifier(srv.URL, testClient())
	// 日本語（3バイト/文字）で上限超過させ、rune境界で正しく切り詰められることを確認する。
	// バイト単位で切り詰めると不正なUTF-8列（文字化け）になりうる。
	ev := Event{TargetName: "t", EventType: EventAnomaly, Message: strings.Repeat("あ", 3000), Timestamp: time.Now()}
	if err := n.Notify(context.Background(), ev); err != nil {
		t.Fatalf("Notify() error = %v", err)
	}
	if !utf8.ValidString(gotContent) {
		t.Errorf("content is not valid UTF-8: truncation broke a multibyte rune boundary")
	}
	if got := utf8.RuneCountInString(gotContent); got != discordContentLimit {
		t.Errorf("rune count = %d, want %d", got, discordContentLimit)
	}
}

func TestDiscordNotifier_ErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	n := NewDiscordNotifier(srv.URL, testClient())
	err := n.Notify(context.Background(), Event{TargetName: "t", EventType: EventFailing, Timestamp: time.Now()})
	if err == nil {
		t.Fatal("Notify() error = nil, want error")
	}
}

func TestFediverseNotifier_Misskey(t *testing.T) {
	var iCalls, noteCalls int32
	var gotVisibleUserIDs []string
	var gotText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/i":
			atomic.AddInt32(&iCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "self-123", "username": "emma-notify"})
		case "/api/notes/create":
			atomic.AddInt32(&noteCalls, 1)
			var body struct {
				Text           string   `json:"text"`
				VisibleUserIDs []string `json:"visibleUserIds"`
				Visibility     string   `json:"visibility"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotVisibleUserIDs = body.VisibleUserIDs
			gotText = body.Text
			if body.Visibility != "specified" {
				t.Errorf("visibility = %q, want specified", body.Visibility)
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	n := NewFediverseNotifier("misskey", srv.URL, "token", testClient())
	ev := Event{TargetName: "misskey-1", EventType: EventGone, Timestamp: time.Now()}

	if err := n.Notify(context.Background(), ev); err != nil {
		t.Fatalf("Notify() error = %v", err)
	}
	if err := n.Notify(context.Background(), ev); err != nil {
		t.Fatalf("Notify() (2nd) error = %v", err)
	}

	if atomic.LoadInt32(&iCalls) != 1 {
		t.Errorf("iCalls = %d, want 1 (selfID should be cached)", iCalls)
	}
	if atomic.LoadInt32(&noteCalls) != 2 {
		t.Errorf("noteCalls = %d, want 2", noteCalls)
	}
	if len(gotVisibleUserIDs) != 1 || gotVisibleUserIDs[0] != "self-123" {
		t.Errorf("visibleUserIds = %v, want [self-123]", gotVisibleUserIDs)
	}
	// self-mention が無いと specified ノートでも Misskey の通知が発火しないため、
	// 本文は必ず @username で始まらなければならない（実運用の通知未達バグの再発防止）。
	if !strings.HasPrefix(gotText, "@emma-notify ") {
		t.Errorf("text = %q, want prefix '@emma-notify '", gotText)
	}
}

func TestFediverseNotifier_Mastodon(t *testing.T) {
	var verifyCalls, statusCalls int32
	var gotAuth, gotStatus string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/accounts/verify_credentials":
			atomic.AddInt32(&verifyCalls, 1)
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"acct": "admin"})
		case "/api/v1/statuses":
			atomic.AddInt32(&statusCalls, 1)
			var body struct {
				Status     string `json:"status"`
				Visibility string `json:"visibility"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotStatus = body.Status
			if body.Visibility != "direct" {
				t.Errorf("visibility = %q, want direct", body.Visibility)
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	n := NewFediverseNotifier("mastodon", srv.URL, "token", testClient())
	ev := Event{TargetName: "mastodon-1", EventType: EventRecovered, Timestamp: time.Now()}

	if err := n.Notify(context.Background(), ev); err != nil {
		t.Fatalf("Notify() error = %v", err)
	}

	if atomic.LoadInt32(&verifyCalls) != 1 {
		t.Errorf("verifyCalls = %d, want 1", verifyCalls)
	}
	if atomic.LoadInt32(&statusCalls) != 1 {
		t.Errorf("statusCalls = %d, want 1", statusCalls)
	}
	if gotAuth != "Bearer token" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer token")
	}
	if !strings.HasPrefix(gotStatus, "@admin ") {
		t.Errorf("status = %q, want prefix '@admin '", gotStatus)
	}
}

// stubNotifier はテスト用の Notifier 実装。
type stubNotifier struct {
	err   error
	calls int32
}

func (s *stubNotifier) Notify(ctx context.Context, ev Event) error {
	atomic.AddInt32(&s.calls, 1)
	return s.err
}

func TestDispatcher_OneSuccessOneFailure(t *testing.T) {
	ok := &stubNotifier{}
	fail := &stubNotifier{err: errors.New("boom")}
	d := NewDispatcher(nil, ok, fail)

	if got := d.Dispatch(context.Background(), Event{TargetName: "t", EventType: EventFailing}); !got {
		t.Errorf("Dispatch() = false, want true (1 success)")
	}
	if ok.calls != 1 || fail.calls != 1 {
		t.Errorf("calls: ok=%d fail=%d, want 1,1", ok.calls, fail.calls)
	}
}

func TestDispatcher_AllFailure(t *testing.T) {
	fail1 := &stubNotifier{err: errors.New("boom1")}
	fail2 := &stubNotifier{err: errors.New("boom2")}
	d := NewDispatcher(nil, fail1, fail2)

	if got := d.Dispatch(context.Background(), Event{TargetName: "t", EventType: EventFailing}); got {
		t.Errorf("Dispatch() = true, want false (all failed)")
	}
}

func TestDispatcher_NoNotifiers(t *testing.T) {
	d := NewDispatcher(nil)
	if got := d.Dispatch(context.Background(), Event{TargetName: "t", EventType: EventFailing}); !got {
		t.Errorf("Dispatch() = false, want true (no notifiers configured = nothing to retry)")
	}
}

// TestDiscordNotifier_NetworkErrorDoesNotLeakURL は、接続エラー時に返るエラー文字列に
// webhook URL（トークンを含む実質シークレット）が含まれないことを確認する再発防止テスト。
// net/http.Client.Do が返す *url.Error はリクエスト URL をそのまま Error() に埋め込むため、
// httpclient.SanitizeError を経由しないと webhook URL がログ・エラーに漏洩する。
func TestDiscordNotifier_NetworkErrorDoesNotLeakURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	webhookURL := srv.URL + "/api/webhooks/12345/super-secret-token"
	srv.Close() // 接続拒否（connection refused）を発生させる

	n := NewDiscordNotifier(webhookURL, testClient())
	err := n.Notify(context.Background(), Event{TargetName: "t", EventType: EventFailing, Timestamp: time.Now()})
	if err == nil {
		t.Fatal("Notify() error = nil, want error (server is closed)")
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Errorf("error message leaks webhook URL/token: %v", err)
	}
}

// TestFediverseNotifier_MisskeyMissingUsernameIsError は、/api/i のレスポンスに
// username が含まれない場合にエラーとして扱われ、キャッシュされないことを検証する。
// self-mention 欠如がエラーにならず静かに通知未達となった今回の不具合の裏返しとして、
// 「フィールドが空ならエラーで気づける」ことを保証する。
func TestFediverseNotifier_MisskeyMissingUsernameIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/i":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "self-123"}) // username 欠落
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	n := NewFediverseNotifier("misskey", srv.URL, "token", testClient())
	ev := Event{TargetName: "misskey-1", EventType: EventGone, Timestamp: time.Now()}

	if err := n.Notify(context.Background(), ev); err == nil {
		t.Fatal("Notify() error = nil, want error when username is missing from /api/i response")
	}
}

func TestFediverseNotifier_UnknownInstanceType(t *testing.T) {
	n := NewFediverseNotifier("unknown", "https://example.test", "token", testClient())
	err := n.Notify(context.Background(), Event{TargetName: "t", EventType: EventFailing, Timestamp: time.Now()})
	if err == nil {
		t.Fatal("Notify() error = nil, want error for unknown instanceType")
	}
}

func TestFediverseNotifier_ConcurrentNotifyCachesSelfIDOnce(t *testing.T) {
	var iCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/i":
			atomic.AddInt32(&iCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "self-123", "username": "emma-notify"})
		case "/api/notes/create":
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	n := NewFediverseNotifier("misskey", srv.URL, "token", testClient())
	ev := Event{TargetName: "misskey-1", EventType: EventGone, Timestamp: time.Now()}

	const concurrency = 20
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			if err := n.Notify(context.Background(), ev); err != nil {
				t.Errorf("Notify() error = %v", err)
			}
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt32(&iCalls); got != 1 {
		t.Errorf("iCalls = %d, want 1 (selfID must be resolved exactly once under concurrency)", got)
	}
}

func TestDispatcher_AllowEventsFiltersDisallowedEventType(t *testing.T) {
	ok := &stubNotifier{}
	d := NewDispatcher(nil, ok).AllowEvents(EventFailing, EventGone)

	if got := d.Dispatch(context.Background(), Event{TargetName: "t", EventType: EventAnomaly}); !got {
		t.Errorf("Dispatch() = false, want true (disallowed event type is treated as nothing-to-send)")
	}
	if ok.calls != 0 {
		t.Errorf("calls = %d, want 0 (notifier must not be invoked for a filtered-out event type)", ok.calls)
	}

	if got := d.Dispatch(context.Background(), Event{TargetName: "t", EventType: EventFailing}); !got {
		t.Errorf("Dispatch() = false, want true")
	}
	if ok.calls != 1 {
		t.Errorf("calls = %d, want 1 (allowed event type must reach the notifier)", ok.calls)
	}
}

func TestDispatcher_AllowEventsWithNoArgsAllowsAll(t *testing.T) {
	ok := &stubNotifier{}
	d := NewDispatcher(nil, ok).AllowEvents(EventFailing).AllowEvents()

	if got := d.Dispatch(context.Background(), Event{TargetName: "t", EventType: EventAnomaly}); !got {
		t.Errorf("Dispatch() = false, want true")
	}
	if ok.calls != 1 {
		t.Errorf("calls = %d, want 1 (AllowEvents() with no args must clear the filter)", ok.calls)
	}
}
