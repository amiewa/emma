package scheduler

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/notify"
	"github.com/amiewa/emma/internal/provider"
	"github.com/amiewa/emma/internal/safety"
	"github.com/amiewa/emma/internal/state"
)

// stubProvider は scheduler のテスト用に Provider インターフェースを実装する。
type stubProvider struct {
	name string
	typ  string

	mu              sync.Mutex
	readCalls       int
	applyCalls      int
	readErr         error
	readResult      []string
	applyErr        error
	applyResult     *provider.ApplyResult
	lastApplyParams provider.ApplyParams
	readDelay       time.Duration

	concurrent    atomic.Int32
	maxConcurrent atomic.Int32
}

func (p *stubProvider) Name() string { return p.name }
func (p *stubProvider) Type() string { return p.typ }

func (p *stubProvider) Read(ctx context.Context) ([]string, error) {
	cur := p.concurrent.Add(1)
	defer p.concurrent.Add(-1)
	for {
		max := p.maxConcurrent.Load()
		if cur <= max || p.maxConcurrent.CompareAndSwap(max, cur) {
			break
		}
	}

	p.mu.Lock()
	p.readCalls++
	delay := p.readDelay
	err := p.readErr
	result := p.readResult
	p.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return result, err
}

func (p *stubProvider) Apply(ctx context.Context, params provider.ApplyParams) (*provider.ApplyResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.applyCalls++
	p.lastApplyParams = params
	if p.applyErr != nil {
		return nil, p.applyErr
	}
	if p.applyResult != nil {
		return p.applyResult, nil
	}
	return &provider.ApplyResult{Total: len(params.Domains)}, nil
}

func (p *stubProvider) counts() (reads, applies int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.readCalls, p.applyCalls
}

// spyNotifier はテスト用に送信された Event を記録する Notifier。
type spyNotifier struct {
	mu     sync.Mutex
	events []notify.Event
}

func (n *spyNotifier) Notify(ctx context.Context, ev notify.Event) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, ev)
	return nil
}

func (n *spyNotifier) eventTypes() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var types []string
	for _, ev := range n.events {
		types = append(types, ev.EventType)
	}
	return types
}

func writeSourceFile(t *testing.T, domains ...string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "domains.txt")
	content := ""
	for _, d := range domains {
		content += d + "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write source file: %v", err)
	}
	return path
}

func testConfig(sourcePath string, targetNames ...string) *config.Config {
	var targets []config.Target
	for _, n := range targetNames {
		targets = append(targets, config.Target{
			Name:     n,
			Type:     provider.TypeMisskey,
			URL:      "https://" + n + ".example.test",
			TokenEnv: n + "_TOKEN",
		})
	}
	return &config.Config{
		Targets: targets,
		Sources: []config.Source{{Type: "file", Path: sourcePath}},
	}
}

func newTestScheduler(t *testing.T, cfg *config.Config, providers map[string]provider.Provider, notifiers ...notify.Notifier) *Scheduler {
	t.Helper()
	stateStore := state.NewStore(t.TempDir())
	httpClient := httpclient.New(httpclient.WithMaxRetries(0))
	dispatcher := notify.NewDispatcher(nil, notifiers...)
	anomalyCfg := &safety.AnomalyConfig{DecreasePct: 20, IncreasePct: 50, MinCount: 100}
	return New(cfg, stateStore, httpClient, providers, dispatcher, anomalyCfg,
		WithTargetDeadline(5*time.Second))
}

