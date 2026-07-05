package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- テストヘルパー ---

const validYAML = `
targets:
  - name: misskey-1
    type: misskey
    url: https://misskey1.example
    token_env: TEST_MISSKEY1_TOKEN
    allow_removal: false
    dry_run: false
    manual_domains: []
    email_required:
      on_cron: "0 22 * * *"
      off_cron: "0 8 * * *"
  - name: mastodon-1
    type: mastodon
    url: https://mastodon1.example
    token_env: TEST_MASTODON1_TOKEN

manual_domains:
  - example-protected.test

sources:
  - type: url
    url: https://example.com/domains.txt
  - type: file
    path: __FILE_PATH__

notify:
  events: [failing, gone, recovered]
  discord:
    enabled: true
    webhook_url_env: TEST_DISCORD_WEBHOOK
  fediverse:
    enabled: true
    type: misskey
    url: https://misskey-home.example
    token_env: TEST_NOTIFY_TOKEN
`

// writeValidConfig は正常な config.yaml を tempDir に書き出し、パスを返す。
// 参照する file ソースと必要な env も併せて用意する。
func writeValidConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	domainFile := filepath.Join(dir, "custom-domains.txt")
	if err := os.WriteFile(domainFile, []byte("example.com\n"), 0o644); err != nil {
		t.Fatalf("failed to write fixture file: %v", err)
	}

	yamlContent := strings.Replace(validYAML, "__FILE_PATH__", domainFile, 1)

	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	t.Setenv("TEST_MISSKEY1_TOKEN", "dummy-misskey-token")
	t.Setenv("TEST_MASTODON1_TOKEN", "dummy-mastodon-token")
	t.Setenv("TEST_DISCORD_WEBHOOK", "https://discord.example/webhook")
	t.Setenv("TEST_NOTIFY_TOKEN", "dummy-notify-token")

	return cfgPath
}

// --- 正常系 ---

func TestLoad_ValidConfig(t *testing.T) {
	path := writeValidConfig(t)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if len(cfg.Targets) != 2 {
		t.Fatalf("expected 2 targets, got %d", len(cfg.Targets))
	}

	m := cfg.Targets[0]
	if m.Name != "misskey-1" || m.Type != "misskey" {
		t.Errorf("unexpected target[0]: %+v", m)
	}
	if m.AllowRemoval == nil || *m.AllowRemoval != false {
		t.Errorf("expected AllowRemoval=false pointer, got %+v", m.AllowRemoval)
	}
	if m.EmailRequired == nil {
		t.Fatal("expected EmailRequired to be set")
	}
	if m.EmailRequired.OnCron != "0 22 * * *" {
		t.Errorf("unexpected OnCron: %q", m.EmailRequired.OnCron)
	}

	if len(cfg.ManualDomains) != 1 || cfg.ManualDomains[0] != "example-protected.test" {
		t.Errorf("unexpected ManualDomains: %v", cfg.ManualDomains)
	}

	if len(cfg.Sources) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(cfg.Sources))
	}

	if cfg.Notify == nil || cfg.Notify.Discord == nil || !cfg.Notify.Discord.Enabled {
		t.Errorf("expected discord notify enabled, got %+v", cfg.Notify)
	}
}

// cron フィールドが YAML の boolean 誤変換を受けず string のまま保持されることを確認する。
// (YAML 1.1 は "on"/"off"/"yes"/"no" を bool に変換するため要注意)
func TestLoad_CronFieldStaysString(t *testing.T) {
	path := writeValidConfig(t)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	er := cfg.Targets[0].EmailRequired
	if er.OnCron != "0 22 * * *" {
		t.Errorf("OnCron corrupted: got %q", er.OnCron)
	}
	if er.OffCron != "0 8 * * *" {
		t.Errorf("OffCron corrupted: got %q", er.OffCron)
	}
}

