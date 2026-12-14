package camoufoxnative

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIdleRenderSuspensionKeeps60HzAndRespectsActiveRequests(t *testing.T) {
	prevDelay := idleRenderSuspendDelay
	idleRenderSuspendDelay = 40 * time.Millisecond
	t.Cleanup(func() { idleRenderSuspendDelay = prevDelay })

	var mu sync.Mutex
	var exprs []string
	suspended := make(chan struct{}, 4)

	worker := &Worker{
		options:   Options{Headless: true},
		contextID: "tab-1",
		tabs:      make(map[string]*tabUse),
		evalChrome: func(_ context.Context, expression string) (map[string]any, error) {
			mu.Lock()
			exprs = append(exprs, expression)
			mu.Unlock()
			if strings.Contains(expression, "renderLayers = false") {
				select {
				case suspended <- struct{}{}:
				default:
				}
			}
			return map[string]any{}, nil
		},
	}
	worker.frameMu.Lock()
	worker.scheduleIdleRenderLocked()
	worker.frameMu.Unlock()
	t.Cleanup(func() {
		worker.stopFrameTimers()
	})

	// 1. 彻底空闲后自动暂停图层绘制，且绝不触碰 frame-rate-divisor
	select {
	case <-suspended:
	case <-time.After(time.Second):
		t.Fatal("等待空闲暂停图层绘制超时")
	}

	mu.Lock()
	if len(exprs) != 1 || !strings.Contains(exprs[0], "renderLayers = false") {
		t.Fatalf("期望仅执行暂停绘制表达式，实际 %v", exprs)
	}
	for _, e := range exprs {
		if strings.Contains(e, "frame-rate-divisor") {
			t.Fatalf("防风控约束违反：不应修改 frame-rate-divisor: %s", e)
		}
	}
	mu.Unlock()

	// 2. 界面操作进入 boostFrames 时立刻恢复 renderLayers = true
	unboost, err := worker.boostFrames(context.Background())
	if err != nil {
		t.Fatalf("boostFrames 失败: %v", err)
	}
	mu.Lock()
	if len(exprs) != 2 || !strings.Contains(exprs[1], "renderLayers = true") {
		t.Fatalf("期望恢复图层绘制表达式，实际 %v", exprs)
	}
	if strings.Contains(exprs[1], "frame-rate-divisor") {
		t.Fatalf("boostFrames 不应修改 frame-rate-divisor: %s", exprs[1])
	}
	mu.Unlock()

	// 3. 活跃流式请求进行中，即使 unboost 已调用并超过 idleRenderSuspendDelay，也不得暂停图层绘制
	worker.mu.Lock()
	worker.useTab("tab-1")
	worker.mu.Unlock()
	unboost()

	select {
	case <-suspended:
		t.Fatal("活跃请求进行中不应暂停图层绘制")
	case <-time.After(120 * time.Millisecond):
	}

	// 4. 最后一个活跃请求结束后，等待 idleRenderSuspendDelay 后重新暂停图层绘制
	worker.finishRequest("tab-1")
	select {
	case <-suspended:
	case <-time.After(time.Second):
		t.Fatal("活跃请求结束后等待空闲暂停图层绘制超时")
	}

	// 5. 多标签页切换（selectTab）时，选中目标标签页的表达式显式确保其 renderLayers = true
	if err := worker.selectTab(context.Background(), "tab-2"); err != nil {
		t.Fatalf("selectTab 失败: %v", err)
	}
	mu.Lock()
	lastExpr := exprs[len(exprs)-1]
	mu.Unlock()
	if !strings.Contains(lastExpr, `"tab-2"`) || !strings.Contains(lastExpr, "renderLayers = true") {
		t.Fatalf("期望 selectTab 显式开启目标标签页 renderLayers，实际表达式: %s", lastExpr)
	}
}

func TestIdleRenderSuspensionSharedHostKeeps60Hz(t *testing.T) {
	prevDelay := idleRenderSuspendDelay
	idleRenderSuspendDelay = 40 * time.Millisecond
	t.Cleanup(func() { idleRenderSuspendDelay = prevDelay })

	var mu sync.Mutex
	var exprs []string
	suspended := make(chan struct{}, 4)

	host := &browserHost{idleDivisor: 60}
	worker := &Worker{
		host:          host,
		userContextID: 12,
		contextID:     "shared-tab-1",
		options:       Options{Headless: true, SharedBrowser: true},
		tabs:          make(map[string]*tabUse),
		evalChrome: func(_ context.Context, expression string) (map[string]any, error) {
			mu.Lock()
			exprs = append(exprs, expression)
			mu.Unlock()
			if strings.Contains(expression, "renderLayers = false") {
				select {
				case suspended <- struct{}{}:
				default:
				}
			}
			return map[string]any{}, nil
		},
	}
	t.Cleanup(func() {
		host.frameMu.Lock()
		worker.frameClosed = true
		worker.stopIdleRenderLocked()
		host.frameMu.Unlock()
	})

	unboost, err := worker.boostFrames(context.Background())
	if err != nil {
		t.Fatalf("shared boostFrames 失败: %v", err)
	}
	unboost()

	select {
	case <-suspended:
	case <-time.After(time.Second):
		t.Fatal("共享宿主空闲后未在期望时长内暂停 renderLayers")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(exprs) != 2 {
		t.Fatalf("期望 2 次 chrome 求值（唤醒 + 空闲暂停），实际 %d 次: %v", len(exprs), exprs)
	}
	for _, e := range exprs {
		if strings.Contains(e, "frame-rate-divisor") {
			t.Fatalf("共享宿主防风控约束违反：不应修改 frame-rate-divisor: %s", e)
		}
		if strings.Contains(e, `raf_div_12", "60"`) || strings.Contains(e, `idle_throttle_ms_12", "500"`) {
			t.Fatalf("共享宿主空闲后不应降低容器刷新分频或开启布局节流: %s", e)
		}
	}
	if !strings.Contains(exprs[0], `raf_div_12", "1"`) || !strings.Contains(exprs[0], "renderLayers = true") {
		t.Fatalf("共享宿主唤醒表达式异常: %s", exprs[0])
	}
	if !strings.Contains(exprs[1], `"shared-tab-1"`) || !strings.Contains(exprs[1], "renderLayers = false") {
		t.Fatalf("共享宿主暂停表达式异常: %s", exprs[1])
	}
}
