package camoufoxnative

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// idleRenderSuspendDelay 为无头 Worker 彻底空闲（无界面提帧且无活跃受保护请求）后关闭图层光栅化的等待时长。
// 期间及暂停后均绝不修改 gfx.display.frame-rate-divisor / raf_div / idle_throttle_ms，始终保持原生 60Hz 前台节律。
var idleRenderSuspendDelay = 30 * time.Second

// keepFullRefreshRateExpr 构造单次 Chrome 表达式：
//   - 绝不修改 gfx.display.frame-rate-divisor，保持原生 60Hz vsync 与 rAF 节律；
//   - active == true 时确保容器 raf_div=1、idle_throttle_ms=0 并恢复目标窗口当前标签页 renderLayers = true；
//   - active == false 时仅关闭目标窗口标签页的 renderLayers = false 降低空载 SWGL CPU。
func keepFullRefreshRateExpr(ucid uint32, contextID string, active bool) string {
	var b strings.Builder
	b.WriteString("(() => {\n")
	if active {
		b.WriteString("  const def = Services.prefs.getDefaultBranch(\"roverfox.s.\");\n")
		if ucid > 0 {
			fmt.Fprintf(&b, "  def.setStringPref(\"raf_div_%d\", \"1\");\n", ucid)
		}
		fmt.Fprintf(&b, "  def.setStringPref(\"idle_throttle_ms_%d\", \"0\");\n", ucid)
	}
	if contextID != "" {
		if active {
			fmt.Fprintf(&b, `  try {
    const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
    for (const win of Services.wm.getEnumerator("navigator:browser")) {
      const tab = win.gBrowser?.tabs.find(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q);
      if (tab) {
        if (win.gBrowser.selectedBrowser) win.gBrowser.selectedBrowser.renderLayers = true;
        break;
      }
    }
  } catch {}
`, contextID)
		} else {
			fmt.Fprintf(&b, `  try {
    const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
    for (const win of Services.wm.getEnumerator("navigator:browser")) {
      const found = win.gBrowser?.tabs.some(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q);
      if (found) {
        for (const tab of win.gBrowser.tabs) {
          if (tab.linkedBrowser) tab.linkedBrowser.renderLayers = false;
        }
        break;
      }
    }
  } catch {}
`, contextID)
		}
	} else if active {
		b.WriteString("  if (typeof gBrowser !== 'undefined' && gBrowser.selectedBrowser) gBrowser.selectedBrowser.renderLayers = true;\n")
	} else {
		b.WriteString("  if (typeof gBrowser !== 'undefined') { for (const tab of gBrowser.tabs) { if (tab.linkedBrowser) tab.linkedBrowser.renderLayers = false; } }\n")
	}
	b.WriteString("})()")
	return b.String()
}

func (worker *Worker) renderFrameMutex() *sync.Mutex {
	if worker.host != nil {
		return &worker.host.frameMu
	}
	return &worker.frameMu
}

func (worker *Worker) evalRenderChrome(ctx context.Context, expression string) (map[string]any, error) {
	if worker.evalChrome != nil {
		return worker.evalChrome(ctx, expression)
	}
	if worker.host != nil {
		return worker.host.chromeEvaluate(ctx, expression)
	}
	return worker.chromeEvaluate(ctx, expression)
}

func (worker *Worker) stopIdleRenderLocked() {
	if worker.idleRender != nil {
		worker.idleRender.Stop()
		worker.idleRender = nil
	}
}

func (worker *Worker) renderBoostCountLocked() int {
	if worker.host != nil {
		return worker.workerBoosts
	}
	return worker.frameBoosts
}

func (worker *Worker) renderFrameClosedLocked() bool {
	if worker.frameClosed {
		return true
	}
	return worker.host != nil && worker.host.frameClosed
}

// scheduleIdleRenderLocked 在本 Worker 彻底空闲（无提帧操作且无活跃受保护请求）时安排 idleRenderSuspendDelay 后暂停图层光栅化。
// 调用方须持有 worker.renderFrameMutex()；锁顺序遵循 frameMu -> worker.mu。
func (worker *Worker) scheduleIdleRenderLocked() {
	if !worker.options.Headless || worker.options.liveView || worker.renderFrameClosedLocked() {
		worker.stopIdleRenderLocked()
		return
	}
	if worker.renderBoostCountLocked() > 0 {
		worker.stopIdleRenderLocked()
		return
	}
	worker.mu.Lock()
	active := worker.closed || len(worker.tabs) > 0
	worker.mu.Unlock()
	if active {
		worker.stopIdleRenderLocked()
		return
	}
	if worker.idleRender != nil {
		worker.idleRender.Reset(idleRenderSuspendDelay)
	} else {
		worker.idleRender = time.AfterFunc(idleRenderSuspendDelay, worker.suspendRendering)
	}
}

// maybeScheduleIdleRender 在最后一个活跃受保护请求结束后尝试排期空闲停绘。
func (worker *Worker) maybeScheduleIdleRender() {
	if !worker.options.Headless || worker.options.liveView {
		return
	}
	mu := worker.renderFrameMutex()
	mu.Lock()
	worker.scheduleIdleRenderLocked()
	mu.Unlock()
}

// suspendRendering 在彻底空闲满 idleRenderSuspendDelay 后仅关闭本窗口标签页的 renderLayers，保持原生 60Hz 不变。
func (worker *Worker) suspendRendering() {
	if !worker.options.Headless || worker.options.liveView {
		return
	}
	mu := worker.renderFrameMutex()
	mu.Lock()
	if worker.renderFrameClosedLocked() || worker.renderBoostCountLocked() > 0 {
		mu.Unlock()
		return
	}
	worker.mu.Lock()
	active := worker.closed || len(worker.tabs) > 0
	ctxID := worker.contextID
	worker.mu.Unlock()
	ucid := worker.userContextID
	mu.Unlock()
	if active {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := worker.evalRenderChrome(ctx, keepFullRefreshRateExpr(ucid, ctxID, false)); err != nil {
		slog.Warn("Camoufox 空闲暂停图层绘制失败", "ucid", ucid, "error", err)
	}
}
