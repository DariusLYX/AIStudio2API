package camoufoxnative

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestSharedBrowserHeadedPreferencesAndCacheIsolation 核对有头共用浏览器的准入、首选项拆分、无头/有头独立缓存锁与稳定容器号共用
func TestSharedBrowserHeadedPreferencesAndCacheIsolation(t *testing.T) {
	root := t.TempDir()
	storage := filepath.Join(root, "acct-a", "storage-state.json")

	if !canShareBrowser(Options{SharedBrowser: true, Headless: true, StorageStatePath: storage}) {
		t.Fatal("无头共用模式应允许共享浏览器")
	}
	if !canShareBrowser(Options{SharedBrowser: true, Headless: false, StorageStatePath: storage}) {
		t.Fatal("有头共用模式应允许共享浏览器")
	}
	if canShareBrowser(Options{SharedBrowser: true, Headless: false, liveView: true, StorageStatePath: storage}) {
		t.Fatal("liveView 不得进入共享浏览器")
	}
	if canShareBrowser(Options{SharedBrowser: true, Headless: false}) {
		t.Fatal("缺少 StorageStatePath 时不得进入共享浏览器")
	}

	prefs, err := firefoxPreferences("", "")
	if err != nil {
		t.Fatal(err)
	}
	applyLaunchPreferences(prefs, map[string]any{"locale:language": "en", "locale:region": "US"}, Options{
		Headless:         false,
		SharedBrowser:    true,
		StorageStatePath: storage,
	}, "windows")
	for _, key := range []string{"fission.camoufox.share_user_context_process", "security.hsts.isolate_by_user_context"} {
		if prefs[key] != true {
			t.Fatalf("有头共用缺少必需偏好 %s=%v", key, prefs[key])
		}
	}
	if prefs["dom.ipc.processPrelaunch.enabled"] != false {
		t.Fatalf("有头共用 dom.ipc.processPrelaunch.enabled=%v, want false", prefs["dom.ipc.processPrelaunch.enabled"])
	}
	if prefs["dom.ipc.processCount.webIsolated"] != sharedWebIsolatedProcessCount {
		t.Fatalf("有头共用 dom.ipc.processCount.webIsolated=%v, want %d", prefs["dom.ipc.processCount.webIsolated"], sharedWebIsolatedProcessCount)
	}
	if prefs["widget.windows.window_occlusion_tracking.enabled"] != false {
		t.Fatalf("Windows 有头模式 widget.windows.window_occlusion_tracking.enabled=%v, want false", prefs["widget.windows.window_occlusion_tracking.enabled"])
	}
	for _, forbidden := range []string{"layout.camoufox.skip_paint", "layout.frame_rate", "gfx.webrender.debug.disable-opaque-pass"} {
		if _, exists := prefs[forbidden]; exists {
			t.Fatalf("有头共用不得写入无头跳过绘制偏好 %s=%v", forbidden, prefs[forbidden])
		}
	}

	ctx := context.Background()
	headlessDir, headlessLock, err := acquireSharedHostCacheLock(ctx, root, true)
	if err != nil {
		t.Fatalf("acquire headless shared lock: %v", err)
	}
	defer func() { _ = releaseAccountCache(headlessLock) }()

	headedDir, headedLock, err := acquireSharedHostCacheLock(ctx, root, false)
	if err != nil {
		t.Fatalf("acquire headed shared lock while headless held: %v", err)
	}
	defer func() { _ = releaseAccountCache(headedLock) }()

	if headlessDir == headedDir {
		t.Fatalf("无头与有头共享缓存目录应分离，got %q", headlessDir)
	}

	hostHeadless := &browserHost{key: sharedHostKey{accountsRoot: root, headless: true}, cacheDir: headlessDir}
	hostHeaded := &browserHost{key: sharedHostKey{accountsRoot: root, headless: false}, cacheDir: headedDir}
	acctCache := filepath.Join(root, "acct-a", "camoufox-cache")
	id1, _, err := hostHeadless.allocateStableUserContextID(acctCache)
	if err != nil {
		t.Fatalf("allocate headless ucid: %v", err)
	}
	id2, _, err := hostHeaded.allocateStableUserContextID(acctCache)
	if err != nil {
		t.Fatalf("allocate headed ucid: %v", err)
	}
	if id1 != id2 {
		t.Fatalf("同一账户在无头与有头共享宿主应复用同一稳定容器号: headless=%d headed=%d", id1, id2)
	}
}

