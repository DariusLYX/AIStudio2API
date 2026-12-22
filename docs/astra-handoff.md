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

## 二、 相对上游的关键代码改造清单（已合并至上游 `v0.4.2` `e0f1c3a`）

本 Fork 以**最小侵入 + 独立模块解耦**的方式嫁接在上游 `v0.4.2`（`e0f1c3a`，含 `v0.4.1`：Firefox 159 / Camoufox `159.0-beta.44` / 多账户共享浏览器容器（支持无头与有头）/ 登录态与 Cookie 恢复 / 小附件首轮内联+后台传 Drive 及 Drive 授权状态入库 / `MODEL_GROUPS` 模型组 / 长输出自动续写与 Camoufox 续写桥修复 / 自定义 Camoufox 来源 / Live Interactions / 差分在线更新）之上，全面复用上游原生 `PointerStyle` 弧线鼠标轨迹与 `triggerIdlePrepare` 预聚焦：

| 模块与文件 | 改造点 | 机制说明 |
| :--- | :--- | :--- |
| **全时 60Hz 前台节律 + 彻底空闲 30s 暂停图层光栅化（兼容 `isolated`/`shared`）**<br>`internal/camoufoxnative/idle_render.go`<br>`internal/camoufoxnative/worker.go`<br>`internal/camoufoxnative/shared_browser.go` | 全时保持原生 60Hz，彻底空闲 30s 后仅关 `renderLayers = false` + 锁外 IPC | 上游空闲后仍会将 `gfx.display.frame-rate-divisor` / `raf_div` 降至 1Hz 并开启 500ms 布局节流。现抽离独立模块 `idle_render.go`：**全时绝不修改 `frame-rate-divisor`，容器保持 `raf_div=1`、`idle_throttle_ms=0`**；仅当本 Worker 活跃受保护请求 `len(worker.tabs) == 0` 且 `boostFrames` 计数归零持续满 30s（`idleRenderSuspendDelay`）后，才关闭本窗口标签页的 `renderLayers = false` 降低 macOS 空载 CPU；任一交互入口（`Generate`/`Proof`/`Reload`/`stopTurn`/`loadChat`/`selectTab`）即刻恢复 `renderLayers = true`。同时吸收上游 `v0.4.2` 共享宿主无锁 IPC 设计（`evalRenderChrome` 在 `host.frameMu` 锁外执行），完整兼容单号独立进程（`isolated`）与多号共享容器（`shared`，含无头/有头）模式。 |
| **多轮原地续聊、多标签页亲和与全链路脏状态自愈**<br>`internal/camoufoxnative/continue_chat.go`<br>`internal/camoufoxnative/generate.go`<br>`internal/camoufoxnative/function.go` | 取消每轮结束自动 `resetChat` + `chatModel` 解耦 + `tab.dirty` 脏状态自愈 | 1. 抽离独立模块 `continue_chat.go`：`releaseChat` 不再在每轮普通回答结束后自动点击 `New chat` 清空页面；`chatTab` 以独立的 `chatModel` 追踪当前对话模型（与页面 UI 模型 `tab.model` 解耦，避免干扰伴随 `CountTokens` 改写与空闲切模型），同文换模型自动走 `chatNew` 防止误触 Rerun。<br>2. 同账号多标签页并发时 `selectTabInPool` 按 `matched > empty(同模型优先) > fallback` 优先续聊健康标签页；空闲后台切模型仅对空白非脏标签页触发，绝不打断正在进行的多轮对话。<br>3. **全链路脏状态自愈**：`startTurn`/`waitSent`/`readResponseHead` 失败、非 200 响应及流式读取中途未完成（`!completed`）均标记 `tab.dirty = true`（`functionTab` 同步拒绝脏/跨模型标签页）；下一轮实测 `chatEmptyExpression`，非空则走 `newChat`（兼容残留 Discard 确认框直接点击）自愈清空。<br>4. **流式分块与归一化指纹精确匹配**：`visibleContentText` 跳过 `part[12]` 思考块并无空格拼接，`nonTextTurnParts` 剥离 `part[1]`/`part[12]`/`part[14]` 精确比对媒体/文件/函数调用与函数结果，与上游 `compactContentFingerprint` 跨轮内联/Drive 归一化完全对齐，同时完整保留上游 `v0.4.1`/`v0.4.2` 的 `chromeStreamBridgeFunction` 长输出续写修复与 `readTurnPreflight` 弹层/聚焦预检。 |
| **回答后克制空闲阅读浏览**<br>`internal/camoufoxnative/post_turn_reading.go`<br>`internal/camoufoxnative/generate.go` | 复用原生 `PointerStyle` + 低概率非机械阅读 + 分步无锁停顿让路 | 专为原地多轮续聊场景补齐“光标长期停留在底部输入/Run 区且零滚动”的行为缺口：普通回答成功完成且非 `liveView`/非工具调用预留期时，以 40% 概率延迟 `1.5~4s` 经 `TryLock(inputMu)` 异步执行；复用原生 `pointerToRect`（继承账户级 `PointerStyle`）将指针移回最新回复可见区并同步清除 `tab.runHovered`；仅在页面确有可滚动溢出时按概率执行“仅悬停 / 单次轻上滚停留 / 轻上滚→释放 `inputMu` 无锁阅读停顿 `0.35~0.9s`→再次 `TryLock` 轻回滚”，前台新请求到达时零阻塞让路。 |
| **多号严格顺序耗尽调度（1→2→3→4 号）、活跃会话粘性、HTTP 503 硬保护与大附件单张即时落缓存**<br>`internal/config/account_order_rules.go`<br>`internal/aistudio/account_order.go`<br>`internal/aistudio/accounts.go`<br>`internal/aistudio/channel.go`<br>`internal/aistudio/runtime_native.go`<br>`internal/aistudio/service.go`<br>`internal/aistudio/upload.go`<br>`internal/app/runtime.go`<br>`internal/app/worker_manager.go` | `restrictFillFirstGroups` 首号收敛 + `MODEL_GROUPS` 协同 + HTTP 503 不换号 + 冷启动指数退避 + 多轮续聊粘性 + 大附件单张即时缓存 | 1. 保留 `ACCOUNT_ORDER_RULES` 多规则引擎（命名预设、`model=` 通配、`key=` 绑定、`X-AIStudio-Account-Order` 请求头与 `[1m]` 后缀归一），并完整融合上游的准入账户范围快照（`ContextWithAccountScope`）、`-build` 专用号隔离与 `v0.4.2` 新增的 `MODEL_GROUPS` 模型组（模型组名会写入 `ModelAlias` 参与规则匹配，逐成员检查 `MODEL_ACCOUNTS` 与 `RequireDrive`/`RequireInteractionDrive`；`fill-first` 下非粘性请求在 `tryAcquireLocked` 与 `tryAcquireGroupLocked` 中均遇首号占满即 `break` 等待，不溢出次号）。<br>2. **HTTP 503 不换号硬保护**：`retryableAccountError` 与 `retryableGenerateAccountError` 默认对上游 HTTP 503 返回 `false`，优先于上游 `v0.4.1` 新增的 `MAX_HIGH_DEMAND_SWITCHES` 配置（保留该配置项与前端表单以维持 `.env` 与上游结构兼容）。<br>3. 非登录类冷启动失败记入跨请求指数退避（30s~5m）；`acquireWarmLease` 通过 `restrictFillFirstGroups` 严格锁定顺位第 1 个可用账户，绝不因并发或附件轮转溢出到第 2/3/4 号；首号 429 冷却、报错或冷启动退避时立即顺位切到第 2 号。<br>4. 已活跃 Warm Worker 若正持有当前多轮续聊会话（`PageChatAccount` 通过 `compactContentFingerprint` 无拷贝匹配，模型组按成员依次检查）或已上传多轮内联图片上下文，优先保持在该账户聊完当前话题。<br>5. 融合上游小附件（≤6MB）首轮直接内联+后台传 Drive 提速与 `recordDriveUpload` 授权状态入库，同时在 `uploadAndBindInlineMedia` 中对单张大附件上传完成即刻以 `driveBindTimeout` 去取消上下文落盘绑定并立即 `recordDriveUpload`，防止多张大图并发上传中途取消后已传完的文件被当孤儿删除。 |

