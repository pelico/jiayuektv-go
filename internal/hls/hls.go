// Package hls 实现 MV 的 HLS 转码（原唱/伴唱多音轨、渐进式播放、缓存清理）。
//
// 方案要点（与原 Node.js 版 hlsgen.js 一致）：
//   - 视频轨与每条音频轨分别独立切片，master.m3u8 通过 EXT-X-MEDIA 声明
//     同一个 AUDIO group，前端 hls.js 切换音轨只重拉音频分片，视频播放位置
//     不受影响；HLS 分片天然可寻址，拖进度条对任意音轨都正常。
//   - 渐进式转码：master.m3u8 只依赖音轨数量即可立即写出，ffmpeg 边转边追加
//     分片（hls_playlist_type=event），请求撞上未产出的分片时由路由层轮询等待。
//   - 视频编码优先 h264 直拷贝，其次 VAAPI 硬编（Tier1 硬解硬编 / Tier2 软解
//     硬编），最后回退 libx264 软件编码，保证任何机器都能出片。
package hls

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ktvhome/internal/binpath"
	"ktvhome/internal/db"
	"ktvhome/internal/logger"
	"ktvhome/internal/scanner"
)

// SegTime 分片时长（秒），只是建议值，ffmpeg 会在最近的关键帧处切割。
const SegTime = 6

// CompleteMarker 转码完成标记文件名。
const CompleteMarker = ".complete"

// CacheVersion 转码产物格式版本。每次改变转码参数/切片策略（如新增关键帧
// 校验、码率限制）都递增，旧版本缓存会被 isFresh 判定失效并自动重建，
// 避免"旧逻辑生成的坏缓存（从中间起播/码率过高）被直接复用"。
//
// v3：h264 直拷贝显式加 h264_mp4toannexb。部分 mp4（如 1920x1080 Main@4.0、
// 双 mp3 音轨的文件）codec_tag 不规范，ffmpeg 不会自动插入该 bsf，直拷贝出的
// TS 分片是坏的（整个分片被当成一个 access unit，播放器解码报
// "missing picture in access unit / non-existing SPS 0"），必须重建缓存。
const CacheVersion = 3

var (
	safeVideoCodecs = map[string]bool{"h264": true}
	safeAudioCodecs = map[string]bool{"aac": true}
	digitDirRe      = regexp.MustCompile(`^\d+$`)
)

// BuildFailedError 表示转码任务失败（对应 JS 的 code=BUILD_FAILED）。
type BuildFailedError struct {
	Cause error
}

func (e *BuildFailedError) Error() string {
	return "转码失败: " + e.Cause.Error()
}

// WaitTimeoutError 表示等待分片生成超时（对应 JS 的 code=TIMEOUT）。
type WaitTimeoutError struct{}

func (e *WaitTimeoutError) Error() string { return "等待分片生成超时" }

// Options 是 armv7/低功耗设备改造项，零值即保持上游默认行为。
type Options struct {
	X264Preset      string // libx264 预设，空=veryfast
	X264CRF         string // libx264 CRF，空=20
	X264Threads     int    // libx264 -threads，0=ffmpeg 自动
	TranscodeSerial bool   // 视频轨与各音频轨串行转码（单任务内只跑 1 个 ffmpeg 进程）
}

// HLS 持有转码所需配置与运行时状态。
type HLS struct {
	Dir         string // HLS 缓存根目录
	VAAPIDevice string
	MaxAgeDays  int
	NVENC       string // auto|on|off，NVIDIA NVENC 硬件编码开关（1.2.0）
	Opts        Options

	vaapiMu    sync.Mutex
	vaapiState *bool // nil=尚未探测，true/false=已探测结果

	nvencMu    sync.Mutex
	nvencState *bool // nil=尚未探测，true/false=已探测结果

	buildingMu sync.Mutex
	tasks      map[int64]*buildTask

	// sem 带优先级的转码并发信号量（S7）：当前播放 TaskPlay > 下一首预热 TaskPreload > 手动缓存 TaskManual；
	// nil 表示不限制并发（TranscodeConcurrency<=0）。
	sem *prioSem

	errMu       sync.Mutex
	buildErrors map[int64]error
}

// TaskKind 区分转码任务类型（S4/S7）。数值越小优先级越高，直接作为 prioSem 的 prio 使用。
type TaskKind int

const (
	TaskPlay    TaskKind = iota // 当前播放：最高优先级，可抢占正在运行的预热/手动缓存槽位
	TaskPreload                 // 下一首预热：队列任务，歌曲离开 playing/waiting 队列即取消
	TaskManual                  // 手动缓存：在后台跑完并写入 .complete，不因不在队列被取消

	// TaskQueue 兼容旧名称：表示当前播放/队列任务（等同 TaskPlay）。
	TaskQueue = TaskPlay
)

// buildTask 单个后台转码任务的运行状态（字段除原子标记外均在 buildingMu 下读写）。
type buildTask struct {
	kind        TaskKind           // 当前有效任务类型/信号量优先级（ensure 复用时只升不降）
	manualKeep  bool               // 曾被手动缓存请求复用：即使后来被更高优先级复用，也不因不在队列被取消
	waiter      *semWaiter         // 当前这次信号量排队的票据（用于优先级提升）
	cancel      context.CancelFunc // 当前这次转码尝试的取消函数（用于抢占正在运行的 ffmpeg）
	holdingSlot bool               // 当前是否持有转码槽位
	preempted   atomic.Bool        // 本次取消是否由「更高优先级抢占」触发（不记为构建失败）
	stopped     atomic.Bool        // 外部主动删除/移除（Remove 等），不再自动重排
	wakeCh      chan struct{}      // 缓冲为 1 的唤醒信号：抢占后休眠重排期间收到新请求时立即唤醒
	inBackoff   bool               // 当前是否正处于抢占后的重排等待中（仅在 buildingMu 下读写）
}

// 任务取消/超时哨兵错误：命中后构建流程立即结束，不再尝试下一档编码。
var (
	errTranscodeCanceled = errors.New("转码已取消（歌曲已不在播放/等待队列）")
	errTranscodeTimeout  = errors.New("ffmpeg 超时被终止")
)

// isAbortErr 判断错误是否属于取消/超时（不应再做 VAAPI/NVENC/libx264 等降级重试）。
func isAbortErr(err error) bool {
	return errors.Is(err, errTranscodeCanceled) || errors.Is(err, errTranscodeTimeout)
}

// vaapiDeviceCandidates 是 VAAPI 渲染节点的候选路径：
// 显式配置的路径优先，其次按常见布局探测，覆盖 Intel 集显(iHD/i965)、
// AMD 核显/独显(radeonsi)、常见 N 卡开源驱动布局。
var vaapiDeviceCandidates = []string{"/dev/dri/renderD128", "/dev/dri/renderD129", "/dev/dri/card0"}

// semWaiter 一次信号量排队的票据：入队后仍可通过 promote 提升优先级。
// done 为 true 表示槽位已授予（ch 已关闭），此后的 promote 是安全空操作。
type semWaiter struct {
	prio int
	seq  uint64
	ch   chan struct{}
	done bool // 仅在 prioSem.mu 下读写
}

// prioSem 三档带优先级的转码并发信号量（S7）：
//   - 优先级数值越小越优先（当前播放 < 下一首预热 < 手动缓存），同优先级按入队先后 FIFO；
//   - 槽位已满时新任务排队，释放槽位直接移交给当前最优等待者（不允许低优先级插队）；
//   - 排队中的任务被 promote 提升优先级后立即参与后续槽位分配，无需退出重排。
type prioSem struct {
	mu      sync.Mutex
	cap     int
	used    int
	seq     uint64
	waiters []*semWaiter
}

