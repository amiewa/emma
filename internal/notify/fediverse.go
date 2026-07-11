package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/amiewa/emma/internal/httpclient"
)

// FediverseNotifier はトークン所有者自身への DM で通知を行う（Misskey/Mastodon 両対応）。
// 通知トークンは admin トークンとは別に発行すること（write:notes / write:statuses のみ）。
type FediverseNotifier struct {
	instanceType string // "misskey" or "mastodon"
	baseURL      string
	token        string
	client       *httpclient.Client

	mu           sync.Mutex
	selfID       string // 初回に自動取得してキャッシュ（misskey: user id / mastodon: acct）
	selfUsername string // misskey のみ使用。self-mention 用の username（初回に自動取得してキャッシュ）
}

// NewFediverseNotifier は instanceType（"misskey" or "mastodon"）のインスタンス
// baseURL へ token を使って DM 通知する FediverseNotifier を返す。
func NewFediverseNotifier(instanceType, baseURL, token string, client *httpclient.Client) *FediverseNotifier {
	return &FediverseNotifier{
		instanceType: instanceType,
		baseURL:      strings.TrimSuffix(baseURL, "/"),
		token:        token,
		client:       client,
	}
}

// Notify は self 宛の DM として Event を送信する。
func (n *FediverseNotifier) Notify(ctx context.Context, ev Event) error {
	switch n.instanceType {
	case "misskey":
		return n.notifyMisskey(ctx, ev)
	case "mastodon":
		return n.notifyMastodon(ctx, ev)
	default:
		return fmt.Errorf("notify(fediverse): 未対応のインスタンス種別です: %q", n.instanceType)
	}
}

func (n *FediverseNotifier) notifyMisskey(ctx context.Context, ev Event) error {
	self, err := n.misskeySelf(ctx)
	if err != nil {
		return err
	}

	// specified（自分宛DM）でも本文に self-mention が無いと Misskey の通知が
	// 発火しない（Mastodon の @acct 付与と対称にする。実運用で通知が届かない
	// 不具合の原因だった）。
	reqBody, err := json.Marshal(map[string]any{
		"i":              n.token,
		"text":           "@" + self.username + " " + formatMessage(ev),
		"visibility":     "specified",
		"visibleUserIds": []string{self.id},
	})
	if err != nil {
		return fmt.Errorf("notify(fediverse/misskey): リクエストボディの作成に失敗しました: %w", err)
	}

	resp, err := n.post(ctx, "/api/notes/create", reqBody, false)
	if err != nil {
		return fmt.Errorf("notify(fediverse/misskey): DM送信に失敗しました: %s", httpclient.SanitizeError(err))
	}
	defer drainAndClose(resp.Body)

	if !isSuccess(resp.StatusCode) {
		return fmt.Errorf("notify(fediverse/misskey): DM送信に失敗しました: status=%d", resp.StatusCode)
	}
	return nil
}

// misskeySelfInfo は自分の user id / username を保持する。
type misskeySelfInfo struct {
	id       string
	username string
}

// misskeySelf は自分の user id と username を取得する。初回のみ POST /api/i を呼び、
// 以降はキャッシュを使う。username は self-mention によって通知を発火させるために使う。
func (n *FediverseNotifier) misskeySelf(ctx context.Context) (misskeySelfInfo, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.selfID != "" && n.selfUsername != "" {
		return misskeySelfInfo{id: n.selfID, username: n.selfUsername}, nil
	}

	reqBody, err := json.Marshal(map[string]string{"i": n.token})
	if err != nil {
		return misskeySelfInfo{}, fmt.Errorf("notify(fediverse/misskey): リクエストボディの作成に失敗しました: %w", err)
	}

	resp, err := n.post(ctx, "/api/i", reqBody, false)
	if err != nil {
		return misskeySelfInfo{}, fmt.Errorf("notify(fediverse/misskey): 自分のuser id取得に失敗しました: %s", httpclient.SanitizeError(err))
	}
	defer drainAndClose(resp.Body)

	if !isSuccess(resp.StatusCode) {
		return misskeySelfInfo{}, fmt.Errorf("notify(fediverse/misskey): 自分のuser id取得に失敗しました: status=%d", resp.StatusCode)
	}

	var user struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return misskeySelfInfo{}, fmt.Errorf("notify(fediverse/misskey): user id レスポンスの解析に失敗しました: %w", err)
	}
	if user.ID == "" {
		return misskeySelfInfo{}, fmt.Errorf("notify(fediverse/misskey): レスポンスに id が含まれていません")
	}
	if user.Username == "" {
		return misskeySelfInfo{}, fmt.Errorf("notify(fediverse/misskey): レスポンスに username が含まれていません")
	}

	n.selfID = user.ID
	n.selfUsername = user.Username
	return misskeySelfInfo{id: n.selfID, username: n.selfUsername}, nil
}

func (n *FediverseNotifier) notifyMastodon(ctx context.Context, ev Event) error {
	acct, err := n.mastodonSelfAcct(ctx)
	if err != nil {
		return err
	}

	reqBody, err := json.Marshal(map[string]string{
		"status":     "@" + acct + " " + formatMessage(ev),
		"visibility": "direct",
	})
	if err != nil {
		return fmt.Errorf("notify(fediverse/mastodon): リクエストボディの作成に失敗しました: %w", err)
	}

	resp, err := n.post(ctx, "/api/v1/statuses", reqBody, true)
	if err != nil {
		return fmt.Errorf("notify(fediverse/mastodon): DM送信に失敗しました: %s", httpclient.SanitizeError(err))
	}
	defer drainAndClose(resp.Body)

	if !isSuccess(resp.StatusCode) {
		return fmt.Errorf("notify(fediverse/mastodon): DM送信に失敗しました: status=%d", resp.StatusCode)
	}
	return nil
}

// mastodonSelfAcct は自分の acct を取得する。初回のみ verify_credentials を呼び、
// 以降はキャッシュを使う。
func (n *FediverseNotifier) mastodonSelfAcct(ctx context.Context) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.selfID != "" {
		return n.selfID, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.baseURL+"/api/v1/accounts/verify_credentials", nil)
	if err != nil {
		return "", fmt.Errorf("notify(fediverse/mastodon): リクエストの作成に失敗しました: %s", httpclient.SanitizeError(err))
	}
	req.Header.Set("Authorization", "Bearer "+n.token)

	resp, err := n.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("notify(fediverse/mastodon): 自分のacct取得に失敗しました: %s", httpclient.SanitizeError(err))
	}
	defer drainAndClose(resp.Body)

	if !isSuccess(resp.StatusCode) {
		return "", fmt.Errorf("notify(fediverse/mastodon): 自分のacct取得に失敗しました: status=%d", resp.StatusCode)
	}

	var account struct {
		Acct string `json:"acct"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&account); err != nil {
		return "", fmt.Errorf("notify(fediverse/mastodon): acct レスポンスの解析に失敗しました: %w", err)
	}
	if account.Acct == "" {
		return "", fmt.Errorf("notify(fediverse/mastodon): レスポンスに acct が含まれていません")
	}

	n.selfID = account.Acct
	return n.selfID, nil
}

// post は path へ POST する。bearerAuth が true の場合は Authorization: Bearer ヘッダを
// 付与する（Mastodon）。false の場合は Misskey 方式（body 内の "i" フィールド）を前提とし、
// 追加のヘッダは付与しない。
func (n *FediverseNotifier) post(ctx context.Context, path string, body []byte, bearerAuth bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("リクエストの作成に失敗しました: %s", httpclient.SanitizeError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	if bearerAuth {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	return n.client.Do(req)
}
