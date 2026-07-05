// Package config は emma の設定ファイル（config.yaml）の型定義・読み込み・
// バリデーションを担う。
package config

// Config は config.yaml のトップレベル構造。
type Config struct {
	Targets       []Target      `yaml:"targets"`
	ManualDomains []string      `yaml:"manual_domains"`
	Sources       []Source      `yaml:"sources"`
	Notify        *NotifyConfig `yaml:"notify"`
}

// Target は1つの Misskey/Mastodon インスタンスへの接続・動作設定を表す。
type Target struct {
	Name          string         `yaml:"name"`
	Type          string         `yaml:"type"` // "misskey" or "mastodon"
	URL           string         `yaml:"url"`
	TokenEnv      string         `yaml:"token_env"`
	AllowRemoval  *bool          `yaml:"allow_removal"` // nil = グローバルに従う
	DryRun        *bool          `yaml:"dry_run"`       // nil = グローバルに従う
	ManualDomains []string       `yaml:"manual_domains"`
	EmailRequired *EmailRequired `yaml:"email_required"` // Misskey 専用、nil = 使わない
}

// ResolvedAllowRemoval は per-target override → グローバルデフォルトの順で解決する。
func (t *Target) ResolvedAllowRemoval(globalDefault bool) bool {
	if t.AllowRemoval != nil {
		return *t.AllowRemoval
	}
	return globalDefault
}

// ResolvedDryRun は per-target override → グローバルデフォルトの順で解決する。
func (t *Target) ResolvedDryRun(globalDefault bool) bool {
	if t.DryRun != nil {
		return *t.DryRun
	}
	return globalDefault
}

// EmailRequired は Misskey の emailRequiredForSignup を切り替える cron 設定。
//
// OnCron/OffCron は明示的に string 型とする。YAML パーサは "on"/"off"/"yes"/"no"
// を boolean に暗黙変換するため、cron 式（例: "0 22 * * *"）を裸のまま書くと
// 解析結果が予期しない型になる事故を防ぐ。config.yaml 側では必ず引用符で囲む。
type EmailRequired struct {
	OnCron  string `yaml:"on_cron"`
	OffCron string `yaml:"off_cron"`
}

// Source はドメインリストの取得元（HTTP または ローカルファイル）。
type Source struct {
	Type string `yaml:"type"` // "url" or "file"
	URL  string `yaml:"url"`
	Path string `yaml:"path"`
}

// NotifyConfig は通知チャンネルの設定。
type NotifyConfig struct {
	Events    []string         `yaml:"events"`
	Discord   *DiscordConfig   `yaml:"discord"`
	Fediverse *FediverseConfig `yaml:"fediverse"`
}

// DiscordConfig は Discord webhook 通知の設定。
type DiscordConfig struct {
	Enabled       bool   `yaml:"enabled"`
	WebhookURLEnv string `yaml:"webhook_url_env"`
}

// FediverseConfig は Fediverse（Misskey/Mastodon）DM 通知の設定。
type FediverseConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Type     string `yaml:"type"` // "misskey" or "mastodon"
	URL      string `yaml:"url"`
	TokenEnv string `yaml:"token_env"`
}
