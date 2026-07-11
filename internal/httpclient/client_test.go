package httpclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testOpts はテスト用に待機時間を極小化した Option 群を返す。
func testOpts(extra ...Option) []Option {
	base := []Option{
		WithBaseDelay(1 * time.Millisecond),
		WithMaxDelay(20 * time.Millisecond),
		WithFactor(2),
		WithTimeout(2 * time.Second),
	}
	return append(base, extra...)
}

func TestDo_RetriesOnTemporaryErrorThenSucceeds(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(testOpts()...)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("calls = %d, want 3", got)
	}
}

func TestDo_RetryExhaustionReturnsLastResponse(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := New(testOpts(WithMaxRetries(2))...)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do returned error, want final response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("StatusCode = %d, want 503", resp.StatusCode)
	}
	// 総試行回数 = 1 + maxRetries
	if got, want := atomic.LoadInt32(&calls), int32(3); got != want {
		t.Errorf("calls = %d, want %d", got, want)
	}
}

func TestDo_ConnectionErrorExhaustionReturnsError(t *testing.T) {
	// 接続を確実に拒否させるため、listen だけして即座に閉じたポートへ接続する。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve a port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // 直後に閉じ、以降の接続は connection refused になる

	c := New(testOpts(WithMaxRetries(1))...)
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr, nil)

	_, err = c.Do(req)
	if err == nil {
		t.Fatal("Do succeeded against closed port, want error")
	}
}

func TestDo_RetryAfterHeaderTakesPriorityOverBackoff(t *testing.T) {
	var calls int32
	var firstCallAt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			firstCallAt = time.Now()
			w.Header().Set("Retry-After", "0.05")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// バックオフの base/cap は極小のままにし、Retry-After (50ms) が優先されることを検証する。
	c := New(testOpts()...)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	elapsed := time.Since(firstCallAt)
	if elapsed < 40*time.Millisecond {
		t.Errorf("elapsed = %v, want >= ~50ms (Retry-After should take priority)", elapsed)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200", resp.StatusCode)
	}
}

func TestDo_429WithoutRetryAfterUsesBackoff(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n < 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(testOpts()...)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200", resp.StatusCode)
	}
}

// TestDo_WithRetry429FalseReturnsImmediatelyWithoutRetrying は、
// WithRetry429(false) を指定した場合に429を一切リトライせず、1回目のレスポンスを
// そのまま（エラーにせず）即座に返すことを確認する再発防止テスト。
//
// 429を（Retry-After尊重・最大5分の待機付きで）リトライする既定挙動のままだと、
// 呼び出し側が独自のレート制限バックオフ戦略（例: emma の Mastodon provider の
// サイクルを跨いだ予算制御）を持つ場合に、リトライ待機中に呼び出し側の
// コンテキストデッドラインを超過し、429という事実そのものが context error に
// すり替わって呼び出し側から見えなくなるおそれがある。WithRetry429(false) は
// これを避けるための明示的なオプトアウトである。
func TestDo_WithRetry429FalseReturnsImmediatelyWithoutRetrying(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Retry-After", "300") // リトライされれば長時間待たされるはずの値
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := New(testOpts(WithMaxRetries(3), WithRetry429(false))...)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

	start := time.Now()
	resp, err := c.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("StatusCode = %d, want 429", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1（429をリトライしない）", got)
	}
	if elapsed >= 1*time.Second {
		t.Errorf("elapsed = %v, want well under 1s（Retry-Afterを無視して即座に返す）", elapsed)
	}
}

func TestDo_RetryAfterZero_RetriesImmediatelyWithoutBackoff(t *testing.T) {
	var calls int32
	var firstCallAt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			firstCallAt = time.Now()
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// バックオフの基本待機を大きくしておき、"Retry-After: 0"（ヘッダ未設定ではなく
	// 明示的に即時再試行を指示している）が計算済みバックオフへフォールバックせず、
	// 実質待機なしで再試行されることを検証する。
	// しきい値は基本待機の 1/10 に取り、フルジッタ（[0, base] の一様乱数）へ
	// 退行した場合でも偶然しきい値を下回って regression を見逃す確率を十分低く抑える
	// （base=3s, しきい値=300ms なら誤検知率は理論上 10%）。
	const base = 3 * time.Second
	const threshold = 300 * time.Millisecond
	c := New(WithBaseDelay(base), WithMaxDelay(base), WithFactor(2), WithTimeout(2*time.Second))
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	elapsed := time.Since(firstCallAt)
	if elapsed >= threshold {
		t.Errorf("elapsed = %v, want well under %v (Retry-After: 0 should skip backoff, not fall back to it)", elapsed, threshold)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200", resp.StatusCode)
	}
}

