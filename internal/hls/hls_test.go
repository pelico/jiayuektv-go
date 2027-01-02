package hls

import (
	"fmt"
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

// isGranted 非阻塞判断票据是否已授予槽位。
func isGranted(w *semWaiter) bool {
	select {
	case <-w.ch:
		return true
	default:
		return false
	}
}

// TestPrioSemPreloadQueuedPlayFirst S7 验收：预热在排队时当前播放先拿到槽位，
// 同优先级内保持 FIFO（当前播放 > 下一首预热 > 手动缓存）。
func TestPrioSemPreloadQueuedPlayFirst(t *testing.T) {
	p := newPrioSem(1)
	holder := p.enqueue(int(TaskManual)) // 手动缓存先占满唯一槽位
	p.wait(holder)
	if !isGranted(holder) {
		t.Fatal("首个任务应立即获得槽位")
	}
	pre1 := p.enqueue(int(TaskPreload))
	man1 := p.enqueue(int(TaskManual))
	play1 := p.enqueue(int(TaskPlay))
	pre2 := p.enqueue(int(TaskPreload))

	// 依次释放槽位，观察唤醒顺序应为：play1 -> pre1 -> pre2 -> man1。
	p.release()
	if !isGranted(play1) || isGranted(pre1) || isGranted(man1) || isGranted(pre2) {
		t.Fatalf("槽位释放后应先唤醒当前播放 play1: play=%v pre1=%v pre2=%v man=%v", isGranted(play1), isGranted(pre1), isGranted(pre2), isGranted(man1))
	}
	p.release()
	if !isGranted(pre1) || isGranted(pre2) || isGranted(man1) {
		t.Fatal("第二个槽位应唤醒最早入队的预热 pre1")
	}
	p.release()
	if !isGranted(pre2) || isGranted(man1) {
		t.Fatal("第三个槽位应唤醒预热 pre2（预热优先于手动缓存）")
	}
	p.release()
	if !isGranted(man1) {
		t.Fatal("最后一个槽位应唤醒手动缓存 man1")
	}
}

// TestPrioSemPromoteQueuedPreload S7 验收：排队中的预热任务被提升优先级后，
// 不必退出重排即可按新优先级优先拿到槽位；已授予槽位后 promote 为空操作。
func TestPrioSemPromoteQueuedPreload(t *testing.T) {
	p := newPrioSem(1)
	holder := p.enqueue(int(TaskPreload))
	p.wait(holder)

	preA := p.enqueue(int(TaskPreload))
	preB := p.enqueue(int(TaskPreload))
	// preB 排在 preA 后面，但现在它变成了当前播放。
	p.promote(preB, int(TaskPlay))
	// 对已持有槽位的 holder 调用 promote 不应破坏状态或重复发放槽位。
	p.promote(holder, int(TaskPlay))

	p.release()
	if !isGranted(preB) || isGranted(preA) {
		t.Fatalf("被提升为当前播放的 preB 应先拿到槽位: B=%v A=%v", isGranted(preB), isGranted(preA))
	}
	// preB 释放后应唤醒 preA（确认 promote 没有额外多占一个槽位）。
	p.release()
	if !isGranted(preA) {
		t.Fatal("preB 释放后应唤醒 preA（不能多占槽位）")
	}
	p.release()
}

// TestPrioSemBlocksWhenFull 验证容量限制：槽位满时新任务阻塞，释放后继续。
func TestPrioSemBlocksWhenFull(t *testing.T) {
	p := newPrioSem(2)
	p.wait(p.enqueue(int(TaskPlay)))
	p.wait(p.enqueue(int(TaskPreload)))
	w3 := p.enqueue(int(TaskPlay))
	if isGranted(w3) {
		t.Fatal("容量满时新任务不应立即获得槽位")
	}
	p.release()
	if !isGranted(w3) {
		t.Fatal("释放后任务应获得槽位")
	}
}

// TestPlayPreemptsRunningPreloadWithOneSlot S7 验收：只有 1 个转码槽位且预热正在跑时，
// 当前播放调用 Ensure 会抢占正在运行的预热 ffmpeg 拿到槽位，不必等预热跑完（30s），
// 且预热被抢占后不记为构建失败、让位后稍后自动重排。
func TestPlayPreemptsRunningPreloadWithOneSlot(t *testing.T) {
	t.Setenv("FAKE_MODE", "exec-sleep")
	t.Setenv("FAKE_SLEEP", "30") // 预热若不抢占需等 30s 才会结束
	h, playSong, logFile := setupHLSTest(t)
	h.sem = newPrioSem(1)

	preSong := *playSong
	preSong.ID = 8
	preSong.Title = "预热歌"
	if _, err := db.DB.Exec("INSERT INTO songs (id, filename, filepath, title) VALUES (?, 'p.mp4', ?, '预热'), (?, 'm.mp4', ?, '播放')", preSong.ID, preSong.Filepath, playSong.ID, playSong.Filepath); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("INSERT INTO queue (song_id, status) VALUES (?, 'waiting'), (?, 'playing')", preSong.ID, playSong.ID); err != nil {
		t.Fatal(err)
	}

	// 启动下一首预热（不在槽位内立即完成，而是持续运行 ffmpeg）。
	if _, err := h.EnsurePreload(&preSong); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 3*time.Second, func() bool { return len(readLines(t, logFile)) >= 1 }, "预热 ffmpeg 启动")

	// 预热必须已经持有唯一槽位。
	waitCond(t, 3*time.Second, func() bool {
		h.buildingMu.Lock()
		defer h.buildingMu.Unlock()
		tk, ok := h.tasks[preSong.ID]
		return ok && tk.holdingSlot
	}, "预热持有槽位")

	// 发起当前播放：应立即抢占预热，而不是排在预热后面等 30s。
	t0 := time.Now()
	if _, err := h.Ensure(playSong); err != nil {
		t.Fatal(err)
	}
	playOutDir := h.OutDir(playSong.ID)
	waitCond(t, 8*time.Second, func() bool {
		for _, ln := range readLines(t, logFile) {
			if strings.Contains(ln, playOutDir) {
				return true
			}
		}
		return false
	}, "当前播放拿到槽位并启动 ffmpeg")
	if elapsed := time.Since(t0); elapsed > 8*time.Second {
		t.Fatalf("当前播放等待槽位过久（%s），说明未抢占预热", elapsed)
	}

	// 预热因抢占被取消后进入重排等待，不应被记为构建失败。
	if err, ok := h.getBuildError(preSong.ID); ok {
		t.Fatalf("预热被抢占不应记为构建失败: %v", err)
	}
	// 清理后台仍在 sleep 的 ffmpeg 与延迟重排，避免测试结束后遗留 goroutine。
	h.unmarkBuilding(preSong.ID)
	h.unmarkBuilding(playSong.ID)
}

