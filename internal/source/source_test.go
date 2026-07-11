package source

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/state"
)

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("testdataの読み込みに失敗しました: %v", err)
	}
	return string(data)
}

func newTestClient() *httpclient.Client {
	return httpclient.New(httpclient.WithMaxRetries(0))
}

func TestFetchAll_HTTPSourceSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"abc123"`)
		_, _ = w.Write([]byte("example.com\nmailinator.com\n"))
	}))
	defer srv.Close()

	sources := []config.Source{{Type: "url", URL: srv.URL}}
	st := &state.SourcesState{}

	result, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertStringSlice(t, result.Domains, []string{"example.com", "mailinator.com"})
	if result.SourcesHadError || result.AllSourcesFailed {
		t.Fatalf("unexpected flags: %+v", result)
	}

	entry, ok := st.Sources[srv.URL]
	if !ok {
		t.Fatalf("sourceState に ETag が保存されていない")
	}
	if entry.ETag != `"abc123"` {
		t.Fatalf("ETag = %q, want %q", entry.ETag, `"abc123"`)
	}
	if entry.LastCount != 2 {
		t.Fatalf("LastCount = %d, want 2", entry.LastCount)
	}
	if entry.LastFetchedAt == nil {
		t.Fatalf("LastFetchedAt が設定されていない")
	}
}

// TestFetchAll_NoConditionalGETAndFullFetchEveryCycle は、emma がドメイン
// リスト本体を state に保存しないため、条件付き GET を送ってはならないことを
// 検証する回帰テストである。過去に If-None-Match を送信し 304 を「寄与ゼロ」
// として扱っていたことで、上流が変更なし（304）を返し続けるだけで統合結果が
// 実質空に近い値へ崩壊し、misskey（全件上書き方式）で急変ガードが誤発火する
// 実運用障害が発生した。
func TestFetchAll_NoConditionalGETAndFullFetchEveryCycle(t *testing.T) {
	const etag = `"v1"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			t.Errorf("If-None-Match ヘッダは送信されないはず: %q", r.Header.Get("If-None-Match"))
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte("example.com\n"))
	}))
	defer srv.Close()

	sources := []config.Source{{Type: "url", URL: srv.URL}}
	st := &state.SourcesState{}

	// 1回目
	first, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertStringSlice(t, first.Domains, []string{"example.com"})

	// 2回目: 前回と同じ ETag をサーバが返しても、条件付き GET を送らないため
	// 常に全件取得できる（寄与がゼロに落ちない）。
	second, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertStringSlice(t, second.Domains, []string{"example.com"})
	if second.SourcesHadError {
		t.Fatalf("unexpected error flag: %+v", second)
	}
}

func TestFetchAll_FileSource(t *testing.T) {
	sources := []config.Source{{Type: "file", Path: filepath.Join("testdata", "domains_clean.txt")}}
	st := &state.SourcesState{}

	result, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"10minutemail.example", "disposable.example", "mailinator.com", "tempmail.example.org"}
	assertStringSlice(t, result.Domains, want)

	if len(st.Sources) != 0 {
		t.Fatalf("file ソースは sourceState に記録されないはず: %+v", st.Sources)
	}
}

func TestFetchAll_PartialFailureContinuesWithSourcesHadError(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("example.com\n"))
	}))
	defer ok.Close()

	sources := []config.Source{
		{Type: "url", URL: ok.URL},
		{Type: "file", Path: filepath.Join("testdata", "does-not-exist.txt")},
	}
	st := &state.SourcesState{}

	result, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("一部成功時はエラーを返さないはず: %v", err)
	}
	assertStringSlice(t, result.Domains, []string{"example.com"})
	if !result.SourcesHadError {
		t.Fatalf("SourcesHadError=true になるべき: %+v", result)
	}
	if result.AllSourcesFailed {
		t.Fatalf("AllSourcesFailed=false になるべき: %+v", result)
	}
}

func TestFetchAll_AllSourcesFailedReturnsError(t *testing.T) {
	sources := []config.Source{
		{Type: "file", Path: filepath.Join("testdata", "does-not-exist-1.txt")},
		{Type: "file", Path: filepath.Join("testdata", "does-not-exist-2.txt")},
	}
	st := &state.SourcesState{}

	result, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err == nil {
		t.Fatalf("全滅時はエラーを返すべき")
	}
	if !result.AllSourcesFailed {
		t.Fatalf("AllSourcesFailed=true になるべき: %+v", result)
	}
	if len(result.Domains) != 0 {
		t.Fatalf("全滅時に Domains は空であるべき（既存維持のため書き込み側は無視すること）: %v", result.Domains)
	}
}

// TestFetchAll_RepeatedCyclesAlwaysFullyFetchEachSource は、上流が同じ ETag を
// 返し続ける（＝コンテンツ無変更）状況でも、emma が毎サイクル無条件 GET で
// 全件取得し続けることを検証する。旧実装は条件付き GET により2回目以降が
// 304 スキップとなり、複数サイクルを跨いだ後の統合結果が空へ収束していた。
func TestFetchAll_RepeatedCyclesAlwaysFullyFetchEachSource(t *testing.T) {
	const etag = `"v1"`
	var hits int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.Header.Get("If-None-Match") != "" {
			t.Errorf("If-None-Match ヘッダは送信されないはず: %q", r.Header.Get("If-None-Match"))
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte("example.com\n"))
	}))
	defer srv.Close()

	sources := []config.Source{{Type: "url", URL: srv.URL}}
	st := &state.SourcesState{}

	const cycles = 3
	for i := 0; i < cycles; i++ {
		result, err := FetchAll(context.Background(), newTestClient(), sources, st)
		if err != nil {
			t.Fatalf("cycle %d: unexpected error: %v", i, err)
		}
		assertStringSlice(t, result.Domains, []string{"example.com"})
	}
	if got := atomic.LoadInt32(&hits); got != cycles {
		t.Fatalf("サーバーへのアクセス回数 = %d, want %d", got, cycles)
	}
}

func TestFetchAll_HTTPErrorStatusIsTreatedAsFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	fileSrc := filepath.Join("testdata", "domains_clean.txt")
	sources := []config.Source{
		{Type: "url", URL: srv.URL},
		{Type: "file", Path: fileSrc},
	}
	st := &state.SourcesState{}

	result, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("一部成功時はエラーを返さないはず: %v", err)
	}
	if !result.SourcesHadError {
		t.Fatalf("SourcesHadError=true になるべき: %+v", result)
	}
	if len(result.Domains) == 0 {
		t.Fatalf("file ソースの結果は反映されるべき: %+v", result)
	}
}
