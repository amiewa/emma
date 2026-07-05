// Package safety は emma の安全機構（初回ガード・急変ガード）を提供する。
// 「壊さない・空で上書きしない・急変を弾く」という全体方針をこのパッケージで担保する。
package safety

import "github.com/amiewa/emma/internal/state"

// IsFirstRun はターゲット状態から初回実行かどうかを判定する。
//
// 初回時の実際の動作（ドライラン強制・state 初期化）は呼び出し側
// （scheduler）の責務であり、本関数は判定のみを行う。
func IsFirstRun(st *state.TargetState) bool {
	return !st.Initialized
}
