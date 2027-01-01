package scanner

import (
	"os"
	"path/filepath"
	"testing"

	"ktvhome/internal/db"
)

// TestBuildFilenameKeepsSourceDir 验证改名保留来源目录前缀（S1）。
func TestBuildFilenameKeepsSourceDir(t *testing.T) {
	cases := []struct {
		old      string
		setLang  bool
		lang     string
		setGenre bool
		genre    string
		want     string
	}{
		{"library1/a.mkv", true, "国语", false, "", "library1/歌手 - 歌名 - 国语.mkv"},
		{"library1/子目录/歌手 - 歌名 - 国语.mkv", false, "", true, "流行", "library1/子目录/歌手 - 歌名 - 国语 - 流行.mkv"},
		{"歌手 - 歌名.mkv", false, "", true, "摇滚", "歌手 - 歌名 - 摇滚.mkv"},
	}
	for _, c := range cases {
		// 让 old 能被解析出 歌手/歌名：文件名部分为「歌手 - 歌名」或已含元数据。
		if filepath.Base(c.old) == "a.mkv" {
			got := FilenameDir(c.old) + BuildFilenameAll("歌手", "歌名", c.lang, c.genre, filepath.Ext(c.old))
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
			continue
		}
		if got := BuildFilename(c.old, c.setLang, c.lang, c.setGenre, c.genre); got != c.want {
			t.Errorf("BuildFilename(%q) = %q, want %q", c.old, got, c.want)
		}
	}
}

// TestRepairBrokenFilenames 验证历史上改名丢失来源前缀的记录在扫描时被修复且 id 不变（S1）。
func TestRepairBrokenFilenames(t *testing.T) {
	dir := t.TempDir()
	if err := db.Init(dir); err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()

	root := filepath.Join(dir, "mv")
	sub := filepath.Join(root, "library1", "子目录")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	fp := filepath.Join(sub, "a.mkv")
	if err := os.WriteFile(fp, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnableSource("library1", true); err != nil {
		t.Fatal(err)
	}
	res, err := db.DB.Exec("INSERT INTO songs (title, artist, filename, filepath) VALUES ('歌名','歌手','a.mkv',?)", fp)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := db.DB.Exec("INSERT INTO favorites (song_id, device_id) VALUES (?, 'd')", id); err != nil {
		t.Fatal(err)
	}

	sc := &Scanner{MVDirs: []string{root}}
	r := sc.ScanLibrary()
	if r.Removed != 0 || r.Added != 0 {
		t.Fatalf("scan result = %+v, want no add/remove", r)
	}
	var fn string
	if err := db.DB.QueryRow("SELECT filename FROM songs WHERE id=?", id).Scan(&fn); err != nil {
		t.Fatalf("record lost: %v", err)
	}
	if fn != "library1/子目录/a.mkv" {
		t.Fatalf("filename = %q, want %q", fn, "library1/子目录/a.mkv")
	}
	var fav int
	_ = db.DB.QueryRow("SELECT COUNT(*) FROM favorites WHERE song_id=?", id).Scan(&fav)
	if fav != 1 {
		t.Fatalf("favorites lost: %d", fav)
	}
}

// TestContainsPathSeparator 验证路径分隔符检测。
func TestContainsPathSeparator(t *testing.T) {
	if !ContainsPathSeparator("a/b") || !ContainsPathSeparator(`a\b`) || ContainsPathSeparator("正常歌名") {
		t.Fatal("ContainsPathSeparator unexpected result")
	}
}
