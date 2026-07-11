package source

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/amiewa/emma/internal/config"
	"github.com/amiewa/emma/internal/httpclient"
	"github.com/amiewa/emma/internal/state"
)

// FetchResult は全ソース統合後の取得結果である。
type FetchResult struct {
	Domains          []string // 統合・正規化・重複排除済みのドメインリスト（ソート済み）
	SourcesHadError  bool     // 1つ以上のソースが失敗した
	AllSourcesFailed bool     // 全ソースが失敗した（呼び出し側は書き込みを中止すること）
}

// FetchAll は全ソースを取得・正規化・統合する。
//
// URL ソースは毎回無条件 GET で全件取得する（If-None-Match は送らない）。
// ドメインリスト自体は state に保存しない設計のため、条件付き GET で 304 を
// 受けるとそのソースの寄与がゼロになり統合結果が崩壊してしまうためである。
// 取得に成功した HTTP ソースの ETag は情報用途として sourceState に記録する
// （保存は呼び出し側の責務）。file ソースは ETag の概念がないため
// sourceState には含めない。
//
// 全ソースが失敗した場合は書き込み中止のトリガとして AllSourcesFailed=true と
// エラーを返す（安全のため、呼び出し側はこの場合ドメインリストを適用してはならない）。
// 一部のみ失敗した場合は取得できたソースだけで継続し、SourcesHadError=true をセットする
// （呼び出し側 Provider は削除を抑制し add-only へ降格すること）。
func FetchAll(
	ctx context.Context,
	client *httpclient.Client,
	sources []config.Source,
	sourceState *state.SourcesState,
) (*FetchResult, error) {
	if sourceState.Sources == nil {
		sourceState.Sources = map[string]state.SourceEntry{}
	}

	union := make(map[string]struct{})
	var (
		hadError     bool
		successCount int
	)

	for _, src := range sources {
		res, err := fetchOne(ctx, client, src)
		if err != nil {
			hadError = true
			slog.Warn("source: ソース取得に失敗しました", "type", src.Type, "error", err)
			continue
		}

		successCount++

		domains := Normalize(res.Body)
		for _, d := range domains {
			union[d] = struct{}{}
		}

		if src.Type == "url" {
			now := time.Now()
			sourceState.Sources[src.URL] = state.SourceEntry{
				ETag:          res.ETag,
				LastFetchedAt: &now,
				LastCount:     len(domains),
			}
		}
	}

	if successCount == 0 {
		return &FetchResult{SourcesHadError: hadError, AllSourcesFailed: true},
			fmt.Errorf("全てのソース取得に失敗しました（%d件）", len(sources))
	}

	result := &FetchResult{SourcesHadError: hadError}

	domains := make([]string, 0, len(union))
	for d := range union {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	result.Domains = domains

	return result, nil
}