// TestRun_LogsDryRunTargetsAtStartup は、起動時（Run 冒頭）に dry-run 解決される
// ターゲットが1行のWarnログとして明示されることを確認する再発防止テスト。
// 本番障害では Misskey ターゲットが気づかれないまま dry-run に解決されており、
// 書き込みが恒久的にスキップされ続けていた。
func TestRun_LogsDryRunTargetsAtStartup(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	dryRun := true
	cfg := &config.Config{
		Targets: []config.Target{{Name: "t1", Type: provider.TypeMisskey, URL: "https://t1.example.test", TokenEnv: "T1_TOKEN", DryRun: &dryRun}},
		Sources: []config.Source{{Type: "file", Path: src}},
	}
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: []string{"example.com"}}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	stateStore := state.NewStore(t.TempDir())
	httpClient := httpclient.New(httpclient.WithMaxRetries(0))
	dispatcher := notify.NewDispatcher(nil)
	anomalyCfg := &safety.AnomalyConfig{DecreasePct: 20, IncreasePct: 50, MinCount: 100}
	s := New(cfg, stateStore, httpClient, map[string]provider.Provider{"t1": prov}, dispatcher, anomalyCfg,
		WithTargetDeadline(5*time.Second), WithLogger(logger))
	s.interval = 10 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if !strings.Contains(buf.String(), "dry-run") || !strings.Contains(buf.String(), "t1") {
		t.Errorf("expected a startup warning naming the dry-run target t1, got log=%q", buf.String())
	}
}

func TestRun_ExecutesImmediatelyThenTicks(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: []string{"example.com"}}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov})
	s.interval = 20 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Millisecond)
	defer cancel()

	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	reads, _ := prov.counts()
	if reads < 3 {
		t.Errorf("readCalls = %d, want >= 3 (immediate run + ticks)", reads)
	}
}

func TestRun_SkipsTickWhenCycleStillRunning(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{
		name: "t1", typ: provider.TypeMisskey,
		readResult: []string{"example.com"},
		readDelay:  80 * time.Millisecond,
	}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov})
	s.interval = 15 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if got := prov.maxConcurrent.Load(); got > 1 {
		t.Errorf("maxConcurrent Read() calls = %d, want <= 1 (overlapping cycles must be skipped)", got)
	}
}

func TestRun_ReturnsPromptlyOnContextCancel(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: []string{"example.com"}}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov})
	s.interval = 10 * time.Second // 十分に長く、ticker が発火しないようにする

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	// 初回サイクル完了を少し待ってからキャンセルする。
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not return promptly after context cancellation")
	}
}

func TestFirstRun_ForcesDryRunAndDoesNotPersistAppliedCount(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: []string{"example.com"}}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov})

	s.runCycle(context.Background())

	_, applies := prov.counts()
	if applies != 1 {
		t.Fatalf("applyCalls = %d, want 1", applies)
	}
	if !prov.lastApplyParams.DryRun {
		t.Errorf("first run must call Apply with DryRun=true")
	}

	st, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if !st.Initialized {
		t.Errorf("Initialized = false, want true after first (dry) run")
	}
	if st.LastAppliedCount != 0 {
		t.Errorf("LastAppliedCount = %d, want 0 (dry-run must not count as an applied write)", st.LastAppliedCount)
	}
}

func TestProcessTarget_ReadFailureDoesNotCallApply(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readErr: errBoom}
	spy := &spyNotifier{}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov}, spy)

	// 初回はドライラン強制のため、まず1回通常サイクルを回して Initialized=true にする。
	prov.readErr = nil
	prov.readResult = []string{"example.com"}
	s.runCycle(context.Background())
	prov.readErr = errBoom

	s.runCycle(context.Background())

	_, applies := prov.counts()
	if applies != 1 {
		t.Fatalf("applyCalls = %d, want 1 (only from the first successful dry-run cycle; the failing read must not trigger Apply)", applies)
	}
}

// TestFirstRun_EventualSuccessAfterFailingClearsFailingStatusAndNotifies は、
// 初回実行（Initialized=false）が3回連続で読み取り失敗して failing まで悪化した後、
// 4回目でようやく成功した場合に、ok へ復帰し recovered 通知が飛ぶことを確認する。
func TestFirstRun_EventualSuccessAfterFailingClearsFailingStatusAndNotifies(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readErr: errBoom}
	spy := &spyNotifier{}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov}, spy)

	for i := 0; i < 3; i++ {
		s.runCycle(context.Background())
	}
	st, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if st.TargetStatus != state.TargetStatusFailing {
		t.Fatalf("precondition failed: TargetStatus = %q, want %q after 3 consecutive read failures", st.TargetStatus, state.TargetStatusFailing)
	}
	if st.Initialized {
		t.Fatalf("precondition failed: Initialized = true, want false (no successful first run yet)")
	}

	prov.mu.Lock()
	prov.readErr = nil
	prov.readResult = []string{"example.com"}
	prov.mu.Unlock()
	s.runCycle(context.Background())

	got, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if !got.Initialized {
		t.Errorf("Initialized = false, want true after the first successful (dry) run")
	}
	if got.TargetStatus != state.TargetStatusOK {
		t.Errorf("TargetStatus = %q, want %q", got.TargetStatus, state.TargetStatusOK)
	}
	if got.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, want 0", got.ConsecutiveFailures)
	}

	found := false
	for _, ev := range spy.eventTypes() {
		if ev == notify.EventRecovered {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a %q notification, got events=%v", notify.EventRecovered, spy.eventTypes())
	}
}

