// Package scanner 负责 MV 曲库扫描：
// 多曲库来源发现（/mv 本地 + /mv-net 网盘，每个子目录一个来源）、
// 后台启用/禁用、递归收集视频文件、ffprobe 探测音轨数、
// 按「歌手 - 歌名」（歌手1&歌手2 多歌手）解析文件名、渐进式入库、
// 补全旧曲目音轨数、清理源文件已缺失的记录（仅限启用来源管辖范围）。
package scanner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ktvhome/internal/binpath"
	"ktvhome/internal/db"
	"ktvhome/internal/logger"
)

// VideoExt 支持的视频格式白名单。
// .strm 为网盘流媒体占位文件（文本内容为一行远程 URL），同样视为曲库文件。
var VideoExt = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".flv": true,
	".mov": true, ".webm": true, ".mpg": true, ".strm": true,
}

// ResolveInputPath 把曲库文件路径解析为 ffmpeg/ffprobe 可用的输入：
//   - .strm 文件：读取其文本内容（通常是一行 http/https 直链或本地路径），
//     返回去掉首尾空白后的 URL/路径；读取失败或内容为空时返回原路径（由后续
//     探测/转码报错自然暴露）。
//   - 其它视频文件：原样返回。
//
// strm 文件本身很小，每次读取开销可忽略，不需要缓存。
func ResolveInputPath(p string) string {
	if !strings.EqualFold(filepath.Ext(p), ".strm") {
		return p
	}
	b, err := os.ReadFile(p)
	if err != nil {
		logger.Warn("SCAN", "读取 strm 文件失败("+p+"): "+err.Error())
		return p
	}
	content := strings.TrimSpace(string(b))
	if content == "" {
		logger.Warn("SCAN", "strm 文件内容为空("+p+")")
		return p
	}
	// 兼容多行文本：取第一行非空内容为实际地址。
	if i := strings.IndexByte(content, '\n'); i >= 0 {
		content = strings.TrimSpace(content[:i])
	}
	logger.Info("SCAN", "strm 解析成功("+p+") -> "+content)
	return content
}

