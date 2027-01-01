package voice

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"ktvhome/internal/db"
)

func writeTestWAV(path string, seconds float64) {
	sr := 32000
	n := int(seconds * float64(sr))
	pcm := make([]byte, n*2)
	for i := 0; i < n; i++ {
		v := int16(1000)
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}
	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+len(pcm)))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sr))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sr*2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, uint32(len(pcm)))
	buf.Write(pcm)
	_ = os.WriteFile(path, buf.Bytes(), 0o644)
}

func TestWavDuration(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.wav")
	writeTestWAV(p, 2.5)
	d, err := WavDuration(p)
	if err != nil || d < 2.49 || d > 2.51 {
		t.Fatalf("dur=%v err=%v", d, err)
	}
}

func TestSinkRegistryTTLAndPosition(t *testing.T) {
	reg := NewRegistry()
	body := `{"port":19090,"song_id":7,"track":1,"position_ms":1000}`
	r := httptest.NewRequest("POST", "/api/voice/sink", bytes.NewBufferString(body))
	r.RemoteAddr = "192.168.3.20:5555"
	w := httptest.NewRecorder()
	reg.HandleSinkRegister(w, r)
	if w.Code != 200 {
		t.Fatalf("register code=%d", w.Code)
	}
	list := reg.List()
	if len(list) != 1 || list[0].IP != "192.168.3.20" || list[0].Port != 19090 {
		t.Fatalf("unexpected sinks: %+v", list)
	}
	if list[0].PosMS < 1000 || list[0].PosMS > 1300 {
		t.Fatalf("position extrapolation wrong: %d", list[0].PosMS)
	}
	// 过期清理
	reg.mu.Lock()
	reg.sinks["192.168.3.20"].lastSeen = reg.sinks["192.168.3.20"].lastSeen.Add(-SinkTTL * 2)
	reg.mu.Unlock()
	if got := len(reg.List()); got != 0 {
		t.Fatalf("expired sink not removed: %d", got)
	}
}

