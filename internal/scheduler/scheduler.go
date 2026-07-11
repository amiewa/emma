// Package scheduler は emma の定期更新ループ（time.Ticker）と
// emailRequiredForSignup の cron 切替（email_required.go）を提供する。
package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/notify"
	"github.com/amiewa/emma/internal/provider"
	"github.com/amiewa/emma/internal/safety"
	"github.com/amiewa/emma/internal/source"
	"github.com/amiewa/emma/internal/state"
)

const (
	defaultIntervalHours    = 24
	defaultTargetDeadlineS  = 300
	defaultFailNotifyThresh = 3
)

// Scheduler は config.yaml の targets[] を逐次処理する定期更新ループを提供する。
type Scheduler struct {
	cfg        *config.Config
	stateStore *state.Store
	httpClient *httpclient.Client
	providers  map[string]provider.Provider
	dispatcher *notify.Dispatcher
	anomalyCfg *safety.AnomalyConfig
	logger     *slog.Logger

	interval            time.Duration
	targetDeadline      time.Duration
	globalAllowRemoval  bool
	globalDryRun        bool
	failNotifyThreshold int

	now func() time.Time

	running atomic.Bool
}

// Option は Scheduler の設定を変更する関数である。
type Option func(*Scheduler)

// WithLogger はログ出力先を設定する。
func WithLogger(l *slog.Logger) Option { return func(s *Scheduler) { s.logger = l } }

// WithInterval は更新サイクルの間隔を設定する（UPDATE_INTERVAL_HOURS 相当）。
func WithInterval(d time.Duration) Option { return func(s *Scheduler) { s.interval = d } }

// WithTargetDeadline はターゲット単位の全体デッドラインを設定する（TARGET_DEADLINE_S 相当）。
func WithTargetDeadline(d time.Duration) Option {
	return func(s *Scheduler) { s.targetDeadline = d }
}

// WithNow は現在時刻取得関数を差し替える（主にテスト用途）。
func WithNow(f func() time.Time) Option { return func(s *Scheduler) { s.now = f } }

// New は Scheduler を構築する。env（UPDATE_INTERVAL_HOURS, TARGET_DEADLINE_S,
// ALLOW_REMOVAL, DRY_RUN, FAIL_NOTIFY_THRESHOLD）から既定値を読み込み、opts で上書きする。
func New(
	cfg *config.Config,
	stateStore *state.Store,
	httpClient *httpclient.Client,
	providers map[string]provider.Provider,
	dispatcher *notify.Dispatcher,
	anomalyCfg *safety.AnomalyConfig,
	opts ...Option,
) *Scheduler {
	s := &Scheduler{
		cfg:                 cfg,
		stateStore:          stateStore,
		httpClient:          httpClient,
		providers:           providers,
		dispatcher:          dispatcher,
		anomalyCfg:          anomalyCfg,
		logger:              slog.Default(),
		interval:            envDurationHours("UPDATE_INTERVAL_HOURS", defaultIntervalHours),
		targetDeadline:      envDurationSeconds("TARGET_DEADLINE_S", defaultTargetDeadlineS),
		globalAllowRemoval:  envBool("ALLOW_REMOVAL", false),
		globalDryRun:        envBool("DRY_RUN", false),
		failNotifyThreshold: envInt("FAIL_NOTIFY_THRESHOLD", defaultFailNotifyThresh),
		now:                 time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Run は起動直後に1回サイクルを実行し、以後 interval ごとに定期実行する。
// ctx がキャンセルされると、実行中のサイクルの完了を待ってから nil を返す
// （猶予時間の強制打ち切りは呼び出し側 cmd/emma/main.go の責務）。
// 前回サイクルが実行中の場合、tick はスキップされる（重複実行防止）。
func (s *Scheduler) Run(ctx context.Context) error {
	s.logDryRunTargets()

	s.running.Store(true)
	s.runCycle(ctx)
	s.running.Store(false)

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if s.running.Load() {
				s.logger.Warn("scheduler: 前回サイクルが実行中のため今回の実行をスキップします")
				continue
			}
			s.running.Store(true)
			s.runCycle(ctx)
			s.running.Store(false)
		}
	}
}

// logDryRunTargets は起動時に dry-run で動作するターゲット（per-target
// dry_run または global DRY_RUN による解決結果）を1行で警告出力する。
// dry-run は「意図した設定」であることも多いが、本番運用で気づかず放置される
// と書き込みが恒久的にスキップされ続けるため、起動のたびに明示する。
func (s *Scheduler) logDryRunTargets() {
	var names []string
	for _, t := range s.cfg.Targets {
		if t.ResolvedDryRun(s.globalDryRun) {
			names = append(names, t.Name)
		}
	}
	if len(names) > 0 {
		s.logger.Warn("scheduler: dry-runで動作するターゲットがあります（書き込みは行われません）", "targets", names)
	}
}

