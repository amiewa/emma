// Package notify は emma の通知システム（Discord webhook / Fediverse DM）を提供する。
// 通知は best-effort であり、失敗してもメインジョブ（スケジューラのサイクル）を止めない。
//
// NewDiscordNotifier / NewFediverseNotifier に渡す *httpclient.Client は、通知専用に
// 低いリトライ回数（1〜2回。httpclient.WithMaxRetries）で構築したものを使うこと。
// メインの Provider 通信用クライアント（既定 3 回）をそのまま流用すると、通知失敗時の
// リトライがメインジョブの完了を不必要に遅延させうる。
package notify

import (
	"context"
	"time"
)

// イベント種別。config.yaml の notify.events や state.TargetState.TargetStatus の
// 状態遷移から導出される。
const (
	EventFailing     = "failing"      // 連続失敗が閾値に到達
	EventGone        = "gone"         // 410 Gone を検知（恒久消滅の可能性）
	EventRecovered   = "recovered"    // failing/gone から ok へ復帰
	EventSourceError = "source_error" // ソース取得の一時的失敗（全滅）
	EventAnomaly     = "anomaly"      // 急変ガード発火（Block/Warn 問わず）
)

// Event は1件の通知内容を表す。
type Event struct {
	TargetName string
	EventType  string
	Message    string
	Count      int // 適用（予定）件数。文脈上意味がない場合は0のまま
	Timestamp  time.Time
}

// Notifier は1つの通知チャンネル（Discord / Fediverse 等）への送信を抽象化する。
type Notifier interface {
	Notify(ctx context.Context, ev Event) error
}
