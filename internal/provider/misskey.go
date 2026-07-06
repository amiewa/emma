package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/source"
)

// misskeyMetaResponse は POST /api/admin/meta のレスポンスから読み取る部分。
// 未知のフィールドは無視され、bannedEmailDomains が存在しない場合は
// ゼロ値（nil スライス）となる（バージョン非均質性への防御:
// 読めたフィールドだけを扱い、エラーにはしない）。
type misskeyMetaResponse struct {
	BannedEmailDomains []string `json:"bannedEmailDomains"`
}

// MisskeyProvider は Misskey インスタンスの禁止メールドメインを
// admin API（全件上書き方式）で読み取り・適用する。
type MisskeyProvider struct {
	name    string
	baseURL string
	token   string
	client  *httpclient.Client
	logger  *slog.Logger
}

// MisskeyOption は MisskeyProvider の設定を変更する関数である。
type MisskeyOption func(*MisskeyProvider)

// WithMisskeyLogger はログ出力先を設定する。
func WithMisskeyLogger(l *slog.Logger) MisskeyOption {
	return func(p *MisskeyProvider) { p.logger = l }
}

// NewMisskeyProvider は name をターゲット名として持つ MisskeyProvider を返す。
func NewMisskeyProvider(name, baseURL, token string, client *httpclient.Client, opts ...MisskeyOption) *MisskeyProvider {
	p := &MisskeyProvider{
		name:    name,
		baseURL: strings.TrimSuffix(baseURL, "/"),
		token:   token,
		client:  client,
		logger:  slog.Default(),
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

func (p *MisskeyProvider) Name() string { return p.name }
func (p *MisskeyProvider) Type() string { return TypeMisskey }

// Read は現在サーバー側に設定されているブロックドメイン一覧をソート済みで返す。
func (p *MisskeyProvider) Read(ctx context.Context) ([]string, error) {
	return p.fetchMeta(ctx)
}

// fetchMeta は admin/meta を呼び出し bannedEmailDomains をソート済みで返す。
// Read/Apply の両方から呼ばれる。
func (p *MisskeyProvider) fetchMeta(ctx context.Context) ([]string, error) {
	reqBody, err := json.Marshal(map[string]string{"i": p.token})
	if err != nil {
		return nil, fmt.Errorf("misskey: リクエストボディの作成に失敗しました: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/admin/meta", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("misskey: リクエストの作成に失敗しました: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("misskey: admin/meta の取得に失敗しました（%s）: %w", p.name, err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("misskey: admin/meta の取得に失敗しました（%s）: %w", p.name, &APIError{StatusCode: resp.StatusCode})
	}

	var meta misskeyMetaResponse
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return nil, fmt.Errorf("misskey: admin/meta レスポンスの解析に失敗しました（%s）: %w", p.name, err)
	}

	domains := append([]string(nil), meta.BannedEmailDomains...)
	sort.Strings(domains)
	return domains, nil
}

// Apply はドメインリストを適用する。
//
// admin/meta の読み取りに失敗した場合は絶対に update-meta を発行しない
// （全件上書き方式のため、現在値不明での書き込みは既存ブロックの
// 消失に直結する。本ツール最重要の安全装置）。
func (p *MisskeyProvider) Apply(ctx context.Context, params ApplyParams) (*ApplyResult, error) {
	current, err := p.fetchMeta(ctx)
	if err != nil {
		return nil, err
	}
	currentSet := make(map[string]struct{}, len(current))
	for _, d := range current {
		currentSet[d] = struct{}{}
	}

	// 投入前バリデーション: config の manual_domains は internal/source.Normalize
	// を経由しないため、大文字や不正な形式のまま渡ってくる可能性がある。
	// Misskey はサーバー側でドメイン形式を検証しないため、ここが唯一の防波堤となる。
	// source.Normalize と同じく小文字化してから検証する。小文字化前に検証すると、
	// 大文字を含むだけの正当なドメイン（手動保護対象等）が不正形式と誤判定され
	// Skip されてしまい、AllowRemoval=true 時に保護対象が誤って削除されうる。
	validated := make([]string, 0, len(params.Domains))
	skipped := 0
	for _, d := range params.Domains {
		lower := strings.ToLower(d)
		if !source.ValidateDomain(lower) {
			p.logger.Warn("misskey: 不正な形式のドメインをskipしました", "target", p.name, "domain", d)
			skipped++
			continue
		}
		validated = append(validated, lower)
	}

	suppressRemoval := !params.AllowRemoval || params.SourcesHadError
	finalSet := make(map[string]struct{}, len(current)+len(validated))
	if suppressRemoval {
		for d := range currentSet {
			finalSet[d] = struct{}{}
		}
	}
	for _, d := range validated {
		finalSet[d] = struct{}{}
	}

	final := make([]string, 0, len(finalSet))
	for d := range finalSet {
		final = append(final, d)
	}
	sort.Strings(final)

	added, removed := 0, 0
	for d := range finalSet {
		if _, ok := currentSet[d]; !ok {
			added++
		}
	}
	for d := range currentSet {
		if _, ok := finalSet[d]; !ok {
			removed++
		}
	}

	if params.DryRun {
		p.logger.Info("misskey: dry-run のため書き込みを行いません",
			"target", p.name, "would_add", added, "would_remove", removed)
		return &ApplyResult{Added: added, Removed: removed, Total: len(final), Skipped: skipped}, nil
	}

	if err := p.updateMeta(ctx, final); err != nil {
		return nil, err
	}

	p.logger.Info("misskey: 適用しました",
		"target", p.name, "added", added, "removed", removed, "skipped", skipped, "total", len(final))
	return &ApplyResult{Added: added, Removed: removed, Total: len(final), Skipped: skipped}, nil
}

// updateMeta は bannedEmailDomains を全件送信する。update-meta は未定義の
// フィールドをスキップするため、他の設定には影響しない。
func (p *MisskeyProvider) updateMeta(ctx context.Context, domains []string) error {
	reqBody, err := json.Marshal(map[string]any{
		"i":                  p.token,
		"bannedEmailDomains": domains,
	})
	if err != nil {
		return fmt.Errorf("misskey: リクエストボディの作成に失敗しました: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/admin/update-meta", bytes.NewReader(reqBody))
	if err != nil {
		return fmt.Errorf("misskey: リクエストの作成に失敗しました: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("misskey: update-meta の送信に失敗しました（%s）: %w", p.name, err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("misskey: update-meta の送信に失敗しました（%s）: %w", p.name, &APIError{StatusCode: resp.StatusCode})
	}
	return nil
}