func waitCond(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("超时未满足条件: %s", what)
		}
		time.Sleep(30 * time.Millisecond)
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

// TestEnsurePromotesBuildingPreload S7 验收：已在信号量里排队的预热任务，在变成当前播放
// （Ensure）后任务类型与信号量票据都被提升，并优先于仍在排队的其它预热拿到槽位。
func TestEnsurePromotesBuildingPreload(t *testing.T) {
	t.Setenv("FAKE_MODE", "exec-sleep")
	t.Setenv("FAKE_SLEEP", "30")
	h, base, logFile := setupHLSTest(t)
	h.sem = newPrioSem(1)

	mkSong := func(id int64, title string) *db.Song {
		s := *base
		s.ID = id
		s.Title = title
		return &s
	}
	manSong := mkSong(9, "手动缓存歌") // 不在队列，但因手动缓存不会离队取消
	p1 := mkSong(8, "预热A")
	p2 := mkSong(10, "预热B")
	if _, err := db.DB.Exec("INSERT INTO songs (id, filename, filepath, title) VALUES (?, 'p1.mp4', ?, 'P1'), (?, 'p2.mp4', ?, 'P2'), (?, 'm.mp4', ?, 'M')", p1.ID, p1.Filepath, p2.ID, p2.Filepath, manSong.ID, manSong.Filepath); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("INSERT INTO queue (song_id, status) VALUES (?, 'waiting'), (?, 'waiting'), (?, 'playing')", p1.ID, p2.ID, p1.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := h.EnsureManual(manSong); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 3*time.Second, func() bool {
		h.buildingMu.Lock()
		defer h.buildingMu.Unlock()
		tk, ok := h.tasks[manSong.ID]
		return ok && tk.holdingSlot
	}, "手动缓存占用唯一槽位")

	_, _ = h.EnsurePreload(p1) // p1 先排队
	_, _ = h.EnsurePreload(p2) // p2 后排队
	waitCond(t, 3*time.Second, func() bool {
		p := h.sem
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.waiters) == 2
	}, "两个预热进入信号量等待队列")

	// p1 变成当前播放：复用原任务并提升优先级。
	if _, err := h.Ensure(p1); err != nil {
		t.Fatal(err)
	}
	if k, ok := h.buildingKind(p1.ID); !ok || k != TaskPlay {
		t.Fatalf("p1 任务类型应提升为 TaskPlay，实际 %v %v", k, ok)
	}
	// 唯一槽位被手动缓存占着：当前播放应抢占手动缓存并尽快开跑（p1 先于 p2）。
	waitCond(t, 8*time.Second, func() bool {
		for _, ln := range readLines(t, logFile) {
			if strings.Contains(ln, h.OutDir(p1.ID)) {
				return true
			}
		}
		return false
	}, "被提升的 p1 抢占手动缓存后启动 ffmpeg")
	h.buildingMu.Lock()
	p2Holding := h.tasks[p2.ID].holdingSlot
	h.buildingMu.Unlock()
	if p2Holding {
		t.Fatal("p2 仍在排队，不应与 p1 同时持有唯一槽位")
	}

	h.unmarkBuilding(manSong.ID)
	h.unmarkBuilding(p1.ID)
	h.unmarkBuilding(p2.ID)
}

