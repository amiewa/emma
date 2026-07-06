package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/amiewa/emma/internal/httpclient"
)

// discordContentLimit は Discord webhook の本文（content）の文字数上限である。
const discordContentLimit = 2000

// DiscordNotifier は Discord webhook への通知を行う。
type DiscordNotifier struct {
	webhookURL string
	client     *httpclient.Client
}

// NewDiscordNotifier は webhookURL へ通知する DiscordNotifier を返す。
func NewDiscordNotifier(webhookURL string, client *httpclient.Client) *DiscordNotifier {
	return &DiscordNotifier{webhookURL: webhookURL, client: client}
}

// Notify は Event を整形して Discord webhook へ POST する。
// 429 応答の Retry-After 尊重は共通の httpclient.Client が担う。
func (n *DiscordNotifier) Notify(ctx context.Context, ev Event) error {
	content := truncateUTF8(formatMessage(ev), discordContentLimit)

	body, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		return fmt.Errorf("notify(discord): リクエストボディの作成に失敗しました: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.webhookURL, bytes.NewReader(body))
	if err != nil {
		// webhookURL 自体がシークレットのため、URL を埋め込む *url.Error をそのまま
		// 返さない（httpclient.SanitizeError で URL 部分を除去する）。
		return fmt.Errorf("notify(discord): リクエストの作成に失敗しました: %s", httpclient.SanitizeError(err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("notify(discord): 送信に失敗しました: %s", httpclient.SanitizeError(err))
	}
	defer drainAndClose(resp.Body)

	if !isSuccess(resp.StatusCode) {
		return fmt.Errorf("notify(discord): 送信に失敗しました: status=%d", resp.StatusCode)
	}
	return nil
}

// formatMessage は Event を人間可読な短い日本語メッセージへ整形する。
func formatMessage(ev Event) string {
	ts := ev.Timestamp.Format("2006-01-02T15:04:05Z07:00")
	msg := fmt.Sprintf("[emma] target=%s event=%s time=%s", ev.TargetName, ev.EventType, ts)
	if ev.Count > 0 {
		msg += fmt.Sprintf(" count=%d", ev.Count)
	}
	if ev.Message != "" {
		msg += " " + ev.Message
	}
	return msg
}

// truncateUTF8 は s をバイト数ではなく文字数（rune 数）上限で切り詰める。
// 日本語等のマルチバイト文字が上限の境界で不正なバイト列に切れることを防ぐ。
func truncateUTF8(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return string(runes[:limit])
}
