package state

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// CurrentSourceSchemaVersion は現在サポートするソース状態のスキーマバージョンである。
const CurrentSourceSchemaVersion = 1

// SourceEntry はソース1件（URL単位）の取得状態である。
type SourceEntry struct {
	ETag          string     `json:"etag"`
	LastFetchedAt *time.Time `json:"last_fetched_at,omitempty"`
	LastCount     int        `json:"last_count"`
}

// SourcesState は全ソース（HTTP のみ。file ソースは対象外）の取得状態である。
// ターゲットに依存せず全ターゲットで共有される（_sources.json）。
type SourcesState struct {
	SchemaVersion int                    `json:"schema_version"`
	Sources       map[string]SourceEntry `json:"sources"` // key = source URL
}

// LoadSources はソース状態を読み込む。
// ファイルが存在しない場合はゼロ値を返す。schema_version が現在のバージョンと
// 異なる場合はエラーとする。
func (s *Store) LoadSources() (*SourcesState, error) {
	path := s.sourcesPath()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &SourcesState{}, nil
		}
		return nil, fmt.Errorf("ソース状態ファイルの読み込みに失敗しました（%s）: %w", path, err)
	}

	var st SourcesState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("ソース状態ファイルの形式が不正です（%s）: %w", path, err)
	}

	if st.SchemaVersion != CurrentSourceSchemaVersion {
		return nil, fmt.Errorf(
			"ソース状態ファイルの schema_version が未対応です（%s）: got=%d want=%d",
			path, st.SchemaVersion, CurrentSourceSchemaVersion,
		)
	}

	return &st, nil
}

// SaveSources はソース状態を atomic write で保存する。
// 保存前に schema_version を現在のバージョンへ正規化し、Sources が nil の場合は
// 空マップへ初期化する（JSON 上で null にならないようにするため）。
func (s *Store) SaveSources(st *SourcesState) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("状態ディレクトリの作成に失敗しました（%s）: %w", s.dir, err)
	}

	// 呼び出し元の st を書き換えないよう、正規化はコピーに対して行う。
	local := *st
	local.SchemaVersion = CurrentSourceSchemaVersion
	if local.Sources == nil {
		local.Sources = map[string]SourceEntry{}
	}

	data, err := json.MarshalIndent(&local, "", "  ")
	if err != nil {
		return fmt.Errorf("ソース状態のシリアライズに失敗しました: %w", err)
	}

	return atomicWrite(s.sourcesPath(), data)
}
