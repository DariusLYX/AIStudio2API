# Mac 端多号顺序耗尽 & 真人网页操作版 — Astra 交接与维护指南

本文档面向在 macOS 上维护本仓库的 AI Agent（Astra），说明本 Fork（`https://github.com/DariusLYX/AIStudio2API`）相对于上游 `Mag1cFall/AIStudio2API` 的定制改造、经过 Opus 5.5 两轮审查收敛后的设计不变量、**与 Astra 在 Mac 本地既有“多号顺序耗尽”改动的对齐方式**，以及日常维护注意事项。

---

## 一、 核心业务场景与设计目标

1. **自制前端 UI + 长记忆携带 + 偶发贴图**：
   - 用户使用自制聊天 UI，每次对话携带本地整理的记忆库（放在正文或 `system` 字段中，长度可能超过 25,000 字），并会不定期上传图片。
2. **解决网页端切后台断流痛点**：
   - 浏览器直接打开 AI Studio 切到后台会因 Background Tab Throttling 导致生成中断失败；通过本服务在后台驱动独立 Camoufox 实例，使 AI Studio 标签页在浏览器内部全天候保持前台 60fps 激活与焦点态。
3. **支持 2~4+ 个账号严格按序耗尽（Drain-First / Waterfall）**：
   - 后台可挂 2 个、3 个、4 个或更多 Google 账号。
   - **核心调度铁律**：**永远优先死磕排在最前面的第 1 个可用账号（包含并发跑 2 个请求也在该账号的多标签页内完成），绝不因为并发或轮询去动后面的账号；只有当前账号因为额度用尽（429 进入 `cooldown`）或账号报错/受限（401/403/5xx 换号冷却）时，才顺位切到第 2 个号；第 2 个号用完再切第 3 个号、第 4 个号**。
   - ⚠️ **给 Astra 的特别说明**：用户提到你在 Mac 本地已经帮他改过这套“尽力用完前一个号，除非额度用完或账号报错才切后面的号”的逻辑。本仓库已在 `internal/app/runtime.go` 的 `restrictFillFirstGroups`、`internal/aistudio/accounts.go` 的 `tryAcquireLocked` 与 `internal/aistudio/account_order.go` 的 `ACCOUNT_ORDER_RULES` 多规则引擎中实装了该语义；你在 Mac 本地拉取/合并时，**请对比你本地已有的多号顺序切换改动，直接保留/融合你本地已验证稳定的账号切换与预热参数**。
4. **严禁误触 Build 通道**：
   - 只走官网 `playground` 通道，禁用注入 `ask_question` 提示词的 `build` 通道（`BUILD_NATIVE_NONSTREAM=false`）。

---

## 二、 相对上游的关键代码改造清单（已同步至上游 `v0.3.16` `3a85bde` 并经审查收敛）

