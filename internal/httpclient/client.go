// Package httpclient は指数バックオフ + フルジッタ付きの HTTP クライアントを提供する。
// ソース取得（internal/source）・各 Provider（internal/provider）・通知（internal/notify）が
// 共通で利用し、一時的な障害（タイムアウト・接続エラー・5xx・429）に対してリトライを行う。
package httpclient

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

const (
	defaultMaxRetries = 3
	defaultBaseDelay  = 1 * time.Second
	defaultFactor     = 2.0
	defaultMaxDelay   = 30 * time.Second
	defaultTimeout    = 30 * time.Second
)

// Client は内部でリトライを行う HTTP クライアントである。
type Client struct {
	httpClient *http.Client
	maxRetries int // 初回試行の後に行う再試行回数。総試行回数は 1+maxRetries。
	baseDelay  time.Duration
	factor     float64
	maxDelay   time.Duration // §5.2 の cap（既定 30s）
	logger     *slog.Logger
	retry429   bool // 429をリトライ対象に含めるか（既定 true）
}

// Option は Client の設定を変更する関数である。
type Option func(*Client)

// WithTimeout は内部 http.Client のリクエスト単位タイムアウトを設定する（HTTP_TIMEOUT_S 相当）。
func WithTimeout(d time.Duration) Option {
	return func(c *Client) { c.httpClient.Timeout = d }
}

// WithMaxRetries はリトライ回数（初回試行を含まない）を設定する。
func WithMaxRetries(n int) Option {
	return func(c *Client) { c.maxRetries = n }
}

// WithBaseDelay はバックオフの基本待機時間を設定する。
func WithBaseDelay(d time.Duration) Option {
	return func(c *Client) { c.baseDelay = d }
}

// WithMaxDelay はバックオフの上限（cap）を設定する。
func WithMaxDelay(d time.Duration) Option {
	return func(c *Client) { c.maxDelay = d }
}

// WithFactor はバックオフの倍率を設定する。
func WithFactor(f float64) Option {
	return func(c *Client) { c.factor = f }
}

// WithLogger はリトライログの出力先を設定する。
func WithLogger(l *slog.Logger) Option {
	return func(c *Client) { c.logger = l }
}

// WithHTTPClient は内部で使う *http.Client を差し替える（主にテスト用途）。
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.httpClient = hc }
}

// WithRetry429 は 429 (Too Many Requests) をこのクライアントのリトライ対象に
// 含めるかどうかを設定する（既定 true）。
//
// 429 リトライは Retry-After ヘッダを尊重し、最大 maxRetryAfter（5分）×
// maxRetries 回まで待ち得る。呼び出し側が429を独自のロジック（例:
// サイクルを跨いだ予算制御・バックオフ）で処理する場合、このクライアント層の
// 待機と呼び出し側のタイムアウト（例: ターゲット単位のデッドライン）が競合し、
// 待機中にデッドライン超過で context error になってしまうと、429という
// 事実そのものが呼び出し側から見えなくなる（通常のエラーと区別できず、
// 致命エラー扱いされてしまう）おそれがある。false を指定すると429は即座に
// （リトライせず）呼び出し側へ返され、この競合を避けられる。
func WithRetry429(enabled bool) Option {
	return func(c *Client) { c.retry429 = enabled }
}

// New は既定値に opts を適用した Client を返す。
func New(opts ...Option) *Client {
	c := &Client{
		httpClient: &http.Client{Timeout: defaultTimeout},
		maxRetries: defaultMaxRetries,
		baseDelay:  defaultBaseDelay,
		factor:     defaultFactor,
		maxDelay:   defaultMaxDelay,
		logger:     slog.Default(),
		retry429:   true,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// EnvOptions は環境変数から Option 群を組み立てる。
// 対応する env: RETRY_MAX, RETRY_BASE_MS, RETRY_CAP_S, HTTP_TIMEOUT_S。
// 未設定・不正な値の場合はその項目の既定値をそのまま使う（New の既定値に委ねる）。
// HTTP_TIMEOUT_S/RETRY_BASE_MS/RETRY_CAP_S は 0 以下だと「タイムアウトなし」等の
// 意図しない挙動になりうるため、正の値のみを有効とする（0 以下は既定値にフォールバック）。
func EnvOptions() []Option {
	var opts []Option

	if n, ok := envInt("RETRY_MAX"); ok && n >= 0 {
		opts = append(opts, WithMaxRetries(n))
	}
	if ms, ok := envInt("RETRY_BASE_MS"); ok && ms > 0 {
		opts = append(opts, WithBaseDelay(time.Duration(ms)*time.Millisecond))
	}
	if s, ok := envInt("RETRY_CAP_S"); ok && s > 0 {
		opts = append(opts, WithMaxDelay(time.Duration(s)*time.Second))
	}
	if s, ok := envInt("HTTP_TIMEOUT_S"); ok && s > 0 {
		opts = append(opts, WithTimeout(time.Duration(s)*time.Second))
	}

	return opts
}

func envInt(key string) (int, bool) {
	v := os.Getenv(key)
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, false
	}
	return n, true
}

// retryableStatus はステータスコード単体でリトライ対象かどうかを判定する。
// リトライ対象: 429（c.retry429 が true の場合のみ）, 500, 502, 503, 504。
// リトライ不可: 401, 403, 400, 422, 404, 410 やその他 2xx/3xx を含む全て（そのまま返す）。
// 404 の冪等化・410 の恒久消滅・継続 500 のエスカレーションといった業務的判断は
// Provider 層（呼び出し側）の責務であり、ここでは行わない。
func (c *Client) retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests: // 429
		return c.retry429
	case http.StatusInternalServerError, // 500
		http.StatusBadGateway,         // 502
		http.StatusServiceUnavailable, // 503
		http.StatusGatewayTimeout:     // 504
		return true
	default:
		return false
	}
}

