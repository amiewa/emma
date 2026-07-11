// Package provider は Misskey/Mastodon インスタンスへの禁止メールドメイン
// リスト読み取り・適用を抽象化するインターフェースを定義する。
// 具象実装（Mastodon/Misskey）は本パッケージの mastodon.go/misskey.go
// （後続ステップ）で提供される。
package provider

import (
	"context"
	"fmt"
)

// Type() が返すターゲット種別。config.yaml の targets[].type と対応する。
const (
	TypeMisskey  = "misskey"
	TypeMastodon = "mastodon"
)

// Provider は1つのターゲット（Misskey/Mastodon インスタンス）に対する
// 禁止メールドメインリストの読み取り・適用を行う。
type Provider interface {
	// Name はターゲット名（config.yaml の targets[].name）を返す。
	Name() string

	// Type は TypeMisskey または TypeMastodon を返す。
	Type() string

	// Read は現在サーバー側に設定されているブロックドメイン一覧を返す。
	//
	// Misskey の Apply は全件上書き方式のため、Apply の直前に Read が
	// 成功していることが安全上の前提となる。読み取りに失敗した場合、
	// 呼び出し側は絶対に Apply を呼び出してはならない（読み取り失敗時の
	// 書き込み禁止は本ツール最重要の安全装置である）。
	Read(ctx context.Context) ([]string, error)

	// Apply はドメインリストを適用する。
	//
	// params.Domains には呼び出し側（scheduler）で
	// source ∪ global_manual ∪ target_manual をマージした最終リストが
	// 渡される。Provider は原則「渡されたリストを書く」ことに集中するが、
	// Misskey は全件上書き方式のため AllowRemoval=false のとき
	// 現在値との union を取る必要がある。この現在値は Apply 呼び出し前の
	// Read 結果を実装側で保持して使ってもよいし、Apply 内で改めて
	// Read を呼び直してもよい（どちらを選ぶかは実装の自由）。
	//
	// エラー時、実装は途中経過（それまでの成功件数を反映した非nilの
	// *ApplyResult）を返してもよい。ただし呼び出し側は err != nil の場合、
	// 結果の値を参考情報としてのみ扱い、成功とみなしてはならない。
	Apply(ctx context.Context, params ApplyParams) (*ApplyResult, error)
}

// ApplyParams は Apply に渡す適用パラメータである。
type ApplyParams struct {
	// Domains は最終的に適用すべきドメインリスト
	// （source ∪ global_manual ∪ target_manual、呼び出し側でマージ済み）。
	Domains []string

	// AllowRemoval が true のとき、Domains にない既存ドメインの削除を許可する。
	// false のときは追加のみ（add-only）。
	AllowRemoval bool

	// DryRun が true のとき、実際の書き込みは行わずログ出力のみで終える。
	DryRun bool

	// SourcesHadError が true のとき、このサイクルで一部ソースの取得に
	// 失敗している。AllowRemoval=true であっても削除を抑制し、
	// add-only へ降格して継続すること（正規ブロックの誤削除を防ぐため）。
	SourcesHadError bool
}

// ApplyResult は Apply の実行結果である。
type ApplyResult struct {
	Added   int // 新規追加した件数
	Removed int // 削除した件数
	Total   int // 適用後の最終件数
	Skipped int // バリデーションエラー・冪等化等で skip した件数

	// Incomplete が true のとき、Apply は err=nil で成功扱いを返しているが、
	// レート制限や1サイクルあたりの上限により Domains 全体をまだ反映しきれて
	// いない（残りは次サイクルへ持ち越される）。呼び出し側はこれを失敗として
	// 扱ってはならない（target_status を failing にしない）が、ログや通知で
	// 区別してよい。
	Incomplete bool
}

// APIError は Read/Apply がターゲット API から非2xx応答を受けたことを表す。
// 呼び出し側（scheduler）は errors.As でこれを検出し、StatusCode に応じた
// 状態遷移（410 → gone 等）を判定する。
type APIError struct {
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("API エラー: status=%d", e.StatusCode)
}