// TestPreemptedManualRequeuesImmediatelyWhenPlayed 复现 PR #4：
// 1 个槽位下手动缓存 B 被当前播放 A 抢占进入 15s 重排等待；A 离开释放槽位后再次点播 B，
// B 应立即唤醒重排并在 1s 内启动 ffmpeg，而不是空等剩余的重排延迟。
func TestPreemptedManualRequeuesImmediatelyWhenPlayed(t *testing.T) {
	t.Setenv("FAKE_MODE", "exec-sleep")
	t.Setenv("FAKE_SLEEP", "30")
	h, base, logFile := setupHLSTest(t)
	h.sem = newPrioSem(1)

	bSong := *base
	bSong.ID = 21
	bSong.Title = "被抢占的手动缓存B"
	aSong := *base
	aSong.ID = 22
	aSong.Title = "当前播放A"
	if _, err := db.DB.Exec("INSERT INTO songs (id, filename, filepath, title) VALUES (?, 'b.mp4', ?, 'B'), (?, 'a.mp4', ?, 'A')", bSong.ID, bSong.Filepath, aSong.ID, aSong.Filepath); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("INSERT INTO queue (song_id, status) VALUES (?, 'playing')", aSong.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := h.EnsureManual(&bSong); err != nil {
		t.Fatal(err)
	}
	bDir := h.OutDir(bSong.ID)
	aDir := h.OutDir(aSong.ID)
	waitCond(t, 3*time.Second, func() bool {
		h.buildingMu.Lock()
		defer h.buildingMu.Unlock()
		tk := h.tasks[bSong.ID]
		return tk != nil && tk.holdingSlot && len(readLines(t, logFile)) >= 1
	}, "B 手动缓存启动 ffmpeg 并占用唯一槽位")

	// A 点播抢占 B。
	if _, err := h.Ensure(&aSong); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, func() bool {
		h.buildingMu.Lock()
		defer h.buildingMu.Unlock()
		tkB := h.tasks[bSong.ID]
		tkA := h.tasks[aSong.ID]
		bPlaying := false
		for _, ln := range readLines(t, logFile) {
			if strings.Contains(ln, aDir) {
				bPlaying = true
				break
			}
		}
		return bPlaying && tkB != nil && tkB.inBackoff && tkA != nil && tkA.holdingSlot
	}, "B 被抢占进入重排休眠、A 正在占用槽位")

	// A 离开队列并移除任务，让唯一槽位空闲出来。
	if _, err := db.DB.Exec("DELETE FROM queue WHERE song_id = ?", aSong.ID); err != nil {
		t.Fatal(err)
	}
	h.unmarkBuilding(aSong.ID)
	waitCond(t, 3*time.Second, func() bool {
		p := h.sem
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.used == 0 && len(p.waiters) == 0
	}, "A 释放后转码槽位完全空闲")

	// 用户切到 B：即使 B 还在重排等待期、槽位又空着，也应在 1 秒内启动 ffmpeg。
	if _, err := db.DB.Exec("INSERT INTO queue (song_id, status) VALUES (?, 'playing')", bSong.ID); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if _, err := h.Ensure(&bSong); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 3*time.Second, func() bool {
		n := 0
		for _, ln := range readLines(t, logFile) {
			if strings.Contains(ln, bDir) {
				n++
			}
		}
		return n >= 2
	}, "B 被重新点播后启动第二次 ffmpeg")
	if elapsed := time.Since(t0); elapsed > 1*time.Second {
		t.Fatalf("B 被重新点播后等待 %s 才启动转码（要求 <= 1s），仍在空等重排延迟", elapsed)
	}

	h.unmarkBuilding(bSong.ID)
}

