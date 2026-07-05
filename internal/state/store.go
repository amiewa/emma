package state

import "path/filepath"

// sourcesFileName はソース状態（ETag 等）を保存するファイル名である。
// 全ターゲットで共有される（ソースの ETag はターゲット非依存のため）。
const sourcesFileName = "_sources.json"

// Store は STATE_DIR 配下のターゲット状態・ソース状態を読み書きする。
type Store struct {
	dir string // STATE_DIR
}

// NewStore は dir を STATE_DIR として使う Store を返す。
// dir の既定値（"./state"）の適用は呼び出し側（cmd/emma/main.go）の責務であり、
// ここでは与えられた値をそのまま使う。
func NewStore(dir string) *Store {
	return &Store{dir: dir}
}

// targetPath はターゲット name の状態ファイルパスを返す。
// name は config バリデーションで ^[a-z0-9][a-z0-9_-]*$ に制約されているため、
// ファイル名として安全に使用できる。
func (s *Store) targetPath(name string) string {
	return filepath.Join(s.dir, name+".json")
}

// sourcesPath はソース状態ファイルのパスを返す。
func (s *Store) sourcesPath() string {
	return filepath.Join(s.dir, sourcesFileName)
}
