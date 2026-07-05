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
	if result.SourcesHadError || result.AllSourcesFailed || result.AllNotModified {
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

func TestFetchAll_ETagNotModifiedSkipsOnSecondFetch(t *testing.T) {
	const etag = `"v1"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte("example.com\n"))
	}))
	defer srv.Close()

	sources := []config.Source{{Type: "url", URL: srv.URL}}
	st := &state.SourcesState{}

	// 1回目: ETag なし → 200
	first, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertStringSlice(t, first.Domains, []string{"example.com"})

	// 2回目: 前回の ETag を送信 → 304 → スキップ
	second, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !second.AllNotModified {
		t.Fatalf("2回目は AllNotModified=true になるべき: %+v", second)
	}
	if len(second.Domains) != 0 {
		t.Fatalf("304時の Domains は空であるべき: %v", second.Domains)
	}
	if second.SourcesHadError {
		t.Fatalf("304はエラーではない: %+v", second)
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

func TestFetchAll_AllNotModifiedAcrossMultipleSources(t *testing.T) {
	const etag = `"v1"`
	var hits int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte("example.com\n"))
	}))
	defer srv.Close()

	sources := []config.Source{{Type: "url", URL: srv.URL}}
	st := &state.SourcesState{}

	if _, err := FetchAll(context.Background(), newTestClient(), sources, st); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	result, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.AllNotModified {
		t.Fatalf("全ソース304のとき AllNotModified=true になるべき: %+v", result)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("サーバーへのアクセス回数 = %d, want 2", hits)
	}
}

func TestFetchAll_NotModifiedWithPartialFailureIsNotAllNotModified(t *testing.T) {
	const etag = `"v1"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte("example.com\n"))
	}))
	defer srv.Close()

	sources := []config.Source{
		{Type: "url", URL: srv.URL},
		{Type: "file", Path: filepath.Join("testdata", "does-not-exist.txt")},
	}
	st := &state.SourcesState{}

	// 1回目: HTTPソースを200で確立し、ETagを保存する。fileソースは失敗する。
	if _, err := FetchAll(context.Background(), newTestClient(), sources, st); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 2回目: HTTPソースは304（スキップ）だが、fileソースは引き続き失敗する。
	// このとき「304のみ＝変更なし」と誤認識してはならない。SourcesHadError=true
	// である以上、AllNotModified は false のままであるべき（Critical指摘の再発防止）。
	result, err := FetchAll(context.Background(), newTestClient(), sources, st)
	if err != nil {
		t.Fatalf("一部成功時はエラーを返さないはず: %v", err)
	}
	if !result.SourcesHadError {
		t.Fatalf("SourcesHadError=true になるべき: %+v", result)
	}
	if result.AllNotModified {
		t.Fatalf("SourcesHadError=true のとき AllNotModified は false であるべき: %+v", result)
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
