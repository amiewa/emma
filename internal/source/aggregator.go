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

	// AllNotModified は失敗ソースが無く、全ソースが304だった（変更なし。Domainsは空）
	// ことを示す。SourcesHadError=true のときは決して true にならない
	// （失敗ソースがある状態を「変更なし」として扱い、通知や削除抑制の判断を
	// 握りつぶすことを防ぐため）。呼び出し側は AllNotModified だけでなく
	// SourcesHadError も必ず確認すること。
	AllNotModified bool
}

// FetchAll は全ソースを取得・正規化・統合する。
//
// sourceState を参照して HTTP ソースの ETag を送信し、304 の場合はそのソースの
// 寄与をゼロとして扱う（ドメインリスト自体は state に保存しない設計のため、
// 304 時に前回のリストを再利用することはできない）。取得に成功した HTTP ソースは
// sourceState を更新する（保存は呼び出し側の責務）。file ソースは ETag の概念が
// ないため sourceState には含めない。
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
		notModCount  int
	)

	for _, src := range sources {
		prevETag := ""
		if src.Type == "url" {
			prevETag = sourceState.Sources[src.URL].ETag
		}

		res, err := fetchOne(ctx, client, src, prevETag)
		if err != nil {
			hadError = true
			slog.Warn("source: ソース取得に失敗しました", "type", src.Type, "error", err)
			continue
		}

		successCount++

		if res.NotModified {
			notModCount++
			continue
		}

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

	// SourcesHadError=true のときは「変更なし」と誤認識させない。
	// 失敗ソースの寄与が失われている可能性があるため、呼び出し側には必ず
	// 通常の Domains 集計結果（＋SourcesHadError）を渡し、削除抑制の判断に回す。
	if !hadError && notModCount == successCount {
		result.AllNotModified = true
		return result, nil
	}

	domains := make([]string, 0, len(union))
	for d := range union {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	result.Domains = domains

	return result, nil
}
