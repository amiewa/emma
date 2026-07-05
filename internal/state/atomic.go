// Package state はターゲット・ソースの実行状態を JSON ファイルとして
// 永続化する。書き込みは atomic write（一時ファイル→rename）で行い、
// 途中失敗時に既存ファイルを壊さないことを保証する。
package state

import (
	"fmt"
	"os"
	"path/filepath"
)

// atomicFilePerm は atomic write で作成するファイルのパーミッションである。
const atomicFilePerm = 0o644

// atomicWrite は path と同一ディレクトリに一時ファイルを作成して書き込み、
// 完了後に rename することでファイル更新を原子的に行う。
// rename 前に失敗した場合は既存の path は一切変更されない。
func atomicWrite(path string, data []byte) (err error) {
	dir := filepath.Dir(path)

	tmp, err := os.CreateTemp(dir, ".emma-*.tmp")
	if err != nil {
		return fmt.Errorf("状態ファイルの一時ファイル作成に失敗しました（%s）: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			// ベストエフォートの後始末。削除に失敗しても呼び出し元へは
			// 既に確定している本来のエラーを返すため、ここでは意図的に無視する。
			_ = os.Remove(tmpName)
		}
	}()

	if err = tmp.Chmod(atomicFilePerm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("状態ファイルのパーミッション設定に失敗しました（%s）: %w", tmpName, err)
	}

	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("状態ファイルの書き込みに失敗しました（%s）: %w", tmpName, err)
	}

	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("状態ファイルの同期に失敗しました（%s）: %w", tmpName, err)
	}

	if err = tmp.Close(); err != nil {
		return fmt.Errorf("状態ファイルのクローズに失敗しました（%s）: %w", tmpName, err)
	}

	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("状態ファイルの置き換えに失敗しました（%s → %s）: %w", tmpName, path, err)
	}

	return nil
}
