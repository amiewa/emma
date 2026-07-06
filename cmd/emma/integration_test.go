package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/safety"
	"github.com/amiewa/emma/internal/scheduler"
	"github.com/amiewa/emma/internal/state"
)

// TestIntegration_OneCycleAppliesToRealMisskeyAndMastodonProviders は、
// internal/config・internal/source・internal/provider（Misskey/Mastodon 実装）・
// internal/scheduler・internal/notify を実際に組み合わせて1サイクル通す結合テスト。
// スタブではなく本物の Provider 実装を httptest モックサーバーに向けて動作させる
// （ROADMAP Step 10「全パッケージの結合テスト」に対応）。
func TestIntegration_OneCycleAppliesToRealMisskeyAndMastodonProviders(t *testing.T) {
	// --- Misskey モックサーバー ---
	var misskeyUpdateBody atomic.Pointer[map[string]any]
	misskeySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/admin/meta":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"bannedEmailDomains": []string{}})
		case "/api/admin/update-meta":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			misskeyUpdateBody.Store(&body)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("misskey: unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer misskeySrv.Close()

	// --- Mastodon モックサーバー ---
	var mastodonAddedDomains []string
	var mastodonMu sync.Mutex
	mastodonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/email_domain_blocks":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]string{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/email_domain_blocks":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mastodonMu.Lock()
			mastodonAddedDomains = append(mastodonAddedDomains, body["domain"])
			mastodonMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "1", "domain": body["domain"]})
		default:
			t.Errorf("mastodon: unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mastodonSrv.Close()

	// --- ソースファイル ---
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "domains.txt")
	if err := os.WriteFile(sourcePath, []byte("spam1.example\nspam2.example\n"), 0o644); err != nil {
		t.Fatalf("failed to write source file: %v", err)
	}

	t.Setenv("IT_MISSKEY_TOKEN", "misskey-secret")
	t.Setenv("IT_MASTODON_TOKEN", "mastodon-secret")

	// AllowRemoval は既定 false のまま（add-only）。この結合テストは初回適用
	// （prevCount=0 → 新規追加のみ）だけを検証しており、削除ロジックは対象外。
	cfg := &config.Config{
		Targets: []config.Target{
			{Name: "misskey-1", Type: "misskey", URL: misskeySrv.URL, TokenEnv: "IT_MISSKEY_TOKEN"},
			{Name: "mastodon-1", Type: "mastodon", URL: mastodonSrv.URL, TokenEnv: "IT_MASTODON_TOKEN"},
		},
		Sources: []config.Source{{Type: "file", Path: sourcePath}},
	}

	stateStore := state.NewStore(t.TempDir())
	// 初回ガードを回避し、実際の書き込みパスを検証するため既に Initialized=true の
	// 状態を用意しておく（初回ドライラン自体は scheduler パッケージで別途テスト済み）。
	for _, name := range []string{"misskey-1", "mastodon-1"} {
		st := &state.TargetState{
			Initialized: true, TargetStatus: state.TargetStatusOK, LastNotifiedStatus: state.TargetStatusOK,
		}
		if err := stateStore.SaveTarget(name, st); err != nil {
			t.Fatalf("SaveTarget(%s) error = %v", name, err)
		}
	}

	httpClient := httpclient.New(httpclient.WithMaxRetries(0))
	providers := buildProviders(cfg, httpClient)
	dispatcher := buildDispatcher(cfg, httpClient)
	anomalyCfg := safety.NewAnomalyConfig()

	sched := scheduler.New(cfg, stateStore, httpClient, providers, dispatcher, anomalyCfg,
		scheduler.WithInterval(time.Hour), scheduler.WithTargetDeadline(5*time.Second))

	// scheduler.Run は次回 tick か ctx キャンセルまでブロックし続けるため、固定時間
	// スリープではなく状態ファイル（stateStore.LoadTarget）をポーリングして打ち切る。
	//
	// 重要: モックサーバーのハンドラ内で更新される変数（misskeyUpdateBody /
	// mastodonAddedDomains）を監視して cancel() してはならない。ハンドラは
	// レスポンスを書く「前」にそれらを更新するため、クライアント側
	// （internal/provider の Apply）がまだレスポンスを読み切っていないタイミングで
	// ctx をキャンセルしてしまい、進行中の HTTP リクエストが context canceled で
	// 中断されるレースが生じる（実測で約2割の頻度で再現した）。状態ファイルへの
	// 書き込みは Apply が完全に復帰した後にのみ行われるため、これをポーリング対象に
	// することでクライアント側の完了を確実に待ってから cancel する。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- sched.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		done := true
		for _, name := range []string{"misskey-1", "mastodon-1"} {
			st, err := stateStore.LoadTarget(name)
			if err != nil {
				t.Fatalf("LoadTarget(%s) error = %v", name, err)
			}
			if st.LastAppliedCount != 2 {
				done = false
				break
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the first cycle to write to both providers")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()

	if err := <-runDone; err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	// --- Misskey: update-meta が2ドメインで呼ばれたことを確認 ---
	body := misskeyUpdateBody.Load()
	if body == nil {
		t.Fatal("misskey update-meta was never called")
	}
	domains, _ := (*body)["bannedEmailDomains"].([]any)
	if len(domains) != 2 {
		t.Errorf("misskey bannedEmailDomains = %v, want 2 entries", domains)
	}

	// --- Mastodon: 2ドメイン分の POST が発行されたことを確認 ---
	mastodonMu.Lock()
	gotMastodon := append([]string(nil), mastodonAddedDomains...)
	mastodonMu.Unlock()
	if len(gotMastodon) != 2 {
		t.Errorf("mastodon added domains = %v, want 2 entries", gotMastodon)
	}

	// --- 状態ファイルが実際の適用件数を反映していることを確認 ---
	for _, name := range []string{"misskey-1", "mastodon-1"} {
		st, err := stateStore.LoadTarget(name)
		if err != nil {
			t.Fatalf("LoadTarget(%s) error = %v", name, err)
		}
		if st.LastAppliedCount != 2 {
			t.Errorf("%s: LastAppliedCount = %d, want 2", name, st.LastAppliedCount)
		}
		if st.TargetStatus != state.TargetStatusOK {
			t.Errorf("%s: TargetStatus = %q, want %q", name, st.TargetStatus, state.TargetStatusOK)
		}
	}
}