func newPrioSem(capacity int) *prioSem {
	if capacity < 1 {
		capacity = 1
	}
	return &prioSem{cap: capacity}
}

// enqueue 非阻塞申请槽位：有空闲且无人排队时立即授予，否则挂入等待队列并返回票据。
func (p *prioSem) enqueue(prio int) *semWaiter {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch := make(chan struct{})
	if p.used < p.cap && len(p.waiters) == 0 {
		p.used++
		close(ch)
		return &semWaiter{prio: prio, ch: ch, done: true}
	}
	p.seq++
	w := &semWaiter{prio: prio, seq: p.seq, ch: ch}
	p.waiters = append(p.waiters, w)
	return w
}

// wait 阻塞直到票据对应的槽位被授予。
func (p *prioSem) wait(w *semWaiter) {
	<-w.ch
}

// promote 提升排队中票据的优先级（prio 数值更小）。已授予槽位或优先级未提高时为空操作。
func (p *prioSem) promote(w *semWaiter, prio int) {
	if w == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.done || prio >= w.prio {
		return
	}
	w.prio = prio
}

// release 归还一个槽位：有等待者时按 (优先级, 入队序) 选最优者直接移交，否则归还计数。
func (p *prioSem) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.waiters) > 0 {
		best := 0
		for i := 1; i < len(p.waiters); i++ {
			a, b := p.waiters[i], p.waiters[best]
			if a.prio < b.prio || (a.prio == b.prio && a.seq < b.seq) {
				best = i
			}
		}
		w := p.waiters[best]
		p.waiters = append(p.waiters[:best], p.waiters[best+1:]...)
		w.done = true
		close(w.ch)
		return
	}
	p.used--
}

// playDeficit 计算「等待中的当前播放任务数 - 当前空闲槽位数」。
// deficit>0 说明当前播放正在等槽位，需要抢占已运行低优先级任务。
func (p *prioSem) playDeficit(playPrio int) int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	waiting := 0
	for _, w := range p.waiters {
		if w.prio == playPrio {
			waiting++
		}
	}
	free := p.cap - p.used
	if deficit := waiting - free; deficit > 0 {
		return deficit
	}
	return 0
}

// TranscodeSem 全局转码并发信号量：已替换为 HLS 实例内的带优先级信号量 sem（S7）。
// 直连流不再占用转码槽位（直连重封装在 main.go 用独立的 directSem 限并发）。
var TranscodeSem chan struct{} // 兼容保留（恒为 nil），旧引用处已全部迁移

func New(dir, vaapiDevice string, maxAgeDays int, nvenc string, transcodeConcurrency int) *HLS {
	return NewWithOptions(dir, vaapiDevice, maxAgeDays, nvenc, transcodeConcurrency, Options{})
}

// NewWithOptions 同 New，并接收 armv7/低功耗设备的转码参数。
func NewWithOptions(dir, vaapiDevice string, maxAgeDays int, nvenc string, transcodeConcurrency int, opts Options) *HLS {
	if nvenc == "" {
		nvenc = "auto"
	}
	if opts.X264Preset == "" {
		opts.X264Preset = "veryfast"
	}
	if opts.X264CRF == "" {
		opts.X264CRF = "20"
	}
	h := &HLS{
		Dir:         dir,
		VAAPIDevice: vaapiDevice,
		MaxAgeDays:  maxAgeDays,
		NVENC:       nvenc,
		Opts:        opts,
		tasks:       make(map[int64]*buildTask),
		buildErrors: make(map[int64]error),
	}
	if transcodeConcurrency > 0 {
		h.sem = newPrioSem(transcodeConcurrency)
	}
	return h
}

// resolveDevice 返回实际可用的 VAAPI 设备节点：
// 优先用显式配置路径，若不存在则遍历候选路径自动探测（1.2.0 增强，
// 解决宿主机渲染节点路径与默认值不一致时核显探测不到的问题）。
func (h *HLS) resolveDevice() string {
	if h.VAAPIDevice != "" {
		if _, err := os.Stat(h.VAAPIDevice); err == nil {
			return h.VAAPIDevice
		}
	}
	for _, cand := range vaapiDeviceCandidates {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return h.VAAPIDevice
}

func (h *HLS) OutDir(id int64) string {
	return filepath.Join(h.Dir, strconv.FormatInt(id, 10))
}

func (h *HLS) MasterPath(id int64) string {
	return filepath.Join(h.OutDir(id), "master.m3u8")
}

func (h *HLS) completeMarkerPath(id int64) string {
	return filepath.Join(h.OutDir(id), CompleteMarker)
}

// execCommand 便于测试替换的进程执行钩子。
var execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// probeCodecName 用 ffprobe 探测指定流的编码名；失败返回空串（走更保险的转码路径）。
func probeCodecName(filepath, selector string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	out, err := execCommand(ctx, binpath.Resolve("ffprobe"),
		"-v", "error",
		"-select_streams", selector,
		"-show_entries", "stream=codec_name",
		"-of", "csv=p=0",
		filepath,
	)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(lines[0]))
}

// probeFirstKeyframeTime 探测视频流第一个关键帧的时间（秒）。
// 失败返回 -1。用于 h264 直拷贝前判断：若源开头没有及时的关键帧，
// copy 切片会从中间关键帧处开始（表现为"从中间开始播放"），此时必须转码。
func probeFirstKeyframeTime(filepath string) float64 {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	out, err := execCommand(ctx, binpath.Resolve("ffprobe"),
		"-v", "error",
		"-select_streams", "v:0",
		"-skip_frame", "nokey",
		"-show_entries", "frame=pts_time",
		"-of", "csv=p=0",
		"-read_intervals", "%+#1",
		filepath,
	)
	if err != nil {
		return -1
	}
	line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	if line == "" {
		return -1
	}
	f, err := strconv.ParseFloat(line, 64)
	if err != nil {
		return -1
	}
	return f
}

// runFFmpegTimeout 单条 ffmpeg 命令的兜底最长执行时间（S5）：
// 之前 5 分钟硬超时会让弱 CPU 软编长 MV 反复超时重来、永远转不完。
// 现在主要靠 runFFmpegFor 的「输出无进展卡死检测」（watchDir 无新分片/文件变化
// 超过 ffmpegStallTimeout 即判卡死终止），本上限只作为兜底，放宽到 40 分钟。
const runFFmpegTimeout = 40 * time.Minute

// ffmpegStallTimeout 卡死判定窗口（S5）：输出目录在这么长时间内没有任何文件
// 变化（新分片/大小或 mtime 变化）则视为 ffmpeg 僵死（源不可读/进程卡死），
// 强制终止。可用 HLS_STALL_TIMEOUT_MS 环境变量调整（网盘 strm 源网络很慢时可调大）。
var ffmpegStallTimeout = func() time.Duration {
	if v := strings.TrimSpace(os.Getenv("HLS_STALL_TIMEOUT_MS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 10_000 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return 120 * time.Second
}()

// queueCheckInterval 队列任务检查歌曲是否仍在队列的间隔（测试可调小）。
var queueCheckInterval = 5 * time.Second

// runFFmpeg 执行 ffmpeg，出错时返回包含退出码与 stderr 尾部信息的 error。
func runFFmpeg(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), runFFmpegTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binpath.Resolve("ffmpeg"), args...)
	cmd.Env = withLibvaEnv()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	b, _ := io.ReadAll(stderr)
	if err := cmd.Wait(); err != nil {
		tail := string(b)
		if len(tail) > 4000 {
			tail = tail[len(tail)-4000:]
		}
		if ctx.Err() != nil {
			return fmt.Errorf("ffmpeg 超时(%s)被终止，已释放转码任务: %s", runFFmpegTimeout, tail)
		}
		return fmt.Errorf("ffmpeg exit %v: %s", err, tail)
	}
	return nil
}

