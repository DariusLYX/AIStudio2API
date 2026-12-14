package camoufoxnative

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func seqIntN(values ...int) func(int) int {
	idx := 0
	return func(n int) int {
		if n <= 0 {
			return 0
		}
		if idx >= len(values) {
			return 0
		}
		v := values[idx]
		idx++
		if v < 0 {
			v = 0
		}
		if v >= n {
			v = n - 1
		}
		return v
	}
}

func TestPlanPostTurnReading(t *testing.T) {
	baseRect := pointerRect{Left: 120, Top: 80, Width: 720, Height: 480, VW: 1280, VH: 800}

	t.Run("短回复不可滚动时仅移入阅读区不滚轮", func(t *testing.T) {
		target := readingTarget{pointerRect: baseRect, Scrollable: false, ScrollTop: 0, MaxScroll: 0}
		plan := planPostTurnReading(target, seqIntN(50, 0, 0, 0))
		if plan.MoveDuration != 210 {
			t.Fatalf("期望 MoveDuration=210，实际 %d", plan.MoveDuration)
		}
		if plan.FirstDeltaY != 0 || plan.SecondDeltaY != 0 {
			t.Fatalf("不可滚动页面不应产生滚轮动作，实际 %+v", plan)
		}
	})

	t.Run("接近顶部无足够上滚余量时不滚轮", func(t *testing.T) {
		target := readingTarget{pointerRect: baseRect, Scrollable: true, ScrollTop: 45, MaxScroll: 300}
		plan := planPostTurnReading(target, seqIntN(20, 0, 0, 0))
		if plan.FirstDeltaY != 0 || plan.SecondDeltaY != 0 {
			t.Fatalf("ScrollTop<60 时不应产生滚轮动作，实际 %+v", plan)
		}
	})

	t.Run("未命中滚轮概率时仅悬停阅读区", func(t *testing.T) {
		target := readingTarget{pointerRect: baseRect, Scrollable: true, ScrollTop: 420, MaxScroll: 420}
		plan := planPostTurnReading(target, seqIntN(30, postTurnReadingScrollChance))
		if plan.FirstDeltaY != 0 || plan.SecondDeltaY != 0 {
			t.Fatalf("未命中滚轮概率时应仅悬停，实际 %+v", plan)
		}
	})

	t.Run("命中上滚但不回滚时停留阅读位置且受ScrollTop钳制", func(t *testing.T) {
		target := readingTarget{pointerRect: baseRect, Scrollable: true, ScrollTop: 110, MaxScroll: 200}
		// move:+10, scrollRoll:10(<55), wantUp:+120(=200->clamped to 110), firstDur:+25(=125), returnRoll:postTurnReadingReturnChance(不回滚)
		plan := planPostTurnReading(target, seqIntN(10, 10, 120, 25, postTurnReadingReturnChance))
		if plan.FirstDeltaY != -110 {
			t.Fatalf("期望 FirstDeltaY 被 ScrollTop 钳制为 -110，实际 %d", plan.FirstDeltaY)
		}
		if plan.FirstDur != 125 {
			t.Fatalf("期望 FirstDur=125，实际 %d", plan.FirstDur)
		}
		if plan.SecondDeltaY != 0 || plan.Pause != 0 {
			t.Fatalf("不回滚分支不应包含回滚动作，实际 %+v", plan)
		}
	})

	t.Run("命中上滚与暂停回滚时带正向余量且停顿落入配置区间", func(t *testing.T) {
		target := readingTarget{pointerRect: baseRect, Scrollable: true, ScrollTop: 500, MaxScroll: 500}
		// move:+40, scrollRoll:5, wantUp:+70(=150), firstDur:+30(=130), returnRoll:10(<60), pause:+100ms, extra:+15(=150+10+15=175), secondDur:+20(=120)
		plan := planPostTurnReading(target, seqIntN(40, 5, 70, 30, 10, 100, 15, 20))
		if plan.FirstDeltaY != -150 || plan.FirstDur != 130 {
			t.Fatalf("首次上滚参数异常: %+v", plan)
		}
		if plan.Pause < postTurnReadingPauseMin || plan.Pause > postTurnReadingPauseMax {
			t.Fatalf("无锁阅读停顿越界: %v", plan.Pause)
		}
		if plan.SecondDeltaY <= -plan.FirstDeltaY {
			t.Fatalf("回滚应带正向余量消除对称性，实际 FirstDeltaY=%d SecondDeltaY=%d", plan.FirstDeltaY, plan.SecondDeltaY)
		}
		if plan.SecondDeltaY != 175 || plan.SecondDur != 120 {
			t.Fatalf("回滚参数异常: %+v", plan)
		}
	})
}

