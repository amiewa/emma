package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/amiewa/emma/internal/httpclient"
)

func newTestMastodonClient() *httpclient.Client {
	return httpclient.New(httpclient.WithMaxRetries(0))
}

func TestMastodonRead_SinglePage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		_ = json.NewEncoder(w).Encode([]mastodonDomainBlock{
			{ID: "1", Domain: "example.com"},
			{ID: "2", Domain: "mailinator.com"},
		})
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	domains, err := p.Read(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertStringSliceEqual(t, domains, []string{"example.com", "mailinator.com"})
}

func TestMastodonRead_MultiplePagesFollowsLinkHeader(t *testing.T) {
	var requestCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&requestCount, 1)
		switch n {
		case 1:
			w.Header().Set("Link", fmt.Sprintf(`<%s/api/v1/admin/email_domain_blocks?max_id=2>; rel="next"`, "http://"+r.Host))
			_ = json.NewEncoder(w).Encode([]mastodonDomainBlock{{ID: "1", Domain: "a.example"}})
		case 2:
			_ = json.NewEncoder(w).Encode([]mastodonDomainBlock{{ID: "2", Domain: "b.example"}})
		default:
			t.Fatalf("想定以上のリクエストが発生した: %d回目", n)
		}
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	domains, err := p.Read(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertStringSliceEqual(t, domains, []string{"a.example", "b.example"})
	if requestCount != 2 {
		t.Fatalf("requestCount = %d, want 2", requestCount)
	}
}

func TestMastodonRead_AuthErrorAbortsImmediately(t *testing.T) {
	var requestCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requestCount, 1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "bad-token", newTestMastodonClient())
	_, err := p.Read(context.Background())
	if err == nil {
		t.Fatalf("403のときエラーを返すべき")
	}
	if requestCount != 1 {
		t.Fatalf("requestCount = %d, want 1（リトライしない）", requestCount)
	}
}

// TestMastodonRead_410ReturnsDetectableAPIError は、一覧取得が 410 Gone を
// 返した場合に errors.As で *APIError（StatusCode=410）として検出できることを
// 確認する。scheduler はこれを使ってターゲットの target_status を gone へ
// 遷移させる（IMPLEMENTATION_DESIGN.md §8）。
func TestMastodonRead_410ReturnsDetectableAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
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

// mastodonTestServer は Apply のテスト用に、ID採番付きの簡易な
// email_domain_blocks API をエミュレートする。
type mastodonTestServer struct {
	blocks        map[string]string // domain -> id
	nextID        int
	postCount     int32
	deleteCount   int32
	getCount      int32
	postFail422   map[string]bool // このドメインへのPOSTは422を返す
	deleteFail404 map[string]bool // このIDへのDELETEは404を返す（既に無い想定）
}

func newMastodonTestServer(initial map[string]string) *mastodonTestServer {
	return &mastodonTestServer{
		blocks:        initial,
		nextID:        len(initial) + 1,
		postFail422:   map[string]bool{},
		deleteFail404: map[string]bool{},
	}
}

