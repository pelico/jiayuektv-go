package hls

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ktvhome/internal/db"
)

// writeFakeFFmpeg 生成假的 ffmpeg/ffprobe：ffprobe 固定报告 h264 + aac，
// ffmpeg 每次调用记录一行到 logFile，sleep 后 touch 最后一个参数（播放列表路径）成功退出。
func writeFakeFFmpeg(t *testing.T, dir, logFile string) {
	t.Helper()
	ffprobe := `#!/bin/sh
case "$*" in
  *"frame=pts_time"*) echo 0.0 ;;
  *"select_streams v:0"*) echo h264 ;;
  *"select_streams a:0"*) echo aac ;;
  *) echo h264 ;;
esac
`
	ffmpeg := `#!/bin/sh
echo "call $*" >> "$FAKE_LOG"
case "$*" in
  *-encoders*) exit 0 ;;
esac
if [ "$FAKE_MODE" = "exec-sleep" ]; then exec sleep "${FAKE_SLEEP:-3}"; fi
sleep "${FAKE_SLEEP:-0.2}"
for last; do :; done
touch "$last" 2>/dev/null
exit 0
`
	for name, body := range map[string]string{"ffprobe": ffprobe, "ffmpeg": ffmpeg} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func setupHLSTest(t *testing.T) (*HLS, *db.Song, string) {
	t.Helper()
	oldInterval := queueCheckInterval
	queueCheckInterval = 100 * time.Millisecond
	t.Cleanup(func() { queueCheckInterval = oldInterval })

	if err := db.Init(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DB.Close() })
	// 初始化 settings 表并清空队列（模拟空队列表）。
	if _, err := db.DB.Exec("DELETE FROM queue"); err != nil {
		t.Fatal(err)
	}

	bin := t.TempDir()
	logFile := filepath.Join(bin, "calls.log")
	writeFakeFFmpeg(t, bin, logFile)
	t.Setenv("FFMPEG_PATH", filepath.Join(bin, "ffmpeg"))
	t.Setenv("FFPROBE_PATH", filepath.Join(bin, "ffprobe"))
	t.Setenv("FAKE_LOG", logFile)

	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "src.mp4")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(src, old, old)
	h := NewWithOptions(t.TempDir(), "", 7, "off", 0, Options{TranscodeSerial: true, X264Threads: 1})
	tracks := int64(1)
	song := &db.Song{ID: 7, Title: "测试", Filename: "s.mp4", Filepath: src, AudioTracks: &tracks}
	return h, song, logFile
}

func readLines(t *testing.T, p string) []string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// TestManualCacheNotCanceled 验证不在队列的歌手动缓存能跑完并写入 .complete（S4 验收）。
func TestManualCacheNotCanceled(t *testing.T) {
	t.Setenv("FAKE_SLEEP", "0.3")
	h, song, _ := setupHLSTest(t)
	if _, err := h.EnsureManual(song); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !h.IsCached(song) {
		if time.Now().After(deadline) {
			e, _ := h.getBuildError(song.ID)
			t.Fatalf("手动缓存未完成: err=%v", e)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestQueueCancelStopsWholeTask 验证队列任务离队后立即结束，不再尝试下一档编码（S4）。
func TestQueueCancelStopsWholeTask(t *testing.T) {
	t.Setenv("FAKE_MODE", "exec-sleep")
	t.Setenv("FAKE_SLEEP", "3")
	h, song, logFile := setupHLSTest(t)
	if _, err := h.Ensure(song); err != nil {
		t.Fatal(err)
	}
	// 等待取消发生（watcher 100ms 后检查队列为空并 kill ffmpeg）。
	time.Sleep(1200 * time.Millisecond)
	if h.IsCached(song) {
		t.Fatal("队列任务离队后不应完成缓存")
	}
	lines := readLines(t, logFile)
	if len(lines) != 1 {
		t.Fatalf("ffmpeg 调用次数=%d（应仅启动过视频轨1次，取消后不得降级重试）: %v", len(lines), lines)
	}
	// 再等一会，确认没有后续重试。
	time.Sleep(600 * time.Millisecond)
	if lines2 := readLines(t, logFile); len(lines2) != 1 {
		t.Fatalf("取消后出现额外 ffmpeg 调用: %v", lines2)
	}
	if _, ok := h.buildingKind(song.ID); ok {
		t.Fatal("取消后 building 标记未释放")
	}
}

// TestPrioSemQueueTaskPreemptsManual 验证 S7：槽位满时，高优先级（队列任务）
// 先于低优先级（手动缓存）获得释放的槽位。
func TestPrioSemQueueTaskPreemptsManual(t *testing.T) {
	p := newPrioSem(1)
	releaseHigh := make(chan struct{})
	highGot := make(chan struct{})

	p.acquire(false) // 手动缓存先占满唯一槽位

	go func() {
		<-releaseHigh
		p.release()
	}()
	// 先来两个低优先级等待者，再一个高优先级等待者
	for i := 0; i < 2; i++ {
		go func() { p.acquire(false); p.release() }()
	}
	go func() {
		p.acquire(true)
		close(highGot)
		p.release()
	}()

	// 给低优先级一点时间进入等待队列，然后释放槽位
	time.Sleep(80 * time.Millisecond)
	close(releaseHigh)

	select {
	case <-highGot:
	case <-time.After(2 * time.Second):
		t.Fatal("高优先级任务未优先获得槽位")
	}
}

// TestPrioSemBlocksWhenFull 验证容量限制：槽位满时新任务阻塞，释放后继续。
func TestPrioSemBlocksWhenFull(t *testing.T) {
	p := newPrioSem(2)
	p.acquire(true)
	p.acquire(false)
	done := make(chan struct{})
	go func() {
		p.acquire(true)
		close(done)
		p.release()
	}()
	select {
	case <-done:
		t.Fatal("容量满时任务不应获得槽位")
	case <-time.After(150 * time.Millisecond):
	}
	p.release()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("释放后任务未获得槽位")
	}
}

// TestSnapDirChangeDetection 验证 S5 卡死检测的快照对比：文件新增/内容变化
// 能被发现，目录无变化时 sameSnap 为 true。
func TestSnapDirChangeDetection(t *testing.T) {
	dir := t.TempDir()
	s1 := snapDir(dir)
	if !sameSnap(s1, snapDir(dir)) {
		t.Fatal("空目录快照应一致")
	}
	_ = os.WriteFile(filepath.Join(dir, "seg1.ts"), []byte("aa"), 0o644)
	s2 := snapDir(dir)
	if sameSnap(s1, s2) {
		t.Fatal("新增文件应被检测为变化")
	}
	time.Sleep(5 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(dir, "seg1.ts"), []byte("bbbb"), 0o644)
	s3 := snapDir(dir)
	if sameSnap(s2, s3) {
		t.Fatal("文件内容变化应被检测为变化")
	}
}