// TestProcessTarget_SubThresholdFailureDoesNotBaselineAsOK は、まだ通知閾値
// （FAIL_NOTIFY_THRESHOLD、既定3）に達していない読み取り失敗の直後に、
// target_status が空のまま last_notified_status を "ok" として確定させて
// しまわないことを確認する再発防止テスト。空を "ok" とみなして記録すると、
// まだ一度も成功していない（＝健全性未確認の）ターゲットが「確認済みの正常」
// として扱われてしまう。
func TestProcessTarget_SubThresholdFailureDoesNotBaselineAsOK(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readErr: errBoom}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov})

	// 初回実行（ドライラン強制）の読み取りがいきなり失敗するケース。
	s.runCycle(context.Background())

	st, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if st.ConsecutiveFailures != 1 {
		t.Fatalf("ConsecutiveFailures = %d, want 1", st.ConsecutiveFailures)
	}
	if st.TargetStatus != "" {
		t.Errorf("TargetStatus = %q, want \"\" (threshold not yet reached)", st.TargetStatus)
	}
	if st.LastNotifiedStatus != "" {
		t.Errorf("LastNotifiedStatus = %q, want \"\" (must not be baselined as ok on an unconfirmed target)", st.LastNotifiedStatus)
	}
}

// TestProcessTarget_PermanentDryRunStillRecoversFromFailing は、target.dry_run が
// 恒久的に true のターゲットでも、Read/Apply が成功すれば failing から ok へ復帰し
// recovered 通知が飛ぶことを確認する再発防止テスト。dry-run は「実際の書き込みを
// 行わない」設定であり、連続失敗数のリセットや状態復帰を止める理由にはならない
// （ハンドオーバー文書 §5.5「復帰で0リセット」は無条件）。
func TestProcessTarget_PermanentDryRunStillRecoversFromFailing(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	dryRun := true
	cfg := &config.Config{
		Targets: []config.Target{{Name: "t1", Type: provider.TypeMisskey, URL: "https://t1.example.test", TokenEnv: "T1_TOKEN", DryRun: &dryRun}},
		Sources: []config.Source{{Type: "file", Path: src}},
	}
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: []string{"example.com"}}
	spy := &spyNotifier{}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov}, spy)

	// 既に failing まで悪化している既存状態を用意する（初回ガードを回避するため Initialized=true）。
	st := &state.TargetState{
		Initialized: true, LastAppliedCount: 1,
		ConsecutiveFailures: 3, TargetStatus: state.TargetStatusFailing, LastNotifiedStatus: state.TargetStatusFailing,
	}
	if err := s.stateStore.SaveTarget("t1", st); err != nil {
		t.Fatalf("SaveTarget() error = %v", err)
	}

	// 恒久 dry-run のまま Read/Apply が成功する（＝疎通・書き込み双方が健全）。
	s.runCycle(context.Background())

	got, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if got.TargetStatus != state.TargetStatusOK {
		t.Errorf("TargetStatus = %q, want %q (must recover even under permanent dry-run)", got.TargetStatus, state.TargetStatusOK)
	}
	if got.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, want 0", got.ConsecutiveFailures)
	}

	found := false
	for _, ev := range spy.eventTypes() {
		if ev == notify.EventRecovered {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a %q notification, got events=%v", notify.EventRecovered, spy.eventTypes())
	}
}