// runCycle は1サイクル分の処理を行う: 全ソース共通の取得を1回行い、
// 各ターゲットを逐次処理する。
func (s *Scheduler) runCycle(ctx context.Context) {
	sourceState, err := s.stateStore.LoadSources()
	if err != nil {
		s.logger.Error("scheduler: ソース状態の読み込みに失敗しました", "error", err)
		return
	}

	fetchResult, err := source.FetchAll(ctx, s.httpClient, s.cfg.Sources, sourceState)
	if err != nil || fetchResult.AllSourcesFailed {
		s.logger.Error("scheduler: 全ソースの取得に失敗しました。このサイクルは中止します（既存の設定は維持されます）", "error", err)
		s.notifyEvent(ctx, "(sources)", notify.EventSourceError, "全ソースの取得に失敗しました。このサイクルは中止します", 0)
		return
	}

	if err := s.stateStore.SaveSources(sourceState); err != nil {
		s.logger.Error("scheduler: ソース状態の保存に失敗しました", "error", err)
	}

	if fetchResult.AllNotModified {
		s.logger.Info("scheduler: 全ソースが未更新のため、このサイクルはスキップします")
		return
	}

	if fetchResult.SourcesHadError {
		s.logger.Warn("scheduler: 一部ソースの取得に失敗しました。削除を抑制して継続します")
		s.notifyEvent(ctx, "(sources)", notify.EventSourceError, "一部ソースの取得に失敗しました（削除を抑制して継続）", 0)
	}

	for _, target := range s.cfg.Targets {
		if ctx.Err() != nil {
			s.logger.Warn("scheduler: シャットダウンのため残りのターゲット処理を中断します")
			return
		}
		s.processTarget(ctx, target, fetchResult)
	}
}

// processTarget は1つのターゲットに対する読み取り・急変ガード・適用・状態更新・
// 通知判定を行う。ターゲット単位の全体デッドライン（TARGET_DEADLINE_S）を設定する。
func (s *Scheduler) processTarget(ctx context.Context, target config.Target, fetchResult *source.FetchResult) {
	tctx, cancel := context.WithTimeout(ctx, s.targetDeadline)
	defer cancel()

	logger := s.logger.With("target", target.Name)

	st, err := s.stateStore.LoadTarget(target.Name)
	if err != nil {
		logger.Error("scheduler: ターゲット状態の読み込みに失敗しました", "error", err)
		return
	}

	prov, ok := s.providers[target.Name]
	if !ok {
		logger.Error("scheduler: providerが登録されていません")
		return
	}

	merged := mergeDomains(fetchResult.Domains, s.cfg.ManualDomains, target.ManualDomains)

	if safety.IsFirstRun(st) {
		s.handleFirstRun(tctx, ctx, target, prov, st, merged, fetchResult, logger)
		return
	}

	// Misskey の Apply は全件上書き方式のため、Apply 直前に Read が成功していることが
	// 安全上の前提となる（Provider インターフェースの契約）。読み取りに失敗した場合、
	// 絶対に Apply を呼び出してはならない。
	if _, err := prov.Read(tctx); err != nil {
		logger.Error("scheduler: 読み取りに失敗しました。書き込みは行いません", "error", err)
		s.recordFailure(ctx, target.Name, st, err, logger)
		return
	}

	anomaly := s.anomalyCfg.Check(st.LastAppliedCount, len(merged), st.ConsecutiveFailures > 0)
	switch anomaly.Action {
	case safety.AnomalyBlock:
		logger.Error("scheduler: 急変ガードにより書き込みを中止します", "message", anomaly.Message)
		s.notifyEvent(ctx, target.Name, notify.EventAnomaly, anomaly.Message, len(merged))
		return
	case safety.AnomalyWarn:
		logger.Warn("scheduler: 急変ガード警告（書き込みは続行します）", "message", anomaly.Message)
		s.notifyEvent(ctx, target.Name, notify.EventAnomaly, anomaly.Message, len(merged))
	}

	dryRun := target.ResolvedDryRun(s.globalDryRun)
	allowRemoval := target.ResolvedAllowRemoval(s.globalAllowRemoval)

	result, err := prov.Apply(tctx, provider.ApplyParams{
		Domains:         merged,
		AllowRemoval:    allowRemoval,
		DryRun:          dryRun,
		SourcesHadError: fetchResult.SourcesHadError,
	})
	if err != nil {
		logger.Error("scheduler: 書き込みに失敗しました", "error", err)
		s.recordFailure(ctx, target.Name, st, err, logger)
		return
	}

	now := s.now()
	st.LastRunAt = &now

	// Read/Apply が成功した時点で、この試行に関しては疎通・書き込み双方が健全と
	// 確認できている。dry-run はあくまで「実際の書き込みを行わない」設定であり、
	// 連続失敗数のリセットや target_status の ok への復帰・通知判定を止める理由には
	// ならない（§5.5「復帰で0リセット」は無条件）。これを怠ると、dry_run を
	// 恒久的に有効にしているターゲットが一度 failing/gone に陥った場合、以後
	// どれだけ健全に動作しても二度と ok に戻らず recovered 通知も送られなくなる。
	st.ConsecutiveFailures = 0
	st.TargetStatus = state.TargetStatusOK

	if dryRun {
		logger.Warn("scheduler: dry-runのため書き込みは行っていません",
			"would_add", result.Added, "would_remove", result.Removed, "would_total", result.Total)
		if err := s.stateStore.SaveTarget(target.Name, st); err != nil {
			logger.Error("scheduler: 状態保存に失敗しました", "error", err)
		}
		s.checkAndNotify(ctx, target.Name, st)
		return
	}

	st.Initialized = true
	st.LastSuccessAt = &now
	st.LastAppliedCount = result.Total
	if err := s.stateStore.SaveTarget(target.Name, st); err != nil {
		logger.Error("scheduler: 状態保存に失敗しました", "error", err)
	}

	if result.Incomplete {
		// レート制限や1サイクルあたりの上限で全件は反映しきれなかったが、
		// ここまでの分は正常に書き込めている。failing 扱いにはせず、
		// 次サイクルで残りが継続処理されることをログで明示する。
		logger.Warn("scheduler: 一部のみ適用しました（レート制限等。次サイクルで継続。failing扱いにはしません）",
			"added", result.Added, "removed", result.Removed, "skipped", result.Skipped, "total", result.Total)
	} else {
		logger.Info("scheduler: 適用しました",
			"added", result.Added, "removed", result.Removed, "skipped", result.Skipped, "total", result.Total)
	}
	s.checkAndNotify(ctx, target.Name, st)
}