---

## 三、 macOS 部署与 `.env` 推荐配置（支持 2~4+ 个号）

```ini
# 强制使用 Camoufox 浏览器后端
WAA_BACKEND=camoufox

# 可选（v0.4.0 新增）：多账户共用单浏览器进程（各账户在独立 Firefox 容器中隔离），显著降低多号内存占用；默认 isolated 为单号独立进程
# CAMOUFOX_BROWSER_MODE=shared
# CAMOUFOX_HEADED=false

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
  - 脚本会自动解析 `.github/actions/static-libraries/action.yml` 中的 `SPIDERMONKEY`（如 `v159.0-aistudio2api.7`）和 `LIBWEBP` 版本并下载缓存至 `~/.cache/aistudio2api-static-libs/`，避免上游新增 C++ 符号时因本地静态库版本落后导致 CGO 链接失败。

### 方式 3：Windows / 主维护端发版命令（供参考）
当在主仓库完成代码修改或上游合并后，推送带定制后缀的 `v*` 标签（如 `v0.4.0-1`、`v0.4.0-2`，既避免与 `upstream` 原生标签冲突，又支持在线热更新与跨版本差分包识别）即可触发 GitHub Actions 免费构建 macOS（`arm64`/`amd64`/`universal.app`/`.dmg`）与 Windows 发行包及 `.zst`/`.bsz` 更新清单并自动发布到 GitHub Releases：
```bash
git tag v0.4.0-1
git push origin main v0.4.0-1
```