func TestWorksUploadMixAndServe(t *testing.T) {
	dir := t.TempDir()
	if err := db.Init(dir); err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()

	// 假 ffmpeg：只记录参数并生成非空输出文件
	fakeDir := t.TempDir()
	logFile := filepath.Join(fakeDir, "args.log")
	script := "#!/bin/sh\nfor last; do :; done\necho \"$*\" >> " + logFile + "\necho fakeaudio > \"$last\"\n"
	ffPath := filepath.Join(fakeDir, "ffmpeg")
	if err := os.WriteFile(ffPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FFMPEG_PATH", ffPath)

	songFile := filepath.Join(dir, "song.mp4")
	_ = os.WriteFile(songFile, []byte("x"), 0o644)
	if _, err := db.DB.Exec("INSERT INTO songs (id, filename, filepath, title, artist) VALUES (1, 'a.mp4', ?, '测试歌', '歌手')", songFile); err != nil {
		t.Fatal(err)
	}

	wk := &Works{Dir: filepath.Join(dir, "works")}
	wavPath := filepath.Join(dir, "v.wav")
	writeTestWAV(wavPath, 3)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("song_id", "1")
	_ = mw.WriteField("start_ms", "10000")
	_ = mw.WriteField("comp_ms", "120")
	_ = mw.WriteField("track", "1")
	_ = mw.WriteField("nickname", "小明")
	fw, _ := mw.CreateFormFile("audio", "v.wav")
	data, _ := os.ReadFile(wavPath)
	_, _ = fw.Write(data)
	mw.Close()

	r := httptest.NewRequest("POST", "/api/works", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	wk.HandleUpload(w, r)
	if w.Code != 200 {
		t.Fatalf("upload code=%d body=%s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["ok"] != true {
		t.Fatalf("upload resp: %v", resp)
	}
	logBytes, _ := os.ReadFile(logFile)
	if len(logBytes) == 0 {
		t.Fatal("ffmpeg not invoked")
	}
	argsLine := string(logBytes)
	for _, want := range []string{"-ss 10.000", "0:a:1", "adelay=120", "amix=inputs=2", "aac"} {
		if !bytes.Contains([]byte(argsLine), []byte(want)) {
			t.Fatalf("ffmpeg args missing %q: %s", want, argsLine)
		}
	}
	fmt.Println("mix args ok")

	// 列表与下载
	lw := httptest.NewRecorder()
	wk.HandleList(lw, httptest.NewRequest("GET", "/api/works", nil))
	var listResp struct {
		Works []struct {
			ID  int64  `json:"id"`
			URL string `json:"url"`
		} `json:"works"`
	}
	_ = json.Unmarshal(lw.Body.Bytes(), &listResp)
	if len(listResp.Works) != 1 {
		t.Fatalf("list count=%d", len(listResp.Works))
	}
	req := httptest.NewRequest("GET", listResp.Works[0].URL, nil)
	req.SetPathValue("id", "1")
	fw2 := httptest.NewRecorder()
	wk.HandleFile(fw2, req)
	if fw2.Code != 200 {
		t.Fatalf("file status=%d", fw2.Code)
	}
	got, _ := io.ReadAll(fw2.Body)
	if string(got) != "fakeaudio\n" {
		t.Fatalf("served content=%q", string(got))
	}
	// 删除
	reqDel := httptest.NewRequest("DELETE", "/api/works/1", nil)
	reqDel.SetPathValue("id", "1")
	wd := httptest.NewRecorder()
	wk.HandleDelete(wd, reqDel)
	if wd.Code != 200 {
		t.Fatalf("delete status=%d", wd.Code)
	}
}

func buildUploadReq(t *testing.T, wk *Works, songID string, wavBytes []byte) (*httptest.ResponseRecorder, int) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("song_id", songID)
	fw, err := mw.CreateFormFile("audio", "v.wav")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(wavBytes)
	mw.Close()
	r := httptest.NewRequest("POST", "/api/works", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	wk.HandleUpload(w, r)
	return w, w.Code
}

// TestWorksUploadBodyAndQuotaLimits 验证上传限制：单文件超限返回 413，目录总配额满返回 507 且不覆盖已有作品。
func TestWorksUploadBodyAndQuotaLimits(t *testing.T) {
	dir := t.TempDir()
	if err := db.Init(dir); err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()

	songFile := filepath.Join(dir, "song.mp4")
	_ = os.WriteFile(songFile, []byte("x"), 0o644)
	if _, err := db.DB.Exec("INSERT INTO songs (id, filename, filepath, title, artist) VALUES (1, 'a.mp4', ?, '测试歌', '歌手')", songFile); err != nil {
		t.Fatal(err)
	}

	fakeDir := t.TempDir()
	script := "#!/bin/sh\nfor last; do :; done\necho fakeaudio > \"$last\"\n"
	ffPath := filepath.Join(fakeDir, "ffmpeg")
	if err := os.WriteFile(ffPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FFMPEG_PATH", ffPath)

	wavPath := filepath.Join(dir, "v.wav")
	writeTestWAV(wavPath, 2) // 32kHz*16bit*mono 2s ≈ 128KB
	wavData, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1) 单次请求体超限 -> 413
	oldMax := MaxUploadBodyBytes
	MaxUploadBodyBytes = int64(len(wavData)) / 2
	defer func() { MaxUploadBodyBytes = oldMax }()

	wk := &Works{Dir: filepath.Join(dir, "works")}
	if w, code := buildUploadReq(t, wk, "1", wavData); code != 413 {
		t.Fatalf("请求体超限应返回 413，实际 %d body=%s", code, w.Body.String())
	}
	MaxUploadBodyBytes = oldMax

	// 2) 总配额限制：配额 = 1.5 份录音大小 -> 第一次成功，第二次因空间不足返回 507。
	wk.MaxTotalBytes = int64(len(wavData)) * 3 / 2
	if w, code := buildUploadReq(t, wk, "1", wavData); code != 200 {
		t.Fatalf("配额内第一次上传应成功，实际 %d body=%s", code, w.Body.String())
	}
	// 假 ffmpeg 产物很小，补一个占位文件模拟作品目录已被历史作品占满（距上限还剩不到一份录音的空间）。
	usedNow := wk.dirSize()
	remainRoom := int64(len(wavData)) / 2
	filler := make([]byte, wk.MaxTotalBytes-remainRoom-usedNow)
	if err := os.WriteFile(filepath.Join(wk.Dir, "existing_works.dat"), filler, 0o644); err != nil {
		t.Fatal(err)
	}
	beforeSize := wk.dirSize()
	if w, code := buildUploadReq(t, wk, "1", wavData); code != 507 {
		t.Fatalf("超出目录总配额应返回 507，实际 %d body=%s", code, w.Body.String())
	}
	if afterSize := wk.dirSize(); afterSize != beforeSize {
		t.Fatalf("配额拒绝后目录占用不应增长: before=%d after=%d", beforeSize, afterSize)
	}
}