// ScanResult 是 /api/scan 的响应体。Error 仅在异常时非空
// （例如所有启用曲库来源都不可访问时置为 "MV_DIR_UNAVAILABLE"）。
type ScanResult struct {
	Total   int    `json:"total"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
	Error   string `json:"error,omitempty"`
}

// Source 描述一个曲库来源（1.2.0 多曲库功能）。
//   - /mv 根目录直接放文件 → 默认来源（Name=""，无前缀），默认启用
//   - /mv/<子目录> 与 /mv-net/<子目录> → 子目录来源（Name=目录名），默认禁用
//   - /mv-net 根目录直接放文件 → 网盘默认来源（Name="net"），默认禁用
//
// filename 入库规则：Name 为空时用相对来源根的路径；否则用 "<Name>/<相对路径>"，
// 保证多个来源之间不会重名冲突。
type Source struct {
	Name    string `json:"name"`
	Label   string `json:"label"`   // 展示名（目录路径）
	Root    string `json:"root"`    // 来源根绝对路径
	Kind    string `json:"kind"`    // local | net
	Enabled bool   `json:"enabled"` // 是否参与扫描
}

// RemoveHLS 用于在清理缺失曲目时同步删除其 HLS 缓存，由 main 注入，
// 避免 scanner 与 hls 包形成循环依赖。
type RemoveHLS func(id int64)

// Scanner 持有扫描所需的环境配置。
type Scanner struct {
	MVDirs    []string // 本地曲库根目录列表（1.0.4 多目录，MV_DIR 冒号分隔）
	MVNetDir  string   // 网盘曲库根，默认 /mv-net
	RemoveHLS RemoveHLS
}

// settingKey 返回来源启用状态的 settings 键。
func sourceSettingKey(name string) string {
	return "library_source:" + name
}

// sourceEnabled 读取来源启用状态；默认来源（Name=""）默认启用，其余默认禁用。
func sourceEnabled(name string) bool {
	if name == "" {
		return true
	}
	v, ok, err := db.GetSetting(sourceSettingKey(name))
	if err != nil {
		logger.Error("SCAN", "读取曲库来源状态失败("+name+"): "+err.Error())
		return false
	}
	return ok && v == "1"
}

// EnableSource 设置曲库来源启用状态（后台「曲库来源」管理）。
func EnableSource(name string, enabled bool) error {
	v := "0"
	if enabled {
		v = "1"
	}
	return db.SetSetting(sourceSettingKey(name), v)
}

// DiscoverSources 扫描曲库根目录，列出全部可用来源及其启用状态。
func (s *Scanner) DiscoverSources() []Source {
	var out []Source
	seen := map[string]bool{} // 已占用的来源名，避免 /mv 与 /mv-net 子目录重名冲突

	// 多本地根（1.0.4）：每个根目录文件 → 默认来源；一级子目录 → 子目录来源。
	// 跨根同名子目录去重（后出现的跳过，避免 filename 前缀冲突）。
	for _, d := range s.MVDirs {
		if add, ok := s.rootSources(d, "local", "", true, seen); ok {
			out = append(out, add...)
		}
	}

	// 网盘根 /mv-net：根目录文件 → Name="net" 默认来源；一级子目录 → 子目录来源。
	// 网盘根已包含在本地多目录列表中时不重复枚举。
	netDupe := false
	for _, d := range s.MVDirs {
		if d == s.MVNetDir {
			netDupe = true
			break
		}
	}
	if s.MVNetDir != "" && !netDupe {
		if add, ok := s.rootSources(s.MVNetDir, "net", "net", false, seen); ok {
			out = append(out, add...)
		}
	}
	return out
}

// rootSources 枚举一个根目录下的来源。netPrefix 用于网盘默认来源命名
// （避免与本地默认来源 Name="" 冲突），seen 用于子目录重名去重。
func (s *Scanner) rootSources(root, kind, netPrefix string, defaultEnabled bool, seen map[string]bool) ([]Source, bool) {
	entries, err := os.ReadDir(root)
	if err != nil {
		// 根目录本身不可访问：不报错（可能未挂载），交给扫描阶段统一判断。
		return nil, false
	}

	var out []Source
	// 根目录直接有视频文件 → 默认来源（本地 Name="", 网盘 Name=netPrefix）。
	hasRootFile := false
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if VideoExt[strings.ToLower(filepath.Ext(e.Name()))] {
			hasRootFile = true
			break
		}
	}
	if hasRootFile {
		name := netPrefix
		label := root
		out = append(out, Source{Name: name, Label: label, Root: root, Kind: kind, Enabled: sourceEnabled(name)})
		if name != "" {
			seen[name] = true
		}
	}

	// 一级子目录 → 子目录来源。
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		// 网盘子目录与本地子目录重名时，加 "_net" 后缀避免 filename 前缀冲突。
		if kind == "net" {
			if name == netPrefix || seen[name] {
				name = name + "_net"
			}
		}
		sub := filepath.Join(root, e.Name())
		out = append(out, Source{Name: name, Label: e.Name(), Root: sub, Kind: kind, Enabled: sourceEnabled(name)})
		seen[name] = true
	}
	return out, true
}

// ProbeAudioTracks 用 ffprobe 读取音频流数量，失败按单音轨处理。
// .strm 输入会先解析为实际 URL/路径再交给 ffprobe。
func ProbeAudioTracks(p string) int64 {
	src := ResolveInputPath(p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	out, err := execCommand(ctx, binpath.Resolve("ffprobe"),
		"-v", "error",
		"-select_streams", "a",
		"-show_entries", "stream=index",
		"-of", "csv=p=0",
		src,
	)
	if err != nil {
		// ffprobe 不可用（如 gyan.dev essentials 版 ffmpeg 不含 ffprobe）时，
		// 回退用 ffmpeg -i 解析 stderr 中的音频流数量，避免多音轨被误判为单音轨。
		logger.Warn("SCAN", "ffprobe 不可用("+src+"): "+err.Error()+"，尝试 ffmpeg 回退探测")
		return probeWithFFmpeg(src)
	}
	count := 0
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	if count > 0 {
		return int64(count)
	}
	return 1
}

// audioStreamRe 匹配 ffmpeg -i 输出中的音频流行（Stream #0:1: Audio: ...）。
var audioStreamRe = regexp.MustCompile(`Stream\s+#\d+:\d+(?:\([^)]*\))?(?:\[[^\]]*\])?:\s*Audio`)

// probeWithFFmpeg 无 ffprobe 时用 ffmpeg -i 探测音轨数：
// ffmpeg 会把媒体流信息打到 stderr，统计 Audio 流行数即可。
func probeWithFFmpeg(filepath string) int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binpath.Resolve("ffmpeg"), "-hide_banner", "-i", filepath)
	var buf bytes.Buffer
	cmd.Stderr = &buf
	_ = cmd.Run() // 未指定输出必然非零退出，忽略错误，只需 stderr 的流信息

	if n := len(audioStreamRe.FindAllString(buf.String(), -1)); n > 0 {
		return int64(n)
	}
	logger.Warn("SCAN", "ffmpeg 回退探测也未识别到音频流("+filepath+")，按单音轨处理")
	return 1
}

// execCommand 封装 exec.CommandContext 输出捕获（便于测试替换）。
var execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.Output()
}

