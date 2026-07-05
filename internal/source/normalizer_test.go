package source

import (
	"strings"
	"testing"
)

func TestNormalize_CommentsAndBlankLines(t *testing.T) {
	raw := "# comment\n\nexample.com\n   \n# another\nmailinator.com\n"
	got := Normalize(raw)
	want := []string{"example.com", "mailinator.com"}
	assertStringSlice(t, got, want)
}

func TestNormalize_LowercasesInput(t *testing.T) {
	got := Normalize("EXAMPLE.COM\nMailinator.Com\n")
	want := []string{"example.com", "mailinator.com"}
	assertStringSlice(t, got, want)
}

func TestNormalize_RemovesCarriageReturn(t *testing.T) {
	got := Normalize("example.com\r\nmailinator.com\r\n")
	want := []string{"example.com", "mailinator.com"}
	assertStringSlice(t, got, want)
}

func TestNormalize_DeduplicatesAndSorts(t *testing.T) {
	got := Normalize("b.example.com\na.example.com\nb.example.com\n")
	want := []string{"a.example.com", "b.example.com"}
	assertStringSlice(t, got, want)
}

func TestNormalize_AllowsSubdomains(t *testing.T) {
	got := Normalize("mail.sub.example.com\n")
	want := []string{"mail.sub.example.com"}
	assertStringSlice(t, got, want)
}

func TestNormalize_RejectsInvalidDomains(t *testing.T) {
	raw := strings.Join([]string{
		"notadomain",       // ドット区切りが1セグメントのみ
		"user@example.com", // @ を含む
		"-bad.example.com", // 先頭ハイフン
		"bad-.example.com", // 末尾ハイフン（ラベル "bad-"）
		"",                 // 空行
		"日本語.example.com",  // 不正文字
	}, "\n")
	got := Normalize(raw)
	if len(got) != 0 {
		t.Fatalf("Normalize(%q) = %v, want empty", raw, got)
	}
}

func TestNormalize_BoundaryLengths(t *testing.T) {
	label63 := strings.Repeat("a", maxLabelLength)
	label64 := strings.Repeat("a", maxLabelLength+1)

	valid := label63 + ".com"
	got := Normalize(valid)
	assertStringSlice(t, got, []string{valid})

	invalid := label64 + ".com"
	got = Normalize(invalid)
	if len(got) != 0 {
		t.Fatalf("Normalize(63+1文字ラベル) = %v, want empty", got)
	}
}

func TestNormalize_TotalLengthBoundary(t *testing.T) {
	// 63文字ラベルを4つ . で連結すると 63*4+3=255 文字で253を超える。
	label := strings.Repeat("a", maxLabelLength)
	tooLong := label + "." + label + "." + label + "." + label
	if len(tooLong) <= maxDomainLength {
		t.Fatalf("test setup invalid: len=%d", len(tooLong))
	}
	got := Normalize(tooLong)
	if len(got) != 0 {
		t.Fatalf("Normalize(253文字超) = %v, want empty", got)
	}
}

func TestNormalize_ExactMaxDomainLengthIsAllowed(t *testing.T) {
	// maxLabelLength(63文字)のラベルを可能な限り並べ、最後のラベルで端数調整し
	// 全体をちょうど maxDomainLength(253文字)にする。
	var labels []string
	remaining := maxDomainLength
	for remaining > maxLabelLength+1 { // +1 はラベル間の "."
		labels = append(labels, strings.Repeat("a", maxLabelLength))
		remaining -= maxLabelLength + 1
	}
	labels = append(labels, strings.Repeat("a", remaining))
	exact := strings.Join(labels, ".")
	if len(exact) != maxDomainLength {
		t.Fatalf("test setup invalid: len=%d, want %d", len(exact), maxDomainLength)
	}

	got := Normalize(exact)
	assertStringSlice(t, got, []string{exact})
}

func TestNormalize_AllowsHyphenInsideLabel(t *testing.T) {
	got := Normalize("my-mail.example.com\n")
	want := []string{"my-mail.example.com"}
	assertStringSlice(t, got, want)
}

func TestNormalize_StripsUTF8BOM(t *testing.T) {
	got := Normalize("\ufeffexample.com\nmailinator.com\n")
	want := []string{"example.com", "mailinator.com"}
	assertStringSlice(t, got, want)
}

func TestNormalize_FixtureFile(t *testing.T) {
	raw := readTestdata(t, "domains_dirty.txt")
	got := Normalize(raw)
	want := []string{"mailinator.com", "sub.disposable.example", "tempmail.example.org"}
	assertStringSlice(t, got, want)
}

func assertStringSlice(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