func TestIsTabIdleForReadingGuards(t *testing.T) {
	contentsA := []json.RawMessage{json.RawMessage(`[[[null,"hi"]],"user"]`)}
	contentsB := []json.RawMessage{json.RawMessage(`[[[null,"hi"]],"user"]`)}

	newIdleFixture := func() (*Worker, *chatTab) {
		tab := &chatTab{
			contextID: "ctx-1",
			contents:  contentsA,
		}
		w := &Worker{
			client:   &bidiClient{},
			chats:    []*chatTab{tab},
			tabs:     map[string]*tabUse{},
			selected: "ctx-1",
		}
		return w, tab
	}

	t.Run("满足全部条件时允许空闲阅读", func(t *testing.T) {
		w, tab := newIdleFixture()
		if _, ok := w.isTabIdleForReading(tab, contentsA); !ok {
			t.Fatal("空闲健康选中标签页应允许阅读")
		}
	})

	t.Run("前台有等待者时拒绝", func(t *testing.T) {
		w, tab := newIdleFixture()
		w.inputWaiters.Store(1)
		if _, ok := w.isTabIdleForReading(tab, contentsA); ok {
			t.Fatal("存在前台输入等待者时必须让路")
		}
	})

	t.Run("工具调用预留期内拒绝", func(t *testing.T) {
		w, tab := newIdleFixture()
		tab.awaitingFunctionUntil = time.Now().Add(time.Minute)
		if _, ok := w.isTabIdleForReading(tab, contentsA); ok {
			t.Fatal("函数调用预留期内不应触发空闲阅读")
		}
	})

	t.Run("脏标签页或忙碌或非当前选中页时拒绝", func(t *testing.T) {
		w, tab := newIdleFixture()
		tab.dirty = true
		if _, ok := w.isTabIdleForReading(tab, contentsA); ok {
			t.Fatal("dirty 标签页不应触发空闲阅读")
		}
		tab.dirty = false
		tab.busy = true
		if _, ok := w.isTabIdleForReading(tab, contentsA); ok {
			t.Fatal("busy 标签页不应触发空闲阅读")
		}
		tab.busy = false
		w.selected = "ctx-other"
		if _, ok := w.isTabIdleForReading(tab, contentsA); ok {
			t.Fatal("非当前选中标签页不应触发空闲阅读")
		}
	})

	t.Run("新一轮对话替换contents后旧定时任务立即失效", func(t *testing.T) {
		w, tab := newIdleFixture()
		tab.contents = contentsB
		if _, ok := w.isTabIdleForReading(tab, contentsA); ok {
			t.Fatal("contents 已被新一轮替换时旧阅读任务必须退出")
		}
	})

	t.Run("标签页已退休或已移出chats时拒绝", func(t *testing.T) {
		w, tab := newIdleFixture()
		w.tabs["ctx-1"] = &tabUse{retired: true}
		if _, ok := w.isTabIdleForReading(tab, contentsA); ok {
			t.Fatal("retired 标签页不应触发空闲阅读")
		}
		delete(w.tabs, "ctx-1")
		w.chats = nil
		if _, ok := w.isTabIdleForReading(tab, contentsA); ok {
			t.Fatal("已移出 chats 的标签页不应触发空闲阅读")
		}
	})
}

func TestPostTurnReadingTryLockNeverBlocks(t *testing.T) {
	contents := []json.RawMessage{json.RawMessage(`[[[null,"hi"]],"user"]`)}
	tab := &chatTab{contextID: "ctx-1", contents: contents}
	w := &Worker{
		client:   &bidiClient{},
		chats:    []*chatTab{tab},
		tabs:     map[string]*tabUse{},
		selected: "ctx-1",
	}

	w.inputMu.Lock()
	defer w.inputMu.Unlock()

	done := make(chan bool, 1)
	go func() {
		_, _, _, ok := w.runPostTurnReadingFirstStep(tab, contents)
		done <- ok
	}()

	select {
	case ok := <-done:
		if ok {
			t.Fatal("inputMu 已被占用时应立即放弃而非执行")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("inputMu 被占用时 runPostTurnReadingFirstStep 发生阻塞")
	}
}

func TestReadingAreaTargetDoesNotForceScrollIntoView(t *testing.T) {
	if strings.Contains(readingAreaTargetFunction, "scrollIntoView") {
		t.Fatal("readingAreaTargetFunction 不应调用 scrollIntoView 以免产生合成滚动跳变")
	}
}
