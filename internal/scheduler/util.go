package scheduler

import "io"

// drainAndClose はレスポンスボディを読み捨ててから閉じ、コネクションの再利用を可能にする。
func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
}
