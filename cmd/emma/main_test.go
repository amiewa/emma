package main

import (
	"context"
	"testing"
	"time"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/provider"
)

func TestBuildProviders(t *testing.T) {
	t.Setenv("MISSKEY_TOKEN", "misskey-secret")
	t.Setenv("MASTODON_TOKEN", "mastodon-secret")

	cfg := &config.Config{
		Targets: []config.Target{
			{Name: "misskey-1", Type: provider.TypeMisskey, URL: "https://misskey.example", TokenEnv: "MISSKEY_TOKEN"},
			{Name: "mastodon-1", Type: provider.TypeMastodon, URL: "https://mastodon.example", TokenEnv: "MASTODON_TOKEN"},
		},
	}

	providers := buildProviders(cfg, httpclient.New())

	if len(providers) != 2 {
		t.Fatalf("len(providers) = %d, want 2", len(providers))
	}
	if p, ok := providers["misskey-1"]; !ok || p.Type() != provider.TypeMisskey {
		t.Errorf("providers[misskey-1] missing or wrong type: %+v", p)
	}
	if p, ok := providers["mastodon-1"]; !ok || p.Type() != provider.TypeMastodon {
		t.Errorf("providers[mastodon-1] missing or wrong type: %+v", p)
	}
}

func TestBuildDispatcher_NoNotifyConfig(t *testing.T) {
	cfg := &config.Config{}
	d := buildDispatcher(cfg, httpclient.New())
	if d == nil {
		t.Fatal("buildDispatcher() = nil")
	}
}

func TestBuildDispatcher_DisabledChannelsAreNotIncluded(t *testing.T) {
	cfg := &config.Config{
		Notify: &config.NotifyConfig{
			Discord:   &config.DiscordConfig{Enabled: false, WebhookURLEnv: "DISCORD_WEBHOOK_URL"},
			Fediverse: &config.FediverseConfig{Enabled: false, Type: "misskey", URL: "https://home.example", TokenEnv: "NOTIFY_TOKEN"},
		},
	}
	// buildDispatcher must not require DISCORD_WEBHOOK_URL/NOTIFY_TOKEN to be set
	// when the channels are disabled.
	d := buildDispatcher(cfg, httpclient.New())
	if d == nil {
		t.Fatal("buildDispatcher() = nil")
	}
}

func TestBuildDispatcher_EnabledFediverseIsWired(t *testing.T) {
	t.Setenv("NOTIFY_TOKEN", "notify-secret")
	cfg := &config.Config{
		Notify: &config.NotifyConfig{
			Events:    []string{"failing", "gone"},
			Fediverse: &config.FediverseConfig{Enabled: true, Type: "misskey", URL: "https://home.example", TokenEnv: "NOTIFY_TOKEN"},
		},
	}
	d := buildDispatcher(cfg, httpclient.New())
	if d == nil {
		t.Fatal("buildDispatcher() = nil")
	}
}

// stubRunner はテスト用に Run(ctx) の挙動を差し替えられる scheduleRunner 実装。
type stubRunner struct {
	run func(ctx context.Context) error
}

func (r *stubRunner) Run(ctx context.Context) error { return r.run(ctx) }

// stubCronStopper はテスト用に Stop() の挙動を差し替えられる cronStopper 実装。
type stubCronStopper struct {
	doneCh chan struct{}
}

func (s *stubCronStopper) Stop() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	if s.doneCh == nil {
		cancel() // 即座に完了したものとして扱う
		return ctx
	}
	go func() {
		<-s.doneCh
		cancel()
	}()
	return ctx
}

func TestRunWithGracefulShutdown_CleanShutdown(t *testing.T) {
	runner := &stubRunner{run: func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	}}
	cronStopper := &stubCronStopper{} // 即座に停止完了

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 直ちにシャットダウンさせる

	schedErr, forced := runWithGracefulShutdown(ctx, runner, cronStopper, 2*time.Second)
	if forced {
		t.Error("forced = true, want false (both Run and cron stop complete promptly)")
	}
	if schedErr != nil {
		t.Errorf("schedErr = %v, want nil", schedErr)
	}
}

func TestRunWithGracefulShutdown_ForcedWhenRunHangsPastGrace(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	runner := &stubRunner{run: func(ctx context.Context) error {
		<-block // ctx がキャンセルされても意図的に戻らない（ハング動作をシミュレート）
		return nil
	}}
	cronStopper := &stubCronStopper{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, forced := runWithGracefulShutdown(ctx, runner, cronStopper, 50*time.Millisecond)
	if !forced {
		t.Error("forced = false, want true (Run never returns within grace)")
	}
}

func TestRunWithGracefulShutdown_ForcedWhenCronStopHangsPastGrace(t *testing.T) {
	runner := &stubRunner{run: func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	}}
	// doneCh is never closed: Stop() の Done() が永久に完了しない（cron ジョブが
	// ハングするケースをシミュレート）。
	cronStopper := &stubCronStopper{doneCh: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, forced := runWithGracefulShutdown(ctx, runner, cronStopper, 50*time.Millisecond)
	if !forced {
		t.Error("forced = false, want true (cron Stop() never completes within grace)")
	}
}
