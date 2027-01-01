package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"ktvhome/internal/db"
	"ktvhome/internal/ws"
)

func initTestDB(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := db.Init(dir); err != nil {
		t.Fatal(err)
	}
	hub = ws.NewHub()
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

func insertSongs(t *testing.T, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		res, err := db.DB.Exec("INSERT INTO songs (title, artist, filename, filepath) VALUES (?,?,?,?)",
			"歌"+itoaTest(int64(i)), "歌手", "f"+itoaTest(int64(i))+".mp4", "/tmp/f"+itoaTest(int64(i))+".mp4")
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		ids = append(ids, id)
	}
	return ids
}

// TestQueueAddConcurrentSinglePlaying 验证空队列并发点歌只有一首 playing（S3）。
func TestQueueAddConcurrentSinglePlaying(t *testing.T) {
	initTestDB(t)
	ids := insertSongs(t, 12)
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(songID int64) {
			defer wg.Done()
			body := `{"song_id":` + itoaTest(songID) + `,"nickname":"n"}`
			req := httptest.NewRequest(http.MethodPost, "/api/queue", strings.NewReader(body))
			w := httptest.NewRecorder()
			handleQueueAdd(w, req)
		}(id)
	}
	wg.Wait()
	var playing, waiting int
	_ = db.DB.QueryRow("SELECT COUNT(*) FROM queue WHERE status='playing'").Scan(&playing)
	_ = db.DB.QueryRow("SELECT COUNT(*) FROM queue WHERE status='waiting'").Scan(&waiting)
	if playing != 1 || waiting != len(ids)-1 {
		t.Fatalf("playing=%d waiting=%d, want 1/%d", playing, waiting, len(ids)-1)
	}
}

// TestQueueNextConcurrentSameQueueID 验证两个并发 next 携带同一 queue_id 只前进一首（S3）。
func TestQueueNextConcurrentSameQueueID(t *testing.T) {
	initTestDB(t)
	ids := insertSongs(t, 3)
	for _, id := range ids {
		body := `{"song_id":` + itoaTest(id) + `}`
		req := httptest.NewRequest(http.MethodPost, "/api/queue", strings.NewReader(body))
		handleQueueAdd(httptest.NewRecorder(), req)
	}
	var curQueueID int64
	if err := db.DB.QueryRow("SELECT id FROM queue WHERE status='playing'").Scan(&curQueueID); err != nil {
		t.Fatal(err)
	}
	body := `{"queue_id":` + itoaTest(curQueueID) + `}`
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/queue/next", strings.NewReader(body))
			handleQueueNext(httptest.NewRecorder(), req)
		}()
	}
	wg.Wait()
	var done, playing int
	_ = db.DB.QueryRow("SELECT COUNT(*) FROM queue WHERE status='done'").Scan(&done)
	_ = db.DB.QueryRow("SELECT COUNT(*) FROM queue WHERE status='playing'").Scan(&playing)
	if done != 1 || playing != 1 {
		t.Fatalf("done=%d playing=%d, want 1/1", done, playing)
	}
	// 第二首 waiting 应成为新的 playing。
	var playingSong int64
	_ = db.DB.QueryRow("SELECT song_id FROM queue WHERE status='playing'").Scan(&playingSong)
	if playingSong != ids[1] {
		t.Fatalf("playing song=%d, want %d (只应前进一首)", playingSong, ids[1])
	}
}

// TestQueueNextLegacyWithoutQueueID 验证旧客户端不带 queue_id 仍可切歌（API 兼容）。
func TestQueueNextLegacyWithoutQueueID(t *testing.T) {
	initTestDB(t)
	ids := insertSongs(t, 2)
	for _, id := range ids {
		req := httptest.NewRequest(http.MethodPost, "/api/queue", strings.NewReader(`{"song_id":`+itoaTest(id)+`}`))
		handleQueueAdd(httptest.NewRecorder(), req)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/queue/next", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	handleQueueNext(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d", w.Code)
	}
	var playingSong int64
	_ = db.DB.QueryRow("SELECT song_id FROM queue WHERE status='playing'").Scan(&playingSong)
	if playingSong != ids[1] {
		t.Fatalf("playing=%d want %d", playingSong, ids[1])
	}
}