func (s *mastodonTestServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			atomic.AddInt32(&s.getCount, 1)
			blocks := make([]mastodonDomainBlock, 0, len(s.blocks))
			for d, id := range s.blocks {
				blocks = append(blocks, mastodonDomainBlock{ID: id, Domain: d})
			}
			_ = json.NewEncoder(w).Encode(blocks)

		case r.Method == http.MethodPost:
			atomic.AddInt32(&s.postCount, 1)
			var body struct {
				Domain string `json:"domain"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if s.postFail422[body.Domain] {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			id := fmt.Sprintf("%d", s.nextID)
			s.nextID++
			s.blocks[body.Domain] = id
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodDelete:
			atomic.AddInt32(&s.deleteCount, 1)
			id := r.URL.Path[len("/api/v1/admin/email_domain_blocks/"):]
			if s.deleteFail404[id] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			for d, existingID := range s.blocks {
				if existingID == id {
					delete(s.blocks, d)
					break
				}
			}
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}
}

func TestMastodonApply_AddsNewDomains(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{"existing.example": "1"})
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"existing.example", "new.example"},
		AllowRemoval: false,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Added != 1 {
		t.Fatalf("Added = %d, want 1", result.Added)
	}
	if result.Removed != 0 {
		t.Fatalf("Removed = %d, want 0", result.Removed)
	}
	if atomic.LoadInt32(&ts.deleteCount) != 0 {
		t.Fatalf("deleteCount = %d, want 0", ts.deleteCount)
	}
}

func TestMastodonApply_AllowRemovalTrueDeletesExtraDomains(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{
		"keep.example":   "1",
		"remove.example": "2",
	})
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"keep.example"},
		AllowRemoval: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Removed != 1 {
		t.Fatalf("Removed = %d, want 1", result.Removed)
	}
	if atomic.LoadInt32(&ts.deleteCount) != 1 {
		t.Fatalf("deleteCount = %d, want 1", ts.deleteCount)
	}
	if _, stillThere := ts.blocks["remove.example"]; stillThere {
		t.Fatalf("remove.example が削除されていない")
	}
}

func TestMastodonApply_AllowRemovalFalseSuppressesDelete(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{
		"keep.example":   "1",
		"remove.example": "2",
	})
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"keep.example"},
		AllowRemoval: false,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Removed != 0 {
		t.Fatalf("Removed = %d, want 0", result.Removed)
	}
	if atomic.LoadInt32(&ts.deleteCount) != 0 {
		t.Fatalf("deleteCount = %d, want 0（AllowRemoval=falseのときDELETEは発行しない）", ts.deleteCount)
	}
}

func TestMastodonApply_SourcesHadErrorSuppressesDeleteEvenWithAllowRemoval(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{
		"keep.example":   "1",
		"remove.example": "2",
	})
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:         []string{"keep.example"},
		AllowRemoval:    true,
		SourcesHadError: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Removed != 0 {
		t.Fatalf("Removed = %d, want 0（SourcesHadError=trueでadd-only降格）", result.Removed)
	}
	if atomic.LoadInt32(&ts.deleteCount) != 0 {
		t.Fatalf("deleteCount = %d, want 0", ts.deleteCount)
	}
}

func TestMastodonApply_422SkipsAndContinues(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{})
	ts.postFail422["invalid.example"] = true
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains: []string{"invalid.example", "valid.example"},
	})
	if err != nil {
		t.Fatalf("422はエラーにせず継続すべき: %v", err)
	}
	if result.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1", result.Skipped)
	}
	if result.Added != 1 {
		t.Fatalf("Added = %d, want 1", result.Added)
	}
}

func TestMastodonApply_PostAuthErrorAbortsWithoutFurtherAttempts(t *testing.T) {
	var postCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode([]mastodonDomainBlock{})
		case http.MethodPost:
			atomic.AddInt32(&postCount, 1)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			t.Fatalf("想定外のメソッド: %s", r.Method)
		}
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "bad-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		// ソート順で "a.example" が先に処理される。1件目で401を受けたら
		// 2件目(b.example)へのPOSTは試行されないはず。
		Domains: []string{"a.example", "b.example"},
	})
	if err == nil {
		t.Fatalf("POSTで401のときエラーを返すべき")
	}
	if result == nil {
		t.Fatalf("エラー時も途中経過のresultを返すべき")
	}
	if postCount != 1 {
		t.Fatalf("postCount = %d, want 1（1件目で中止し2件目は試行しない）", postCount)
	}
}

func TestMastodonApply_DeleteServerErrorAbortsImmediately(t *testing.T) {
	// リトライ機構自体は internal/httpclient の責務（Step3で検証済み）のため、
	// ここではリトライ無し設定で「非2xx/404はDELETEでも即座に中止する」ことのみを検証する。
	ts := newMastodonTestServer(map[string]string{"remove.example": "1"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		ts.handler()(w, r)
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", httpclient.New(httpclient.WithMaxRetries(0)))
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{},
		AllowRemoval: true,
	})
	if err == nil {
		t.Fatalf("DELETEで500のときエラーを返すべき")
	}
	if result == nil {
		t.Fatalf("エラー時も途中経過のresultを返すべき")
	}
	if result.Removed != 0 {
		t.Fatalf("Removed = %d, want 0（削除前に中止したため）", result.Removed)
	}
	if result.Total != 1 {
		t.Fatalf("Total = %d, want 1（削除できず現状維持）", result.Total)
	}
}

func TestMastodonFetchBlocks_MaxLinkPagesGuardsInfiniteLoop(t *testing.T) {
	var requestCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requestCount, 1)
		// 常に次ページを指すLinkヘッダを返す不具合サーバーを模擬する。
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, "http://"+r.Host+"/api/v1/admin/email_domain_blocks?max_id=x"))
		_ = json.NewEncoder(w).Encode([]mastodonDomainBlock{})
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	_, err := p.Read(context.Background())
	if err == nil {
		t.Fatalf("ページネーション上限到達でエラーを返すべき")
	}
	if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("エラーメッセージに上限到達の旨が含まれるべき: %v", err)
	}
	if requestCount != maxLinkPages {
		t.Fatalf("requestCount = %d, want %d（ちょうど上限で打ち切り）", requestCount, maxLinkPages)
	}
}

func TestMastodonProvider_NameTypeAndLoggerOption(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]mastodonDomainBlock{})
	}))
	defer srv.Close()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	p := NewMastodonProvider("mastodon-1", srv.URL, "token", newTestMastodonClient(), WithMastodonLogger(logger))
	if p.Name() != "mastodon-1" {
		t.Fatalf("Name() = %q, want mastodon-1", p.Name())
	}
	if p.Type() != TypeMastodon {
		t.Fatalf("Type() = %q, want %q", p.Type(), TypeMastodon)
	}

	// WithMastodonLogger で渡したロガーが実際に使われることを確認する
	// （DryRunを発火させ、そのログがbufへ出力されることを検証）。
	_, err := p.Apply(context.Background(), ApplyParams{Domains: []string{"example.com"}, DryRun: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "mastodon-1") {
		t.Fatalf("WithMastodonLoggerで渡したロガーにログが出力されていない: %q", buf.String())
	}
}

func TestMastodonApply_404OnDeleteTreatedAsSuccess(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{"gone.example": "99"})
	ts.deleteFail404["99"] = true
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{},
		AllowRemoval: true,
	})
	if err != nil {
		t.Fatalf("404は成功扱いにすべき: %v", err)
	}
	if result.Removed != 1 {
		t.Fatalf("Removed = %d, want 1（404も成功扱い）", result.Removed)
	}
}

func TestMastodonApply_AuthErrorOnListAbortsBeforeAnyWrite(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		t.Fatalf("一覧取得が失敗した時点で書き込みリクエストが発行されるべきではない: %s", r.Method)
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "bad-token", newTestMastodonClient())
	_, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"example.com"},
		AllowRemoval: true,
	})
	if err == nil {
		t.Fatalf("401のときエラーを返すべき")
	}
}

func TestMastodonApply_DryRunDoesNotWrite(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{
		"keep.example":   "1",
		"remove.example": "2",
	})
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"keep.example", "new.example"},
		AllowRemoval: true,
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt32(&ts.postCount) != 0 {
		t.Fatalf("postCount = %d, want 0（DryRunでは書き込まない）", ts.postCount)
	}
	if atomic.LoadInt32(&ts.deleteCount) != 0 {
		t.Fatalf("deleteCount = %d, want 0（DryRunでは書き込まない）", ts.deleteCount)
	}
	if result.Added != 1 {
		t.Fatalf("Added(想定) = %d, want 1", result.Added)
	}
	if result.Removed != 1 {
		t.Fatalf("Removed(想定) = %d, want 1", result.Removed)
	}
}

func assertStringSliceEqual(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