func TestResolvedAllowRemoval(t *testing.T) {
	trueVal := true
	falseVal := false

	tests := []struct {
		name          string
		override      *bool
		globalDefault bool
		want          bool
	}{
		{"nil follows global true", nil, true, true},
		{"nil follows global false", nil, false, false},
		{"override true wins over global false", &trueVal, false, true},
		{"override false wins over global true", &falseVal, true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := &Target{AllowRemoval: tt.override}
			if got := target.ResolvedAllowRemoval(tt.globalDefault); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestResolvedDryRun(t *testing.T) {
	trueVal := true
	target := &Target{DryRun: &trueVal}
	if !target.ResolvedDryRun(false) {
		t.Error("expected override true to win")
	}

	target = &Target{DryRun: nil}
	if target.ResolvedDryRun(true) != true {
		t.Error("expected nil to follow global default")
	}
}

// --- 探索順 ---

func TestFirstExisting_Priority(t *testing.T) {
	dir := t.TempDir()

	flagPath := filepath.Join(dir, "flag.yaml")
	envPath := filepath.Join(dir, "env.yaml")
	cwdPath := filepath.Join(dir, "cwd.yaml")

	for _, p := range []string{flagPath, envPath, cwdPath} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatalf("failed to write %s: %v", p, err)
		}
	}

	// 全て存在する場合、先頭（flag相当）が優先される。
	if got := firstExisting([]string{flagPath, envPath, cwdPath}); got != flagPath {
		t.Errorf("expected flagPath to win, got %q", got)
	}

	// flag が空 → env相当が優先される。
	if got := firstExisting([]string{"", envPath, cwdPath}); got != envPath {
		t.Errorf("expected envPath to win, got %q", got)
	}

	// flag, env とも空 → cwd相当。
	if got := firstExisting([]string{"", "", cwdPath}); got != cwdPath {
		t.Errorf("expected cwdPath to win, got %q", got)
	}

	// どれも存在しない/空 → 空文字。
	if got := firstExisting([]string{"", "", filepath.Join(dir, "nope.yaml")}); got != "" {
		t.Errorf("expected empty result, got %q", got)
	}
}

func TestFirstExisting_SkipsDirectory(t *testing.T) {
	dir := t.TempDir()

	subDir := filepath.Join(dir, "not-a-file.yaml")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("failed to create dir: %v", err)
	}

	filePath := filepath.Join(dir, "actual.yaml")
	if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
		t.Fatalf("failed to write file: %v", err)
	}

	// 先頭候補がディレクトリの場合、スキップして次の候補（ファイル）を返す。
	if got := firstExisting([]string{subDir, filePath}); got != filePath {
		t.Errorf("expected directory candidate to be skipped, got %q", got)
	}
}

func TestLoad_FlagPathNotFound_FailsFast(t *testing.T) {
	// --config で明示的に指定したパスが存在しない場合、他の候補への
	// フォールバックはせず即座にエラーとする。
	dir := t.TempDir()
	t.Setenv("CONFIG_PATH", writeValidConfig(t))

	_, err := Load(filepath.Join(dir, "typo.yaml"))
	if err == nil {
		t.Fatal("expected error when --config path does not exist, even if CONFIG_PATH is valid")
	}
}

func TestLoad_NoConfigFound(t *testing.T) {
	// CONFIG_PATH を空にし、flagPath も存在しないパスを渡す。
	// カレントディレクトリや /etc/emma に config.yaml が実在しない前提のテスト環境で実行される。
	t.Setenv("CONFIG_PATH", "")

	dir := t.TempDir()
	_, err := Load(filepath.Join(dir, "does-not-exist.yaml"))
	if err == nil {
		t.Fatal("expected error when no config file found, got nil")
	}
}

// --- バリデーション: targets ---

func validBaseConfig(t *testing.T) *Config {
	t.Helper()
	t.Setenv("TEST_TOKEN_A", "token-a")
	t.Setenv("TEST_TOKEN_B", "token-b")

	return &Config{
		Targets: []Target{
			{Name: "misskey-1", Type: "misskey", URL: "https://a.example", TokenEnv: "TEST_TOKEN_A"},
		},
		Sources: []Source{
			{Type: "url", URL: "https://example.com/list.txt"},
		},
	}
}

func TestValidate_TargetsEmpty(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets = nil

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for empty targets")
	}
}

func TestValidate_TargetNameEmpty(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets[0].Name = ""

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for empty target name")
	}
}

func TestValidate_TargetNamePattern(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets[0].Name = "Invalid_Name!"

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for invalid target name pattern")
	}
}

func TestValidate_TargetNameDuplicate(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets = append(cfg.Targets, Target{
		Name: "misskey-1", Type: "mastodon", URL: "https://b.example", TokenEnv: "TEST_TOKEN_B",
	})

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for duplicate target name")
	}
}

func TestValidate_TargetTypeInvalid(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets[0].Type = "wordpress"

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for invalid target type")
	}
}

