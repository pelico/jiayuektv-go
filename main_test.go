package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ktvhome/internal/db"
)

func initTestDB(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := db.Init(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DB.Close() })
	return dir
}

// TestUpdateSongRenameKeepsPrefix 验证单曲改名保留来源目录前缀，不丢失原 id（S1）。
func TestUpdateSongRenameKeepsPrefix(t *testing.T) {
	dir := initTestDB(t)
	sub := filepath.Join(dir, "library1", "子目录")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(sub, "a.mkv")
	if err := os.WriteFile(oldPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := db.DB.Exec("INSERT INTO songs (title, artist, filename, filepath) VALUES ('旧名','旧歌手','library1/子目录/a.mkv',?)", oldPath)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()

	body := `{"title":"歌名","artist":"歌手","language":"国语","genre":"流行","renameFiles":true}`
	req := httptest.NewRequest(http.MethodPut, "/api/songs/1", strings.NewReader(body))
	req.SetPathValue("id", itoaTest(id))
	w := httptest.NewRecorder()
	handleUpdateSong(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Renamed  bool   `json:"renamed"`
		Filename string `json:"filename"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	want := "library1/子目录/歌手 - 歌名 - 国语 - 流行.mkv"
	if !resp.Renamed || resp.Filename != want {
		t.Fatalf("resp=%+v want filename %q", resp, want)
	}
	newPath := filepath.Join(sub, "歌手 - 歌名 - 国语 - 流行.mkv")
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("renamed file missing: %v", err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old file still exists")
	}
	// id 不变且 filename 正确
	var fn string
	if err := db.DB.QueryRow("SELECT filename FROM songs WHERE id=?", id).Scan(&fn); err != nil || fn != want {
		t.Fatalf("db filename=%q err=%v", fn, err)
	}
}

// TestUpdateSongRejectsSeparator 验证歌名含路径分隔符被拒绝（S1）。
func TestUpdateSongRejectsSeparator(t *testing.T) {
	initTestDB(t)
	res, err := db.DB.Exec("INSERT INTO songs (title, artist, filename, filepath) VALUES ('旧名','旧歌手','a.mkv','/tmp/a.mkv')")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	body := `{"title":"../../evil","artist":"歌手","renameFiles":true}`
	req := httptest.NewRequest(http.MethodPut, "/api/songs/1", strings.NewReader(body))
	req.SetPathValue("id", itoaTest(id))
	w := httptest.NewRecorder()
	handleUpdateSong(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", w.Code, w.Body.String())
	}
}

func itoaTest(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
