package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/amiewa/emma/internal/httpclient"
)

// maxLinkPages はページネーションの安全上限である。
// Link ヘッダの不具合等で next リンクが無限に続く事故を防ぐ。
const maxLinkPages = 1000

// mastodonDomainBlock は /api/v1/admin/email_domain_blocks の1エントリ。
type mastodonDomainBlock struct {
	ID     string `json:"id"`
	Domain string `json:"domain"`
}

// MastodonProvider は Mastodon インスタンスの禁止メールドメインを
// admin API（ID ベースの個別管理）で読み取り・適用する。
type MastodonProvider struct {
	name    string
	baseURL string
	token   string
	client  *httpclient.Client
	logger  *slog.Logger
}

// MastodonOption は MastodonProvider の設定を変更する関数である。
type MastodonOption func(*MastodonProvider)

// WithMastodonLogger はログ出力先を設定する。
func WithMastodonLogger(l *slog.Logger) MastodonOption {
	return func(p *MastodonProvider) { p.logger = l }
}

// NewMastodonProvider は name をターゲット名として持つ MastodonProvider を返す。
func NewMastodonProvider(name, baseURL, token string, client *httpclient.Client, opts ...MastodonOption) *MastodonProvider {
	p := &MastodonProvider{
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

func (p *MastodonProvider) Name() string { return p.name }
func (p *MastodonProvider) Type() string { return TypeMastodon }

// Read は現在サーバー側に設定されているブロックドメイン一覧をソート済みで返す。
func (p *MastodonProvider) Read(ctx context.Context) ([]string, error) {
	blocks, err := p.fetchBlocks(ctx)
	if err != nil {
		return nil, err
	}
	domains := make([]string, 0, len(blocks))
	for _, b := range blocks {
		domains = append(domains, b.Domain)
	}
	sort.Strings(domains)
	return domains, nil
}

// fetchBlocks は一覧取得APIをページネーション込みで呼び出し、全エントリを返す。
// Read/Apply の両方から呼ばれる。呼び出しごとに毎回サーバーへ問い合わせるため、
// Apply が直前の Read 結果に依存しなくても正しく動作する。
func (p *MastodonProvider) fetchBlocks(ctx context.Context) ([]mastodonDomainBlock, error) {
	url := p.baseURL + "/api/v1/admin/email_domain_blocks?limit=200"

	var all []mastodonDomainBlock
	for page := 0; ; page++ {
		if page >= maxLinkPages {
			return nil, fmt.Errorf("mastodon: ページネーションが上限（%d）を超えました", maxLinkPages)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("mastodon: リクエストの作成に失敗しました: %w", err)
		}
		p.setAuthHeader(req)

		resp, err := p.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("mastodon: 一覧取得に失敗しました（%s）: %w", p.name, err)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			drainAndClose(resp.Body)
			return nil, fmt.Errorf("mastodon: 一覧取得に失敗しました（%s）: %w", p.name, &APIError{StatusCode: resp.StatusCode})
		}

		var blocks []mastodonDomainBlock
		if err := json.NewDecoder(resp.Body).Decode(&blocks); err != nil {
			drainAndClose(resp.Body)
			return nil, fmt.Errorf("mastodon: 一覧レスポンスの解析に失敗しました（%s）: %w", p.name, err)
		}
		next := parseNextLink(resp.Header.Get("Link"))
		drainAndClose(resp.Body)

		all = append(all, blocks...)

		if next == "" {
			break
		}
		url = next
	}

	return all, nil
}

var linkNextPattern = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// parseNextLink は Link ヘッダ（RFC 5988形式）から rel="next" の URL を抽出する。
// 見つからない場合は空文字を返す。
func parseNextLink(header string) string {
	if header == "" {
		return ""
	}
	m := linkNextPattern.FindStringSubmatch(header)
	if m == nil {
		return ""
	}
	return m[1]
}

// Apply はドメインリストを適用する。現在値は毎回 fetchBlocks で取得し直すため、
// 呼び出し側が事前に Read を呼んでいるかどうかに依存しない。
func (p *MastodonProvider) Apply(ctx context.Context, params ApplyParams) (*ApplyResult, error) {
	blocks, err := p.fetchBlocks(ctx)
	if err != nil {
		return nil, err
	}

	currentIDByDomain := make(map[string]string, len(blocks))
	for _, b := range blocks {
		currentIDByDomain[b.Domain] = b.ID
	}

	wantSet := make(map[string]struct{}, len(params.Domains))
	for _, d := range params.Domains {
		wantSet[d] = struct{}{}
	}

	var toAdd []string
	for d := range wantSet {
		if _, ok := currentIDByDomain[d]; !ok {
			toAdd = append(toAdd, d)
		}
	}
	sort.Strings(toAdd)

	suppressRemoval := !params.AllowRemoval || params.SourcesHadError
	var toRemove []string
	if !suppressRemoval {
		for d := range currentIDByDomain {
			if _, ok := wantSet[d]; !ok {
				toRemove = append(toRemove, d)
			}
		}
		sort.Strings(toRemove)
	}

	if params.DryRun {
		p.logger.Info("mastodon: dry-run のため書き込みを行いません",
			"target", p.name, "would_add", len(toAdd), "would_remove", len(toRemove))
		return &ApplyResult{
			Added:   len(toAdd),
			Removed: len(toRemove),
			Total:   len(currentIDByDomain) + len(toAdd) - len(toRemove),
		}, nil
	}

	result := &ApplyResult{}

	for _, d := range toAdd {
		skipped, err := p.addDomain(ctx, d)
		if err != nil {
			// 途中経過（ここまでの成功件数）を運用者が把握できるよう、
			// エラーとあわせて result も返す。サーバー側の状態は
			// fetchBlocks を毎回取り直す設計のため、これによる不整合はない。
			result.Total = len(currentIDByDomain) + result.Added - result.Removed
			return result, err
		}
		if skipped {
			result.Skipped++
		} else {
			result.Added++
		}
	}

	for _, d := range toRemove {
		id := currentIDByDomain[d]
		if err := p.removeDomain(ctx, id); err != nil {
			result.Total = len(currentIDByDomain) + result.Added - result.Removed
			return result, err
		}
		result.Removed++
	}

	result.Total = len(currentIDByDomain) + result.Added - result.Removed
	p.logger.Info("mastodon: 適用しました",
		"target", p.name, "added", result.Added, "removed", result.Removed, "skipped", result.Skipped, "total", result.Total)
	return result, nil
}

// addDomain はドメインを1件追加する。422（バリデーションエラー・重複）は
// skip 扱いとし、呼び出し元は処理を継続する。それ以外の非2xxはエラーとして
// 中止する。
func (p *MastodonProvider) addDomain(ctx context.Context, domain string) (skipped bool, err error) {
	body, err := json.Marshal(map[string]string{"domain": domain})
	if err != nil {
		return false, fmt.Errorf("mastodon: リクエストボディの作成に失敗しました: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/v1/admin/email_domain_blocks", bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("mastodon: リクエストの作成に失敗しました: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("mastodon: ドメイン追加に失敗しました（%s）: %w", p.name, err)
	}
	defer drainAndClose(resp.Body)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusUnprocessableEntity:
		p.logger.Warn("mastodon: ドメイン追加をskipしました（422）", "target", p.name)
		return true, nil
	default:
		return false, fmt.Errorf("mastodon: ドメイン追加に失敗しました（%s）: %w", p.name, &APIError{StatusCode: resp.StatusCode})
	}
}

// removeDomain はドメインをID指定で削除する。404（既に存在しない）は
// 成功扱いとする（冪等化）。それ以外の非2xxはエラーとして中止する。
func (p *MastodonProvider) removeDomain(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, p.baseURL+"/api/v1/admin/email_domain_blocks/"+id, nil)
	if err != nil {
		return fmt.Errorf("mastodon: リクエストの作成に失敗しました: %w", err)
	}
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("mastodon: ドメイン削除に失敗しました（%s）: %w", p.name, err)
	}
	defer drainAndClose(resp.Body)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("mastodon: ドメイン削除に失敗しました（%s）: %w", p.name, &APIError{StatusCode: resp.StatusCode})
	}
}

func (p *MastodonProvider) setAuthHeader(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+p.token)
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
}
