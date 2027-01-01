# 复查遗留问题

复查基线：`main` @ `39d542d`。编号 S4、S7、D1 等沿用 PR #1 的审查清单（该清单未合入 `main`，本文自带说明，可单独阅读）。

设备：PPTV（p34a4p），Android 5.1.1（API 22），armeabi-v7a，1920×1080，density 240。

## 需要改代码

### 1. S7：下一首预热与当前播放同优先级（✅ 已修复，待合入）

现状：

- `internal/hls/hls.go` 里 `high := kind == TaskQueue`，只区分"队列任务"和"手动缓存"。
- 当前播放（`master.m3u8` → `h.Ensure`）和下一首预热（`POST /api/preload` → `h.Ensure`）都是 `TaskQueue`。
- 转码槽位最多 2 个，已在运行的任务不会被抢占。切到一首未缓存的歌时，可能要排在预热任务后面。

要求：

- 优先级分三档：当前播放 > 下一首预热 > 手动缓存。
- 排队中的预热任务一旦变成当前播放，要提升优先级（现在 `ensure` 对已存在的任务直接复用，不会改变它在信号量里的位置）。
- 只有 1 个槽位时，当前播放不应等预热任务跑完。

验收：补一个单元测试，覆盖"预热在排队时当前播放先拿到槽位"和"排队中的预热被提升"。

### 2. 录音作品接口没有登录验证（✅ 已修复，待合入）

`main.go` 中 `POST /api/works` 和 `DELETE /api/works/{id}` 没有任何验证，局域网内任何设备都能上传或删除录音。

要求：删除接口加 `adm.RequireAuth`；上传接口限制单文件大小和总占用（如已有限制，请在 PR 说明里写明数值）。

另外请确认：手机话筒和录音（M5/M6）是否需要保留。它不在原审查清单内；如果不需要，应整体移除，上面这条也就不用做了。

### 3. S4：手动缓存没有客户端入口（✅ 已修复，待合入）

服务端 `/api/preload` 支持 `manual: true`，但安卓端的"缓存"按钮已按界面精简去掉，网页端也没有入口。

二选一：在网页管理端加"缓存"操作（传 `manual: true`）；或删掉手动缓存相关代码。个人用建议前者优先级放低。

## 需要验证（不一定要改代码）

- [x] GitHub Actions 对 `39d542d` 的安卓构建是否通过（已通过：run `53152546977` 成功；产物 1.2.0 已归档，为通用包）。
- [ ] 真机：点歌面板在"标准"大小下完整显示 5 首。
- [ ] 真机：依次切换各档"界面大小"，布局是否正常（重点看"特大"是否放得下 5 首）。
- [ ] 真机：只用遥控器完成点歌、翻页、长按收藏、切歌、返回退出。
- [ ] 真机：点歌面板停留时不会自动消失。

## 交付要求

请从 `main` 开分支，通过 PR 提交到 `pelico/jiayuektv-go`（不是上游 `chuanwen168`），不要直接推 `main`。

---

## 本轮处理说明（分支 `fix/followup-pr2`）

### 代码修复
1. **S7 三档优先级 + 提升 + 抢占**
   - `TaskKind` 拆为三档（数值即信号量优先级）：`TaskPlay=0`（当前播放，`master.m3u8` → `Ensure`）、`TaskPreload=1`（下一首预热，`POST /api/preload` 非 manual → `EnsurePreload`）、`TaskManual=2`（手动缓存，`manual:true` → `EnsureManual`）。
   - `prioSem` 改为票据（`semWaiter`）制：`enqueue` 非阻塞入队、`promote` 原地提升排队票据优先级（已授予则安全空操作）、`release` 按 `(prio, seq)` 选最优等待者直接移交，不允许低优先级插队。
   - `ensure` 复用已有任务时 `t.kind` 只升不降并调用 `sem.promote`；手动缓存的「离队不取消」独立用 `manualKeep` 标记保存，不会为取消保护而牺牲信号量优先级。
   - 槽位抢占：当前播放因槽位满进入等待（或排队预热提升为当前播放）时，`preemptForPlay` 按先手动缓存、后预热顺序取消正在运行的低优先级 ffmpeg；被抢占任务**不记构建失败**，预热在让位 3s 后自动重新排队（兼容客户端 `lastPreloadSongId` 只预热一次的行为），手动缓存 15s 后重排。
   - 新增测试：`TestPrioSemPreloadQueuedPlayFirst`、`TestPrioSemPromoteQueuedPreload`、`TestPlayPreemptsRunningPreloadWithOneSlot`（1 槽位真实抢占 30s 假 ffmpeg）、`TestEnsurePromotesBuildingPreload`（排队预热提升为当前播放并抢占手动缓存，且排在其它预热前）。

2. **作品接口鉴权与上传限制**
   - `DELETE /api/works/{id}` 已挂 `adm.RequireAuth`；手机网页 `/m/` 作品页删除时自动校验管理员会话，未登录引导输入曲库管理密码登录后再删除。
   - `POST /api/works` 上传限制数值（`internal/voice/voice.go`）：
     - 单次请求体硬上限 **64 MiB**（`http.MaxBytesReader`），超限返回 **413**；
     - 人声 WAV 时长限制 **0.5s ~ 1800s**（不足 0.5s 拒绝，超过 30 分钟截断到 1800s）；
     - 作品目录总占用上限默认 **1 GiB**（可用环境变量 `WORKS_MAX_TOTAL_MB` 配置），超配额返回 **507**；
     - 上传检查与混音用互斥锁串行执行，同一时刻最多 1 个混音 ffmpeg，防止并发上传打满磁盘或 CPU。
   - 新增测试 `TestWorksUploadBodyAndQuotaLimits` 覆盖 413 与 507 分支。
   - **M5/M6（手机话筒与录音作品）保留**：是明确提出的产品需求（手机实时当话筒 + 混音作品回放），不在本次移除，已补齐安全与配额保护。

3. **S4 手动缓存入口**
   - 网页曲库管理（`/admin/`）每行操作新增「缓存」按钮，调用 `POST /api/preload` 并传 `manual: true`；已缓存提示「已缓存完成」，未缓存提示开始后台手动缓存。

### 验证结果
- `go vet ./...` 与 `go test ./... -count=1`（Linux/arm64 容器）全部通过；改动页面的内联 JS 通过 `node --check`。
- `go test -race` 在编译 modernc sqlite 时因容器内存不足被 OOM kill，未跑出 race 结果。
- 安卓 CI：`39d542d` 对应 run `53152546977` 已构建成功（本分支未改动安卓代码）。
- **真机项未完成**：复查时 `192.168.3.6:5555` adb 连接超时（电视疑似关机/断网），面板 5 首显示、「界面大小」各档、遥控器点歌/翻页/收藏/切歌/退出、面板不自动消失等真机项仍需电视开机后验证。