func TestProcessTarget_410ReadTransitionsToGoneAndNotifies(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: []string{"example.com"}}
	spy := &spyNotifier{}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov}, spy)

	// 初回ドライランで Initialized=true にする。
	s.runCycle(context.Background())

	prov.mu.Lock()
	prov.readErr = &provider.APIError{StatusCode: 410}
	prov.mu.Unlock()

	s.runCycle(context.Background())

	st, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if st.TargetStatus != state.TargetStatusGone {
		t.Errorf("TargetStatus = %q, want %q", st.TargetStatus, state.TargetStatusGone)
	}

	found := false
	for _, ev := range spy.eventTypes() {
		if ev == notify.EventGone {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a %q notification, got events=%v", notify.EventGone, spy.eventTypes())
	}
}

// TestProcessTarget_GoneIsNotDowngradedToFailingByTransientError は、既に gone
// と判定されたターゲットに対し、410 以外の一時エラー（timeout 等）が通知閾値回数
// 発生しても target_status が failing へ格下げされないことを確認する再発防止テスト。
// gone は「叩き続けて復帰（成功）を待つ」恒久的な状態であり、想定されている遷移は
// ok→failing / failing→gone / gone→recovered のみである。
func TestProcessTarget_GoneIsNotDowngradedToFailingByTransientError(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: []string{"example.com"}}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov})

	// 初回ドライランで Initialized=true にした後、410 で gone へ遷移させる。
	s.runCycle(context.Background())
	prov.mu.Lock()
	prov.readErr = &provider.APIError{StatusCode: 410}
	prov.mu.Unlock()
	s.runCycle(context.Background())

	st, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if st.TargetStatus != state.TargetStatusGone {
		t.Fatalf("precondition failed: TargetStatus = %q, want %q", st.TargetStatus, state.TargetStatusGone)
	}

	// gone のまま、410 以外の一時エラーが通知閾値回数連続して発生する。
	prov.mu.Lock()
	prov.readErr = errBoom
	prov.mu.Unlock()
	for i := 0; i < 5; i++ {
		s.runCycle(context.Background())
	}

	got, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if got.TargetStatus != state.TargetStatusGone {
		t.Errorf("TargetStatus = %q, want %q (must not be downgraded to failing by a non-410 error)", got.TargetStatus, state.TargetStatusGone)
	}
}

// TestProcessTarget_NonDryRunRecoversFromFailingWithRealWrite covers the real
// (non-dry-run) write path recovering from failing back to ok: LastSuccessAt and
// LastAppliedCount must be updated (unlike the dry-run recovery path, which
// deliberately leaves them untouched), and a recovered notification must fire.
func TestProcessTarget_NonDryRunRecoversFromFailingWithRealWrite(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1") // dry_run 未指定 = false（実書き込み）
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: []string{"example.com"}}
	spy := &spyNotifier{}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov}, spy)

	// 初回ドライランで Initialized=true にする。
	s.runCycle(context.Background())

	// 通知閾値（既定3）回連続で読み取り失敗させ、failing へ遷移させる。
	prov.mu.Lock()
	prov.readErr = errBoom
	prov.mu.Unlock()
	for i := 0; i < 3; i++ {
		s.runCycle(context.Background())
	}

	pre, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if pre.TargetStatus != state.TargetStatusFailing {
		t.Fatalf("precondition failed: TargetStatus = %q, want %q", pre.TargetStatus, state.TargetStatusFailing)
	}

	// 実際に書き込みが成功する（非dry-run）。
	prov.mu.Lock()
	prov.readErr = nil
	prov.applyResult = &provider.ApplyResult{Total: 42}
	prov.mu.Unlock()
	s.runCycle(context.Background())

	got, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if got.TargetStatus != state.TargetStatusOK {
		t.Errorf("TargetStatus = %q, want %q", got.TargetStatus, state.TargetStatusOK)
	}
	if got.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, want 0", got.ConsecutiveFailures)
	}
	if got.LastAppliedCount != 42 {
		t.Errorf("LastAppliedCount = %d, want 42 (a real write must update it, unlike the dry-run path)", got.LastAppliedCount)
	}
	if got.LastSuccessAt == nil {
		t.Errorf("LastSuccessAt is nil, want set after a real successful write")
	}

	found := false
	for _, ev := range spy.eventTypes() {
		if ev == notify.EventRecovered {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a %q notification, got events=%v", notify.EventRecovered, spy.eventTypes())
	}
}