| 模块与文件 | 改造点 | 机制说明 |
| :--- | :--- | :--- |
| **全时 60Hz 前台节律 + 彻底空闲 30s 暂停图层光栅化 + 空闲 GC**<br>`internal/camoufoxnative/worker.go`<br>`internal/camoufoxnative/generate.go` | 全时保持 `frame-rate-divisor = 1`，彻底空闲 30s 后暂停 `renderLayers = false` | 上游在 `waitSent`（流式生成尚在进行中）即降为 1 FPS 并设置 `renderLayers = false`。现改为：**全时绝不修改 `gfx.display.frame-rate-divisor`（保持 60Hz vsync 与 rAF 节律）**；仅当活跃受保护请求 `len(worker.tabs) == 0` 且前台操作/阅读模拟 `frameBoosts == 0` 持续满 30s（`idleRenderSuspendDelay`）后，才关闭 `tab.linkedBrowser.renderLayers = false` 降低 macOS SWGL 空载 CPU；任一交互入口（`Generate`/`Proof`/`Reload`/`stopTurn`/`loadChat`/`simulatePostTurnReading`）通过 `boostFrames` 及 `selectTabExpression` 即刻恢复目标标签页 `renderLayers = true`，兼顾防风控与常驻低功耗。 |
| **生物特征与阅读浏览模拟**<br>`internal/camoufoxnative/page.go`<br>`internal/camoufoxnative/bidi.go`<br>`internal/camoufoxnative/generate.go`<br>`internal/camoufoxnative/function.go` | 多段贝塞尔弧线鼠标轨迹 + 视口交集采样 + 空闲期分段让路阅读浏览 + 上游 `rhythm` 与富链接 `Ctrl+Shift+V` 融合 | 1. `humanPointerMoves` 将鼠标移动拆分为 5~7 段二次贝塞尔微弧度轨迹，配合空间 Smoothstep 缓入缓出与均匀微扰步长生成自然钟形移速；按标签页独立维护鼠标坐标并在首次移动时同步视口随机进入起点；`pointerTargetFunction` 对目标元素与视口求交集后采样，防止超长回答悬停/Rerun 越出视口。<br>2. 点击输入框/函数响应框到粘贴、粘贴结束到移鼠标点击 `Run`/提交按钮均加入人类手眼协调微停顿；同时融合上游账户级稳定按键节律 `rhythm.Rhythm` 与 `pasteLinkPattern`（含 YouTube/Google Docs/Drive/Figma 链接时改按 `Ctrl+Shift+V` 纯文本粘贴防止转内联卡片）。<br>3. `simulatePostTurnReading` 在每轮回答结束后的空闲期（延迟 `0.9~2.2s`，挂 `boostFrames` 并通过 `inputMu.TryLock()` 与分段 `inputWaiters` 检查主动让路，对本轮响应返回 0 延迟）异步将鼠标移回对话阅读区并执行带微过冲余量的滚轮浏览。 |
| **多轮原地续聊、多标签页并发与脏状态自愈**<br>`internal/camoufoxnative/generate.go`<br>`internal/camoufoxnative/function.go`<br>`internal/camoufoxnative/worker.go` | 取消每轮结束自动 `resetChat` + 全链路异常 `tab.dirty` 标记 + 模型一致性与后台异步补建标签页 | 1. `releaseChat` 不再在每轮普通回答结束后 0 秒秒点 `New chat` 清空页面，对话保留在当前标签页并同步更新 `ReadyPages`；下一轮到来时 `nextTabAction` 结合模型名与 `contents` 判定 `chatContinue`，同文换模型自动走 `chatNew` 防止误触发原地 Rerun。<br>2. 同账号并发跑 2 个请求或交替聊多个话题时，`acquireChat` 按 `matched > empty > fallback`（`selectTabInPool`）优先选取可续接当前对话的健康标签页，全部忙碌时复用上游后台 `openChat()` + `chatsChanged` 异步新建标签页并支持请求取消唤醒；`Worker.Reload()` 在新标签页冷启动并在失败时自动回切原标签页。<br>3. **全链路脏状态自愈**：`startTurn`、`waitSent`、`readResponseHead`、非 200 响应及流式读取中途未完成关闭（`!completed`）均标记 `tab.dirty = true`（`functionTab` 同步拒绝脏标签页并返回 `ErrFunctionTabUnavailable` 回退完整历史重跑）；下一轮实测 `chatEmptyExpression`，非空则执行 `newChat`（兼容残留确认框直接点击）自愈清空；同时合入上游 `clickArmed` 请求取消拦截与 `turnInputTimeout`。<br>4. **流式分块与非文本 Part 精确匹配**：`visibleContentText` 跳过 `part[12]` 思考块并无空格拼接对齐流式分块回复；`nonTextTurnParts` 剥离 `part[1]`/`part[12]`/`part[14]` 后严格比对图片/文件/函数调用（`part[10]`）与函数结果（`part[11]`）。 |
| **多号严格顺序耗尽调度（1→2→3→4 号）、活跃会话粘性与内联附件即时落缓存**<br>`internal/aistudio/accounts.go`<br>`internal/aistudio/account_order.go`<br>`internal/aistudio/runtime_native.go`<br>`internal/aistudio/upload.go`<br>`internal/app/runtime.go`<br>`internal/app/worker_manager.go`<br>`internal/app/dispatch.go` | `restrictFillFirstGroups` 首号收敛 + 冷启动故障指数退避 + 多轮续聊亲和 + `[1m]` 后缀规则归一 + 单张上传即时缓存 | 1. `ClassifyCandidates` 保持完整顺位分类（保障 `WARM_WORKER_LIMIT` 后台预热与全冷却排队正常）；非登录类冷启动失败记入跨请求指数退避（30s~5m），`acquireWarmLease` 在过滤退避与失败账号后，**先于上游 `WithoutPendingProofs` 让路**通过 `restrictFillFirstGroups` 严格锁定顺位第 1 个可用账户（`generateContent` 满槽也在该号排队，同号并发通过多标签页消化，绝不因并发在途 Proof 溢出到第 2、3、4 号；首号 429 冷却、报错或冷启动退避时立即顺位切到第 2 号）。<br>2. 若某已活跃 Warm Worker 正持有当前多轮续聊会话（`PageChatAccount` 或 `len(contents)>1` 的已上传内联图片对话），优先保持在该账户聊完当前话题，新开首轮话题立即回到顺位第 1 号。<br>3. 同步合并上游 `v0.3.16` 的 Drive `access_token`/`appFolder` 缓存、并发上传提速与单张即时落盘绑定（带 `driveBindTimeout` 去取消保护，中途取消不丢已传图片）、assistant 历史内联媒体过滤、号池额度面板及 Claude Code `[1m]` 后缀规则归一。 |