// isSongStillQueued 判断歌曲是否仍在播放/等待队列（转码取消检查用）。
// 歌被切走/播完(done)/移除后返回 false，未完成的转码应随之终止，避免 ffmpeg 空转吃 CPU。
func isSongStillQueued(songID int64) bool {
	if songID <= 0 {
		return true
	}
	var n int
	err := db.DB.QueryRow("SELECT COUNT(*) FROM queue WHERE song_id=? AND status IN ('playing','waiting')", songID).Scan(&n)
	return err == nil && n > 0
}

// withLibvaEnv 返回继承的环境变量，并强制注入 trim 版 libva 驱动路径：
// fnOS 上 ffmpeg 链接 trim 的 libva（/usr/trim/lib/mediasrv/lib），驱动在 lib/dri，
// 默认 LIBVA_DRIVERS_PATH 找不到该目录导致 VAAPI 初始化失败（Device creation failed: -22）。
// 强制过滤掉系统中已有的 LIBVA_DRIVERS_PATH（fnOS 可能注入错误默认值），确保硬编可用。
func withLibvaEnv() []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LIBVA_DRIVERS_PATH=") {
			continue
		}
		env = append(env, kv)
	}
	// 仅当 fnOS 的 VAAPI 驱动目录真实存在时才注入；否则（如 Docker 容器内
	// 路径为 /usr/lib/.../dri）保留 libva 默认搜索路径，避免指向不存在的
	// 目录导致硬编初始化失败而回退软编。
	if _, err := os.Stat("/usr/trim/lib/mediasrv/lib/dri"); err == nil {
		env = append(env, "LIBVA_DRIVERS_PATH=/usr/trim/lib/mediasrv/lib/dri")
	}
	return env
}

// runFFmpegFor 执行 ffmpeg（同 runFFmpeg），随任务上下文支持取消：
// 任务被取消（离队）或单条命令超时即终止 ffmpeg，并返回哨兵错误，
// 调用方据此立即结束整个任务，不再降级重试其它编码档位。
// S5：watchDir 非空时启用卡死检测——输出目录在 ffmpegStallTimeout 内没有任何
// 文件变化（新分片/m3u8 刷新/大小或 mtime 变化）即判定 ffmpeg 僵死并终止，
// 替代此前一刀切的 5 分钟硬超时（弱 CPU 软编长 MV 会被误杀且反复重来）。
func runFFmpegFor(taskCtx context.Context, leftQueue *atomic.Bool, watchDir string, args ...string) error {
	ctx, cancel := context.WithTimeout(taskCtx, runFFmpegTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binpath.Resolve("ffmpeg"), args...)
	cmd.Env = withLibvaEnv()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// S5 卡死看门狗：轮询输出目录快照，无变化超过窗口即终止。
	var stalled atomic.Bool
	if watchDir != "" {
		watchDone := make(chan struct{})
		watchStop := make(chan struct{})
		go func() {
			defer close(watchDone)
			t := time.NewTicker(10 * time.Second)
			defer t.Stop()
			last := snapDir(watchDir) // 初值含启动时刻的目录状态
			lastChange := time.Now()  // 首个输出出现前按窗口整段计时（容忍慢源起播探测）
			for {
				select {
				case <-watchStop:
					return
				case <-t.C:
					cur := snapDir(watchDir)
					if !sameSnap(cur, last) {
						last = cur
						lastChange = time.Now()
						continue
					}
					if time.Since(lastChange) > ffmpegStallTimeout {
						logger.Warn("TRANSCODE", fmt.Sprintf("ffmpeg 输出目录 %s 已 %s 无任何文件变化，判定卡死并终止（可用 HLS_STALL_TIMEOUT_MS 调整）", watchDir, ffmpegStallTimeout))
						stalled.Store(true)
						cancel()
						return
					}
				}
			}
		}()
		defer func() {
			select {
			case <-watchDone: // 看门狗已因卡死自行退出
			default:
				close(watchStop)
				<-watchDone
			}
		}()
	}
	b, _ := io.ReadAll(stderr)
	if err := cmd.Wait(); err != nil {
		tail := string(b)
		if len(tail) > 4000 {
			tail = tail[len(tail)-4000:]
		}
		if stalled.Load() {
			return fmt.Errorf("%w（输出 %s 无进展，疑似僵死）: %s", errTranscodeTimeout, ffmpegStallTimeout, tail)
		}
		if leftQueue != nil && leftQueue.Load() {
			return fmt.Errorf("%w: %s", errTranscodeCanceled, tail)
		}
		if taskCtx.Err() != nil {
			return fmt.Errorf("%w: %s", errTranscodeCanceled, tail)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w(%s): %s", errTranscodeTimeout, runFFmpegTimeout, tail)
		}
		return fmt.Errorf("ffmpeg exit %v: %s", err, tail)
	}
	return nil
}

// snapDir 采集输出目录快照：文件名 -> (大小, mtime)。目录不存在/读取失败返回空表
// （ffmpeg 启动初期目录可能尚未创建，属正常状态）。
func snapDir(dir string) map[string]int64 {
	m := make(map[string]int64)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return m
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		m[e.Name()] = info.Size() ^ info.ModTime().UnixNano()
	}
	return m
}

