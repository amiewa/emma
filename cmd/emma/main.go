// Command emma は Misskey/Mastodon の禁止メールドメインリストを自動更新する常駐ツールである。
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	// distroless イメージには /usr/share/zoneinfo が無いため、TZ 環境変数
	// （例: Asia/Tokyo）を解決できるようタイムゾーンデータをバイナリに埋め込む。
	_ "time/tzdata"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/notify"
	"github.com/amiewa/emma/internal/provider"
	"github.com/amiewa/emma/internal/safety"
	"github.com/amiewa/emma/internal/scheduler"
	"github.com/amiewa/emma/internal/state"
	"github.com/robfig/cron/v3"
)

// shutdownGrace は SIGTERM/SIGINT 受信後、実行中サイクルの完了を待つ最大時間である
// （Docker のデフォルト stop timeout と一致。§7.3）。
const shutdownGrace = 30 * time.Second

func main() {
	configPath := flag.String("config", "", "path to config.yaml")
	flag.Parse()

	config.SetupLogger()

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("config load failed", "error", err)
		os.Exit(1)
	}

	stateDir := os.Getenv("STATE_DIR")
	if stateDir == "" {
		stateDir = "./state"
	}
	stateStore := state.NewStore(stateDir)

	httpClient := httpclient.New(httpclient.EnvOptions()...)
	// 通知は best-effort のためメインジョブ用より控えめなリトライ回数にする
	// （internal/notify のパッケージ doc 参照）。
	notifyClient := httpclient.New(append(httpclient.EnvOptions(), httpclient.WithMaxRetries(1))...)

	providers := buildProviders(cfg, httpClient)
	dispatcher := buildDispatcher(cfg, notifyClient)
	anomalyCfg := safety.NewAnomalyConfig()

	sched := scheduler.New(cfg, stateStore, httpClient, providers, dispatcher, anomalyCfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	cronRunner := cron.New()
	if err := sched.SetupEmailRequiredCrons(cronRunner); err != nil {
		slog.Error("email_required cronの設定に失敗しました", "error", err)
		os.Exit(1)
	}
	cronRunner.Start()

	schedErr, forced := runWithGracefulShutdown(ctx, sched, cronRunner, shutdownGrace)
	if forced {
		slog.Error("scheduler: シャットダウンが猶予時間内に完了しなかったため強制終了します", "grace", shutdownGrace)
		os.Exit(1)
	}
	if schedErr != nil {
		slog.Error("scheduler error", "error", schedErr)
		os.Exit(1)
	}

	slog.Info("shutdown complete")
}

// scheduleRunner は *scheduler.Scheduler の Run を抽象化する（テスト用途）。
type scheduleRunner interface {
	Run(ctx context.Context) error
}

// cronStopper は *cron.Cron の Stop を抽象化する（テスト用途）。
type cronStopper interface {
	Stop() context.Context
}

// runWithGracefulShutdown は sched.Run を実行し、ctx がキャンセルされた後は
// 実行中サイクルの完了と cronRunner の停止（email_required の cron ジョブは
// 対象デッドライン、既定 TARGET_DEADLINE_S=300秒、を持つため長時間残る可能性が
// ある）を*並行して*単一の grace 予算内で待つ。逐次に待つと最悪 2*grace かかり、
// Docker の stop_grace_period（既定 grace と一致させる想定）を超過して SIGKILL
// されるおそれがあるため、必ず単一の grace でバウンドする。超過した場合 forced=true
// を返し、呼び出し元は強制終了すべきである。
func runWithGracefulShutdown(ctx context.Context, sched scheduleRunner, cronRunner cronStopper, grace time.Duration) (schedErr error, forced bool) {
	runErr := make(chan error, 1)
	go func() { runErr <- sched.Run(ctx) }()

	select {
	case schedErr = <-runErr:
		// ctx キャンセルなしで Run が終了（現状の実装では発生しない想定だが将来のため）。
		return waitCronStop(cronRunner, grace, schedErr)
	case <-ctx.Done():
	}

	timeout := time.After(grace)
	cronDone := cronRunner.Stop().Done()
	schedDone, cronStopped := false, false
	for !schedDone || !cronStopped {
		select {
		case schedErr = <-runErr:
			schedDone = true
		case <-cronDone:
			cronStopped = true
		case <-timeout:
			return schedErr, true
		}
	}
	return schedErr, false
}

// waitCronStop は cronRunner の停止のみを最大 grace 秒待つ。
func waitCronStop(cronRunner cronStopper, grace time.Duration, schedErr error) (error, bool) {
	select {
	case <-cronRunner.Stop().Done():
		return schedErr, false
	case <-time.After(grace):
		return schedErr, true
	}
}

// buildProviders は config.yaml の targets[] から Provider を構築する。
// トークンは token_env が指す環境変数から解決する（config にトークンを直書きしない）。
//
// Mastodon には httpClient とは別に、429 (Too Many Requests) をリトライしない
// 専用クライアントを渡す。Mastodon Provider は1ドメイン1POSTで書き込むため、
// レート制限を独自の予算制御・サイクル跨ぎの再試行（provider.Apply の
// Incomplete）で処理する設計であり、httpclient 層で429をさらにリトライ
// （Retry-After 尊重、最大5分×maxRetries回）すると、その待機中に
// ターゲット単位のデッドライン（TARGET_DEADLINE_S）を超過して context error
// になり得る。その場合429という事実が呼び出し側から見えなくなり、
// せっかく成功していた分まで failing 扱いにされてしまう
// （§本番障害の再発経路のため、明示的に無効化する）。
func buildProviders(cfg *config.Config, httpClient *httpclient.Client) map[string]provider.Provider {
	mastodonClient := httpclient.New(append(httpclient.EnvOptions(), httpclient.WithRetry429(false))...)

	providers := make(map[string]provider.Provider, len(cfg.Targets))
	for _, t := range cfg.Targets {
		token := os.Getenv(t.TokenEnv)
		switch t.Type {
		case provider.TypeMisskey:
			providers[t.Name] = provider.NewMisskeyProvider(t.Name, t.URL, token, httpClient)
		case provider.TypeMastodon:
			providers[t.Name] = provider.NewMastodonProvider(t.Name, t.URL, token, mastodonClient, provider.MastodonEnvOptions()...)
		}
	}
	return providers
}

// buildDispatcher は config.yaml の notify 設定から Dispatcher を構築する。
// notify が未指定、または各チャンネルが enabled=false の場合はそのチャンネルを含めない
// （Dispatcher.Dispatch は通知先0件のとき常に成功扱いを返す）。
func buildDispatcher(cfg *config.Config, notifyClient *httpclient.Client) *notify.Dispatcher {
	var notifiers []notify.Notifier

	if cfg.Notify != nil {
		if d := cfg.Notify.Discord; d != nil && d.Enabled {
			notifiers = append(notifiers, notify.NewDiscordNotifier(os.Getenv(d.WebhookURLEnv), notifyClient))
		}
		if f := cfg.Notify.Fediverse; f != nil && f.Enabled {
			notifiers = append(notifiers, notify.NewFediverseNotifier(f.Type, f.URL, os.Getenv(f.TokenEnv), notifyClient))
		}
	}

	dispatcher := notify.NewDispatcher(slog.Default(), notifiers...)
	if cfg.Notify != nil && len(cfg.Notify.Events) > 0 {
		dispatcher.AllowEvents(cfg.Notify.Events...)
	}
	return dispatcher
}