// Do はリクエストを実行し、リトライ対象のエラー/ステータスの場合はバックオフ付きで
// 再試行する。req.Context() のキャンセル/デッドライン超過は即座に呼び出し元へ伝播し、
// リトライは行わない。
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if err := rewindBody(req); err != nil {
				return nil, err
			}
		}

		resp, err := c.httpClient.Do(req)

		if err != nil {
			// 呼び出し元のコンテキストが原因のキャンセル/タイムアウトはリトライしない。
			// http.Client.Timeout（リクエスト単位タイムアウト）は req.Context() を
			// 変化させないため、ここには該当せずリトライ対象として扱われる。
			if ctxErr := req.Context().Err(); ctxErr != nil {
				return nil, ctxErr
			}

			if attempt >= c.maxRetries {
				return nil, err
			}
			if !c.wait(req.Context(), attempt, 0, false, "接続エラー", req, err) {
				return nil, req.Context().Err()
			}
			continue
		}

		if !c.retryableStatus(resp.StatusCode) {
			return resp, nil
		}

		if attempt >= c.maxRetries {
			return resp, nil
		}

		retryAfter, hasRetryAfter := time.Duration(0), false
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter, hasRetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
			if hasRetryAfter && retryAfter > maxRetryAfter {
				retryAfter = maxRetryAfter
			}
		}

		// 次の試行に備え、現在のレスポンスボディを読み捨てて接続を解放する。
		drainAndClose(resp.Body)

		reason := strconv.Itoa(resp.StatusCode)
		if !c.wait(req.Context(), attempt, retryAfter, hasRetryAfter, reason, req, nil) {
			return nil, req.Context().Err()
		}
	}
}

// maxRetryAfter は Retry-After ヘッダの値をそのまま信用しないための安全上限である。
// サーバーが極端な値を返した場合でも、際限なく待ち続けることを防ぐ。
const maxRetryAfter = 5 * time.Minute

// wait はリトライ前の待機を行う。hasOverride が true の場合は override（Retry-After 由来。
// 0 の場合は「即座に再試行してよい」を意味する）を使い、そうでなければ calcBackoff による
// バックオフ待機を用いる。コンテキストがキャンセルされた場合は待機を中断して false を返す。
func (c *Client) wait(ctx context.Context, attempt int, override time.Duration, hasOverride bool, reason string, req *http.Request, err error) bool {
	delay := override
	if !hasOverride {
		delay = calcBackoff(attempt, c.baseDelay, c.maxDelay, c.factor)
	}

	c.logRetry(req, attempt, delay, reason, err)

	if delay <= 0 {
		return ctx.Err() == nil
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// logRetry はリトライの試行回数・待機時間・理由をログ出力する。
// トークンや Authorization ヘッダの値は出力しない。URL はスキーム+ホストのみとし、
// パス・クエリ文字列は出力しない。Discord webhook のようにパス自体にシークレットを
// 含む URL があるため、汎用クライアントとしてはパスも安全とはみなさない。
// err もそのまま出力しない。net/http のエラーは *url.Error でラップされており、
// その Error() 文字列にはリクエスト URL（パス・クエリ含む）がそのまま埋め込まれるため、
// *url.Error の場合は内側の Err のみを出力する。
func (c *Client) logRetry(req *http.Request, attempt int, delay time.Duration, reason string, err error) {
	safeURL := &url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host}
	attrs := []any{
		"method", req.Method,
		"host", safeURL.String(),
		"attempt", attempt + 1,
		"wait", delay.String(),
		"reason", reason,
	}
	if err != nil {
		attrs = append(attrs, "error", SanitizeError(err))
	}
	c.logger.Warn("httpclient: リトライします", attrs...)
}

// SanitizeError はログ出力・エラーメッセージ用にエラー文字列から URL（パス・クエリ含む）を
// 取り除く。net/http が返すエラー（Client.Do の接続エラーや http.NewRequestWithContext の
// URL パースエラー）は *url.Error でラップされており、その Error() はリクエスト URL をそのまま
// 埋め込むため、その場合は内側の Err のみを返す。webhook URL のようにパス自体に
// シークレットを含む URL を扱う呼び出し元（internal/notify 等）は、client.Do や
// http.NewRequest が返すエラーをログ出力・エラーラップする前に必ずこれを通すこと。
func SanitizeError(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err.Error()
	}
	return err.Error()
}

// rewindBody は再試行のためにリクエストボディを先頭に巻き戻す。
// ボディが無い場合は何もしない。GetBody が設定されていないボディ付きリクエストは
// 再送不能なためエラーを返す（黙って空のボディを送らない）。
func rewindBody(req *http.Request) error {
	if req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	if req.GetBody == nil {
		return &bodyNotRewindableError{}
	}
	body, err := req.GetBody()
	if err != nil {
		return err
	}
	req.Body = body
	return nil
}

type bodyNotRewindableError struct{}

func (e *bodyNotRewindableError) Error() string {
	return "リクエストボディを再送できません（GetBody が設定されていません）"
}

// drainAndClose はレスポンスボディを読み捨ててから閉じ、コネクションの再利用を可能にする。
func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
}
