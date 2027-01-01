package scanner

import (
	"os"
	"path/filepath"
	"testing"

	"ktvhome/internal/db"
)

func setupCleanupTest(t *testing.T, names ...string) (root string, sc *Scanner) {
	t.Helper()
	dir := t.TempDir()
	if err := db.Init(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DB.Close() })
	root = filepath.Join(dir, "mv")
	sub := filepath.Join(root, "library1")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnableSource("library1", true); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		fp := filepath.Join(sub, n)
		if err := os.WriteFile(fp, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB.Exec("INSERT INTO songs (title, artist, filename, filepath) VALUES (?,?,?,?)",
			n, "歌手", "library1/"+n, fp); err != nil {
			t.Fatal(err)
		}
	}
	return root, &Scanner{MVDirs: []string{root}}
}

func countSongs(t *testing.T) int {
	t.Helper()
	var n int
	if err := db.DB.QueryRow("SELECT COUNT(*) FROM songs").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestScanEmptySourceKeepsLibrary 验证来源目录被清空/未挂载（0 文件）时不删记录（S2）。
func TestScanEmptySourceKeepsLibrary(t *testing.T) {
	root, sc := setupCleanupTest(t, "a.mkv", "b.mkv", "c.mkv")
	if err := os.RemoveAll(filepath.Join(root, "library1")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "library1"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := sc.ScanLibrary()
	if r.Removed != 0 || countSongs(t) != 3 {
		t.Fatalf("empty source removed=%d songs=%d, want 0/3", r.Removed, countSongs(t))
	}
}

// TestScanRemoveRatioThreshold 验证待删比例超过阈值时跳过清理（S2）。
func TestScanRemoveRatioThreshold(t *testing.T) {
	root, sc := setupCleanupTest(t, "a.mkv", "b.mkv", "c.mkv")
	sub := filepath.Join(root, "library1")
	for _, n := range []string{"a.mkv", "b.mkv"} {
		if err := os.Remove(filepath.Join(sub, n)); err != nil {
			t.Fatal(err)
		}
	}
	r := sc.ScanLibrary()
	if r.Removed != 0 || countSongs(t) != 3 {
		t.Fatalf("over threshold removed=%d songs=%d, want 0/3", r.Removed, countSongs(t))
	}
}

// TestScanRemoveSingleDeletedFile 验证删除个别文件仍正常清理（S2 验收）。
func TestScanRemoveSingleDeletedFile(t *testing.T) {
	root, sc := setupCleanupTest(t, "a.mkv", "b.mkv", "c.mkv")
	if err := os.Remove(filepath.Join(root, "library1", "b.mkv")); err != nil {
		t.Fatal(err)
	}
	r := sc.ScanLibrary()
	if r.Removed != 1 || countSongs(t) != 2 {
		t.Fatalf("single delete removed=%d songs=%d, want 1/2", r.Removed, countSongs(t))
	}
	var n int
	_ = db.DB.QueryRow("SELECT COUNT(*) FROM songs WHERE filename='library1/b.mkv'").Scan(&n)
	if n != 0 {
		t.Fatal("deleted file record still exists")
	}
}

// TestScanNetSourceRemovedKeepsRecords 验证网盘来源不可访问/消失时不再自动删记录（S2）。
func TestScanNetSourceRemovedKeepsRecords(t *testing.T) {
	dir := t.TempDir()
	if err := db.Init(dir); err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	root := filepath.Join(dir, "mv")
	netRoot := filepath.Join(dir, "mv-net")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(netRoot, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	strm := filepath.Join(netRoot, "net", "a.strm")
	if err := os.WriteFile(strm, []byte("http://example.com/a.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("INSERT INTO songs (title, filename, filepath) VALUES ('a','net/a.strm',?)", strm); err != nil {
		t.Fatal(err)
	}
	sc := &Scanner{MVDirs: []string{root}, MVNetDir: netRoot}
	sc.ScanLibrary()
	if countSongs(t) != 1 {
		t.Fatalf("first scan songs=%d", countSongs(t))
	}
	// 移除网盘挂载目录：记录应保留并告警，不再自动删除。
	if err := os.RemoveAll(netRoot); err != nil {
		t.Fatal(err)
	}
	r := sc.ScanLibrary()
	if r.Removed != 0 || countSongs(t) != 1 {
		t.Fatalf("net source gone removed=%d songs=%d, want 0/1", r.Removed, countSongs(t))
	}
}
