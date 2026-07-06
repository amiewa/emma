package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/amiewa/emma/internal/httpclient"
)

func newTestMisskeyClient() *httpclient.Client {
	return httpclient.New(httpclient.WithMaxRetries(0))
}

// misskeyTestServer は Apply のテスト用に admin/meta・update-meta の
// 簡易モックを提供する。
type misskeyTestServer struct {
	bannedEmailDomains []string
	metaStatus         int // 0の場合は200相当
	updateMetaStatus   int
	metaCount          int32
	updateMetaCount    int32
	lastUpdateBody     map[string]any
	omitDomainsField   bool // trueの場合レスポンスからbannedEmailDomainsフィールド自体を省略
}

func (s *misskeyTestServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/admin/meta":
			atomic.AddInt32(&s.metaCount, 1)
			if s.metaStatus != 0 {
				w.WriteHeader(s.metaStatus)
				return
			}
			if s.omitDomainsField {
				_ = json.NewEncoder(w).Encode(map[string]any{})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"bannedEmailDomains": s.bannedEmailDomains})

		case "/api/admin/update-meta":
			atomic.AddInt32(&s.updateMetaCount, 1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.lastUpdateBody = body
			if s.updateMetaStatus != 0 {
				w.WriteHeader(s.updateMetaStatus)
				return
			}
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestMisskeyRead_ReturnsBannedEmailDomains(t *testing.T) {
	ts := &misskeyTestServer{bannedEmailDomains: []string{"b.example", "a.example"}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	domains, err := p.Read(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertStringSliceEqual(t, domains, []string{"a.example", "b.example"})
}

func TestMisskeyRead_MissingFieldReturnsEmptySlice(t *testing.T) {
	ts := &misskeyTestServer{omitDomainsField: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	domains, err := p.Read(context.Background())
	if err != nil {
		t.Fatalf("bannedEmailDomains欠落時もエラーにすべきではない: %v", err)
	}
	if len(domains) != 0 {
		t.Fatalf("domains = %v, want empty", domains)
	}
}

func TestMisskeyApply_AllowRemovalFalseKeepsCurrentAndAdds(t *testing.T) {
	ts := &misskeyTestServer{bannedEmailDomains: []string{"existing.example"}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"new.example"},
		AllowRemoval: false,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sent := ts.lastUpdateBody["bannedEmailDomains"].([]any)
	got := make([]string, len(sent))
	for i, v := range sent {
		got[i] = v.(string)
	}
	assertStringSliceEqual(t, got, []string{"existing.example", "new.example"})
	if result.Added != 1 {
		t.Fatalf("Added = %d, want 1", result.Added)
	}
	if result.Removed != 0 {
		t.Fatalf("Removed = %d, want 0", result.Removed)
	}
}

func TestMisskeyApply_AllowRemovalTrueDropsDomainsNotInParams(t *testing.T) {
	ts := &misskeyTestServer{bannedEmailDomains: []string{"keep.example", "remove.example"}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"keep.example"},
		AllowRemoval: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sent := ts.lastUpdateBody["bannedEmailDomains"].([]any)
	got := make([]string, len(sent))
	for i, v := range sent {
		got[i] = v.(string)
	}
	assertStringSliceEqual(t, got, []string{"keep.example"})
	if result.Removed != 1 {
		t.Fatalf("Removed = %d, want 1", result.Removed)
	}
}

func TestMisskeyApply_AllowRemovalTrueWithSourcesHadErrorSuppressesRemoval(t *testing.T) {
	ts := &misskeyTestServer{bannedEmailDomains: []string{"keep.example", "remove.example"}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:         []string{"keep.example"},
		AllowRemoval:    true,
		SourcesHadError: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sent := ts.lastUpdateBody["bannedEmailDomains"].([]any)
	got := make([]string, len(sent))
	for i, v := range sent {
		got[i] = v.(string)
	}
	assertStringSliceEqual(t, got, []string{"keep.example", "remove.example"})
	if result.Removed != 0 {
		t.Fatalf("Removed = %d, want 0（SourcesHadError=trueで削除抑制）", result.Removed)
	}
}

func TestMisskeyApply_ManualDomainProtectedEvenWithAllowRemoval(t *testing.T) {
	// manual_domains由来のドメインは scheduler 側で params.Domains に
	// マージ済みという前提。AllowRemoval=true（削除許可）でも、
	// params.Domains に含まれている限り最終リストに残ることを確認する。
	ts := &misskeyTestServer{bannedEmailDomains: []string{}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	_, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"manual-protected.example"},
		AllowRemoval: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sent := ts.lastUpdateBody["bannedEmailDomains"].([]any)
	if len(sent) != 1 || sent[0].(string) != "manual-protected.example" {
		t.Fatalf("manual_domains相当のドメインが保護されていない: %v", sent)
	}
}

func TestMisskeyApply_UppercaseManualDomainIsNotSkippedAndProtected(t *testing.T) {
	// manual_domains は internal/source.Normalize を経由しないため、
	// config.yaml で大文字混じりに書かれる可能性がある（例: "Example.COM"）。
	// 小文字化せずに ValidateDomain へ渡すと不正形式と誤判定されSkipされ、
	// AllowRemoval=true のとき保護対象が誤って削除される（再発防止テスト）。
	ts := &misskeyTestServer{bannedEmailDomains: []string{}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"Manual-Protected.EXAMPLE"},
		AllowRemoval: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Skipped != 0 {
		t.Fatalf("Skipped = %d, want 0（大文字混じりでも不正形式ではない）", result.Skipped)
	}
	sent := ts.lastUpdateBody["bannedEmailDomains"].([]any)
	if len(sent) != 1 || sent[0].(string) != "manual-protected.example" {
		t.Fatalf("大文字混じりのmanual_domains相当ドメインが保護されていない: %v", sent)
	}
}

func TestMisskeyApply_ReadFailureAbortsBeforeAnyWrite(t *testing.T) {
	ts := &misskeyTestServer{metaStatus: http.StatusInternalServerError}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	_, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"example.com"},
		AllowRemoval: true,
	})
	if err == nil {
		t.Fatalf("admin/meta 読み取り失敗時はエラーを返すべき")
	}
	if atomic.LoadInt32(&ts.updateMetaCount) != 0 {
		t.Fatalf("updateMetaCount = %d, want 0（読み取り失敗時はupdate-metaを絶対に発行しない）", ts.updateMetaCount)
	}
}

// TestMisskeyRead_410ReturnsDetectableAPIError は、admin/meta が 410 Gone を
// 返した場合に errors.As で *APIError（StatusCode=410）として検出できることを
// 確認する。scheduler はこれを使ってターゲットの target_status を gone へ
// 遷移させる（IMPLEMENTATION_DESIGN.md §8）。
func TestMisskeyRead_410ReturnsDetectableAPIError(t *testing.T) {
	ts := &misskeyTestServer{metaStatus: http.StatusGone}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	_, err := p.Read(context.Background())
	if err == nil {
		t.Fatalf("410 のときエラーを返すべき")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("errors.As(err, &APIError{}) = false, want true: err=%v", err)
	}
	if apiErr.StatusCode != http.StatusGone {
		t.Fatalf("StatusCode = %d, want %d", apiErr.StatusCode, http.StatusGone)
	}
}

func TestMisskeyApply_InvalidDomainFormatIsSkipped(t *testing.T) {
	ts := &misskeyTestServer{bannedEmailDomains: []string{}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"valid.example", "not a domain", "user@example.com"},
		AllowRemoval: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Skipped != 2 {
		t.Fatalf("Skipped = %d, want 2", result.Skipped)
	}
	sent := ts.lastUpdateBody["bannedEmailDomains"].([]any)
	if len(sent) != 1 || sent[0].(string) != "valid.example" {
		t.Fatalf("不正なドメインが送信されてしまっている: %v", sent)
	}
}

func TestMisskeyApply_UpdateMetaBodyContainsOnlyExpectedFields(t *testing.T) {
	ts := &misskeyTestServer{bannedEmailDomains: []string{}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	_, err := p.Apply(context.Background(), ApplyParams{Domains: []string{"a.example"}, AllowRemoval: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ts.lastUpdateBody) != 2 {
		t.Fatalf("update-metaのbodyは i と bannedEmailDomains のみを含むべき: %v", ts.lastUpdateBody)
	}
	if ts.lastUpdateBody["i"] != "test-token" {
		t.Fatalf("i = %v, want test-token", ts.lastUpdateBody["i"])
	}
}

func TestMisskeyApply_UpdateMetaFailureReturnsError(t *testing.T) {
	ts := &misskeyTestServer{bannedEmailDomains: []string{}, updateMetaStatus: http.StatusInternalServerError}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	result, err := p.Apply(context.Background(), ApplyParams{Domains: []string{"a.example"}, AllowRemoval: true})
	if err == nil {
		t.Fatalf("update-meta失敗時はエラーを返すべき")
	}
	if result != nil {
		t.Fatalf("update-meta失敗（all-or-nothing）時はresultをnilにすべき: %+v", result)
	}
}

func TestMisskeyApply_DryRunDoesNotCallUpdateMeta(t *testing.T) {
	ts := &misskeyTestServer{bannedEmailDomains: []string{"keep.example", "remove.example"}}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMisskeyProvider("misskey-1", srv.URL, "test-token", newTestMisskeyClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"keep.example", "new.example"},
		AllowRemoval: true,
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt32(&ts.updateMetaCount) != 0 {
		t.Fatalf("updateMetaCount = %d, want 0（DryRunでは書き込まない）", ts.updateMetaCount)
	}
	if result.Added != 1 {
		t.Fatalf("Added(想定) = %d, want 1", result.Added)
	}
	if result.Removed != 1 {
		t.Fatalf("Removed(想定) = %d, want 1", result.Removed)
	}
}