// TestPreemptedRequeuePreemptsLowPrioritySlotHolder 验证 PR #4 第 4 点推断：
// 被抢占任务休眠等待期间，空出的槽位被另一低优先级任务 C 占上；随后 B 被点播并重排为 TaskPlay 时，
// 重排分支补调的 preemptForPlay 应立即抢占 C，而不必等 C 转完整首。
func TestPreemptedRequeuePreemptsLowPrioritySlotHolder(t *testing.T) {
	t.Setenv("FAKE_MODE", "exec-sleep")
	t.Setenv("FAKE_SLEEP", "30")
	h, base, logFile := setupHLSTest(t)
	h.sem = newPrioSem(1)

	mk := func(id int64, title string) *db.Song {
		s := *base
		s.ID = id
		s.Title = title
		s.Filename = fmt.Sprintf("test-%d.mp4", id)
		return &s
	}
	bSong := mk(23, "手动缓存B")
	aSong := mk(24, "播放A")
	cSong := mk(25, "手动缓存C")
	for _, s := range []*db.Song{bSong, aSong, cSong} {
		if _, err := db.DB.Exec("INSERT INTO songs (id, filename, filepath, title) VALUES (?, ?, ?, ?)", s.ID, s.Filename, s.Filepath, s.Title); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.DB.Exec("INSERT INTO queue (song_id, status) VALUES (?, 'playing')", aSong.ID); err != nil {
		t.Fatal(err)
	}

	countCalls := func(dir string) int {
		n := 0
		for _, ln := range readLines(t, logFile) {
			if strings.Contains(ln, dir) {
				n++
			}
		}
		return n
	}

	_, _ = h.EnsureManual(bSong)
	waitCond(t, 3*time.Second, func() bool {
		h.buildingMu.Lock()
		defer h.buildingMu.Unlock()
		tk := h.tasks[bSong.ID]
		return tk != nil && tk.holdingSlot
	}, "B 占用唯一槽位")

	_, _ = h.Ensure(aSong)
	waitCond(t, 5*time.Second, func() bool {
		h.buildingMu.Lock()
		defer h.buildingMu.Unlock()
		tkB := h.tasks[bSong.ID]
		tkA := h.tasks[aSong.ID]
		return tkB != nil && tkB.inBackoff && tkA != nil && tkA.holdingSlot
	}, "B 进入重排休眠、A 持有槽位")

	// C 手动缓存排队等待 A 释放槽位。
	_, _ = h.EnsureManual(cSong)
	waitCond(t, 3*time.Second, func() bool {
		p := h.sem
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.waiters) == 1
	}, "C 进入信号量等待队列")

	// A 切走释放槽位，C 接手占用并运行 ffmpeg；B 此时仍在 15s 休眠期。
	_, _ = db.DB.Exec("DELETE FROM queue WHERE song_id = ?", aSong.ID)
	h.unmarkBuilding(aSong.ID)
	cDir := h.OutDir(cSong.ID)
	waitCond(t, 5*time.Second, func() bool {
		h.buildingMu.Lock()
		defer h.buildingMu.Unlock()
		tkC := h.tasks[cSong.ID]
		tkB := h.tasks[bSong.ID]
		return tkC != nil && tkC.holdingSlot && countCalls(cDir) >= 1 && tkB != nil && tkB.inBackoff
	}, "C 接手槽位运行且 B 仍在休眠")

	// 点播 B：应立即唤醒并以 TaskPlay 重排、抢占正在运行的 C。
	_, _ = db.DB.Exec("INSERT INTO queue (song_id, status) VALUES (?, 'playing')", bSong.ID)
	t0 := time.Now()
	_, _ = h.Ensure(bSong)
	bDir := h.OutDir(bSong.ID)
	waitCond(t, 4*time.Second, func() bool {
		return countCalls(bDir) >= 2
	}, "B 抢占 C 后启动第二次 ffmpeg")
	if elapsed := time.Since(t0); elapsed > 1*time.Second {
		t.Fatalf("B 唤醒重排后耗时 %s 才抢占 C 启动（要求 <= 1s）", elapsed)
	}

	h.unmarkBuilding(bSong.ID)
	h.unmarkBuilding(cSong.ID)
}