// sameSnap 判断两次快照是否一致（任何文件的新增/删除/大小或 mtime 变化都算进展）。
func sameSnap(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// hlsOutArgs 生成 HLS 输出参数。使用 event 播放列表：ffmpeg 随分片产出
// 持续刷新 .m3u8，播放器可边转边播，全部转完才写入 #EXT-X-ENDLIST。
func hlsOutArgs(segPattern, playlistPath string) []string {
	return []string{
		"-f", "hls",
		"-hls_time", strconv.Itoa(SegTime),
		"-hls_playlist_type", "event",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_segment_filename", segPattern,
		playlistPath,
	}
}

// ---------- VAAPI 硬件加速探测 ----------

// detectVAAPI 三态缓存探测：设备文件存在时再做一次最小成本的真实编码自检，
// 确保后续歌曲能直接复用可靠结论，而不是每首各自试错。
func (h *HLS) detectVAAPI() bool {
	h.vaapiMu.Lock()
	defer h.vaapiMu.Unlock()
	if h.vaapiState != nil {
		return *h.vaapiState
	}

	// 1.2.0 增强：显式配置路径不可用时自动探测常见候选渲染节点。
	device := h.resolveDevice()
	if device != h.VAAPIDevice && h.VAAPIDevice != "" {
		logger.Info("VAAPI", "配置的渲染节点 "+h.VAAPIDevice+" 不存在，已自动探测到可用节点: "+device)
	}
	h.VAAPIDevice = device

	logger.Info("VAAPI", "开始探测核显硬件加速，渲染节点: "+h.VAAPIDevice)

	if h.VAAPIDevice == "" {
		logger.Warn("VAAPI", "未检测到任何 VAAPI 渲染节点（宿主机可能没有核显/独显，或容器未直通 /dev/dri）—— 核显调用: 失败，本次运行全程使用软件编码 (libx264)")
		h.vaapiState = boolPtr(false)
		return false
	}
	if _, err := os.Stat(h.VAAPIDevice); err != nil {
		logger.Warn("VAAPI", "未检测到渲染节点 "+h.VAAPIDevice+"（宿主机可能没有核显，或安装/升级时 devices 段落被自动裁掉）—— 核显调用: 失败，本次运行全程使用软件编码 (libx264)")
		h.vaapiState = boolPtr(false)
		return false
	}
	logger.Info("VAAPI", "渲染节点 "+h.VAAPIDevice+" 存在，开始做最小成本的真实编码自检（1x1帧/1帧 h264_vaapi 编码）")

	// vainfo 驱动摘要尽力而为的诊断，失败不影响判断。
	{
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		out, err := execCommand(ctx, "vainfo")
		cancel()
		if err != nil {
			logger.Warn("VAAPI", "vainfo 诊断执行失败（不影响后续判断）: "+firstLine(err.Error()))
		} else {
			info := string(out)
			driverLine := ""
			for _, l := range strings.Split(info, "\n") {
				if strings.Contains(l, "Driver version") {
					driverLine = strings.TrimSpace(l)
					break
				}
			}
			if driverLine == "" {
				lines := strings.Split(strings.TrimSpace(info), "\n")
				if len(lines) > 0 {
					driverLine = strings.TrimSpace(lines[0])
				}
			}
			logger.Info("VAAPI", "vainfo 驱动信息: "+driverLine)
		}
	}

	t0 := time.Now()
	err := runFFmpeg(
		"-loglevel", "error",
		"-init_hw_device", "vaapi=va:"+h.VAAPIDevice,
		"-filter_hw_device", "va",
		"-f", "lavfi", "-i", "color=black:size=64x64:rate=1",
		"-frames:v", "1",
		"-vf", "format=nv12,hwupload",
		"-c:v", "h264_vaapi",
		"-f", "null", "-",
	)
	if err != nil {
		logger.Warn("VAAPI", fmt.Sprintf("核显调用: 失败，自检未通过（耗时 %dms），原因: %s —— 回退到软件编码 (libx264)", time.Since(t0).Milliseconds(), lastLine(err.Error())))
		h.vaapiState = boolPtr(false)
		return false
	}
	logger.Info("VAAPI", fmt.Sprintf("核显调用: 成功，自检耗时 %dms —— 后续转码将优先使用 h264_vaapi 硬件编解码", time.Since(t0).Milliseconds()))
	h.vaapiState = boolPtr(true)
	return true
}

// Warmup 启动时预热 VAAPI/NVENC 自检，避免第一首歌额外多等探测耗时。
func (h *HLS) Warmup() {
	logger.Info("VAAPI", "服务启动，开始预热核显自检...")
	ok := h.detectVAAPI()
	logger.Info("VAAPI", fmt.Sprintf("预热完成，核显硬件加速当前%s", map[bool]string{true: "可用", false: "不可用"}[ok]))
	if h.NVENC != "off" {
		h.detectNVENC()
	}
}

// ---------- NVENC 硬件加速探测（1.2.0） ----------

// detectNVENC 探测 NVIDIA h264_nvenc 编码器是否可用：
// ffmpeg -encoders 列出 h264_nvenc（Debian 官方 ffmpeg 通常未启用，需自编译
// 或使用第三方带 nvenc 的构建）后再做一次 1 帧真实编码自检，确保可用才启用。
func (h *HLS) detectNVENC() bool {
	h.nvencMu.Lock()
	defer h.nvencMu.Unlock()
	if h.nvencState != nil {
		return *h.nvencState
	}

	if h.NVENC == "off" {
		logger.Info("NVENC", "NVENC 已被 NVENC_ENABLE=off 显式禁用")
		h.nvencState = boolPtr(false)
		return false
	}

	logger.Info("NVENC", "开始探测 NVIDIA h264_nvenc 编码器...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	out, err := execCommand(ctx, binpath.Resolve("ffmpeg"), "-hide_banner", "-encoders")
	cancel()
	if err != nil || !strings.Contains(string(out), "h264_nvenc") {
		logger.Info("NVENC", "当前 ffmpeg 未包含 h264_nvenc 编码器（Debian 官方构建默认不带 NVIDIA 编码器），NVENC 不可用，转码将使用 VAAPI/libx264")
		h.nvencState = boolPtr(false)
		return false
	}

	t0 := time.Now()
	err = runFFmpeg(
		"-loglevel", "error",
		"-f", "lavfi", "-i", "color=black:size=64x64:rate=1",
		"-frames:v", "1",
		"-c:v", "h264_nvenc", "-preset", "p4",
		"-f", "null", "-",
	)
	if err != nil {
		logger.Warn("NVENC", fmt.Sprintf("NVENC 自检未通过（耗时 %dms），原因: %s —— NVENC 不可用", time.Since(t0).Milliseconds(), lastLine(err.Error())))
		h.nvencState = boolPtr(false)
		return false
	}
	logger.Info("NVENC", fmt.Sprintf("NVENC 自检通过（耗时 %dms），后续转码可用 h264_nvenc 硬件编码", time.Since(t0).Milliseconds()))
	h.nvencState = boolPtr(true)
	return true
}

func boolPtr(v bool) *bool { return &v }

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// ---------- 轨道构建 ----------

func (h *HLS) buildVideoRendition(ctx context.Context, leftQueue *atomic.Bool, src, dir, songTag string) error {
	common := []string{"-loglevel", "error", "-y", "-i", src, "-map", "0:v:0", "-an"}
	out := hlsOutArgs(filepath.Join(dir, "video_%04d.ts"), filepath.Join(dir, "video.m3u8"))
	codec := probeCodecName(src, "v:0")
	firstKey := probeFirstKeyframeTime(src)
	t0 := time.Now()

	logger.Info("TRANSCODE", fmt.Sprintf("%s 视频轨: 源编码=%s, 首个关键帧=%.3fs", songTag, codecOrUnknown(codec), firstKey))

	// h264 直拷贝条件：编码安全 且 源开头有及时的关键帧（<1s）。
	// 若源开头关键帧过晚（如从视频中间裁剪的素材、开头无 IDR），copy 切片会
	// 从第一个关键帧处开始，播放器表现为"从中间开始播放"，此时必须转码保证从 0 起播。
	if safeVideoCodecs[codec] && firstKey >= 0 && firstKey < 1.0 {
		// 必须显式指定 h264_mp4toannexb：部分 mp4 的 codec_tag 不规范，ffmpeg 不会
		// 自动插入该 bsf，直拷贝出的 mpegts 分片损坏（解码器报 missing picture）。
		args := append(append([]string{}, common...), append([]string{"-c:v", "copy", "-bsf:v", "h264_mp4toannexb"}, out...)...)
		if err := runFFmpegFor(ctx, leftQueue, dir, args...); err == nil {
			logger.Info("TRANSCODE", fmt.Sprintf("%s 视频轨: 直接封装拷贝(copy)完成，耗时 %dms，未使用核显", songTag, time.Since(t0).Milliseconds()))
			return nil
		} else if isAbortErr(err) {
			return err
		} else {
			logger.Warn("TRANSCODE", fmt.Sprintf("%s 视频轨: h264 -c copy 仍失败，改为重新编码: %s", songTag, lastLine(err.Error())))
		}
	} else if safeVideoCodecs[codec] {
		logger.Info("TRANSCODE", fmt.Sprintf("%s 视频轨: 源开头关键帧过晚(%.3fs>1s)，copy 会从中间起播，改为重新编码", songTag, firstKey))
	}

	// 硬编回退链（1.2.0）：VAAPI（Tier1 硬解硬编 / Tier2 软解硬编）→
	// NVENC（NVIDIA，软解硬编）→ libx264 软件编码兜底。
	if h.detectVAAPI() {
		// Tier 1：硬件解码 + 硬件编码
		t1 := time.Now()
		args := []string{
			"-loglevel", "error", "-y",
			"-hwaccel", "vaapi", "-hwaccel_device", h.VAAPIDevice, "-hwaccel_output_format", "vaapi",
			"-i", src, "-map", "0:v:0", "-an",
			"-c:v", "h264_vaapi", "-g", "48",
			"-b:v", "4000k", "-maxrate", "6000k", "-bufsize", "9000k",
		}
		args = append(args, out...)
		err := runFFmpegFor(ctx, leftQueue, dir, args...)
		if err == nil {
			logger.Info("TRANSCODE", fmt.Sprintf("%s 视频轨: 核显调用成功(Tier1 硬解+硬编 h264_vaapi)，耗时 %dms", songTag, time.Since(t1).Milliseconds()))
			return nil
		}
		if isAbortErr(err) {
			return err
		}
		logger.Warn("TRANSCODE", fmt.Sprintf("%s 视频轨: 核显硬解+硬编失败(Tier1)，尝试软解+硬编(Tier2): %s", songTag, lastLine(err.Error())))

		// Tier 2：软件解码 + 硬件编码
		t2 := time.Now()
		args = append(append([]string{}, common...), []string{
			"-vaapi_device", h.VAAPIDevice,
			"-vf", "format=nv12,hwupload",
			"-c:v", "h264_vaapi", "-g", "48",
			"-b:v", "4000k", "-maxrate", "6000k", "-bufsize", "9000k",
		}...)
		args = append(args, out...)
		err = runFFmpegFor(ctx, leftQueue, dir, args...)
		if err == nil {
			logger.Info("TRANSCODE", fmt.Sprintf("%s 视频轨: 核显调用成功(Tier2 软解+硬编 h264_vaapi)，耗时 %dms", songTag, time.Since(t2).Milliseconds()))
			return nil
		}
		if isAbortErr(err) {
			return err
		}
		logger.Warn("TRANSCODE", fmt.Sprintf("%s 视频轨: 核显调用失败(Tier2 软解+硬编)，尝试 NVENC/软件编码: %s", songTag, lastLine(err.Error())))
	} else {
		logger.Info("TRANSCODE", fmt.Sprintf("%s 视频轨: 核显不可用，尝试 NVENC/软件编码", songTag))
	}

	if h.detectNVENC() {
		tN := time.Now()
		args := append(append([]string{}, common...), []string{
			"-c:v", "h264_nvenc", "-preset", "p4", "-g", "48",
			"-b:v", "6000k", "-maxrate", "8000k", "-bufsize", "12000k",
			"-pix_fmt", "yuv420p",
		}...)
		args = append(args, out...)
		err := runFFmpegFor(ctx, leftQueue, dir, args...)
		if err == nil {
			logger.Info("TRANSCODE", fmt.Sprintf("%s 视频轨: NVIDIA NVENC 硬编(h264_nvenc)成功，耗时 %dms", songTag, time.Since(tN).Milliseconds()))
			return nil
		}
		if isAbortErr(err) {
			return err
		}
		logger.Warn("TRANSCODE", fmt.Sprintf("%s 视频轨: NVENC 硬编失败，回退到纯软件编码(Tier3 libx264): %s", songTag, lastLine(err.Error())))
	}

	// Tier 3：纯软件编码兜底（AV1/H265 源转码后码率会明显高于原片，限制输出
	// 码率避免安卓端解码/局域网传输压力过大导致起播卡顿）
	t3 := time.Now()
	x264 := []string{
		"-c:v", "libx264", "-preset", h.Opts.X264Preset, "-crf", h.Opts.X264CRF,
	}
	if h.Opts.X264Threads > 0 {
		x264 = append(x264, "-threads", strconv.Itoa(h.Opts.X264Threads))
	}
	x264 = append(x264,
		"-b:v", "4000k", "-maxrate", "6000k", "-bufsize", "9000k",
		"-g", "48", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
	)
	args := append(append([]string{}, common...), x264...)
	args = append(args, out...)
	if err := runFFmpegFor(ctx, leftQueue, dir, args...); err != nil {
		return err
	}
	logger.Info("TRANSCODE", fmt.Sprintf("%s 视频轨: 软件编码(Tier3 libx264)完成，耗时 %dms，未使用核显", songTag, time.Since(t3).Milliseconds()))
	return nil
}

func (h *HLS) buildAudioRendition(ctx context.Context, leftQueue *atomic.Bool, src, dir string, track int64, songTag string) error {
	common := []string{"-loglevel", "error", "-y", "-i", src, "-map", fmt.Sprintf("0:a:%d", track), "-vn"}
	out := hlsOutArgs(filepath.Join(dir, fmt.Sprintf("audio%d_%%04d.ts", track)), filepath.Join(dir, fmt.Sprintf("audio%d.m3u8", track)))
	codec := probeCodecName(src, fmt.Sprintf("a:%d", track))
	trackName := "原唱"
	if track == 1 {
		trackName = "伴唱"
	} else if track >= 2 {
		trackName = fmt.Sprintf("音轨%d", track)
	}
	t0 := time.Now()

	logger.Info("TRANSCODE", fmt.Sprintf("%s 音轨%d(%s): 源编码=%s", songTag, track, trackName, codecOrUnknown(codec)))

	if safeAudioCodecs[codec] {
		args := append(append([]string{}, common...), append([]string{"-c:a", "copy"}, out...)...)
		if err := runFFmpegFor(ctx, leftQueue, dir, args...); err == nil {
			logger.Info("TRANSCODE", fmt.Sprintf("%s 音轨%d(%s): 直接封装拷贝(copy)完成，耗时 %dms", songTag, track, trackName, time.Since(t0).Milliseconds()))
			return nil
		} else if isAbortErr(err) {
			return err
		} else {
			logger.Warn("TRANSCODE", fmt.Sprintf("%s 音轨%d(%s): aac -c copy 仍失败，改为重新编码: %s", songTag, track, trackName, lastLine(err.Error())))
		}
	}

	t1 := time.Now()
	// aac_coder fast：native aac 编码默认 twoloop 很慢（弱主机上 3 分钟歌曲要 90s），
	// fast 约快一倍，听感差异在 KTV 场景可忽略。
	args := append(append([]string{}, common...), append([]string{"-c:a", "aac", "-b:a", "192k", "-aac_coder", "fast"}, out...)...)
	if err := runFFmpegFor(ctx, leftQueue, dir, args...); err != nil {
		return err
	}
	logger.Info("TRANSCODE", fmt.Sprintf("%s 音轨%d(%s): 软件编码(aac)完成，耗时 %dms", songTag, track, trackName, time.Since(t1).Milliseconds()))
	return nil
}

func codecOrUnknown(codec string) string {
	if codec == "" {
		return "未知"
	}
	return codec
}

// writeMasterPlaylist 立即写出 master.m3u8（只依赖音轨数量，不依赖转码进度）。
func (h *HLS) writeMasterPlaylist(dir string, trackCount int64) {
	names := []string{"原唱"}
	if trackCount >= 2 {
		names = []string{"原唱", "伴唱"}
	}
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n")
	for t := int64(0); t < trackCount; t++ {
		name := ""
		if t < int64(len(names)) {
			name = names[t]
		} else {
			name = fmt.Sprintf("音轨%d", t+1)
		}
		def := "NO"
		if t == 0 {
			def = "YES"
		}
		sb.WriteString(fmt.Sprintf("#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"%s\",DEFAULT=%s,AUTOSELECT=%s,URI=\"audio%d.m3u8\"\n", name, def, def, t))
	}
	sb.WriteString("#EXT-X-STREAM-INF:BANDWIDTH=8000000,AUDIO=\"aud\"\nvideo.m3u8\n")
	_ = os.WriteFile(filepath.Join(dir, "master.m3u8"), []byte(sb.String()), 0o644)
}

// trackCount 从歌曲记录中取音轨数（至少 1）。
func trackCount(song *db.Song) int64 {
	if song.AudioTracks == nil || *song.AudioTracks < 1 {
		return 1
	}
	return *song.AudioTracks
}

// buildHLS 并发构建视频轨与全部音频轨，全部成功后才写 .complete 标记。
// .strm 网盘占位文件在此统一解析为实际 URL/路径作为 ffmpeg 输入。
// kind=TaskManual（手动缓存）不检查队列；队列任务在歌曲离开 playing/waiting 时
// 取消任务上下文，所有轨道 ffmpeg 立即终止且不再降级重试（S4）。
func (h *HLS) buildHLS(taskCtx context.Context, taskCancel context.CancelFunc, song *db.Song, dir string, kind TaskKind) error {
	tc := trackCount(song)
	songTag := fmt.Sprintf(`[歌曲 id=%d "%s"]`, song.ID, titleOrFilename(song))
	src := scanner.ResolveInputPath(song.Filepath)
	if src != song.Filepath {
		logger.Info("TRANSCODE", fmt.Sprintf("%s 为网盘 strm 曲目，使用远程地址转码: %s", songTag, src))
	}
	t0 := time.Now()

	logger.Info("TRANSCODE", fmt.Sprintf("%s 开始转码，共 %d 条音轨%s%s%s", songTag, tc, map[bool]string{true: "（1=原唱, 2=伴唱）", false: ""}[tc >= 2], map[bool]string{true: "，串行模式", false: ""}[h.Opts.TranscodeSerial], map[bool]string{true: "，手动缓存", false: ""}[kind == TaskManual]))

	var leftQueue atomic.Bool
	if song.ID > 0 {
		go func() {
			t := time.NewTicker(queueCheckInterval)
			defer t.Stop()
			for {
				select {
				case <-taskCtx.Done():
					return
				case <-t.C:
					// 运行中被升级为手动缓存（或带 manualKeep 标记）任务：不再因离队取消。
					if h.skipQueueCancel(song.ID) {
						continue
					}
					if !isSongStillQueued(song.ID) {
						logger.Info("TRANSCODE", fmt.Sprintf("[歌曲 id=%d] 已不在播放/等待队列，取消未完成转码并终止 ffmpeg", song.ID))
						leftQueue.Store(true)
						taskCancel()
						return
					}
				}
			}
		}()
	}

	if h.Opts.TranscodeSerial {
		// 串行模式：视频轨 → 各音频轨依次执行，单任务内同一时刻只有 1 个 ffmpeg 进程，
		// 避免 armv7/低内存设备上多进程并发导致内存峰值翻倍触发 OOM。
		if err := h.buildVideoRendition(taskCtx, &leftQueue, src, dir, songTag); err != nil {
			logBuildFailure(songTag, t0, err)
			return err
		}
		for t := int64(0); t < tc; t++ {
			if err := h.buildAudioRendition(taskCtx, &leftQueue, src, dir, t, songTag); err != nil {
				logBuildFailure(songTag, t0, err)
				return err
			}
		}
		_ = os.WriteFile(h.completeMarkerPath(song.ID), []byte(fmt.Sprintf("%d|%d", CacheVersion, time.Now().UnixMilli())), 0o644)
		logger.Info("TRANSCODE", fmt.Sprintf("%s 全部轨道转码完成，总耗时 %dms", songTag, time.Since(t0).Milliseconds()))
		return nil
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 1+int(tc))

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := h.buildVideoRendition(taskCtx, &leftQueue, src, dir, songTag); err != nil {
			errCh <- err
		}
	}()

	for t := int64(0); t < tc; t++ {
		track := t
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.buildAudioRendition(taskCtx, &leftQueue, src, dir, track, songTag); err != nil {
				errCh <- err
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			logBuildFailure(songTag, t0, err)
			return err
		}
	}

	_ = os.WriteFile(h.completeMarkerPath(song.ID), []byte(fmt.Sprintf("%d|%d", CacheVersion, time.Now().UnixMilli())), 0o644)
	logger.Info("TRANSCODE", fmt.Sprintf("%s 全部轨道转码完成，总耗时 %dms", songTag, time.Since(t0).Milliseconds()))
	return nil
}

// logBuildFailure 按失败类型输出日志：离队取消记为提示，其它记为错误。
func logBuildFailure(songTag string, t0 time.Time, err error) {
	if errors.Is(err, errTranscodeCanceled) {
		logger.Info("TRANSCODE", fmt.Sprintf("%s 转码已取消（离队），总耗时 %dms", songTag, time.Since(t0).Milliseconds()))
		return
	}
	logger.Error("TRANSCODE", fmt.Sprintf("%s 转码失败，总耗时 %dms，原因: %s", songTag, time.Since(t0).Milliseconds(), lastLine(err.Error())))
}

func titleOrFilename(song *db.Song) string {
	if song.Title != "" {
		return song.Title
	}
	return song.Filename
}

// ---------- 渐进式生成 ----------

// isFresh 判断是否已有可复用的完整转码缓存：
// .complete 标记存在、版本号与当前 CacheVersion 一致、且不早于源文件。
// 版本不一致（旧逻辑产物）或早于源文件（源被替换）都视为不可复用。
func (h *HLS) isFresh(id int64, srcPath string) bool {
	marker := h.completeMarkerPath(id)
	srcStat, err1 := os.Stat(srcPath)
	outStat, err2 := os.Stat(marker)
	if err1 != nil || err2 != nil {
		return false
	}
	if !outStat.ModTime().After(srcStat.ModTime()) {
		return false
	}
	// 版本校验：标记内容格式 "版本|时间戳"。旧版（纯时间戳）或版本不符 → 失效重建。
	b, err := os.ReadFile(marker)
	if err != nil {
		return false
	}
	ver, _, ok := strings.Cut(strings.TrimSpace(string(b)), "|")
	if !ok || ver != strconv.Itoa(CacheVersion) {
		return false
	}
	return true
}

func (h *HLS) buildingKind(id int64) (TaskKind, bool) {
	h.buildingMu.Lock()
	defer h.buildingMu.Unlock()
	t, ok := h.tasks[id]
	if !ok {
		return 0, false
	}
	return t.kind, true
}

func (h *HLS) skipQueueCancel(id int64) bool {
	h.buildingMu.Lock()
	defer h.buildingMu.Unlock()
	t, ok := h.tasks[id]
	return ok && (t.kind == TaskManual || t.manualKeep)
}

// unmarkBuilding 外部主动终止并移除任务标记（Remove 等）：阻止自动重排并取消正在跑的 ffmpeg。
// 任务自身协程退出时使用 finishTaskIfCurrent（只摘除自己这一代任务，避免误删复用期间新建的同名任务）。
func (h *HLS) unmarkBuilding(id int64) {
	h.buildingMu.Lock()
	defer h.buildingMu.Unlock()
	if t, ok := h.tasks[id]; ok {
		t.stopped.Store(true)
		if t.cancel != nil {
			t.cancel()
		}
		if t.wakeCh != nil {
			select {
			case t.wakeCh <- struct{}{}:
			default:
			}
		}
		delete(h.tasks, id)
	}
}

func (h *HLS) finishTaskIfCurrent(id int64, t *buildTask) {
	h.buildingMu.Lock()
	defer h.buildingMu.Unlock()
	if h.tasks[id] == t {
		delete(h.tasks, id)
	}
}

func (h *HLS) getBuildError(id int64) (error, bool) {
	h.errMu.Lock()
	defer h.errMu.Unlock()
	e, ok := h.buildErrors[id]
	return e, ok
}

func (h *HLS) setBuildError(id int64, err error) {
	h.errMu.Lock()
	h.buildErrors[id] = err
	h.errMu.Unlock()
}

func (h *HLS) clearBuildError(id int64) {
	h.errMu.Lock()
	delete(h.buildErrors, id)
	h.errMu.Unlock()
}

// IsCached 判断歌曲是否已有可复用的完整转码缓存（.complete 且版本/时间有效）。
func (h *HLS) IsCached(song *db.Song) bool {
	return h.isFresh(song.ID, song.Filepath)
}

// Ensure 当前播放任务：最高优先级（TaskPlay）。歌曲离开 playing/waiting 队列时会被取消；
// 槽位不足时会抢占正在运行的预热/手动缓存任务，保证切歌不必等预热跑完（S7）。
func (h *HLS) Ensure(song *db.Song) (string, error) {
	return h.ensure(song, TaskPlay)
}

// EnsurePreload 下一首预热任务：中优先级（TaskPreload），队列任务随离队取消（S7）。
func (h *HLS) EnsurePreload(song *db.Song) (string, error) {
	return h.ensure(song, TaskPreload)
}

// EnsureManual 手动缓存任务：最低优先级（TaskManual），在后台跑完并写入 .complete，不因歌曲不在队列被取消（S4）。
// 若已有预热任务在跑，收到手动缓存请求只升级「离队不取消」属性、不降低其已获得/已排队的优先级（S4/S7 兼容）。
func (h *HLS) EnsureManual(song *db.Song) (string, error) {
	return h.ensure(song, TaskManual)
}

func (h *HLS) ensure(song *db.Song, kind TaskKind) (string, error) {
	id := song.ID
	songTag := fmt.Sprintf(`[歌曲 id=%d "%s"]`, id, titleOrFilename(song))

	if h.isFresh(id, song.Filepath) {
		// S6 缓存命中续期：刷新 .complete 的 mtime，让 MaxAgeDays 清理按
		// 「最近一次播放时间」而非「首次转码时间」计算，常播的歌永不清理。
		marker := h.completeMarkerPath(id)
		now := time.Now()
		_ = os.Chtimes(marker, now, now)
		logger.Info("TRANSCODE", fmt.Sprintf("%s 命中已转码缓存，直接复用，不重新转码", songTag))
		return h.MasterPath(id), nil
	}

	// 检查与登记在同一把锁内完成，避免并发请求重复创建任务。
	h.buildingMu.Lock()
	if t, ok := h.tasks[id]; ok {
		// 已有任务直接复用并提升优先级（只升不降）：
		//   - 预热/手动缓存变成当前播放 -> 升为 TaskPlay 并提升信号量排队位置，必要时抢占运行中的低优先级槽位；
		//   - 队列任务收到手动缓存请求 -> 保留较高优先级，但标记离队不取消（TaskManual 语义由队列 watcher 判断）；
		// 注：优先级数值只升不降时，手动缓存的「不随离队取消」通过 manualKeep 标志独立记录，避免降级信号量优先级。
		if kind < t.kind {
			t.kind = kind
		}
		if kind == TaskManual {
			t.manualKeep = true
		}
		w := t.waiter
		sem := h.sem
		prioNow := int(t.kind)
		needPreempt := t.kind == TaskPlay
		// 若任务正处于抢占后的休眠重排期，票据早已用完（promote 是空操作），
		// 必须唤醒它立即重新入队。检查与发送都在锁内完成，保证不会残留旧信号。
		if t.inBackoff {
			select {
			case t.wakeCh <- struct{}{}:
			default:
			}
		}
		h.buildingMu.Unlock()

		if sem != nil {
			sem.promote(w, prioNow)
		}
		if needPreempt {
			h.preemptForPlay(id)
		}
		logger.Info("TRANSCODE", fmt.Sprintf("%s 已有转码任务在后台进行中，本次请求复用并提升优先级（当前类型 %d）", songTag, prioNow))
		return h.MasterPath(id), nil
	}
	t := &buildTask{kind: kind, wakeCh: make(chan struct{}, 1)}
	h.tasks[id] = t
	h.buildingMu.Unlock()

	// 清空旧目录（上一次失败/源文件替换留下的半成品），立即写出 master。
	dir := h.OutDir(id)
	if err := os.RemoveAll(dir); err != nil {
		h.finishTaskIfCurrent(id, t)
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.finishTaskIfCurrent(id, t)
		return "", err
	}
	h.writeMasterPlaylist(dir, trackCount(song))
	h.clearBuildError(id)

	// 同步入队信号量（非阻塞），保证后续 promote 一定能拿到票据。
	h.buildingMu.Lock()
	if h.sem != nil {
		t.waiter = h.sem.enqueue(int(kind))
	}
	h.buildingMu.Unlock()
	if kind == TaskPlay {
		h.preemptForPlay(id)
	}

	go func() {
		defer h.finishTaskIfCurrent(id, t)
		for attempt := 0; ; attempt++ {
			h.buildingMu.Lock()
			w := t.waiter
			h.buildingMu.Unlock()
			if h.sem != nil && w != nil {
				h.sem.wait(w)
			}

			h.buildingMu.Lock()
			if t.stopped.Load() || h.tasks[id] != t {
				h.buildingMu.Unlock()
				if h.sem != nil {
					h.sem.release()
				}
				return
			}
			t.holdingSlot = true
			curKind := t.kind
			taskCtx, taskCancel := context.WithCancel(context.Background())
			t.cancel = taskCancel
			h.buildingMu.Unlock()

			logger.Info("TRANSCODE", fmt.Sprintf("%s 获得转码槽位（类型 %d）", songTag, curKind))
			err := h.buildHLS(taskCtx, taskCancel, song, dir, curKind)
			taskCancel()

			h.buildingMu.Lock()
			t.holdingSlot = false
			t.cancel = nil
			h.buildingMu.Unlock()
			if h.sem != nil {
				h.sem.release()
			}

			if err == nil {
				return
			}
			if t.stopped.Load() {
				return
			}
			if t.preempted.Load() {
				t.preempted.Store(false)
				if attempt >= 4 {
					logger.Warn("TRANSCODE", fmt.Sprintf("%s 多次被更高优先级任务抢占，本次任务结束（后续请求会重新触发）", songTag))
					return
				}
				h.buildingMu.Lock()
				kindNow := t.kind
				manualKeepNow := t.manualKeep
				h.buildingMu.Unlock()
				if kindNow != TaskManual && !manualKeepNow && !isSongStillQueued(id) {
					logger.Info("TRANSCODE", fmt.Sprintf("%s 让出槽位后歌曲已不在队列，取消预热重排", songTag))
					return
				}
				// 让槽先给当前播放使用；稍后重新排队恢复未完成的预热/缓存，避免预热只触发一次而永久丢失。
				// 等待用可唤醒定时器而非 time.Sleep：若等待期间该歌被点播（ensure 复用并发 wakeCh），立即唤醒重排。
				delay := 3 * time.Second
				if kindNow == TaskManual && curKind == TaskManual {
					delay = 15 * time.Second
				}
				logger.Info("TRANSCODE", fmt.Sprintf("%s 已被当前播放抢占让位，%s 后重新排队（不记为失败，期间收到请求立即重排）", songTag, delay))
				h.buildingMu.Lock()
				t.inBackoff = true
				select {
				case <-t.wakeCh:
				default:
				}
				h.buildingMu.Unlock()
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-t.wakeCh:
					timer.Stop()
				}
				h.buildingMu.Lock()
				t.inBackoff = false
				if t.stopped.Load() || h.tasks[id] != t {
					h.buildingMu.Unlock()
					return
				}
				kindAfter := t.kind
				if h.sem != nil {
					t.waiter = h.sem.enqueue(int(t.kind))
				} else {
					t.waiter = nil
				}
				h.buildingMu.Unlock()
				// 唤醒后重新入队须再走一次抢占检查：休眠期间可能有低优先级任务占用了刚空出的槽位。
				if kindAfter == TaskPlay {
					h.preemptForPlay(id)
				}
				continue
			}
			h.setBuildError(id, err)
			return
		}
	}()

	return h.MasterPath(id), nil
}

