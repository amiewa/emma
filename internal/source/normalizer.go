// Package source は禁止メールドメインの取得元（HTTP / ローカルファイル）から
// 生テキストを取得し、正規化・重複排除・複数ソースの統合を行う。
package source

import (
	"sort"
	"strings"
)

// maxDomainLength はドメイン全体の最大文字数（RFC 1035 準拠）。
const maxDomainLength = 253

// maxLabelLength はドメインの1ラベル（`.` で区切られた各セグメント）の最大文字数。
const maxLabelLength = 63

// Normalize は生テキストを行単位で正規化し、有効なドメインのみを重複なく・
// ソート済みで返す。パイプライン（ハンドオーバー文書 §8 準拠）:
//
//	入力(行単位) → CR除去 → trim → 空行skip → コメント行skip(#先頭)
//	→ lowercase → バリデーション → 重複排除(set) → 出力
//
// 出力を毎回ソートするのは、差分計算・テストの結果を決定的にするため。
func Normalize(raw string) []string {
	raw = strings.TrimPrefix(raw, "\ufeff") // UTF-8 BOM 除去（先頭ドメインの誤除去を防ぐ）
	raw = strings.ReplaceAll(raw, "\r", "")
	lines := strings.Split(raw, "\n")

	seen := make(map[string]struct{})
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.ToLower(line)
		if !validateDomain(line) {
			continue
		}
		seen[line] = struct{}{}
	}

	result := make([]string, 0, len(seen))
	for d := range seen {
		result = append(result, d)
	}
	sort.Strings(result)
	return result
}

// validateDomain はドメイン形式の妥当性を検証する。
//
// 条件:
//   - 空文字でない
//   - `@` を含まない
//   - 全体が maxDomainLength 文字以下
//   - ドット区切りで2セグメント以上（TLD 単体は弾く）
//   - 各ラベルが maxLabelLength 文字以下・使用可能文字は a-z/0-9/- のみ・
//     先頭/末尾のハイフンは不可
func validateDomain(d string) bool {
	if d == "" {
		return false
	}
	if strings.Contains(d, "@") {
		return false
	}
	if len(d) > maxDomainLength {
		return false
	}

	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return false
	}

	for _, label := range labels {
		if !validateLabel(label) {
			return false
		}
	}
	return true
}

// validateLabel はドメインの1ラベルを検証する。
func validateLabel(label string) bool {
	if label == "" || len(label) > maxLabelLength {
		return false
	}
	if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
		return false
	}
	for _, r := range label {
		if !isValidLabelChar(r) {
			return false
		}
	}
	return true
}

// isValidLabelChar は a-z, 0-9, - のみを許可する。
func isValidLabelChar(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z':
		return true
	case r >= '0' && r <= '9':
		return true
	case r == '-':
		return true
	default:
		return false
	}
}