// TestSharedBoostFramesDoesNotHoldGlobalLockDuringIPC 验证共享宿主提帧不在持 host.frameMu 期间执行 BiDi IPC，
// 一个账户提帧 IPC 阻塞时另一账户提帧不受阻，且全时保持 60Hz（不改 frame-rate-divisor、不设 raf_div=60 / idle_throttle_ms=500）
func TestSharedBoostFramesDoesNotHoldGlobalLockDuringIPC(t *testing.T) {
	upgrader := websocket.Upgrader{}
	boostStarted := make(chan struct{}, 1)
	releaseBoost := make(chan struct{})
	var mu sync.Mutex
	var evalExprs []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var writeMu sync.Mutex
		sendOK := func(id any) {
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = conn.WriteJSON(map[string]any{"id": id, "type": "success", "result": map[string]any{"result": map[string]any{"type": "undefined"}}})
		}
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil {
				continue
			}
			expr, _ := req.Params["expression"].(string)
			mu.Lock()
			evalExprs = append(evalExprs, expr)
			mu.Unlock()
			if strings.Contains(expr, `"ctx-a"`) {
				go func(id any) {
					select {
					case boostStarted <- struct{}{}:
					default:
					}
					<-releaseBoost
					sendOK(id)
				}(req.ID)
				continue
			}
			sendOK(req.ID)
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock bidi: %v", err)
	}
	defer func() { _ = conn.Close() }()

	client := newBiDiClient(conn, nil)
	host := &browserHost{
		client:      client,
		chromeCtxID: "chrome-host",
		idleDivisor: 60,
	}
	workerA := &Worker{
		host:          host,
		client:        client,
		options:       Options{Headless: true, SharedBrowser: true},
		profile:       AccountProfile{FrameRate: 60},
		userContextID: 10,
		contextID:     "ctx-a",
		chromeCtxID:   "chrome-a",
	}
	workerB := &Worker{
		host:          host,
		client:        client,
		options:       Options{Headless: true, SharedBrowser: true},
		profile:       AccountProfile{FrameRate: 60},
		userContextID: 11,
		contextID:     "ctx-b",
		chromeCtxID:   "chrome-b",
	}
	t.Cleanup(func() {
		host.frameMu.Lock()
		workerA.frameClosed = true
		workerB.frameClosed = true
		workerA.stopIdleRenderLocked()
		workerB.stopIdleRenderLocked()
		host.frameMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	boostADone := make(chan func(), 1)
	go func() {
		unboostA, aErr := workerA.boostFrames(ctx)
		if aErr != nil {
			t.Errorf("workerA boostFrames: %v", aErr)
		}
		boostADone <- unboostA
	}()

	select {
	case <-boostStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("workerA boost IPC 未发出")
	}

	// workerA 提帧 IPC 阻塞期间，host.frameMu 必须已释放，workerB 提帧立即完成
	if !host.frameMu.TryLock() {
		t.Fatal("workerA 提帧 IPC 期间仍持有全局 host.frameMu")
	}
	host.frameMu.Unlock()

	boostBDone := make(chan error, 1)
	var unboostB func()
	go func() {
		var bErr error
		unboostB, bErr = workerB.boostFrames(ctx)
		boostBDone <- bErr
	}()

	select {
	case bErr := <-boostBDone:
		if bErr != nil {
			t.Fatalf("workerB boostFrames 失败: %v", bErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("workerB boostFrames 被 workerA 提帧 IPC 阻塞")
	}

	close(releaseBoost)
	unboostA := <-boostADone
	if unboostA != nil {
		unboostA()
	}
	unboostB()

	mu.Lock()
	defer mu.Unlock()
	if len(evalExprs) < 2 {
		t.Fatalf("预期至少 2 次图层恢复 IPC，实际 %d", len(evalExprs))
	}
	for _, expr := range evalExprs {
		if strings.Contains(expr, "frame-rate-divisor") {
			t.Fatalf("防风控约束违反：不应修改 frame-rate-divisor: %s", expr)
		}
		if strings.Contains(expr, `raf_div_10", "60"`) || strings.Contains(expr, `idle_throttle_ms_10", "500"`) ||
			strings.Contains(expr, `raf_div_11", "60"`) || strings.Contains(expr, `idle_throttle_ms_11", "500"`) {
			t.Fatalf("防风控约束违反：不应降低容器刷新分频或开启空闲布局节流: %s", expr)
		}
		if !strings.Contains(expr, "renderLayers = true") {
			t.Fatalf("boostFrames 应恢复 renderLayers = true: %s", expr)
		}
	}
}

// TestSharedBoostFramesNoStaleSeqOnWorkerReplacement 验证同一容器回收并新建 Worker 后，
// 全时 60Hz 图层恢复表达式不依赖单调序号状态，新 Worker 首轮 boostFrames 即可直接生效
func TestSharedBoostFramesNoStaleSeqOnWorkerReplacement(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var mu sync.Mutex
	var evalExprs []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil {
				continue
			}
			if expr, _ := req.Params["expression"].(string); expr != "" {
				mu.Lock()
				evalExprs = append(evalExprs, expr)
				mu.Unlock()
			}
			_ = conn.WriteJSON(map[string]any{"id": req.ID, "type": "success", "result": map[string]any{"result": map[string]any{"type": "undefined"}}})
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock bidi: %v", err)
	}
	defer func() { _ = conn.Close() }()

	client := newBiDiClient(conn, nil)
	host := &browserHost{
		client:      client,
		chromeCtxID: "chrome-host",
		idleDivisor: 60,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	workerOld := &Worker{
		host:          host,
		client:        client,
		options:       Options{Headless: true, SharedBrowser: true},
		profile:       AccountProfile{FrameRate: 60},
		userContextID: 10,
		contextID:     "ctx-old",
		chromeCtxID:   "chrome-old",
	}
	for range 2 {
		unboost, err := workerOld.boostFrames(ctx)
		if err != nil {
			t.Fatalf("workerOld boostFrames: %v", err)
		}
		unboost()
	}

	workerNew := &Worker{
		host:          host,
		client:        client,
		options:       Options{Headless: true, SharedBrowser: true},
		profile:       AccountProfile{FrameRate: 60},
		userContextID: 10,
		contextID:     "ctx-new",
		chromeCtxID:   "chrome-new",
	}
	t.Cleanup(func() {
		host.frameMu.Lock()
		workerOld.frameClosed = true
		workerNew.frameClosed = true
		workerOld.stopIdleRenderLocked()
		workerNew.stopIdleRenderLocked()
		host.frameMu.Unlock()
	})
	unboostNew, err := workerNew.boostFrames(ctx)
	if err != nil {
		t.Fatalf("workerNew boostFrames: %v", err)
	}
	unboostNew()

	mu.Lock()
	defer mu.Unlock()
	if len(evalExprs) != 3 {
		t.Fatalf("预期 3 次图层恢复 IPC（无即时降帧 IPC），实际 %d", len(evalExprs))
	}
	if !strings.Contains(evalExprs[2], `"ctx-new"`) || !strings.Contains(evalExprs[2], `raf_div_10", "1"`) || !strings.Contains(evalExprs[2], "renderLayers = true") {
		t.Fatalf("新 Worker 首轮 boostFrames 表达式异常: %s", evalExprs[2])
	}
	for _, expr := range evalExprs {
		if strings.Contains(expr, "frame-rate-divisor") {
			t.Fatalf("不应修改 frame-rate-divisor: %s", expr)
		}
	}
}
