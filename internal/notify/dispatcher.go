package notify

import (
	"context"
	"log/slog"
)

// Dispatcher は複数の Notifier へ best-effort で配信する。
// 通知の送信失敗はメインジョブ（スケジューラのサイクル）を止めない。
type Dispatcher struct {
	notifiers     []Notifier
	logger        *slog.Logger
	allowedEvents map[string]bool // nil = 全イベントを許可（config.yaml の notify.events 未指定時の既定）
}

// NewDispatcher は notifiers へ配信する Dispatcher を返す。
func NewDispatcher(logger *slog.Logger, notifiers ...Notifier) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{notifiers: notifiers, logger: logger}
}

// AllowEvents は Dispatch する対象のイベント種別を制限する
// （config.yaml の notify.events に対応）。引数が空の場合は制限を解除し、
// 全イベントを許可する状態に戻す。
func (d *Dispatcher) AllowEvents(events ...string) *Dispatcher {
	if len(events) == 0 {
		d.allowedEvents = nil
		return d
	}
	m := make(map[string]bool, len(events))
	for _, e := range events {
		m[e] = true
	}
	d.allowedEvents = m
	return d
}

// Dispatch は全 Notifier に順に送信し、1つでも成功したら anySuccess=true を返す。
//
// 通知先が1つも設定されていない場合（notifiers が空）、または AllowEvents で
// このイベント種別が許可されていない場合は true を返す。送るべきチャンネルが
// 無い（あるいは設定上送るべきでない）状態を「確定」として扱い、呼び出し側
// （scheduler）が last_notified_status を前進できるようにする。false のままだと
// 該当環境で毎サイクル再送を試み続けることになるため。
func (d *Dispatcher) Dispatch(ctx context.Context, ev Event) (anySuccess bool) {
	if len(d.notifiers) == 0 {
		return true
	}
	if d.allowedEvents != nil && !d.allowedEvents[ev.EventType] {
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
