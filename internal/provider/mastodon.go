package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/amiewa/emma/internal/httpclient"
)

// maxLinkPages はページネーションの安全上限である。
// Link ヘッダの不具合等で next リンクが無限に続く事故を防ぐ。
const maxLinkPages = 1000

// defaultMastodonMaxAddsPerRun は1サイクルあたりの新規追加件数の既定上限である。
// Mastodon の Rack::Attack スロットル（既定で概ね300 req/5分）に安全に収まる
// よう抑制するための値。1ドメイン=1 POST のため、初回バックフィルのように
// 追加対象がこの件数を超える場合は複数サイクルに分割して収束させる
// （超過分は Apply が Incomplete=true・err=nil で返し、次サイクルへ持ち越す）。
const defaultMastodonMaxAddsPerRun = 250

// mastodonDomainBlock は /api/v1/admin/email_domain_blocks の1エントリ。
type mastodonDomainBlock struct {
	ID     string `json:"id"`
	Domain string `json:"domain"`
}

// MastodonProvider は Mastodon インスタンスの禁止メールドメインを
// admin API（ID ベースの個別管理）で読み取り・適用する。
//
// 重要: client には 429 (Too Many Requests) をリトライしない
// httpclient.Client（httpclient.WithRetry429(false)）を渡すこと。
// 429のレート制限対応は maxAddsPerRun による予算制御とサイクルを跨いだ
// 再試行（Apply の Incomplete）でこの Provider 自身が行う設計であり、
// httpclient 層でも429をリトライ（Retry-After 尊重、最大5分×maxRetries回）
// すると、その待機中にターゲット単位のデッドラインを超過して429が
// 通常のエラーにすり替わり、addDomain/removeDomain が rateLimited を
// 検出できなくなる（成功済み分を失って致命エラー扱いされる）。
type MastodonProvider struct {
	name          string
	baseURL       string
	token         string
	client        *httpclient.Client
	logger        *slog.Logger
	maxAddsPerRun int
}

// MastodonOption は MastodonProvider の設定を変更する関数である。
type MastodonOption func(*MastodonProvider)

// WithMastodonLogger はログ出力先を設定する。
func WithMastodonLogger(l *slog.Logger) MastodonOption {
	return func(p *MastodonProvider) { p.logger = l }
}

// WithMastodonMaxAddsPerRun は1サイクルあたりの新規追加件数の上限を設定する
// （既定 defaultMastodonMaxAddsPerRun）。0以下は無視され既定値のままとなる。
func WithMastodonMaxAddsPerRun(n int) MastodonOption {
	return func(p *MastodonProvider) {
		if n > 0 {
			p.maxAddsPerRun = n
		}
	}
}

// MastodonEnvOptions は環境変数から MastodonOption 群を組み立てる。
// 対応する env: MASTODON_MAX_ADDS_PER_RUN。未設定・不正な値（0以下・非数値）の
// 場合は既定値（defaultMastodonMaxAddsPerRun）のまま使う。
func MastodonEnvOptions() []MastodonOption {
	var opts []MastodonOption
	if n, ok := envPositiveInt("MASTODON_MAX_ADDS_PER_RUN"); ok {
		opts = append(opts, WithMastodonMaxAddsPerRun(n))
	}
	return opts
}