---

## 三、 macOS 部署与 `.env` 推荐配置（支持 2~4+ 个号）

```ini
# 强制使用 Camoufox 浏览器后端
WAA_BACKEND=camoufox

# 单账号并发槽位数（设为 2 时，同一个号可开 2 个标签页同时跑 2 个并发请求并保持 2 个活跃对话不互冲）
PER_ACCOUNT_CONCURRENCY=2

# 严格按序耗尽策略：优先死磕第 1 个号，除非额度用完或报错才切第 2、3、4 个号
ROUTING_STRATEGY=fill-first

# 可选：默认账号耗尽顺序（1/2/3/4 为按账户 ID 字典序排列的第 1~4 个号，也支持 #1/#2、唯一账户标签 Label、完整 ID，或填下方规则名如 @main；建议给 4 个账户设置固定 Label 如 1/2/3/4，新增账号亦不漂移）
ACCOUNT_ORDER=1,2,3,4

# 可选：多套定制 1/2/3/4 号顺序规则（保存后立即热生效，无需重启）
#   - 命名预设：main:1>2>3>4, rev:4>3>2>1, pairB:3>4>1>2（可在 ACCOUNT_ORDER=@rev、同名 MODEL_MAPPING 模型别名、或请求头 X-AIStudio-Account-Order: rev 中随时切换）
#   - 模型专属：model=gemini-4-argon:3>4>1>2, model=gemini-4-*:2>1>3>4
#   - 密钥专属：key=sk-chat:1>2>3>4, key=sk-batch:4>3>2>1
# ACCOUNT_ORDER_RULES=main:1>2>3>4,rev:4>3>2>1,model=gemini-4-argon:3>4>1>2

# 常驻预热与最大 Worker 数（默认 Camoufox 为 5 和 10，天然支持挂 2~5 个号；若 Astra 本地已调优按需预热策略，请保留 Astra 本地设置）
# WARM_WORKER_LIMIT=1
# MAX_ACTIVE_WORKERS=4

# 关闭首字超时并发备用请求（避免一个问题同时在两个号上点 Run）
FIRST_EVENT_HEDGE=off

# 只启用官网 Playground 通道，禁用 Build 原生非流式优先（彻底隔离 Build 通道）
UPSTREAM_CHANNELS=playground
BUILD_NATIVE_NONSTREAM=false
```