// preemptForPlay 为当前播放腾出转码槽位：当信号量中等待的当前播放任务数多于空闲槽位时，
// 取消正在占用槽位的低优先级任务（先手动缓存、再下一首预热），使其释放槽位。
func (h *HLS) preemptForPlay(exceptID int64) {
	if h.sem == nil {
		return
	}
	h.buildingMu.Lock()
	defer h.buildingMu.Unlock()
	deficit := h.sem.playDeficit(int(TaskPlay))
	if deficit <= 0 {
		return
	}
	type victim struct {
		id int64
		t  *buildTask
	}
	var victims []victim
	for id, t := range h.tasks {
		if id == exceptID || !t.holdingSlot || t.kind == TaskPlay || t.cancel == nil {
			continue
		}
		victims = append(victims, victim{id: id, t: t})
	}
	sort.Slice(victims, func(i, j int) bool {
		if victims[i].t.kind != victims[j].t.kind {
			return victims[i].t.kind > victims[j].t.kind // 数值大 = 优先级低，先让位
		}
		return victims[i].id < victims[j].id
	})
	for i := 0; i < deficit && i < len(victims); i++ {
		v := victims[i]
		v.t.preempted.Store(true)
		v.t.cancel()
		logger.Info("TRANSCODE", fmt.Sprintf("[歌曲 id=%d] 当前播放等待槽位：抢占终止低优先级转码（类型 %d）为其让位", v.id, v.t.kind))
	}
}

