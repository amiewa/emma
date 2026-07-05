package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mustTime(t *testing.T, s string) *time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("time.Parse(%q) failed: %v", s, err)
	}
	return &tm
}

// --- パス構築 ---

func TestStore_PathConstruction(t *testing.T) {
	s := NewStore("/var/lib/emma/state")

	if got, want := s.targetPath("misskey-1"), filepath.Join("/var/lib/emma/state", "misskey-1.json"); got != want {
		t.Errorf("targetPath = %q, want %q", got, want)
	}
	if got, want := s.sourcesPath(), filepath.Join("/var/lib/emma/state", "_sources.json"); got != want {
		t.Errorf("sourcesPath = %q, want %q", got, want)
	}
}

// --- TargetState 往復 ---

func TestTargetState_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)

	want := &TargetState{
		Initialized:         true,
		LastRunAt:           mustTime(t, "2025-01-15T22:00:00+09:00"),
		LastSuccessAt:       mustTime(t, "2025-01-15T22:00:00+09:00"),
		LastAppliedCount:    7925,
		ConsecutiveFailures: 0,
		TargetStatus:        TargetStatusOK,
		LastNotifiedStatus:  TargetStatusOK,
		LastNotifiedAt:      mustTime(t, "2025-01-15T22:00:05+09:00"),
	}

	if err := s.SaveTarget("misskey-1", want); err != nil {
		t.Fatalf("SaveTarget failed: %v", err)
	}

	got, err := s.LoadTarget("misskey-1")
	if err != nil {
		t.Fatalf("LoadTarget failed: %v", err)
	}

	if got.SchemaVersion != CurrentTargetSchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", got.SchemaVersion, CurrentTargetSchemaVersion)
	}
	if got.Initialized != want.Initialized ||
		got.LastAppliedCount != want.LastAppliedCount ||
		got.ConsecutiveFailures != want.ConsecutiveFailures ||
		got.TargetStatus != want.TargetStatus ||
		got.LastNotifiedStatus != want.LastNotifiedStatus {
		t.Errorf("round trip mismatch: got=%+v want=%+v", got, want)
	}
	if !got.LastRunAt.Equal(*want.LastRunAt) {
		t.Errorf("LastRunAt = %v, want %v", got.LastRunAt, want.LastRunAt)
	}
	if !got.LastSuccessAt.Equal(*want.LastSuccessAt) {
		t.Errorf("LastSuccessAt = %v, want %v", got.LastSuccessAt, want.LastSuccessAt)
	}
	if !got.LastNotifiedAt.Equal(*want.LastNotifiedAt) {
		t.Errorf("LastNotifiedAt = %v, want %v", got.LastNotifiedAt, want.LastNotifiedAt)
	}
}

// --- SourcesState 往復 ---

func TestSourcesState_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)

	want := &SourcesState{
		Sources: map[string]SourceEntry{
			"https://example.com/domains.txt": {
				ETag:          `"abc123def"`,
				LastFetchedAt: mustTime(t, "2025-01-15T21:59:50+09:00"),
				LastCount:     65,
			},
			"https://example.com/blocklist.conf": {
				ETag:          `"789xyz"`,
				LastFetchedAt: mustTime(t, "2025-01-15T21:59:51+09:00"),
				LastCount:     7860,
			},
		},
	}

	if err := s.SaveSources(want); err != nil {
		t.Fatalf("SaveSources failed: %v", err)
	}

	got, err := s.LoadSources()
	if err != nil {
		t.Fatalf("LoadSources failed: %v", err)
	}

	if got.SchemaVersion != CurrentSourceSchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", got.SchemaVersion, CurrentSourceSchemaVersion)
	}
	if len(got.Sources) != len(want.Sources) {
		t.Fatalf("len(Sources) = %d, want %d", len(got.Sources), len(want.Sources))
	}
	for url, wantEntry := range want.Sources {
		gotEntry, ok := got.Sources[url]
		if !ok {
			t.Fatalf("missing source entry for %q", url)
		}
		if gotEntry.ETag != wantEntry.ETag || gotEntry.LastCount != wantEntry.LastCount {
			t.Errorf("entry[%q] = %+v, want %+v", url, gotEntry, wantEntry)
		}
		if !gotEntry.LastFetchedAt.Equal(*wantEntry.LastFetchedAt) {
			t.Errorf("entry[%q].LastFetchedAt = %v, want %v", url, gotEntry.LastFetchedAt, wantEntry.LastFetchedAt)
		}
	}
}

// --- 未存在時のゼロ値 ---

func TestLoadTarget_NotExist_ReturnsZeroValue(t *testing.T) {
	s := NewStore(t.TempDir())

	got, err := s.LoadTarget("no-such-target")
	if err != nil {
		t.Fatalf("LoadTarget returned error for missing file: %v", err)
	}
	if got.Initialized {
		t.Errorf("Initialized = true, want false for missing file")
	}
}

func TestLoadSources_NotExist_ReturnsZeroValue(t *testing.T) {
	s := NewStore(t.TempDir())

	got, err := s.LoadSources()
	if err != nil {
		t.Fatalf("LoadSources returned error for missing file: %v", err)
	}
	if got.Sources != nil {
		t.Errorf("Sources = %v, want nil for missing file", got.Sources)
	}
	if got.SchemaVersion != 0 {
		t.Errorf("SchemaVersion = %d, want 0 for missing file", got.SchemaVersion)
	}
}

// --- 不正な JSON ---

func TestLoadTarget_InvalidJSON(t *testing.T) {
	dir := t.TempDir()
	copyTestdata(t, "target_invalid_json.json", filepath.Join(dir, "bad.json"))

	s := NewStore(dir)
	if _, err := s.LoadTarget("bad"); err == nil {
		t.Fatal("LoadTarget succeeded on invalid JSON, want error")
	}
}