func TestDo_NonRetryableStatuses(t *testing.T) {
	statuses := []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusGone,
		http.StatusUnprocessableEntity,
	}

	for _, status := range statuses {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				w.WriteHeader(status)
			}))
			defer srv.Close()

			c := New(testOpts()...)
			req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

			resp, err := c.Do(req)
			if err != nil {
				t.Fatalf("Do failed: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != status {
				t.Errorf("StatusCode = %d, want %d", resp.StatusCode, status)
			}
			if got := atomic.LoadInt32(&calls); got != 1 {
				t.Errorf("calls = %d, want 1 (no retry)", got)
			}
		})
	}
}

func TestDo_RetryableStatuses(t *testing.T) {
	statuses := []int{
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	}

	for _, status := range statuses {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := atomic.AddInt32(&calls, 1)
				if n < 2 {
					w.WriteHeader(status)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			c := New(testOpts()...)
			req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

			resp, err := c.Do(req)
			if err != nil {
				t.Fatalf("Do failed: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusOK {
				t.Errorf("StatusCode = %d, want 200 after retry", resp.StatusCode)
			}
			if got := atomic.LoadInt32(&calls); got != 2 {
				t.Errorf("calls = %d, want 2 (one retry)", got)
			}
		})
	}
}

func TestDo_TimeoutRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			time.Sleep(150 * time.Millisecond)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(testOpts(WithTimeout(30 * time.Millisecond))...)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("calls = %d, want 2 (first timed out, second succeeded)", got)
	}
}

func TestDo_ContextCancelAbortsImmediately(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	// バックオフを長めにし、待機中に確実にキャンセルできるようにする。
	c := New(WithBaseDelay(5*time.Second), WithMaxDelay(5*time.Second), WithFactor(2), WithTimeout(2*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)

	done := make(chan struct{})
	var err error
	go func() {
		_, err = c.Do(req)
		close(done)
	}()

	// 最初のレスポンス（503）を受け取ってバックオフ待機に入るのを少し待ってからキャンセルする。
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Do did not return promptly after context cancellation")
	}
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Do succeeded after context cancellation, want error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("Do took %v to abort after cancel, want prompt return", elapsed)
	}
}

func TestDo_RetriesResendRequestBody(t *testing.T) {
	var calls int32
	var receivedBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		receivedBodies = append(receivedBodies, string(body))
		n := atomic.AddInt32(&calls, 1)
		if n < 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(testOpts()...)
	req, _ := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader([]byte(`{"domain":"example.com"}`)))

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200", resp.StatusCode)
	}
	if len(receivedBodies) != 2 {
		t.Fatalf("received %d requests, want 2", len(receivedBodies))
	}
	for i, b := range receivedBodies {
		if b != `{"domain":"example.com"}` {
			t.Errorf("request %d body = %q, want the original JSON body", i, b)
		}
	}
}

// --- calcBackoff ---

func TestCalcBackoff_WithinBounds(t *testing.T) {
	base := 10 * time.Millisecond
	maxDelay := 100 * time.Millisecond
	factor := 2.0

	for attempt := 0; attempt < 10; attempt++ {
		want := float64(base)
		for i := 0; i < attempt; i++ {
			want *= factor
			if want >= float64(maxDelay) {
				want = float64(maxDelay)
				break
			}
		}
		upperBound := time.Duration(want)

		for i := 0; i < 20; i++ {
			got := calcBackoff(attempt, base, maxDelay, factor)
			if got < 0 || got > upperBound {
				t.Fatalf("attempt=%d: calcBackoff = %v, want in [0, %v]", attempt, got, upperBound)
			}
		}
	}
}

func TestCalcBackoff_ZeroBase(t *testing.T) {
	if got := calcBackoff(0, 0, time.Second, 2); got != 0 {
		t.Errorf("calcBackoff with base=0 = %v, want 0", got)
	}
}

// --- parseRetryAfter ---

func TestParseRetryAfter(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantOK  bool
		wantDur time.Duration
	}{
		{"integer seconds", "2", true, 2 * time.Second},
		{"float seconds", "0.05", true, 50 * time.Millisecond},
		{"empty", "", false, 0},
		{"non-numeric", "abc", false, 0},
		{"negative clamped to zero", "-1", true, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, ok := parseRetryAfter(tt.input)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if ok && d != tt.wantDur {
				t.Errorf("duration = %v, want %v", d, tt.wantDur)
			}
		})
	}
}

// --- EnvOptions ---