// WaitForFile 轮询等待某个分片/子播放列表出现；转码失败或超时则返回错误。
func (h *HLS) WaitForFile(filepath string, songID int64) error {
	const (
		timeoutMs  = 60000
		intervalMs = 200
	)
	deadline := time.Now().Add(timeoutMs * time.Millisecond)
	for {
		if _, err := os.Stat(filepath); err == nil {
			return nil
		}
		if e, ok := h.getBuildError(songID); ok {
			return &BuildFailedError{Cause: e}
		}
		if time.Now().After(deadline) {
			return &WaitTimeoutError{}
		}
		time.Sleep(intervalMs * time.Millisecond)
	}
}

// Remove 删除歌曲的 HLS 缓存产物并清理任务状态。
func (h *HLS) Remove(id int64) {
	_ = os.RemoveAll(h.OutDir(id))
	h.unmarkBuilding(id)
	h.clearBuildError(id)
	logger.Info("TRANSCODE", fmt.Sprintf("[歌曲 id=%d] 已清理 HLS 转码产物", id))
}

// ---------- 缓存每日清理 ----------

// CleanupResult 为一次清理的统计。
type CleanupResult struct {
	Scanned int `json:"scanned"`
	Removed int `json:"removed"`
}

// CleanupExpired 清理孤儿缓存与过期缓存：
//   - 孤儿目录：目录名（歌曲 id）在数据库已无对应记录；
//   - 过期缓存：距 .complete 标记超过 MaxAgeDays；无 .complete 的半成品目录
//     以目录 mtime 兜底判断；
//   - 正在后台转码的目录一律跳过。
func (h *HLS) CleanupExpired(getValidSongIds func() []int64) CleanupResult {
	if _, err := os.Stat(h.Dir); err != nil {
		return CleanupResult{}
	}

	entries, err := os.ReadDir(h.Dir)
	if err != nil {
		logger.Error("HLS_CLEAN", "读取 HLS 缓存目录失败，本次清理已跳过: "+err.Error())
		return CleanupResult{}
	}

	var validIds map[int64]bool
	if getValidSongIds != nil {
		validIds = make(map[int64]bool)
		for _, id := range getValidSongIds() {
			validIds[id] = true
		}
	}

	// S6：正在播放/等待播放的歌曲缓存不清理（即使已超过 MaxAgeDays），
	// 避免清理刚把正在唱的歌缓存删掉导致播放中断。
	activeIds := make(map[int64]bool)
	if rows, err := db.DB.Query("SELECT DISTINCT song_id FROM queue WHERE status IN ('playing','waiting')"); err == nil {
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				activeIds[id] = true
			}
		}
		rows.Close()
	}

	maxAge := time.Duration(h.MaxAgeDays) * 24 * time.Hour
	now := time.Now()
	scanned, removed := 0, 0

	for _, entry := range entries {
		if !entry.IsDir() || !digitDirRe.MatchString(entry.Name()) {
			continue // 只处理「数字目录名=歌曲id」的规范产物
		}
		id, _ := strconv.ParseInt(entry.Name(), 10, 64)
		if _, building := h.buildingKind(id); building {
			continue
		}
		if activeIds[id] {
			continue // S6：播放/等待中的歌曲缓存不清理
		}
		scanned++

		var reason string
		if validIds != nil && !validIds[id] {
			reason = "对应歌曲已不在曲库中(孤儿缓存)"
		} else {
			marker := h.completeMarkerPath(id)
			st, err := os.Stat(marker)
			if err == nil {
				if now.Sub(st.ModTime()) > maxAge {
					reason = fmt.Sprintf("距上次转码完成已超过 %d 天", h.MaxAgeDays)
				}
			} else {
				// .complete 不存在：可能是半成品残留（上次转码中途异常退出），
				// 用目录自身 mtime 兜底判断是否陈旧。
				if dirStat, err2 := os.Stat(h.OutDir(id)); err2 == nil && now.Sub(dirStat.ModTime()) > maxAge {
					reason = "半成品缓存目录长期未完成转码，判定为陈旧残留"
				}
			}
		}

		if reason != "" {
			if err := os.RemoveAll(h.OutDir(id)); err != nil {
				logger.Error("HLS_CLEAN", fmt.Sprintf("[歌曲 id=%d] 缓存清理失败: %s", id, err.Error()))
				continue
			}
			h.unmarkBuilding(id)
			h.clearBuildError(id)
			removed++
			logger.Info("HLS_CLEAN", fmt.Sprintf("[歌曲 id=%d] 缓存已清理，原因: %s", id, reason))
		}
	}

	logger.Info("HLS_CLEAN", fmt.Sprintf("本次清理完成：共检查 %d 个缓存目录，清理 %d 个", scanned, removed))
	return CleanupResult{Scanned: scanned, Removed: removed}
}

// ScheduleCleanup 注册每日清理：启动 5 分钟后先跑一次（避开初始扫描高峰），
// 之后每 24 小时跑一次。
func (h *HLS) ScheduleCleanup(getValidSongIds func() []int64) {
	time.AfterFunc(5*time.Minute, func() { h.CleanupExpired(getValidSongIds) })
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			h.CleanupExpired(getValidSongIds)
		}
	}()
	logger.Info("HLS_CLEAN", fmt.Sprintf("HLS 缓存每日清理任务已注册，过期阈值 %d 天", h.MaxAgeDays))
}

// EnsureDir 确保 HLS 根目录存在。
func (h *HLS) EnsureDir() {
	if err := os.MkdirAll(h.Dir, 0o755); err != nil {
		logger.Error("HLS", "创建 HLS 缓存目录失败: "+err.Error())
	}
}

// ListOutDirs 返回全部数字目录（供测试/管理使用）。
func (h *HLS) ListOutDirs() []string {
	var out []string
	entries, err := os.ReadDir(h.Dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() && digitDirRe.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}
