// Package voice 实现「手机当话筒」的服务端部分（M5/M6）：
//   - P2P 信令：电视端 UDP 接收器注册自己的局域网端口（心跳附带正在播放的
//     song_id / position_ms / track），手机端查询活跃接收器列表后，声音 PCM 包
//     通过 UDP 直接发往电视，完全不经过服务器中转。
//   - 录音作品：手机录下人声 WAV 后上传到本模块，服务端用 ffmpeg 将人声与原曲
//     伴奏音轨按歌曲位置与补偿值对齐混音，输出 .m4a 供各端在线回放。
package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ktvhome/internal/binpath"
	"ktvhome/internal/db"
	"ktvhome/internal/logger"
	"ktvhome/internal/scanner"
)

// SinkTTL 接收器心跳有效期：超过未上报则从发现列表隐藏。
const SinkTTL = 20 * time.Second

// Sink 一个电视端 UDP 语音接收器。
type Sink struct {
	IP       string `json:"ip"`
	Port     int    `json:"port"`
	SongID   int64  `json:"song_id"`
	Track    int    `json:"track"`
	PosMS    int64  `json:"position_ms"` // 计算到当前时刻的歌曲位置估计
	ActiveMS int64  `json:"age_ms"`      // 距上次心跳毫秒数（用于判断新鲜度）
	lastSeen time.Time
}

// Registry 维护局域网内的语音接收器列表。
type Registry struct {
	mu    sync.Mutex
	sinks map[string]*Sink
}

func NewRegistry() *Registry {
	return &Registry{sinks: make(map[string]*Sink)}
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return strings.Trim(r.RemoteAddr, "[]")
	}
	return host
}

