package config

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// targetNamePattern は targets[].name に許可される文字パターン。
// state ファイル名（<name>.json）にそのまま使えるよう安全な文字のみ許可する。
var targetNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Validate は config の全フィールドを検証する。
// 問題は個別のエラーとして収集し、errors.Join で結合して一度に返す。
// 1件でも問題があれば non-nil を返す。
func Validate(cfg *Config) error {
	var errs []error

	errs = append(errs, validateTargets(cfg.Targets)...)
	errs = append(errs, validateSources(cfg.Sources)...)
	errs = append(errs, validateNotify(cfg.Notify)...)

	return errors.Join(errs...)
}

func validateTargets(targets []Target) []error {
	var errs []error

	if len(targets) == 0 {
		errs = append(errs, errors.New("targets: 1件以上指定してください"))
		return errs
	}

	seenNames := make(map[string]bool, len(targets))
	for i, t := range targets {
		prefix := fmt.Sprintf("targets[%d]", i)

		switch {
		case t.Name == "":
			errs = append(errs, fmt.Errorf("%s.name: 空にできません", prefix))
		case !targetNamePattern.MatchString(t.Name):
			errs = append(errs, fmt.Errorf("%s.name %q: 使用可能な文字は英小文字・数字・ハイフン・アンダースコアのみで、先頭は英小文字か数字にしてください", prefix, t.Name))
		case seenNames[t.Name]:
			errs = append(errs, fmt.Errorf("%s.name %q: 他のターゲットと重複しています", prefix, t.Name))
		default:
			seenNames[t.Name] = true
		}

		if t.Type != "misskey" && t.Type != "mastodon" {
			errs = append(errs, fmt.Errorf("%s.type %q: \"misskey\" または \"mastodon\" を指定してください", prefix, t.Type))
		}

		if !strings.HasPrefix(t.URL, "https://") {
			errs = append(errs, fmt.Errorf("%s.url %q: \"https://\" で始まる URL を指定してください", prefix, t.URL))
		}

		if t.TokenEnv == "" {
			errs = append(errs, fmt.Errorf("%s.token_env: 空にできません", prefix))
		} else if os.Getenv(t.TokenEnv) == "" {
			errs = append(errs, fmt.Errorf("%s.token_env %q: 環境変数が未定義または空です", prefix, t.TokenEnv))
		}

		if t.EmailRequired != nil {
			if t.Type != "misskey" {
				errs = append(errs, fmt.Errorf("%s.email_required: misskey タイプ以外のターゲットには指定できません（type=%q）", prefix, t.Type))
			}
			if t.EmailRequired.OnCron == "" || t.EmailRequired.OffCron == "" {
				errs = append(errs, fmt.Errorf("%s.email_required: on_cron と off_cron の両方を指定してください（片方だけの指定は事故の元です）", prefix))
			}
		}
	}

	return errs
}

func validateSources(sources []Source) []error {
	var errs []error

	if len(sources) == 0 {
		errs = append(errs, errors.New("sources: 1件以上指定してください"))
		return errs
	}

	for i, s := range sources {
		prefix := fmt.Sprintf("sources[%d]", i)

		switch s.Type {
		case "url":
			if !strings.HasPrefix(s.URL, "https://") {
				errs = append(errs, fmt.Errorf("%s.url %q: \"https://\" で始まる URL を指定してください", prefix, s.URL))
			}
		case "file":
			if s.Path == "" {
				errs = append(errs, fmt.Errorf("%s.path: type=file では必須です", prefix))
			} else if _, err := os.Stat(s.Path); err != nil {
				errs = append(errs, fmt.Errorf("%s.path %q: ファイルが存在しません", prefix, s.Path))
			}
		default:
			errs = append(errs, fmt.Errorf("%s.type %q: \"url\" または \"file\" を指定してください", prefix, s.Type))
		}
	}

	return errs
}

func validateNotify(n *NotifyConfig) []error {
	if n == nil {
		return nil
	}

	var errs []error

	if n.Discord != nil && n.Discord.Enabled {
		if n.Discord.WebhookURLEnv == "" {
			errs = append(errs, errors.New("notify.discord.webhook_url_env: enabled=true のとき必須です"))
		} else if os.Getenv(n.Discord.WebhookURLEnv) == "" {
			errs = append(errs, fmt.Errorf("notify.discord.webhook_url_env %q: 環境変数が未定義または空です", n.Discord.WebhookURLEnv))
		}
	}

	if n.Fediverse != nil && n.Fediverse.Enabled {
		f := n.Fediverse
		if f.Type != "misskey" && f.Type != "mastodon" {
			errs = append(errs, fmt.Errorf("notify.fediverse.type %q: enabled=true のとき \"misskey\" または \"mastodon\" を指定してください", f.Type))
		}
		if f.URL == "" {
			errs = append(errs, errors.New("notify.fediverse.url: enabled=true のとき必須です"))
		}
		if f.TokenEnv == "" {
			errs = append(errs, errors.New("notify.fediverse.token_env: enabled=true のとき必須です"))
		} else if os.Getenv(f.TokenEnv) == "" {
			errs = append(errs, fmt.Errorf("notify.fediverse.token_env %q: 環境変数が未定義または空です", f.TokenEnv))
		}
	}

	return errs
}