// listFilesRecursive 递归收集曲库视频文件（用于子目录来源）：
// os.Stat 会跟随符号链接，断链/目标已删除的文件在此被排除；
// 返回的 ok 表示整棵目录树是否全部读取成功（false 时本轮不可据此清理缺失记录）。
func listFilesRecursive(dir string) (results []string, ok bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Error("SCAN", "曲库目录读取失败，已跳过("+dir+"): "+err.Error())
		return results, false
	}
	ok = true
	for _, entry := range entries {
		full := filepath.Join(dir, entry.Name())
		// 跟随符号链接校验目标真实存在性，死链/不可访问跳过。
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		if info.IsDir() {
			sub, subOK := listFilesRecursive(full)
			results = append(results, sub...)
			if !subOK {
				ok = false
			}
		} else if VideoExt[strings.ToLower(filepath.Ext(entry.Name()))] {
			results = append(results, full)
		}
	}
	return results, ok
}

// rootLevelFiles 只收集目录根级（不递归子目录）的视频文件。
// 用于默认根来源（/mv、/mv-net 根直接放文件的用法）：子目录由各自来源
// 负责扫描，默认根不再递归，避免与子目录来源重复入库。
// 返回的 ok 表示根目录是否读取成功。
func rootLevelFiles(dir string) (results []string, ok bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Error("SCAN", "曲库目录读取失败，已跳过("+dir+"): "+err.Error())
		return results, false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		if !info.IsDir() && VideoExt[strings.ToLower(filepath.Ext(entry.Name()))] {
			results = append(results, full)
		}
	}
	return results, true
}

// DefaultLanguages 语种预设（1.2.0：文件名尾部 "-语种-风格" 解析 + 后台可自定义）。
var DefaultLanguages = []string{"国语", "粤语", "英语", "日语", "韩语", "其他"}

// DefaultGenres 风格预设。文件名里的变体（如"流行歌曲"）会归一化到基础风格。
var DefaultGenres = []string{"流行", "摇滚", "怀旧", "儿歌", "民谣", "舞曲", "合唱", "DJ", "其他"}

// genreAliases 风格变体归一化：文件名里常见的"XX歌曲/XX风"等后缀归一为预设风格。
var genreAliases = map[string]string{
	"流行歌曲": "流行", "流行风": "流行",
	"摇滚歌曲": "摇滚", "摇滚风": "摇滚",
	"怀旧歌曲": "怀旧", "怀旧风": "怀旧",
	"儿歌":   "儿歌",
	"民谣歌曲": "民谣",
	"舞曲":   "舞曲",
	"合唱":   "合唱",
	"DJ":   "DJ",
	"其他":   "其他",
}

// NormalizeGenre 将风格变体（流行歌曲/摇滚风等）归一为预设基础风格；
// 无法识别时原样返回。
func NormalizeGenre(g string) string {
	g = strings.TrimSpace(g)
	if norm, ok := genreAliases[g]; ok {
		return norm
	}
	return g
}

// SplitArtists 把"歌手1&歌手2"等多歌手字符串按 & 拆分为独立歌手列表。
// 空格不参与拆分（英文歌手名含空格，如 "Connie Talbot"）。
func SplitArtists(artist string) []string {
	var out []string
	for _, a := range strings.Split(artist, "&") {
		a = strings.TrimSpace(a)
		if a != "" {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		out = append(out, "未知歌手")
	}
	return out
}

// ParseFilename 解析文件名（不含路径）为歌手、歌名、语种、风格。
// 兼容格式：
//
//	歌手 - 歌名.mp4                 郭静 - 心墙
//	歌手-歌名.mkv                  胡歌-逍遥叹
//	歌手-歌名-语种-风格.mp4          郭静-心墙-国语-流行歌曲.mkv
//	歌手-歌名 - 国语 - 怀旧.mkv      卓依婷-花好月圆 - 国语 - 怀旧
//	歌手-歌名-语种.mkv             胡歌-逍遥叹-国语
//	歌手1&歌手2 - 歌名.mkv          高进&小沈阳 - 我的好兄弟
//
// 规则：先把文件名按空格分隔符 " - " 切成"块"，再把每块按无空格 "-"
// 切成"单元"，得到单元序列——第一个单元是歌手；尾部若命中"语种-风格"、
// 仅语种或仅风格则提取；其余单元拼接为歌名。精确匹配避免误拆歌名。
func ParseFilename(filename string) (artist, title, language, genre string) {
	base := filepath.Base(filename)
	base = strings.TrimSuffix(base, filepath.Ext(base))

	var units []string
	for _, block := range strings.Split(base, " - ") {
		for _, u := range strings.Split(block, "-") {
			u = strings.TrimSpace(u)
			if u != "" {
				units = append(units, u)
			}
		}
	}
	if len(units) == 0 {
		return "未知歌手", "未知歌名", "", ""
	}
	artist = units[0]
	rest := units[1:]
	if len(rest) == 0 {
		return artist, "未知歌名", "", ""
	}

	// 尾部语种/风格提取（精确匹配）：
	//  1) 末尾两段命中 语种-风格
	//  2) 末尾一段单独命中 语种
	//  3) 末尾一段单独命中 风格
	extracted := 0
	if len(rest) >= 2 {
		if l, ok := matchLanguage(rest[len(rest)-2]); ok {
			if g, ok2 := matchGenre(rest[len(rest)-1]); ok2 {
				language, genre = l, g
				extracted = 2
			}
		}
	}
	if extracted == 0 {
		if l, ok := matchLanguage(rest[len(rest)-1]); ok {
			language = l
			extracted = 1
		} else if g, ok := matchGenre(rest[len(rest)-1]); ok {
			genre = g
			extracted = 1
		}
	}
	if extracted > 0 {
		rest = rest[:len(rest)-extracted]
	}

	title = strings.Join(rest, "-")
	if title == "" {
		title = "未知歌名"
	}
	return artist, title, language, genre
}

// FilenameDir 返回曲库 filename 中的目录前缀（含结尾 '/'），无目录时返回空串。
// filename 统一使用正斜杠分隔（见 ScanLibrary），这里兼容历史反斜杠数据。
func FilenameDir(filename string) string {
	s := strings.ReplaceAll(filename, "\\", "/")
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[:i+1]
	}
	return ""
}

