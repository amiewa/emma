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
	Body string
	ETag string // type=url のときのみ意味を持つ（情報用途。次回送信はしない）。
}

// fetchOne は1つのソース（HTTP または ローカルファイル）を取得する。
// type=url の場合、常に無条件 GET で全件取得する（If-None-Match は送らない）。
// ドメインリスト本体を state に保存しない設計のため、条件付き GET で 304 を
// 受けてしまうと当該ソースの寄与がゼロになり、統合結果が崩壊してしまう
// （実運用で misskey の急変ガードが誤発火する原因になった）。
func fetchOne(ctx context.Context, client *httpclient.Client, src config.Source) (*fetchResult, error) {
	switch src.Type {
	case "file":
		return fetchFile(src.Path)
	case "url":
		return fetchURL(ctx, client, src.URL)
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

func fetchURL(ctx context.Context, client *httpclient.Client, url string) (*fetchResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("リクエストの作成に失敗しました（%s）: %w", url, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTPソースの取得に失敗しました（%s）: %w", url, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTPソースの取得に失敗しました（%s）: status=%d", url, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("レスポンスボディの読み込みに失敗しました（%s）: %w", url, err)
	}

	return &fetchResult{Body: string(body), ETag: resp.Header.Get("ETag")}, nil
}
