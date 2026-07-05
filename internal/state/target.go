package state

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// CurrentTargetSchemaVersion は現在サポートするターゲット状態のスキーマバージョンである。
const CurrentTargetSchemaVersion = 1

// ターゲットの現在ステータス。
const (
	TargetStatusOK      = "ok"
	TargetStatusFailing = "failing"
	TargetStatusGone    = "gone"
)

// TargetState はターゲット（Misskey/Mastodon インスタンス）1件分の実行状態である。
// ドメインリスト自体は保持せず、件数のみを保持する（§4.1）。
type TargetState struct {
	SchemaVersion       int        `json:"schema_version"`
	Initialized         bool       `json:"initialized"`
	LastRunAt           *time.Time `json:"last_run_at,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	LastAppliedCount    int        `json:"last_applied_count"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	TargetStatus        string     `json:"target_status"`
	LastNotifiedStatus  string     `json:"last_notified_status"`
	LastNotifiedAt      *time.Time `json:"last_notified_at,omitempty"`
}

// LoadTarget はターゲット name の状態を読み込む。
// ファイルが存在しない場合はゼロ値（Initialized=false）を返し、これを
// 初回実行の判定に用いる。schema_version が現在のバージョンと異なる場合はエラーとする。
func (s *Store) LoadTarget(name string) (*TargetState, error) {
	path := s.targetPath(name)

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &TargetState{}, nil
		}
		return nil, fmt.Errorf("ターゲット状態ファイルの読み込みに失敗しました（%s）: %w", path, err)
	}

	var st TargetState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("ターゲット状態ファイルの形式が不正です（%s）: %w", path, err)
	}

	if st.SchemaVersion != CurrentTargetSchemaVersion {
		return nil, fmt.Errorf(
			"ターゲット状態ファイルの schema_version が未対応です（%s）: got=%d want=%d",
			path, st.SchemaVersion, CurrentTargetSchemaVersion,
		)
	}

	return &st, nil
}

// SaveTarget はターゲット name の状態を atomic write で保存する。
// 保存前に schema_version を現在のバージョンへ正規化する。
func (s *Store) SaveTarget(name string, st *TargetState) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("状態ディレクトリの作成に失敗しました（%s）: %w", s.dir, err)
	}

	// 呼び出し元の st を書き換えないよう、正規化はコピーに対して行う。
	local := *st
	local.SchemaVersion = CurrentTargetSchemaVersion

	data, err := json.MarshalIndent(&local, "", "  ")
	if err != nil {
		return fmt.Errorf("ターゲット状態のシリアライズに失敗しました（%s）: %w", name, err)
	}

	return atomicWrite(s.targetPath(name), data)
}