// --- schema_version 不一致 ---

func TestLoadTarget_UnknownSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	copyTestdata(t, "target_unknown_version.json", filepath.Join(dir, "future.json"))

	s := NewStore(dir)
	if _, err := s.LoadTarget("future"); err == nil {
		t.Fatal("LoadTarget succeeded on unknown schema_version, want error")
	}
}

func TestLoadSources_UnknownSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	data := []byte(`{"schema_version": 999, "sources": {}}`)
	if err := os.WriteFile(filepath.Join(dir, sourcesFileName), data, 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	s := NewStore(dir)
	if _, err := s.LoadSources(); err == nil {
		t.Fatal("LoadSources succeeded on unknown schema_version, want error")
	}
}

// --- testdata の正常サンプルがロード可能であること ---

func TestLoadTarget_TestdataValid(t *testing.T) {
	dir := t.TempDir()
	copyTestdata(t, "target_valid.json", filepath.Join(dir, "valid.json"))

	s := NewStore(dir)
	got, err := s.LoadTarget("valid")
	if err != nil {
		t.Fatalf("LoadTarget failed on valid testdata: %v", err)
	}
	if got.LastAppliedCount != 7925 {
		t.Errorf("LastAppliedCount = %d, want 7925", got.LastAppliedCount)
	}
}

func TestLoadSources_TestdataValid(t *testing.T) {
	dir := t.TempDir()
	copyTestdata(t, "sources_valid.json", filepath.Join(dir, sourcesFileName))

	s := NewStore(dir)
	got, err := s.LoadSources()
	if err != nil {
		t.Fatalf("LoadSources failed on valid testdata: %v", err)
	}
	if len(got.Sources) != 2 {
		t.Errorf("len(Sources) = %d, want 2", len(got.Sources))
	}
}

// --- schema_version の正規化 ---

func TestSaveTarget_NormalizesSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)

	st := &TargetState{SchemaVersion: 0, TargetStatus: TargetStatusOK}
	if err := s.SaveTarget("t1", st); err != nil {
		t.Fatalf("SaveTarget failed: %v", err)
	}

	got, err := s.LoadTarget("t1")
	if err != nil {
		t.Fatalf("LoadTarget failed: %v", err)
	}
	if got.SchemaVersion != CurrentTargetSchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", got.SchemaVersion, CurrentTargetSchemaVersion)
	}
}

func TestSaveSources_NormalizesSchemaVersionAndNilMap(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)

	st := &SourcesState{SchemaVersion: 0, Sources: nil}
	if err := s.SaveSources(st); err != nil {
		t.Fatalf("SaveSources failed: %v", err)
	}

	got, err := s.LoadSources()
	if err != nil {
		t.Fatalf("LoadSources failed: %v", err)
	}
	if got.SchemaVersion != CurrentSourceSchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", got.SchemaVersion, CurrentSourceSchemaVersion)
	}
	if got.Sources == nil {
		t.Error("Sources = nil, want non-nil empty map")
	}
}

// --- atomic write: 途中失敗時に既存ファイルが無傷であること ---

func TestSaveTarget_FailurePreservesExistingFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ではディレクトリのパーミッションチェックがバイパスされるためスキップ")
	}

	dir := t.TempDir()
	s := NewStore(dir)

	original := &TargetState{TargetStatus: TargetStatusOK, LastAppliedCount: 42}
	if err := s.SaveTarget("t1", original); err != nil {
		t.Fatalf("initial SaveTarget failed: %v", err)
	}

	before, err := os.ReadFile(s.targetPath("t1"))
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}

	// ディレクトリを読み取り専用にすることで、以降の os.CreateTemp（新規ファイル作成）を
	// rename 前の時点で確実に失敗させる。既存ファイルの読み取り自体は引き続き可能。
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("Chmod failed: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Errorf("failed to restore dir permissions for cleanup: %v", err)
		}
	})

	if err := s.SaveTarget("t1", &TargetState{TargetStatus: TargetStatusFailing}); err == nil {
		t.Fatal("SaveTarget succeeded on read-only directory, want error")
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod restore failed: %v", err)
	}

	// 既存の状態ファイルは失敗した Save の影響を受けず、元の内容のままであること。
	after, err := os.ReadFile(s.targetPath("t1"))
	if err != nil {
		t.Fatalf("ReadFile after failed save: %v", err)
	}
	if string(before) != string(after) {
		t.Error("existing state file was modified after a failed atomic write")
	}

	// 一時ファイルが残っていないこと。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Errorf("leftover temp file found: %s", e.Name())
		}
	}
}

func TestAtomicWrite_RenameFailureLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()

	// path 自体をディレクトリにしておくと、tmp の作成・書き込み・Sync・Close は
	// すべて成功するが、最後の os.Rename(tmpName, path) が「path は空でないディレクトリ
	// には rename できない」という理由で失敗する。rename 直前までの全工程が
	// 成功するケースをカバーする。
	path := filepath.Join(dir, "target.json")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("Mkdir failed: %v", err)
	}

	if err := atomicWrite(path, []byte(`{"schema_version":1}`)); err == nil {
		t.Fatal("atomicWrite succeeded despite path being a directory, want error")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	for _, e := range entries {
		if e.Name() != "target.json" {
			t.Errorf("leftover temp file found after rename failure: %s", e.Name())
		}
	}
}

func copyTestdata(t *testing.T, srcName, dstPath string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", srcName))
	if err != nil {
		t.Fatalf("failed to read testdata/%s: %v", srcName, err)
	}
	if err := os.WriteFile(dstPath, data, 0o644); err != nil {
		t.Fatalf("failed to write %s: %v", dstPath, err)
	}
}