// handleFirstRun は初回実行時にドライランを強制する。書き込みは行わず、差分を
// ログ出力するのみで Initialized=true に更新して state を保存する。
// notifyCtx は通知送信用の（processTarget から渡された、ターゲットデッドラインに
// 縛られない）親コンテキストである。
func (s *Scheduler) handleFirstRun(
	tctx, notifyCtx context.Context,
	target config.Target,
	prov provider.Provider,
	st *state.TargetState,
	merged []string,
	fetchResult *source.FetchResult,
	logger *slog.Logger,
) {
	logger.Info("scheduler: 初回実行のためドライランを強制します（書き込みは行いません）")

	if _, err := prov.Read(tctx); err != nil {
		logger.Error("scheduler: 初回実行の読み取りに失敗しました", "error", err)
		s.recordFailure(notifyCtx, target.Name, st, err, logger)
		return
	}

	allowRemoval := target.ResolvedAllowRemoval(s.globalAllowRemoval)
	result, err := prov.Apply(tctx, provider.ApplyParams{
		Domains:         merged,
		AllowRemoval:    allowRemoval,
		DryRun:          true,
		SourcesHadError: fetchResult.SourcesHadError,
	})
	if err != nil {
		logger.Error("scheduler: 初回実行の差分計算に失敗しました", "error", err)
		s.recordFailure(notifyCtx, target.Name, st, err, logger)
		return
	}

	logger.Info("scheduler: 初回ドライラン差分",
		"would_add", result.Added, "would_remove", result.Removed, "would_total", result.Total)

	now := s.now()
	st.Initialized = true
	st.LastRunAt = &now
	// Read/Apply が成功したため、初回実行より前に蓄積していた失敗（サブ閾値の
	// 連続失敗や failing/gone 遷移）があればここで解消する。processTarget の
	// 成功パスと同じ理由（§5.5「復帰で0リセット」は無条件）による。
	st.ConsecutiveFailures = 0
	st.TargetStatus = state.TargetStatusOK
	if err := s.stateStore.SaveTarget(target.Name, st); err != nil {
		logger.Error("scheduler: 状態保存に失敗しました", "error", err)
	}
	s.checkAndNotify(notifyCtx, target.Name, st)
}