func envPositiveInt(key string) (int, bool) {
	v := os.Getenv(key)
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// NewMastodonProvider は name をターゲット名として持つ MastodonProvider を返す。
func NewMastodonProvider(name, baseURL, token string, client *httpclient.Client, opts ...MastodonOption) *MastodonProvider {
	p := &MastodonProvider{
		name:          name,
		baseURL:       strings.TrimSuffix(baseURL, "/"),
		token:         token,
		client:        client,
		logger:        slog.Default(),
		maxAddsPerRun: defaultMastodonMaxAddsPerRun,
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
	budget := p.maxAddsPerRun
	if budget <= 0 {
		budget = defaultMastodonMaxAddsPerRun
	}

	// incomplete が true になった場合、現サイクルはここまでの成功分を持って
	// 正常終了（err=nil）とする（追加ループ自体は break で直ちに打ち切る）。
	incomplete := false

	for i, d := range toAdd {
		if i >= budget {
			p.logger.Warn("mastodon: 1サイクルあたりの追加上限に達したため中断します（次サイクルで継続）",
				"target", p.name, "added", result.Added, "budget", budget, "remaining", len(toAdd)-i)
			incomplete = true
			break
		}
		skipped, rateLimited, err := p.addDomain(ctx, d)
		if err != nil {
			// 途中経過（ここまでの成功件数）を運用者が把握できるよう、
			// エラーとあわせて result も返す。サーバー側の状態は
			// fetchBlocks を毎回取り直す設計のため、これによる不整合はない。
			result.Total = len(currentIDByDomain) + result.Added - result.Removed
			return result, err
		}
		if rateLimited {
			p.logger.Warn("mastodon: レート制限（429）のため追加を中断します（次サイクルで継続）",
				"target", p.name, "added", result.Added, "remaining", len(toAdd)-i)
			incomplete = true
			break
		}
		if skipped {
			result.Skipped++
		} else {
			result.Added++
		}
	}

	// 追加がレート制限/上限で中断したサイクルでは削除を一切試行しない。
	// 追加漏れが残る状態で削除まで行うと整合性の判断がさらに複雑になるため
	// （削除自体は次サイクル、追加が完了した状態で改めて行う）。
	if !incomplete {
		for i, d := range toRemove {
			id := currentIDByDomain[d]
			rateLimited, err := p.removeDomain(ctx, id)
			if err != nil {
				result.Total = len(currentIDByDomain) + result.Added - result.Removed
				return result, err
			}
			if rateLimited {
				p.logger.Warn("mastodon: レート制限（429）のため削除を中断します（次サイクルで継続）",
					"target", p.name, "removed", result.Removed, "remaining", len(toRemove)-i)
				incomplete = true
				break
			}
			result.Removed++
		}
	}

	result.Total = len(currentIDByDomain) + result.Added - result.Removed
	result.Incomplete = incomplete
	if incomplete {
		p.logger.Warn("mastodon: レート制限/上限のため一部のみ適用しました（次サイクルで継続。failing扱いにはしません）",
			"target", p.name, "added", result.Added, "removed", result.Removed, "skipped", result.Skipped, "total", result.Total)
	} else {
		p.logger.Info("mastodon: 適用しました",
			"target", p.name, "added", result.Added, "removed", result.Removed, "skipped", result.Skipped, "total", result.Total)
	}
	return result, nil
}

// addDomain はドメインを1件追加する。422（バリデーションエラー・重複）は
// skip 扱いとし、呼び出し元は処理を継続する。429（レート制限）は
// rateLimited として区別し、呼び出し元がサイクルを打ち切って次サイクルへ
// 持ち越せるようにする（どちらもエラーにはしない）。それ以外の非2xxは
// エラーとして中止する。
func (p *MastodonProvider) addDomain(ctx context.Context, domain string) (skipped, rateLimited bool, err error) {
	body, err := json.Marshal(map[string]string{"domain": domain})
	if err != nil {
		return false, false, fmt.Errorf("mastodon: リクエストボディの作成に失敗しました: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/v1/admin/email_domain_blocks", bytes.NewReader(body))
	if err != nil {
		return false, false, fmt.Errorf("mastodon: リクエストの作成に失敗しました: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return false, false, fmt.Errorf("mastodon: ドメイン追加に失敗しました（%s）: %w", p.name, err)
	}
	defer drainAndClose(resp.Body)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, false, nil
	case resp.StatusCode == http.StatusUnprocessableEntity:
		p.logger.Warn("mastodon: ドメイン追加をskipしました（422）", "target", p.name)
		return true, false, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return false, true, nil
	default:
		return false, false, fmt.Errorf("mastodon: ドメイン追加に失敗しました（%s）: %w", p.name, &APIError{StatusCode: resp.StatusCode})
	}
}

// removeDomain はドメインをID指定で削除する。404（既に存在しない）は
// 成功扱いとする（冪等化）。429（レート制限）は rateLimited として区別し、
// 呼び出し元がサイクルを打ち切って次サイクルへ持ち越せるようにする
// （エラーにはしない）。それ以外の非2xxはエラーとして中止する。
func (p *MastodonProvider) removeDomain(ctx context.Context, id string) (rateLimited bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, p.baseURL+"/api/v1/admin/email_domain_blocks/"+id, nil)
	if err != nil {
		return false, fmt.Errorf("mastodon: リクエストの作成に失敗しました: %w", err)
	}
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("mastodon: ドメイン削除に失敗しました（%s）: %w", p.name, err)
	}
	defer drainAndClose(resp.Body)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		p.logger.Warn("mastodon: レート制限のため削除をskipしました（429）", "target", p.name)
		return true, nil
	default:
		return false, fmt.Errorf("mastodon: ドメイン削除に失敗しました（%s）: %w", p.name, &APIError{StatusCode: resp.StatusCode})
	}
}

func (p *MastodonProvider) setAuthHeader(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+p.token)
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
}
