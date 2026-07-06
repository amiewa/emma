package notify

import (
	"context"
	"log/slog"
)

// Dispatcher は複数の Notifier へ best-effort で配信する。
// 通知の送信失敗はメインジョブ（スケジューラのサイクル）を止めない。
type Dispatcher struct {
	notifiers []Notifier
	logger    *slog.Logger
}

// NewDispatcher は notifiers へ配信する Dispatcher を返す。
func NewDispatcher(logger *slog.Logger, notifiers ...Notifier) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{notifiers: notifiers, logger: logger}
}

// Dispatch は全 Notifier に順に送信し、1つでも成功したら anySuccess=true を返す。
//
// 通知先が1つも設定されていない場合（notifiers が空）は true を返す。送るべき
// チャンネルが無い状態を「確定」として扱い、呼び出し側（scheduler）が
// last_notified_status を前進できるようにする。false のままだと通知先未設定の
// 環境で毎サイクル再送を試み続けることになるため。
func (d *Dispatcher) Dispatch(ctx context.Context, ev Event) (anySuccess bool) {
	if len(d.notifiers) == 0 {
		return true
	}

	for _, n := range d.notifiers {
		if err := n.Notify(ctx, ev); err != nil {
			d.logger.Warn("notify: 通知の送信に失敗しました",
				"target", ev.TargetName, "event", ev.EventType, "error", err)
			continue
		}
		anySuccess = true
	}
	return anySuccess
}