// HandleSinkRegister POST /api/voice/sink：电视注册/心跳自己的 UDP 端口与播放位置。
// body: {port, song_id, track, position_ms}；port<=0 表示注销。
func (reg *Registry) HandleSinkRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Port     int   `json:"port"`
		SongID   int64 `json:"song_id"`
		Track    int   `json:"track"`
		Position int64 `json:"position_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	ip := clientIP(r)
	reg.mu.Lock()
	if body.Port <= 0 {
		delete(reg.sinks, ip)
		reg.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	reg.sinks[ip] = &Sink{
		IP: ip, Port: body.Port, SongID: body.SongID, Track: body.Track,
		PosMS: maxInt64(0, body.Position), lastSeen: time.Now(),
	}
	reg.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// List 返回当前活跃接收器（过期项顺带清理），position_ms 按上报时间外推。
func (reg *Registry) List() []*Sink {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	now := time.Now()
	out := make([]*Sink, 0, len(reg.sinks))
	for ip, s := range reg.sinks {
		age := now.Sub(s.lastSeen)
		if age > SinkTTL {
			delete(reg.sinks, ip)
			continue
		}
		c := *s
		c.ActiveMS = age.Milliseconds()
		c.PosMS = s.PosMS + age.Milliseconds()
		out = append(out, &c)
	}
	return out
}

// HandleSinksGet GET /api/voice/sinks：手机发现局域网内所有话筒接收器。
func (reg *Registry) HandleSinksGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sinks": reg.List()})
}

// 录音作品上传限制（防局域网内任意设备刷爆磁盘/并发 ffmpeg 拖垮服务器）：
//   - 单次请求体上限 64 MiB（手机端最长录 10 分钟、32kHz PCM16 mono WAV 约 38MB，64MiB 留足余量）；
//   - 作品目录总占用默认上限 1 GiB，可用环境变量 WORKS_MAX_TOTAL_MB 或 Works.MaxTotalBytes 覆盖；
//   - 上传混音串行执行（wk.mu），同一时刻最多跑一个混音 ffmpeg。
const DefaultMaxTotalBytes int64 = 1 << 30

// MaxUploadBodyBytes 单次上传请求体上限（var 以便测试调小验证 413 分支）。
var MaxUploadBodyBytes int64 = 64 << 20

// Works 管理录音作品混音与查询。
type Works struct {
	Dir string
	// MaxTotalBytes 作品目录总占用上限（<=0 时用 WORKS_MAX_TOTAL_MB 环境变量，再默认 1 GiB）。
	MaxTotalBytes int64
	// mu 串行化「配额检查 + 写临时文件 + ffmpeg 混音 + 入库」，同时防止并发上传挤爆磁盘或 CPU。
	mu sync.Mutex
	// SongLookup 测试可注入假歌曲；默认查 db。
	SongLookup func(id int64) (filepathStr, title, artist string, err error)
}

func (wk *Works) maxTotalBytes() int64 {
	if wk.MaxTotalBytes > 0 {
		return wk.MaxTotalBytes
	}
	if v := strings.TrimSpace(os.Getenv("WORKS_MAX_TOTAL_MB")); v != "" {
		if mb, err := strconv.ParseInt(v, 10, 64); err == nil && mb > 0 {
			return mb << 20
		}
	}
	return DefaultMaxTotalBytes
}

// dirSize 统计作品目录内现有文件总字节数（目录不存在按 0 计）。
func (wk *Works) dirSize() int64 {
	entries, err := os.ReadDir(wk.Dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (wk *Works) lookupSong(id int64) (string, string, string, error) {
	if wk.SongLookup != nil {
		return wk.SongLookup(id)
	}
	var fp, title, artist string
	err := db.DB.QueryRow("SELECT filepath, COALESCE(title,''), COALESCE(artist,'') FROM songs WHERE id=?", id).Scan(&fp, &title, &artist)
	return fp, title, artist, err
}

// WavDuration 从 RIFF/WAVE 头解析 PCM 数据时长（秒），兼容 44 字节标准头及扩展头。
func WavDuration(path string) (float64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	head := make([]byte, 12)
	if _, err := io.ReadFull(f, head); err != nil {
		return 0, err
	}
	if string(head[0:4]) != "RIFF" || string(head[8:12]) != "WAVE" {
		return 0, fmt.Errorf("不是 WAV 文件")
	}
	var sampleRate, channels, bits uint32
	for {
		ch := make([]byte, 8)
		if _, err := io.ReadFull(f, ch); err != nil {
			return 0, fmt.Errorf("WAV 缺少 data 块")
		}
		sz := binary.LittleEndian.Uint32(ch[4:])
		switch string(ch[0:4]) {
		case "fmt ":
			buf := make([]byte, sz)
			if _, err := io.ReadFull(f, buf); err != nil || len(buf) < 16 {
				return 0, fmt.Errorf("fmt 块损坏")
			}
			channels = uint32(binary.LittleEndian.Uint16(buf[2:4]))
			sampleRate = binary.LittleEndian.Uint32(buf[4:8])
			bits = uint32(binary.LittleEndian.Uint16(buf[14:16]))
			if sz%2 == 1 {
				_, _ = f.Seek(1, io.SeekCurrent)
			}
		case "data":
			if sampleRate == 0 || channels == 0 || bits == 0 {
				return 0, fmt.Errorf("fmt 参数不完整")
			}
			return float64(sz) / float64(sampleRate*channels*(bits/8)), nil
		default:
			skip := int64(sz)
			if sz%2 == 1 {
				skip++
			}
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return 0, err
			}
		}
	}
}

// HandleUpload POST /api/works（multipart/form-data）：
//   - 文件字段 audio：手机录制的人声 WAV（PCM16 mono）
//   - 字段 song_id, nickname, start_ms（录音开始时歌曲进度）, comp_ms（人声落后伴奏的补偿毫秒数）, track（音轨序号）
//
// 人声落后伴奏 compMs（电视外放→空气传播→手机麦克风听到伴奏比真实进度晚），
// 因此把伴奏往后延迟 compMs 与人声对齐（compMs<0 则改为延迟人声）。
func (wk *Works) HandleUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBodyBytes)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var mbErr *http.MaxBytesError
		if errors.As(err, &mbErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, "上传录音过大（单次请求上限 64MB）")
			return
		}
		writeErr(w, http.StatusBadRequest, "上传解析失败: "+err.Error())
		return
	}
	songID, _ := strconv.ParseInt(r.FormValue("song_id"), 10, 64)
	if songID <= 0 {
		writeErr(w, http.StatusBadRequest, "缺少有效 song_id")
		return
	}
	fp, title, artist, err := wk.lookupSong(songID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "歌曲不存在")
		return
	}
	nickname := strings.TrimSpace(r.FormValue("nickname"))
	if nickname == "" {
		nickname = "我"
	}
	startMS, _ := strconv.ParseInt(r.FormValue("start_ms"), 10, 64)
	if startMS < 0 {
		startMS = 0
	}
	compMS, _ := strconv.Atoi(r.FormValue("comp_ms"))
	track, _ := strconv.Atoi(r.FormValue("track"))
	if track < 0 {
		track = 0
	}

	if err := os.MkdirAll(wk.Dir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "创建作品目录失败")
		return
	}

	// 串行执行配额检查与混音：避免并发上传同时通过配额检查后把目录写超，也限制 ffmpeg 并发数。
	wk.mu.Lock()
	defer wk.mu.Unlock()

	file, fh, err := r.FormFile("audio")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "缺少 audio 录音文件")
		return
	}
	defer file.Close()

	maxTotal := wk.maxTotalBytes()
	if used := wk.dirSize(); used+fh.Size > maxTotal {
		writeErr(w, http.StatusInsufficientStorage, fmt.Sprintf("作品存储已满（已用 %dMB / 上限 %dMB），请先删除部分旧作品", used>>20, maxTotal>>20))
		return
	}

	stamp := time.Now().UnixMilli()
	voicePath := filepath.Join(wk.Dir, fmt.Sprintf("voice_%d.wav", stamp))
	outName := fmt.Sprintf("work_%d.m4a", stamp)
	outPath := filepath.Join(wk.Dir, outName)

	vf, err := os.Create(voicePath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "写入录音失败")
		return
	}
	_, copyErr := io.Copy(vf, file)
	vf.Close()
	if used := wk.dirSize(); copyErr == nil && used > maxTotal {
		_ = os.Remove(voicePath)
		writeErr(w, http.StatusInsufficientStorage, "作品存储已满，请先删除部分旧作品")
		return
	}
	defer os.Remove(voicePath) // 人声中间产物混音后清理
	if copyErr != nil {
		writeErr(w, http.StatusInternalServerError, "保存录音失败")
		return
	}

	dur, err := WavDuration(voicePath)
	if err != nil || dur < 0.5 {
		writeErr(w, http.StatusBadRequest, "录音时长过短或文件格式不正确")
		return
	}
	if dur > 1800 {
		dur = 1800
	}

	srcPath := scanner.ResolveInputPath(fp)
	if err := runMix(srcPath, voicePath, outPath, startMS, compMS, dur, track); err != nil {
		logger.Warn("WORKS", fmt.Sprintf("作品混音失败 song=%d: %s", songID, err.Error()))
		_ = os.Remove(outPath)
		writeErr(w, http.StatusInternalServerError, "混音失败: "+lastLine(err.Error()))
		return
	}

	durOut := dur
	res, err := db.DB.Exec("INSERT INTO works (song_id,title,artist,nickname,track,duration,file) VALUES (?,?,?,?,?,?,?)",
		songID, title, artist, nickname, track, durOut, outName)
	if err != nil {
		_ = os.Remove(outPath)
		logger.Error("WORKS", "作品入库失败: "+err.Error())
		writeErr(w, http.StatusInternalServerError, "作品入库失败")
		return
	}
	id, _ := res.LastInsertId()
	logger.Info("WORKS", fmt.Sprintf("生成录音作品 id=%d 歌曲《%s》 时长 %.1fs 位置 %.1fs 补偿 %dms", id, title, durOut, float64(startMS)/1000, compMS))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": id, "title": title, "duration": durOut,
		"url": "/api/works/" + strconv.FormatInt(id, 10) + "/file",
	})
}

func runMix(songSrc, voicePath, outPath string, startMS int64, compMS int, dur float64, track int) error {
	try := func(trackLabel string) error {
		args := []string{"-y", "-hide_banner", "-loglevel", "error"}
		if startMS > 0 {
			args = append(args, "-ss", fmt.Sprintf("%.3f", float64(startMS)/1000))
		}
		args = append(args, "-i", songSrc, "-i", voicePath)
		var a0, a1 string
		if compMS >= 0 {
			a0 = fmt.Sprintf("[%s]volume=0.8,adelay=%d:all=1[a0]", trackLabel, compMS)
			a1 = "[1:a]volume=1.5[a1]"
		} else {
			a0 = fmt.Sprintf("[%s]volume=0.8[a0]", trackLabel)
			a1 = fmt.Sprintf("[1:a]volume=1.5,adelay=%d:all=1[a1]", -compMS)
		}
		filter := a0 + ";" + a1 + ";[a0][a1]amix=inputs=2:duration=longest:normalize=0:dropout_transition=0,alimiter=limit=0.95[out]"
		args = append(args,
			"-filter_complex", filter,
			"-map", "[out]", "-t", fmt.Sprintf("%.3f", dur),
			"-c:a", "aac", "-b:a", "192k", outPath,
		)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, binpath.Resolve("ffmpeg"), args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %s", err, string(out))
		}
		return nil
	}
	if err := try(fmt.Sprintf("0:a:%d", track)); err == nil {
		return nil
	}
	// 目标音轨不存在等场景回退到默认音轨再试一次。
	return try("0:a")
}

// HandleList GET /api/works：按时间倒序列出最近 100 个作品。
func (wk *Works) HandleList(w http.ResponseWriter, r *http.Request) {
	rows, err := db.DB.Query("SELECT id, song_id, title, artist, nickname, track, duration, file, created_at FROM works ORDER BY id DESC LIMIT 100")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "works": []any{}})
		return
	}
	defer rows.Close()
	type item struct {
		ID        int64   `json:"id"`
		SongID    int64   `json:"song_id"`
		Title     string  `json:"title"`
		Artist    string  `json:"artist"`
		Nickname  string  `json:"nickname"`
		Track     int     `json:"track"`
		Duration  float64 `json:"duration"`
		URL       string  `json:"url"`
		CreatedAt string  `json:"created_at"`
	}
	list := make([]item, 0)
	for rows.Next() {
		var it item
		var f string
		if rows.Scan(&it.ID, &it.SongID, &it.Title, &it.Artist, &it.Nickname, &it.Track, &it.Duration, &f, &it.CreatedAt) == nil {
			it.URL = "/api/works/" + strconv.FormatInt(it.ID, 10) + "/file"
			list = append(list, it)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "works": list})
}

func (wk *Works) workFile(id int64) (path, title string, ok bool) {
	var f string
	err := db.DB.QueryRow("SELECT file, title FROM works WHERE id=?", id).Scan(&f, &title)
	if err != nil || f == "" {
		return "", "", false
	}
	// 防目录穿越：只取纯文件名。
	f = filepath.Base(f)
	return filepath.Join(wk.Dir, f), title, true
}

// HandleFile GET /api/works/{id}/file：流式回放（支持 Range 拖动进度条）。
func (wk *Works) HandleFile(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	path, title, ok := wk.workFile(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "作品不存在")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "作品文件已删除")
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	var mt time.Time
	if st != nil {
		mt = st.ModTime()
	}
	w.Header().Set("Content-Type", "audio/mp4")
	http.ServeContent(w, r, title+".m4a", mt, f)
}

// HandleDelete DELETE /api/works/{id}：删除作品文件与记录。
func (wk *Works) HandleDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id <= 0 {
		writeErr(w, http.StatusBadRequest, "无效 id")
		return
	}
	if path, _, ok := wk.workFile(id); ok {
		_ = os.Remove(path)
	}
	_, _ = db.DB.Exec("DELETE FROM works WHERE id=?", id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
