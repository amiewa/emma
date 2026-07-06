package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/notify"
	"github.com/amiewa/emma/internal/provider"
	"github.com/robfig/cron/v3"
)

// SetupEmailRequiredCrons は、email_required が設定された Misskey ターゲットごとに
// on_cron/off_cron の cron ジョブを登録する。ブロックリスト更新（time.Ticker）とは
// 独立したスケジュールで動作する。
func (s *Scheduler) SetupEmailRequiredCrons(c *cron.Cron) error {
	for _, target := range s.cfg.Targets {
		if target.Type != provider.TypeMisskey || target.EmailRequired == nil {
			continue
		}
		t := target // ループ変数キャプチャ

		if _, err := c.AddFunc(t.EmailRequired.OnCron, func() {
			s.runEmailRequiredJob(t, true)
		}); err != nil {
			return fmt.Errorf("scheduler: on_cron の登録に失敗しました（target=%s）: %w", t.Name, err)
		}
		if _, err := c.AddFunc(t.EmailRequired.OffCron, func() {
			s.runEmailRequiredJob(t, false)
		}); err != nil {
			return fmt.Errorf("scheduler: off_cron の登録に失敗しました（target=%s）: %w", t.Name, err)
		}
	}
	return nil
}

// runEmailRequiredJob は setEmailRequired にターゲット単位のデッドラインを設定して呼び出す。
func (s *Scheduler) runEmailRequiredJob(target config.Target, value bool) {
	ctx, cancel := context.WithTimeout(context.Background(), s.targetDeadline)
	defer cancel()
	s.setEmailRequired(ctx, target, value)
}

// setEmailRequired は emailRequiredForSignup を切り替える。共通の httpClient
// （バックオフ・最大リトライ回数は httpclient.Client の設定に従う）で送信し、
// 最終的に失敗した場合は次の cron 発火まで放置する（state に成否は持たない。§5.8）。
func (s *Scheduler) setEmailRequired(ctx context.Context, target config.Target, value bool) {
	logger := s.logger.With("target", target.Name)

	token := os.Getenv(target.TokenEnv)
	if token == "" {
		logger.Error("scheduler: email_required切替に必要なトークンが未設定です")
		return
	}

	body, err := json.Marshal(map[string]any{
		"i":                      token,
		"emailRequiredForSignup": value,
	})
	if err != nil {
		logger.Error("scheduler: email_required切替のリクエストボディ作成に失敗しました", "error", err)
		return
	}

	baseURL := strings.TrimSuffix(target.URL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/admin/update-meta", bytes.NewReader(body))
	if err != nil {
		logger.Error("scheduler: email_required切替のリクエスト作成に失敗しました", "error", httpclient.SanitizeError(err))
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		logger.Warn("scheduler: email_required切替に失敗しました。次回のcron発火まで放置します", "error", httpclient.SanitizeError(err))
		s.notifyEvent(ctx, target.Name, notify.EventSourceError,
			fmt.Sprintf("emailRequiredForSignup切替に失敗しました（value=%v）", value), 0)
		return
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warn("scheduler: email_required切替に失敗しました。次回のcron発火まで放置します", "status", resp.StatusCode)
		s.notifyEvent(ctx, target.Name, notify.EventSourceError,
			fmt.Sprintf("emailRequiredForSignup切替に失敗しました（value=%v, status=%d）", value, resp.StatusCode), 0)
		return
	}

	logger.Info("scheduler: emailRequiredForSignupを切り替えました", "value", value)
}