func TestEnvOptions_AppliesEnvValues(t *testing.T) {
	t.Setenv("RETRY_MAX", "5")
	t.Setenv("RETRY_BASE_MS", "10")
	t.Setenv("RETRY_CAP_S", "1")
	t.Setenv("HTTP_TIMEOUT_S", "7")

	c := New(EnvOptions()...)

	if c.maxRetries != 5 {
		t.Errorf("maxRetries = %d, want 5", c.maxRetries)
	}
	if c.baseDelay != 10*time.Millisecond {
		t.Errorf("baseDelay = %v, want 10ms", c.baseDelay)
	}
	if c.maxDelay != 1*time.Second {
		t.Errorf("maxDelay = %v, want 1s", c.maxDelay)
	}
	if c.httpClient.Timeout != 7*time.Second {
		t.Errorf("Timeout = %v, want 7s", c.httpClient.Timeout)
	}
}

func TestEnvOptions_MissingOrInvalidUsesDefaults(t *testing.T) {
	// 明示的に未設定であることを保証する。
	t.Setenv("RETRY_MAX", "")
	t.Setenv("RETRY_BASE_MS", "not-a-number")

	c := New(EnvOptions()...)

	if c.maxRetries != defaultMaxRetries {
		t.Errorf("maxRetries = %d, want default %d", c.maxRetries, defaultMaxRetries)
	}
	if c.baseDelay != defaultBaseDelay {
		t.Errorf("baseDelay = %v, want default %v", c.baseDelay, defaultBaseDelay)
	}
}

func TestEnvOptions_NonPositiveValuesFallBackToDefaults(t *testing.T) {
	// HTTP_TIMEOUT_S=0 は http.Client.Timeout を「タイムアウトなし」にしてしまうため、
	// 0 以下は無効値として既定値にフォールバックする。
	t.Setenv("RETRY_BASE_MS", "0")
	t.Setenv("RETRY_CAP_S", "-1")
	t.Setenv("HTTP_TIMEOUT_S", "0")

	c := New(EnvOptions()...)

	if c.baseDelay != defaultBaseDelay {
		t.Errorf("baseDelay = %v, want default %v", c.baseDelay, defaultBaseDelay)
	}
	if c.maxDelay != defaultMaxDelay {
		t.Errorf("maxDelay = %v, want default %v", c.maxDelay, defaultMaxDelay)
	}
	if c.httpClient.Timeout != defaultTimeout {
		t.Errorf("Timeout = %v, want default %v", c.httpClient.Timeout, defaultTimeout)
	}
}

// --- rewindBody ---

func TestRewindBody_NilBody_NoOp(t *testing.T) {
	req := &http.Request{}
	if err := rewindBody(req); err != nil {
		t.Errorf("rewindBody with nil body returned error: %v", err)
	}
}

func TestRewindBody_NoGetBody_ReturnsError(t *testing.T) {
	// http.NewRequest は bytes/strings リーダに対して GetBody を自動設定するため、
	// GetBody が無いケースを再現するにはリクエストを手動で組み立てる。
	req := &http.Request{Body: io.NopCloser(strings.NewReader("hello"))}

	err := rewindBody(req)
	if err == nil {
		t.Fatal("rewindBody succeeded despite nil GetBody, want error")
	}
}

// --- ログに機密情報が漏れないこと ---

func TestLogRetry_DoesNotLeakSecretsInURL(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	const secretToken = "SECRET_WEBHOOK_TOKEN_12345"
	const secretQuery = "SECRET_QUERY_VALUE_67890"

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n < 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(testOpts(WithLogger(logger))...)
	// Discord webhook のようにパスにトークンを含み、クエリにも機密値を含む URL を模す。
	reqURL := srv.URL + "/api/webhooks/12345/" + secretToken + "?extra=" + secretQuery
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	logged := buf.String()
	if strings.Contains(logged, secretToken) {
		t.Errorf("log output leaked the webhook token:\n%s", logged)
	}
	if strings.Contains(logged, secretQuery) {
		t.Errorf("log output leaked the query secret:\n%s", logged)
	}
}

func TestLogRetry_ConnectionError_DoesNotLeakURLViaErrorMessage(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve a port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	const secretToken = "SECRET_TOKEN_ABC"
	c := New(testOpts(WithMaxRetries(1), WithLogger(logger))...)
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/webhooks/"+secretToken, nil)

	if _, err := c.Do(req); err == nil {
		t.Fatal("Do succeeded against closed port, want error")
	}

	logged := buf.String()
	if strings.Contains(logged, secretToken) {
		t.Errorf("log output leaked the secret token via the error message:\n%s", logged)
	}
}

// --- 並行利用 ---

func TestDo_SafeForConcurrentUse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(testOpts()...)

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
			resp, err := c.Do(req)
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("status = %d, want 200", resp.StatusCode)
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent Do failed: %v", err)
	}
}