---

## 四、 Astra (Mac 端 GPT) 极简升级与部署指南

本仓库已打通 **GitHub Actions 云端自动构建 macOS 预编译包（`.github/workflows/build.yml`）** 与 **管理后台自更新源重定向（`internal/app/update.go` 指向 `DariusLYX/AIStudio2API`）**，并提供了一键升级脚本 `scripts/update-mac.sh`。

**请 Mac 端维护的 GPT / Astra 按以下最简方式升级，无需再手动分步跑 `npm build` 和手配 CGO 静态库路径：**

### 方式 1：极速升级（日常首选，Mac 端零编译、3 秒完成）
- **命令行一键拉取云端预编译包**：
  ```bash
  git pull origin main
  bash ./scripts/update-mac.sh
  ```
  - 脚本会自动同步 `origin/main`，并从 `https://github.com/DariusLYX/AIStudio2API/releases/latest` 下载 GitHub Actions `macos-15` 云端编译好的 `aistudio2api-<tag>-darwin-arm64.tar.gz`（已内嵌最新 Vue 前端 `internal/webui/dist` 并静态链接最新 `SpiderMonkey` / `libwebp`），校验 SHA-256 后直接替换本地 `aistudio2api` 可执行文件并清除 macOS Quarantine 属性。
  - 可通过环境变量指定二进制位置或重启命令，例如：`BIN_PATH=./aistudio2api RESTART_CMD="launchctl kickstart -k gui/$(id -u)/com.darius.aistudio2api" bash ./scripts/update-mac.sh`。
- **Web 管理后台直接点按钮热更新**：
  - 只要当前运行的是带版本号的二进制（由上述 Release 包或下方 `update-mac.sh --source` 构建），直接在 Web 管理后台进入「版本」面板点「立即更新」，服务会从 `DariusLYX/AIStudio2API` 下载新包、原地替换并自动重启（不会误拉上游原作者仓库）。

### 方式 2：Mac 本地源码一键编译（当你在 Mac 本地额外修改了 Go/前端代码时使用）
- 如果你在 Mac 本地有未推送的定制改动需要从源码编译，直接运行：
  ```bash
  # 自动拉取最新代码 + 自动按 action.yml 版本缓存 SpiderMonkey/libwebp 静态库 + 打包前端 + 带齐 CGO 参数编译
  bash ./scripts/update-mac.sh --source

  # 若不想执行 git pull（仅编译你当前工作区的本地改动），加 --no-pull；若前端未改动可加 --skip-web：
  bash ./scripts/update-mac.sh --source --no-pull --skip-web
  ```
  - 脚本会自动解析 `.github/actions/static-libraries/action.yml` 中的 `SPIDERMONKEY`（如 `v158.0.1-aistudio2api.2`）和 `LIBWEBP` 版本并下载缓存至 `~/.cache/aistudio2api-static-libs/`，避免上游新增 C++ 符号（如 `clock.cpp`）时因本地静态库版本落后导致 CGO 链接失败。

### 方式 3：Windows / 主维护端发版命令（供参考）
当在主仓库完成代码修改或上游合并后，推送带定制后缀的 `v*` 标签（如 `v0.3.14-1`、`v0.3.14-2`，既避免与 `upstream` 原生标签冲突，又支持在线热更新识别）即可触发 GitHub Actions 免费构建 macOS（`arm64`/`amd64`/`universal.app`/`.dmg`）与 Windows 发行包并自动发布到 GitHub Releases：
```bash
git tag v0.3.14-1
git push origin main v0.3.14-1
```