// recordFailure は読み取り/書き込み失敗を state に反映する。410 Gone を検知した
// 場合は target_status を gone に遷移させ、それ以外は連続失敗数を加算し、閾値到達で
// failing に遷移させる。
//
// gone は「叩き続けて復帰（成功）を待つ」恒久的な状態であり（§5.6）、状態遷移として
// 想定されているのは ok→failing / failing→gone / gone→recovered のみである。
// 既に gone のターゲットに、410 以外の一時エラー（timeout 等）が閾値回数発生しても
// failing へ格下げしない（想定外の遷移で誤った failing 通知が飛ぶことを防ぐ）。
func (s *Scheduler) recordFailure(ctx context.Context, targetName string, st *state.TargetState, err error, logger *slog.Logger) {
	now := s.now()
	st.LastRunAt = &now

	var apiErr *provider.APIError
	switch {
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusGone:
		st.TargetStatus = state.TargetStatusGone
	case st.TargetStatus == state.TargetStatusGone:
		st.ConsecutiveFailures++
	default:
		st.ConsecutiveFailures++
		if st.ConsecutiveFailures >= s.failNotifyThreshold {
			st.TargetStatus = state.TargetStatusFailing
		}
	}

	if err := s.stateStore.SaveTarget(targetName, st); err != nil {
		logger.Error("scheduler: 状態保存に失敗しました", "error", err)
	}
	s.checkAndNotify(ctx, targetName, st)
}

// checkAndNotify は target_status の変化を検知し、変化があれば通知を試行する。
// 1チャンネルでも送信に成功した場合のみ last_notified_status を前進させる
// （全チャンネル失敗時は次サイクルで再試行）。
//
// TargetStatus が空（まだ ok/failing/gone のいずれにも確定していない。例:
// 連続失敗数が通知閾値未満、あるいは初回実行の読み取りが失敗して終わった直後）の
// 場合は、確定した状態が無いため何もしない。ここで空を "ok" とみなして
// last_notified_status に記録してしまうと、実際にはまだ健全性が確認できていない
// ターゲットが「確認済みの正常」として扱われてしまう。
//
// まだ一度も通知していない状態（LastNotifiedStatus が空）から ok への遷移は
// 「復帰」ではなく初回のベースライン確立のため、通知は送らずに記録のみ行う。
func (s *Scheduler) checkAndNotify(ctx context.Context, targetName string, st *state.TargetState) {
	if st.TargetStatus == "" {
		return
	}
	if st.TargetStatus == st.LastNotifiedStatus {
		return
	}

	if st.LastNotifiedStatus == "" && st.TargetStatus == state.TargetStatusOK {
		st.LastNotifiedStatus = st.TargetStatus
		now := s.now()
		st.LastNotifiedAt = &now
		if err := s.stateStore.SaveTarget(targetName, st); err != nil {
			s.logger.Error("scheduler: 通知状態の保存に失敗しました", "target", targetName, "error", err)
		}
		return
	}

	ev := notify.Event{
		TargetName: targetName,
		EventType:  mapStatusToEventType(st.LastNotifiedStatus, st.TargetStatus),
		Count:      st.LastAppliedCount,
		Timestamp:  s.now(),
	}

	if s.dispatcher.Dispatch(ctx, ev) {
		st.LastNotifiedStatus = st.TargetStatus
		now := s.now()
		st.LastNotifiedAt = &now
		if err := s.stateStore.SaveTarget(targetName, st); err != nil {
			s.logger.Error("scheduler: 通知状態の保存に失敗しました", "target", targetName, "error", err)
		}
	}
}

// notifyEvent は state に紐付かない一時的イベント（source_error/anomaly）を
// best-effort で通知する。失敗しても状態は持たず、条件が再度成立すれば次サイクルで
// 再度呼ばれる。
func (s *Scheduler) notifyEvent(ctx context.Context, targetName, eventType, message string, count int) {
	s.dispatcher.Dispatch(ctx, notify.Event{
		TargetName: targetName,
		EventType:  eventType,
		Message:    message,
		Count:      count,
		Timestamp:  s.now(),
	})
}

// mapStatusToEventType は状態遷移からイベント種別を導出する。
// 呼び出し元（checkAndNotify）で oldStatus != newStatus であることを保証済み。
func mapStatusToEventType(oldStatus, newStatus string) string {
	switch newStatus {
	case state.TargetStatusGone:
		return notify.EventGone
	case state.TargetStatusFailing:
		return notify.EventFailing
	default: // ok への遷移。oldStatus は failing/gone のいずれか（ok→ok は呼ばれない）
		_ = oldStatus
		return notify.EventRecovered
	}
}

// mergeDomains は source ∪ global_manual ∪ target_manual を統合し、
// internal/source の正規化パイプライン（lowercase・バリデーション・重複排除・ソート）を
// 通す。manual_domains は config の生文字列のため、source.Normalize で他の
// ドメインと同じ検証・正規化を受けさせる。
func mergeDomains(sourceDomains, globalManual, targetManual []string) []string {
	all := make([]string, 0, len(sourceDomains)+len(globalManual)+len(targetManual))
	all = append(all, sourceDomains...)
	all = append(all, globalManual...)
	all = append(all, targetManual...)
	return source.Normalize(strings.Join(all, "\n"))
}