func TestValidate_TargetURLNotHTTPS(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets[0].URL = "http://a.example"

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for non-https target url")
	}
}

func TestValidate_TargetTokenEnvUndefined(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets[0].TokenEnv = "TEST_TOKEN_UNDEFINED_XYZ"

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for undefined token env")
	}
}

func TestValidate_EmailRequiredOnMastodon(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets[0].Type = "mastodon"
	cfg.Targets[0].EmailRequired = &EmailRequired{OnCron: "0 22 * * *", OffCron: "0 8 * * *"}

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for email_required on mastodon target")
	}
}

func TestValidate_EmailRequiredPartialCron(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Targets[0].EmailRequired = &EmailRequired{OnCron: "0 22 * * *", OffCron: ""}

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error when only on_cron is set")
	}
}

// --- バリデーション: sources ---

func TestValidate_SourcesEmpty(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Sources = nil

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for empty sources")
	}
}

func TestValidate_SourceURLNotHTTPS(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Sources[0].URL = "ftp://example.com/list.txt"

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for non-https source url")
	}
}

func TestValidate_SourceFileNotExist(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Sources = []Source{{Type: "file", Path: "/nonexistent/path/domains.txt"}}

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for nonexistent source file")
	}
}

func TestValidate_SourceFilePathEmpty(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Sources = []Source{{Type: "file", Path: ""}}

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for empty source file path")
	}
}

func TestValidate_SourceTypeInvalid(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Sources[0].Type = "ftp"

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for invalid source type")
	}
}

// --- バリデーション: notify ---

func TestValidate_DiscordEnabledMissingEnv(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Notify = &NotifyConfig{
		Discord: &DiscordConfig{Enabled: true, WebhookURLEnv: "TEST_DISCORD_UNDEFINED_XYZ"},
	}

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for discord enabled with undefined env")
	}
}

func TestValidate_DiscordDisabledNoEnvRequired(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Notify = &NotifyConfig{
		Discord: &DiscordConfig{Enabled: false},
	}

	if err := Validate(cfg); err != nil {
		t.Fatalf("expected no error when discord disabled, got: %v", err)
	}
}

func TestValidate_FediverseEnabledMissingTokenEnv(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Notify = &NotifyConfig{
		Fediverse: &FediverseConfig{
			Enabled: true, Type: "misskey", URL: "https://home.example", TokenEnv: "TEST_NOTIFY_UNDEFINED_XYZ",
		},
	}

	if err := Validate(cfg); err == nil {
		t.Fatal("expected error for fediverse enabled with undefined token env")
	}
}

func TestValidate_FediverseEnabledMissingTypeAndURL(t *testing.T) {
	cfg := validBaseConfig(t)
	t.Setenv("TEST_NOTIFY_TOKEN_OK", "dummy-token")
	cfg.Notify = &NotifyConfig{
		Fediverse: &FediverseConfig{
			Enabled: true, Type: "wordpress", URL: "", TokenEnv: "TEST_NOTIFY_TOKEN_OK",
		},
	}

	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected error for invalid fediverse type and missing url")
	}
	if !strings.Contains(err.Error(), "notify.fediverse.type") {
		t.Errorf("expected error to mention notify.fediverse.type, got: %v", err)
	}
	if !strings.Contains(err.Error(), "notify.fediverse.url") {
		t.Errorf("expected error to mention notify.fediverse.url, got: %v", err)
	}
}

func TestValidate_NotifyNilIsOK(t *testing.T) {
	cfg := validBaseConfig(t)
	cfg.Notify = nil

	if err := Validate(cfg); err != nil {
		t.Fatalf("expected no error when notify is nil, got: %v", err)
	}
}

// --- logger ---

func TestParseLevel(t *testing.T) {
	tests := []struct {
		in   string
		want slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"DEBUG", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"warning", slog.LevelWarn},
		{"error", slog.LevelError},
		{"nonsense", slog.LevelInfo},
	}

	for _, tt := range tests {
		if got := parseLevel(tt.in); got != tt.want {
			t.Errorf("parseLevel(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestSetupLogger_DoesNotPanic(t *testing.T) {
	t.Setenv("LOG_FORMAT", "json")
	t.Setenv("LOG_LEVEL", "debug")
	SetupLogger()

	t.Setenv("LOG_FORMAT", "text")
	t.Setenv("LOG_LEVEL", "")
	SetupLogger()
}
