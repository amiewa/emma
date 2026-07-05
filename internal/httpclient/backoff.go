package httpclient

import (
	"crypto/rand"
	"math/big"
	"strconv"
	"time"
)

// calcBackoff は指数バックオフ + フルジッタを計算する。
// delay = min(maxDelay, base * factor^attempt) とし、その [0, delay] の範囲で
// 一様乱数を返す（フルジッタ）。attempt は 0 始まり（0 回目のリトライ待機）。
// 乱数は crypto/rand を使う（math/rand の seed 管理を避けるため）。
func calcBackoff(attempt int, base, maxDelay time.Duration, factor float64) time.Duration {
	if base <= 0 {
		return 0
	}

	delay := float64(base)
	for i := 0; i < attempt; i++ {
		delay *= factor
		if delay >= float64(maxDelay) {
			delay = float64(maxDelay)
			break
		}
	}
	if delay > float64(maxDelay) {
		delay = float64(maxDelay)
	}
	if delay <= 0 {
		return 0
	}

	return fullJitter(time.Duration(delay))
}

// fullJitter は [0, d] の範囲で一様乱数の time.Duration を返す。
func fullJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d)+1))
	if err != nil {
		// 乱数生成に失敗した場合は安全側に倒し、ジッタなしで上限まで待つ。
		return d
	}
	return time.Duration(n.Int64())
}

// parseRetryAfter は Retry-After ヘッダの値（秒。整数または float。例: "2", "0.5"）を
// time.Duration に変換する。HTTP-date 形式（例: "Wed, 21 Oct 2015 07:28:00 GMT"）は
// 本ツールが通信する対象 API（Discord/Misskey/Mastodon）では使用されないため非対応。
// 空文字・不正な値の場合は ok=false を返す。負値は 0 に丸める。
func parseRetryAfter(v string) (d time.Duration, ok bool) {
	if v == "" {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, false
	}
	if seconds < 0 {
		seconds = 0
	}
	return time.Duration(seconds * float64(time.Second)), true
}
