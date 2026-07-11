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
	"time"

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
	blocks           map[string]string // domain -> id
	nextID           int
	postCount        int32
	deleteCount      int32
	getCount         int32
	postFail422      map[string]bool // このドメインへのPOSTは422を返す
	deleteFail404    map[string]bool // このIDへのDELETEは404を返す（既に無い想定）
	rateLimitEnabled bool            // trueのとき、POSTがrateLimitAfter回を超えたら429を返す
	rateLimitAfter   int32           // rateLimitEnabled時、この回数のPOSTまでは成功させる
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
			n := atomic.AddInt32(&s.postCount, 1)
			if s.rateLimitEnabled && n > s.rateLimitAfter {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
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

// TestMastodonApply_RateLimitReturnsPartialSuccessNotError は、追加の途中で
// 429（レート制限）を受けた場合に、Apply がエラーではなく err=nil かつ
// Incomplete=true の部分成功として返すことを確認する再発防止テスト。
// 本番障害では Mastodon の Rack::Attack スロットル（約300req/5分）に阻まれ、
// 429 を致命エラー扱いにしていたため、成功済みの追加分まで捨てて failing に
// 落ちていた（cm.mieux.cc）。
func TestMastodonApply_RateLimitReturnsPartialSuccessNotError(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{})
	ts.rateLimitEnabled = true
	ts.rateLimitAfter = 2 // 3件目のPOSTから429を返す
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains: []string{"a.example", "b.example", "c.example", "d.example", "e.example"},
	})
	if err != nil {
		t.Fatalf("429は部分成功として扱うべき（エラーにしない）: %v", err)
	}
	if !result.Incomplete {
		t.Fatalf("Incomplete = false, want true")
	}
	if result.Added != 2 {
		t.Fatalf("Added = %d, want 2（2件目までは成功、3件目の429で中断）", result.Added)
	}
	if result.Total != 2 {
		t.Fatalf("Total = %d, want 2", result.Total)
	}
}

// TestMastodonApply_MaxAddsPerRunBudgetStopsBeforeRateLimit は、実際に429を
// 受ける前でも WithMastodonMaxAddsPerRun の上限に達したら追加を打ち切り、
// 部分成功として返すことを確認する。
func TestMastodonApply_MaxAddsPerRunBudgetStopsBeforeRateLimit(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{})
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient(),
		WithMastodonMaxAddsPerRun(2))
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains: []string{"a.example", "b.example", "c.example", "d.example", "e.example"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Incomplete {
		t.Fatalf("Incomplete = false, want true")
	}
	if result.Added != 2 {
		t.Fatalf("Added = %d, want 2（上限で打ち切り）", result.Added)
	}
	if got := atomic.LoadInt32(&ts.postCount); got != 2 {
		t.Fatalf("postCount = %d, want 2（上限を超えてPOSTしない）", got)
	}
}

// TestMastodonApply_IncompleteAddSkipsRemovalThisRun は、追加がレート制限で
// 中断したサイクルでは削除を一切試行しないことを確認する。追加漏れが残る
// 状態で削除まで行うと、整合性の判断がさらに複雑になるため。
func TestMastodonApply_IncompleteAddSkipsRemovalThisRun(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{"remove.example": "1"})
	ts.rateLimitEnabled = true
	ts.rateLimitAfter = 0 // 1件目から429
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{"new.example"},
		AllowRemoval: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Incomplete {
		t.Fatalf("Incomplete = false, want true")
	}
	if got := atomic.LoadInt32(&ts.deleteCount); got != 0 {
		t.Fatalf("deleteCount = %d, want 0（追加が中断したサイクルでは削除しない）", got)
	}
}

// TestMastodonApply_RateLimitWithProductionLikeClientDoesNotBlockOnRetry は、
// 本番相当の設定（RETRY_MAX既定に近い3回・WithRetry429(false)）のクライアントを
// 使っても、429を受けた瞬間に（httpclient層でリトライして長時間待つことなく）
// 即座に部分成功として返ることを確認する再発防止テスト。
//
// もし呼び出し側の httpclient.Client が429をリトライする設定のまま渡された
// 場合、Retry-After（本テストでは長めの値）を尊重した待機がターゲット単位の
// デッドラインを超過し、429という事実ではなく context error が addDomain に
// 渡ってしまう（＝本番障害の再発経路）。cmd/emma/main.go の buildProviders が
// Mastodon 用に WithRetry429(false) のクライアントを渡すことで防いでいる
// （このテストはその前提が Provider 側の挙動として正しく機能することを検証する）。
func TestMastodonApply_RateLimitWithProductionLikeClientDoesNotBlockOnRetry(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{})
	ts.rateLimitEnabled = true
	ts.rateLimitAfter = 1 // 2件目のPOSTから429
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Retry-After", "300") // リトライされれば長時間待たされるはずの値
		}
		ts.handler()(w, r)
	}))
	defer srv.Close()

	client := httpclient.New(httpclient.WithMaxRetries(3), httpclient.WithRetry429(false))
	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", client)

	start := time.Now()
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains: []string{"a.example", "b.example", "c.example"},
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("429は部分成功として扱うべき（エラーにしない）: %v", err)
	}
	if !result.Incomplete {
		t.Fatalf("Incomplete = false, want true")
	}
	if result.Added != 1 {
		t.Fatalf("Added = %d, want 1（1件目は成功、2件目の429で中断）", result.Added)
	}
	if got := atomic.LoadInt32(&ts.postCount); got != 2 {
		t.Fatalf("postCount = %d, want 2（429をhttpclient層でリトライしない）", got)
	}
	if elapsed >= 1*time.Second {
		t.Fatalf("elapsed = %v, want well under 1s（Retry-Afterによる待機が発生していない）", elapsed)
	}
}

// TestMastodonApply_RateLimitDuringRemovalReturnsPartialRemovedCount は、
// 追加フェーズは完了したが削除フェーズの途中で429を受けたケースで、
// removeDomain の rateLimited 分岐に実際に到達し、Removed の部分カウントと
// Total 計算が正しいことを確認する。
func TestMastodonApply_RateLimitDuringRemovalReturnsPartialRemovedCount(t *testing.T) {
	ts := newMastodonTestServer(map[string]string{
		"remove-a.example": "1",
		"remove-b.example": "2",
	})
	// mastodonTestServer.rateLimitAfter はPOST専用のため、DELETE側は個別の
	// ハンドラで2件目から429を返す（追加対象は空にし、削除のみを検証する）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			n := atomic.AddInt32(&ts.deleteCount, 1)
			if n > 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			id := r.URL.Path[len("/api/v1/admin/email_domain_blocks/"):]
			for d, existingID := range ts.blocks {
				if existingID == id {
					delete(ts.blocks, d)
					break
				}
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		ts.handler()(w, r)
	}))
	defer srv.Close()

	p := NewMastodonProvider("mastodon-1", srv.URL, "test-token", newTestMastodonClient())
	result, err := p.Apply(context.Background(), ApplyParams{
		Domains:      []string{},
		AllowRemoval: true,
	})
	if err != nil {
		t.Fatalf("429は部分成功として扱うべき（エラーにしない）: %v", err)
	}
	if !result.Incomplete {
		t.Fatalf("Incomplete = false, want true")
	}
	if result.Removed != 1 {
		t.Fatalf("Removed = %d, want 1（1件目は成功、2件目の429で中断）", result.Removed)
	}
	if result.Total != 1 {
		t.Fatalf("Total = %d, want 1（2件中1件のみ削除できた状態）", result.Total)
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