// ContainsPathSeparator 判断文本是否含有路径分隔符（/ 或 \）。
// 歌名/歌手/语种/风格会被拼进磁盘文件名，含分隔符会逃出曲库目录，必须拒绝。
func ContainsPathSeparator(s string) bool {
	return strings.ContainsAny(s, `/\`)
}

// BuildFilename 根据原文件名与新的语种/风格，构造规范化新文件名：
//
//	歌手 - 歌名 - 语种 - 风格.ext（未设置的段保留原文件名解析值，仍为空则省略）
//
// 保留原 filename 的目录前缀（如 library1/子目录/），只重写最后一段文件名；
// 否则写回库里的 filename 会丢掉来源前缀，下次扫描被当成新歌（S1）。
// 供管理后台"批量设置语种/风格 + 同步修改文件名"使用；文件名前缀（歌手/歌名）
// 原样保留，仅重写尾部元数据段，保证与 ParseFilename 解析规则互逆。
func BuildFilename(oldFilename string, setLang bool, lang string, setGenre bool, genre string) string {
	dir := FilenameDir(oldFilename)
	base := filepath.Base(strings.ReplaceAll(oldFilename, "\\", "/"))
	ext := filepath.Ext(base)
	artist, title, oldLang, oldGenre := ParseFilename(base)
	finalLang, finalGenre := oldLang, oldGenre
	if setLang {
		finalLang = lang
	}
	if setGenre {
		finalGenre = genre
	}
	parts := []string{artist, title}
	if finalLang != "" {
		parts = append(parts, finalLang)
	}
	if finalGenre != "" {
		parts = append(parts, finalGenre)
	}
	return dir + strings.Join(parts, " - ") + ext
}

// BuildFilenameAll 根据歌手/歌名/语种/风格完整重建文件名（单曲编辑同步改名用）。
// 与 BuildFilename 不同：前缀也用新值（编辑场景歌名/歌手可能已修改）。
func BuildFilenameAll(artist, title, lang, genre, ext string) string {
	artist = strings.TrimSpace(artist)
	title = strings.TrimSpace(title)
	if artist == "" {
		artist = "未知歌手"
	}
	if title == "" {
		title = "未知歌名"
	}
	parts := []string{artist, title}
	if lang != "" {
		parts = append(parts, lang)
	}
	if genre != "" {
		parts = append(parts, genre)
	}
	return strings.Join(parts, " - ") + ext
}

func matchLanguage(s string) (string, bool) {
	for _, l := range DefaultLanguages {
		if s == l {
			return l, true
		}
	}
	switch s {
	case "中文", "普通话":
		return "国语", true
	}
	return s, false
}

func matchGenre(s string) (string, bool) {
	if norm, ok := genreAliases[s]; ok {
		return norm, true
	}
	for _, g := range DefaultGenres {
		if s == g {
			return g, true
		}
	}
	return s, false
}

// ScanLibrary 执行一轮完整扫描，返回统计结果。
func (s *Scanner) ScanLibrary() ScanResult {
	sources := s.DiscoverSources()
	enabled := make([]Source, 0, len(sources))
	for _, src := range sources {
		if src.Enabled {
			enabled = append(enabled, src)
		}
	}
	if len(enabled) == 0 {
		logger.Error("SCAN", "没有任何启用的曲库来源，已跳过本次扫描以避免误删曲库")
		return ScanResult{Error: "MV_DIR_UNAVAILABLE"}
	}

	// 安全防护：所有启用来源根都不可访问时直接中止，绝不触发"清理已缺失记录"。
	okRoot := 0
	for _, src := range enabled {
		if _, err := os.Stat(src.Root); err == nil {
			okRoot++
		}
	}
	if okRoot == 0 {
		logger.Error("SCAN", "曲库目录不可访问，已跳过本次扫描以避免误删曲库")
		return ScanResult{Error: "MV_DIR_UNAVAILABLE"}
	}

	// S1 修复：历史上因改名只写回文件名、丢失来源目录前缀的记录，
	// 在扫描比对前先按 filepath 反推正确的 filename，保住 id 及收藏/历史/点唱数。
	repairBrokenFilenames(enabled)

	// 收集已入库文件名（全量，用于渐进式去重）。
	existingSet := make(map[string]bool)
	rows, err := db.DB.Query("SELECT filename FROM songs")
	if err == nil {
		for rows.Next() {
			var fn string
			if rows.Scan(&fn) == nil {
				existingSet[fn] = true
			}
		}
		rows.Close()
	}

	// 渐进式入库：逐来源逐文件探测、立即入库，扫描过程中的新歌立即可查。
	// 默认根来源只扫根级文件，子目录来源递归；filename 统一用正斜杠
	// （filepath.ToSlash），保证跨平台（Windows 开发 / Linux 部署）一致。
	// 1.0.4：ffprobe 音轨探测改为并发（限 2 个 worker），大曲库扫描提速；
	// 入库仍逐条独立 INSERT，无顺序依赖。
	added := 0
	total := 0
	validSet := make(map[string]bool) // 当前启用来源下有效 filename 集合（用于清理）
	// 每个来源本轮的扫描情况（S2）：扫到文件数 + 目录树是否完整可读，
	// 供 removeMissing 判断该来源是否允许执行缺失清理。
	stats := make(map[Source]sourceStat, len(enabled))
	type job struct{ path, filename string }
	var pending []job
	for _, src := range enabled {
		if _, err := os.Stat(src.Root); err != nil {
			logger.Error("SCAN", "曲库来源不可访问，已跳过("+src.Label+"): "+err.Error())
			stats[src] = sourceStat{scanned: 0, readable: false}
			continue
		}
		var files []string
		var ok bool
		if src.Name == "" {
			files, ok = rootLevelFiles(src.Root)
		} else {
			files, ok = listFilesRecursive(src.Root)
		}
		stats[src] = sourceStat{scanned: len(files), readable: ok}
		prefix := src.Name
		if prefix != "" {
			prefix += "/"
		}
		for _, f := range files {
			rel, err := filepath.Rel(src.Root, f)
			if err != nil {
				rel = f
			}
			filename := prefix + filepath.ToSlash(rel)
			validSet[filename] = true
			total++
			if existingSet[filename] {
				continue
			}
			pending = append(pending, job{path: f, filename: filename})
		}
	}

	// 并发探测 + 入库（worker=2）；existingSet/added 由锁保护。
	var mu sync.Mutex
	jobs := make(chan job)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				artist, title, language, genre := ParseFilename(j.path)
				tracks := ProbeAudioTracks(j.path)
				res, err := db.DB.Exec(
					`INSERT INTO songs (title, artist, filename, filepath, audio_tracks, language, genre)
					 VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(filename) DO NOTHING`,
					title, artist, j.filename, j.path, tracks, language, genre,
				)
				if err != nil {
					logger.Error("SCAN", "曲库扫描-新增文件入库失败("+j.filename+"): "+err.Error())
					continue
				}
				if n, _ := res.RowsAffected(); n > 0 {
					mu.Lock()
					added++
					existingSet[j.filename] = true
					mu.Unlock()
				}
			}
		}()
	}
	for _, j := range pending {
		jobs <- j
	}
	close(jobs)
	wg.Wait()

	// 兼容旧版本：给 audio_tracks 为空的老曲目补测音轨数。
	s.backfillAudioTracks()

	// 重建歌手拆分关联表：把每首歌 artist 字段按 & 拆分后逐位写入
	// song_artists（含管理员在后台改过的 artist），TV/手机歌手列表独立可见。
	rebuildSongArtists()

	// 清理源文件已不存在的记录（仅清理启用来源管辖范围内的记录，
	// 未启用/已移除来源的记录保留，避免误删未挂载曲库）。
	removed := s.removeMissing(validSet, enabled, stats)

	return ScanResult{Total: total, Added: added, Removed: removed}
}

// RebuildSongArtists 供 main（歌曲编辑后）调用：重建全部歌手拆分关联。
func RebuildSongArtists() {
	rebuildSongArtists()
}

// rebuildSongArtists 全量重建 song_artists：DELETE 后按 songs.artist 的
// & 拆分重插。曲库规模内开销可忽略（单表全量重写，扫描末尾执行一次）。
func rebuildSongArtists() {
	if _, err := db.DB.Exec("DELETE FROM song_artists"); err != nil {
		logger.Error("SCAN", "歌手关联表重建失败(清空): "+err.Error())
		return
	}
	rows, err := db.DB.Query("SELECT id, artist FROM songs WHERE artist IS NOT NULL AND artist != ''")
	if err != nil {
		logger.Error("SCAN", "歌手关联表重建失败(读取): "+err.Error())
		return
	}
	type pair struct {
		id     int64
		artist string
	}
	var all []pair
	for rows.Next() {
		var p pair
		if rows.Scan(&p.id, &p.artist) == nil {
			all = append(all, p)
		}
	}
	rows.Close()

	tx, err := db.DB.Begin()
	if err != nil {
		logger.Error("SCAN", "歌手关联表重建失败(事务): "+err.Error())
		return
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare("INSERT INTO song_artists (song_id, artist) VALUES (?, ?)")
	if err != nil {
		logger.Error("SCAN", "歌手关联表重建失败(准备): "+err.Error())
		return
	}
	defer stmt.Close()
	for _, p := range all {
		for _, a := range SplitArtists(p.artist) {
			if _, err := stmt.Exec(p.id, a); err != nil {
				logger.Error("SCAN", "歌手关联表重建失败(写入): "+err.Error())
				return
			}
		}
	}
	if err := tx.Commit(); err != nil {
		logger.Error("SCAN", "歌手关联表重建失败(提交): "+err.Error())
	}
}

func (s *Scanner) backfillAudioTracks() {
	rows, err := db.DB.Query("SELECT id, filepath FROM songs WHERE audio_tracks IS NULL")
	if err != nil {
		logger.Error("SCAN", "曲库扫描-音轨补全阶段失败: "+err.Error())
		return
	}
	defer rows.Close()

	type pending struct {
		id       int64
		filepath string
	}
	var items []pending
	for rows.Next() {
		var p pending
		if rows.Scan(&p.id, &p.filepath) == nil {
			items = append(items, p)
		}
	}
	for _, p := range items {
		if _, err := db.DB.Exec("UPDATE songs SET audio_tracks = ? WHERE id = ?", ProbeAudioTracks(p.filepath), p.id); err != nil {
			logger.Error("SCAN", "曲库扫描-音轨补全失败(id="+itoa(p.id)+"): "+err.Error())
		}
	}
}

// repairBrokenFilenames 修复库里 filename 丢失来源目录前缀的旧记录（S1）：
// 以实际存在的 filepath 为准，按所属启用来源反推 filename（来源前缀 + 相对路径），
// 若与库内不符且目标 filename 未被其它记录占用，则就地更新 filename（id 不变）。
// 只处理 filepath 真实存在且位于启用来源根下的记录，不碰其它数据。
func repairBrokenFilenames(sources []Source) int {
	rows, err := db.DB.Query("SELECT id, filename, filepath FROM songs")
	if err != nil {
		return 0
	}
	type rec struct {
		id       int64
		filename string
		filepath string
	}
	var all []rec
	owner := map[string]int64{}
	for rows.Next() {
		var r rec
		if rows.Scan(&r.id, &r.filename, &r.filepath) == nil {
			all = append(all, r)
			owner[r.filename] = r.id
		}
	}
	rows.Close()
	if len(all) == 0 {
		return 0
	}

	// 归一化来源根，便于按路径前缀匹配（长根优先，避免嵌套目录误判）。
	type rootRule struct {
		root   string
		name   string
		isRoot bool // 默认根来源（只收根级文件，无目录前缀）
	}
	var rules []rootRule
	for _, src := range sources {
		abs, err := filepath.Abs(src.Root)
		if err != nil {
			continue
		}
		rules = append(rules, rootRule{root: filepath.Clean(abs), name: src.Name, isRoot: src.Name == ""})
	}
	sort.SliceStable(rules, func(i, j int) bool { return len(rules[i].root) > len(rules[j].root) })

	expectedFilename := func(fp string) (string, bool) {
		abs, err := filepath.Abs(fp)
		if err != nil {
			return "", false
		}
		abs = filepath.Clean(abs)
		for _, r := range rules {
			rel, err := filepath.Rel(r.root, abs)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				continue
			}
			rel = filepath.ToSlash(rel)
			if r.isRoot {
				if strings.Contains(rel, "/") {
					continue // 根来源只管根级文件
				}
				return rel, true
			}
			return r.name + "/" + rel, true
		}
		return "", false
	}

	fixed := 0
	for _, r := range all {
		st, err := os.Stat(r.filepath)
		if err != nil || st.IsDir() {
			continue
		}
		want, ok := expectedFilename(r.filepath)
		if !ok || want == r.filename {
			continue
		}
		if other, used := owner[want]; used && other != r.id {
			logger.Warn("SCAN", fmt.Sprintf("修复曲目 filename 失败(id=%d): 目标 %q 已被 id=%d 占用", r.id, want, other))
			continue
		}
		if _, err := db.DB.Exec("UPDATE songs SET filename=? WHERE id=?", want, r.id); err != nil {
			logger.Warn("SCAN", fmt.Sprintf("修复曲目 filename 失败(id=%d): %s", r.id, err.Error()))
			continue
		}
		delete(owner, r.filename)
		owner[want] = r.id
		fixed++
		logger.Warn("SCAN", fmt.Sprintf("已修复丢失来源前缀的曲目(id=%d): %q -> %q", r.id, r.filename, want))
	}
	return fixed
}

// removeMissing 删除数据库中源文件已不存在的歌曲记录及其关联数据。
//   - filename 先统一转为正斜杠（filepath.ToSlash）参与判断，兼容旧数据里
//     可能的反斜杠（Windows 开发环境早期版本产生）；
//   - 规范化后重复的记录（同一文件在默认根递归时期与子目录来源各入一次库）
//     只保留一条：优先保留本来就是正斜杠规范化的记录，其次保留较小 id；
//   - 只处理属于启用来源管辖范围的记录；
//   - S2 安全防护：来源目录不可访问、目录树读取不完整、本轮扫到 0 个文件、
//     或待删记录占该来源库内记录比例超过 maxCleanupRemoveRatio 时，跳过该来源的
//     缺失清理并逐条告警，防止硬盘未挂载/空目录挂载时清空曲库；
//   - 网盘来源（/mv-net）不可访问或来源目录消失时同样不自动清理，只告警。
//
// sourceStat 记录一个来源在本轮扫描中的状态（S2 清理安全判定用）。
type sourceStat struct {
	scanned  int  // 本轮扫到的视频文件数
	readable bool // 目录树是否读取完整（任一级 ReadDir 失败即 false）
}

// maxCleanupRemoveRatio 单次扫描允许自动清理的缺失记录比例上限：
// 待删记录占该来源库内记录的比例超过该值，视为挂载异常/目录被清空，跳过清理并告警。
const maxCleanupRemoveRatio = 0.5

func (s *Scanner) removeMissing(validSet map[string]bool, sources []Source, stats map[Source]sourceStat) int {
	// 来源前缀规则：Name="" 的默认来源用空串表示"无前缀根文件"；
	// rootPath 用于判断来源目录当前是否可访问；kind 区分本地/网盘。
	type prefixRule struct {
		prefix   string
		root     bool   // 默认根（无前缀），只匹配不含 "/" 的根级 filename
		rootPath string // 来源根路径
		kind     string // local | net
		scanned  int
		readable bool
		accessOK bool
	}
	var rules []prefixRule
	for _, src := range sources {
		st := stats[src]
		_, statErr := os.Stat(src.Root)
		rule := prefixRule{
			prefix:   src.Name + "/",
			rootPath: src.Root,
			kind:     src.Kind,
			scanned:  st.scanned,
			readable: st.readable,
			accessOK: statErr == nil,
		}
		if src.Name == "" {
			rule.prefix = ""
			rule.root = true
		}
		rules = append(rules, rule)
	}
	belongsToEnabled := func(filename string) (int, *prefixRule) {
		for i := range rules {
			r := &rules[i]
			if r.root {
				if !strings.Contains(filename, "/") {
					return i, r
				}
				continue
			}
			if strings.HasPrefix(filename, r.prefix) {
				return i, r
			}
		}
		return -1, nil
	}

	rows, err := db.DB.Query("SELECT id, filename FROM songs")
	if err != nil {
		logger.Error("SCAN", "曲库扫描-清理缺失文件阶段失败: "+err.Error())
		return 0
	}
	defer rows.Close()

	type songRef struct {
		id       int64
		filename string
	}
	var all []songRef
	for rows.Next() {
		var r songRef
		if rows.Scan(&r.id, &r.filename) == nil {
			all = append(all, r)
		}
	}

	// 第一遍：规范化去重（与来源无关），并收集各来源的"库内总数"与"待删候选"。
	removed := 0
	normSeen := make(map[string]int64) // 规范化 filename -> 保留的记录 id
	normFilenames := make(map[int64]string)
	del := func(id int64) {
		if err := DeleteSongAndRefs(id); err != nil {
			logger.Error("SCAN", "曲库扫描-删除已缺失曲目失败(id="+itoa(id)+"): "+err.Error())
			return
		}
		if s.RemoveHLS != nil {
			s.RemoveHLS(id)
		}
		removed++
	}
	ruleTotal := make([]int, len(rules)) // 该来源库内记录总数（有效 + 待删）
	missing := make([][]songRef, len(rules))
	for _, r := range all {
		key := filepath.ToSlash(r.filename)
		// 规范化后重复：优先保留正斜杠记录，其次保留较小 id。
		if prevID, ok := normSeen[key]; ok {
			prevF := normFilenames[prevID]
			keep := prevID
			if !strings.Contains(r.filename, "\\") && strings.Contains(prevF, "\\") {
				keep = r.id
			} else if r.id < prevID && strings.Contains(r.filename, "\\") == strings.Contains(prevF, "\\") {
				keep = r.id
			}
			delID := prevID
			if keep == prevID {
				delID = r.id
			}
			normSeen[key] = keep
			normFilenames[keep] = "" // 保留的是规范化记录
			del(delID)
			continue
		}
		normSeen[key] = r.id
		normFilenames[r.id] = r.filename
		idx, rule := belongsToEnabled(key)
		if rule == nil {
			// 来源目录已从发现结果中消失（未启用/已移除挂载）：保留记录，
			// 网盘来源也不再自动清理（S2：除非用户确认，否则不自动删）。
			if isNetFilename(key) {
				logger.Warn("SCAN", "网盘来源已不可发现，保留曲目记录（不自动清理）: "+key)
			}
			continue
		}
		ruleTotal[idx]++
		if !validSet[key] {
			missing[idx] = append(missing[idx], r)
		}
	}

	// 第二遍：仅对读取完整、可访问、本轮确实扫到文件且缺失比例未超阈值的来源执行清理。
	for i, rule := range rules {
		cands := missing[i]
		if len(cands) == 0 {
			continue
		}
		blocked := ""
		switch {
		case !rule.accessOK:
			blocked = fmt.Sprintf("来源目录不可访问(%s)", rule.rootPath)
		case !rule.readable:
			blocked = "来源目录存在读取失败"
		case rule.scanned == 0:
			blocked = "本轮扫描到 0 个文件（疑似未挂载/目录为空）"
		case ruleTotal[i] > 0 && float64(len(cands))/float64(ruleTotal[i]) > maxCleanupRemoveRatio:
			blocked = fmt.Sprintf("待删 %d/%d 超过 %.0f%% 阈值", len(cands), ruleTotal[i], maxCleanupRemoveRatio*100)
		}
		if blocked != "" {
			logger.Warn("SCAN", fmt.Sprintf("跳过缺失清理，保留 %d 条记录：%s（来源 %s）", len(cands), blocked, rule.rootPath))
			for _, r := range cands {
				logger.Warn("SCAN", fmt.Sprintf("  保留疑似缺失曲目记录(id=%d): %s", r.id, r.filename))
			}
			continue
		}
		for _, r := range cands {
			logger.Info("SCAN", "清理已删除文件对应的曲目: "+r.filename)
			del(r.id)
		}
	}
	return removed
}

// isNetFilename 从 filename 判断是否属于网盘曲库（用于网盘来源被移除挂载、
// DiscoverSources 不再返回该来源时的清理判定）：
//   - 网盘默认根来源的曲目前缀为 "net/"
//   - 与本地子目录重名时网盘子目录被命名为 "<目录>_net"，曲目前缀为 "<目录>_net/"
func isNetFilename(filename string) bool {
	if strings.HasPrefix(filename, "net/") {
		return true
	}
	if i := strings.IndexByte(filename, '/'); i > 0 {
		return strings.HasSuffix(filename[:i], "_net")
	}
	return false
}

// DeleteSongAndRefs 在单个事务中删除歌曲及其所有关联引用
// （queue 对 songs 有真实外键，done 状态的队列记录会挡住删除，必须一并清理；
// song_artists 亦有外键引用，删除前必须先行清理）。
func DeleteSongAndRefs(id int64) error {
	tx, err := db.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, q := range []string{
		"DELETE FROM queue WHERE song_id = ?",
		"DELETE FROM history WHERE song_id = ?",
		"DELETE FROM favorites WHERE song_id = ?",
		"DELETE FROM song_artists WHERE song_id = ?",
		"DELETE FROM songs WHERE id = ?",
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// itoa 极简 int64 转字符串。
func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}