// TestProcessTarget_IncompleteApplyStaysOKAndPersistsProgress は、Apply が
// レート制限等で一部のみ適用（Incomplete=true, err=nil）を返した場合に、
// failing へ遷移させず ok のまま維持し、LastAppliedCount にはその時点までの
// 進捗（Total）を保存することを確認する再発防止テスト。Mastodon のように
// 1件ずつ書き込む Provider は、レート制限が続く限り全件反映に複数サイクル
// かかるため、途中経過を failing 扱いにしてはならない
// （本番障害: cm.mieux.cc が429で毎回 failing に落ちていた）。
func TestProcessTarget_IncompleteApplyStaysOKAndPersistsProgress(t *testing.T) {
	src := writeSourceFile(t, "example.com")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{
		name: "t1", typ: provider.TypeMastodon,
		readResult:  []string{"example.com"},
		applyResult: &provider.ApplyResult{Added: 250, Total: 250, Incomplete: true},
	}
	spy := &spyNotifier{}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov}, spy)

	// 初回ドライランで Initialized=true にする。
	s.runCycle(context.Background())

	// 実際の（非dry-run）サイクルで、レート制限により一部のみ適用される。
	s.runCycle(context.Background())

	got, err := s.stateStore.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget() error = %v", err)
	}
	if got.TargetStatus != state.TargetStatusOK {
		t.Errorf("TargetStatus = %q, want %q (partial success must not be treated as failing)", got.TargetStatus, state.TargetStatusOK)
	}
	if got.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, want 0", got.ConsecutiveFailures)
	}
	if got.LastAppliedCount != 250 {
		t.Errorf("LastAppliedCount = %d, want 250 (progress so far must be persisted)", got.LastAppliedCount)
	}

	for _, ev := range spy.eventTypes() {
		if ev == notify.EventFailing {
			t.Errorf("unexpected %q notification for a partial success: events=%v", notify.EventFailing, spy.eventTypes())
		}
	}
}

func TestProcessTarget_AnomalyBlockPreventsApply(t *testing.T) {
	// ソースの内容を大きく減らして減少ガードを発火させる。
	src := writeSourceFile(t, "only-one.example")
	cfg := testConfig(src, "t1")
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey, readResult: nil}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov})

	// 前回200件適用済みという既存状態を用意しておく（初回ガードを回避）。
	st := &state.TargetState{Initialized: true, LastAppliedCount: 200, TargetStatus: state.TargetStatusOK, LastNotifiedStatus: state.TargetStatusOK}
	if err := s.stateStore.SaveTarget("t1", st); err != nil {
		t.Fatalf("SaveTarget() error = %v", err)
	}

	s.runCycle(context.Background())

	_, applies := prov.counts()
	if applies != 0 {
		t.Errorf("applyCalls = %d, want 0 (anomaly guard must block the write: 200 -> 1 is a huge decrease)", applies)
	}
}

func TestRunCycle_AllSourcesFailedSkipsAllTargetsAndNotifies(t *testing.T) {
	cfg := &config.Config{
		Targets: []config.Target{{Name: "t1", Type: provider.TypeMisskey, URL: "https://t1.example.test", TokenEnv: "T1_TOKEN"}},
		Sources: []config.Source{{Type: "file", Path: "/no/such/file/should/not/exist.txt"}},
	}
	prov := &stubProvider{name: "t1", typ: provider.TypeMisskey}
	spy := &spyNotifier{}
	s := newTestScheduler(t, cfg, map[string]provider.Provider{"t1": prov}, spy)

	s.runCycle(context.Background())

	reads, applies := prov.counts()
	if reads != 0 || applies != 0 {
		t.Errorf("reads=%d applies=%d, want 0,0 (all-sources-failed must skip every target)", reads, applies)
	}

	found := false
	for _, ev := range spy.eventTypes() {
		if ev == notify.EventSourceError {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a %q notification, got events=%v", notify.EventSourceError, spy.eventTypes())
	}
}

var errBoom = &boomError{}

type boomError struct{}

func (e *boomError) Error() string { return "boom" }
