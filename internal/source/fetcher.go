package source

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
)

// このパッケージはソース URL・ファイルパスをエラーメッセージ・ログにそのまま
// 出力する。source は公開のブロックリスト配布元（GitHub raw 等）とローカル
// ファイルのみを扱う前提であり、認証情報やトークンを含む URL を config の
// sources に指定してはならない（秘匿情報が必要なターゲット接続は
// internal/provider・internal/httpclient 側の責務）。

// fetchResult は単一ソースの取得結果である。
type fetchResult struct {
	Body        string
	ETag        string // type=url かつ 200 のときのみ意味を持つ。file/304 では空。
	NotModified bool   // type=url かつ 304 のときのみ true。
}

// fetchOne は1つのソース（HTTP または ローカルファイル）を取得する。
// type=url の場合、prevETag が空でなければ If-None-Match ヘッダを付与する。
// 304 が返った場合は NotModified=true とし、Body は空のまま返す
// （寄与ゼロ。前回のドメインリストは state に保存していないため再利用しない）。
func fetchOne(ctx context.Context, client *httpclient.Client, src config.Source, prevETag string) (*fetchResult, error) {
	switch src.Type {
	case "file":
		return fetchFile(src.Path)
	case "url":
		return fetchURL(ctx, client, src.URL, prevETag)
	default:
		return nil, fmt.Errorf("未対応のソース種別です: %q", src.Type)
	}
}

func fetchFile(path string) (*fetchResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("ファイルソースの読み込みに失敗しました（%s）: %w", path, err)
	}
	return &fetchResult{Body: string(data)}, nil
}

func fetchURL(ctx context.Context, client *httpclient.Client, url, prevETag string) (*fetchResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("リクエストの作成に失敗しました（%s）: %w", url, err)
	}
	if prevETag != "" {
		req.Header.Set("If-None-Match", prevETag)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTPソースの取得に失敗しました（%s）: %w", url, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusNotModified {
		return &fetchResult{NotModified: true}, nil
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTPソースの取得に失敗しました（%s）: status=%d", url, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("レスポンスボディの読み込みに失敗しました（%s）: %w", url, err)
	}

	return &fetchResult{Body: string(body), ETag: resp.Header.Get("ETag")}, nil
}
