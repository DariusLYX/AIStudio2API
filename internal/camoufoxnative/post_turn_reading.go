package camoufoxnative

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"slices"
	"time"
)

// 克制版回答后空闲阅读参数（包内变量便于单元测试覆盖，生产环境保持默认低侵入配置）
var (
	// postTurnReadingChance 为普通回答完成后触发空闲阅读的百分比概率（默认 40%，避免每轮机械触发）
	postTurnReadingChance = 40
	// postTurnReadingScrollChance 为触发阅读且页面确实可滚动时执行滚轮动作的百分比概率（其余仅移入阅读区停驻）
	postTurnReadingScrollChance = 55
	// postTurnReadingReturnChance 为执行上滚浏览后进一步暂停并回滚到底部的百分比概率（其余停留在上滚位置不强制弹回）
	postTurnReadingReturnChance = 60
	// postTurnReadingMinDelay / postTurnReadingMaxDelay 为回答完成后等待进入空闲阅读的延迟范围
	postTurnReadingMinDelay = 1500 * time.Millisecond
	postTurnReadingMaxDelay = 4000 * time.Millisecond
	// postTurnReadingPauseMin / postTurnReadingPauseMax 为上滚与回滚之间的无锁阅读停顿范围
	postTurnReadingPauseMin = 350 * time.Millisecond
	postTurnReadingPauseMax = 900 * time.Millisecond
	// postTurnReadingStepTimeout 为单步阅读动作（移鼠标或单次滚轮）的 BiDi 超时上限
	postTurnReadingStepTimeout = 2500 * time.Millisecond
)

// readingAreaTargetFunction 查找最后一个可见对话轮次在视口内的可见区域与垂直滚动容器信息；
// 不调用 scrollIntoView，避免在真人滚轮前产生合成滚动跳变。
const readingAreaTargetFunction = `() => {
  const turns = [...document.querySelectorAll('ms-chat-turn')].filter(node =>
    node.checkVisibility({visibilityProperty: true})
  );
  if (turns.length === 0) return '';
  const item = turns[turns.length - 1];
  const box = item.getBoundingClientRect();
  const vw = window.innerWidth || Math.ceil(box.right);
  const vh = window.innerHeight || Math.ceil(box.bottom);
  const left = Math.max(0, box.left);
  const top = Math.max(0, box.top);
  const right = Math.min(vw, box.right);
  const bottom = Math.min(vh, box.bottom);
  const width = Math.max(0, right - left);
  const height = Math.max(0, bottom - top);
  if (width < 40 || height < 24) return '';
  let scroller = null;
  for (let el = item.parentElement; el; el = el.parentElement) {
    const style = getComputedStyle(el);
    const overflowY = style ? style.overflowY : '';
    if ((overflowY === 'auto' || overflowY === 'scroll' || overflowY === 'overlay') && el.scrollHeight > el.clientHeight + 24) {
      scroller = el;
      break;
    }
  }
  if (!scroller && document.scrollingElement && document.scrollingElement.scrollHeight > document.scrollingElement.clientHeight + 24) {
    scroller = document.scrollingElement;
  }
  const maxScroll = scroller ? Math.max(0, scroller.scrollHeight - scroller.clientHeight) : 0;
  const scrollTop = scroller ? Math.max(0, scroller.scrollTop) : 0;
  return JSON.stringify({
    left, top, width, height, vw, vh,
    scrollable: maxScroll >= 80,
    scrollTop,
    maxScroll
  });
}`

type readingTarget struct {
	pointerRect
	Scrollable bool    `json:"scrollable"`
	ScrollTop  float64 `json:"scrollTop"`
	MaxScroll  float64 `json:"maxScroll"`
}

type postTurnReadingPlan struct {
	MoveDuration int
	FirstDeltaY  int
	FirstDur     int
	Pause        time.Duration
	SecondDeltaY int
	SecondDur    int
}

func randomDurationBetween(minD, maxD time.Duration, intN func(int) int) time.Duration {
	if maxD <= minD {
		return minD
	}
	spanMs := int((maxD - minD) / time.Millisecond)
	if spanMs <= 0 {
		return minD
	}
	return minD + time.Duration(intN(spanMs+1))*time.Millisecond
}

// planPostTurnReading 按克制分布规划一次空闲阅读动作：
//   - 始终先沿账户 PointerStyle 移入最新对话可见阅读区；
//   - 仅在页面确实存在溢出可滚动高度且当前有足够上滚余量时，按概率执行单次轻滚（悬停不滚 / 上滚停留 / 上滚暂停后轻回滚）。
func planPostTurnReading(target readingTarget, intN func(int) int) postTurnReadingPlan {
	plan := postTurnReadingPlan{
		MoveDuration: 160 + intN(140),
	}
	if !target.Scrollable || target.ScrollTop < 60 {
		return plan
	}
	if intN(100) >= postTurnReadingScrollChance {
		return plan
	}
	maxUp := int(target.ScrollTop)
	wantUp := 80 + intN(150)
	if wantUp > maxUp {
		wantUp = maxUp
	}
	if wantUp < 40 {
		return plan
	}
	plan.FirstDeltaY = -wantUp
	plan.FirstDur = 100 + intN(70)
	if intN(100) < postTurnReadingReturnChance {
		plan.Pause = randomDurationBetween(postTurnReadingPauseMin, postTurnReadingPauseMax, intN)
		plan.SecondDeltaY = wantUp + 10 + intN(30)
		plan.SecondDur = 100 + intN(70)
	}
	return plan
}

// maybeSchedulePostTurnReading 在普通对话成功结束后按克制概率异步安排一次阅读浏览。
// 跳过 liveView 人工交互会话、函数调用预留期与异常脏标签页，对本轮响应返回零阻塞。
func (worker *Worker) maybeSchedulePostTurnReading(tab *chatTab, expectedContents []json.RawMessage) {
	if tab == nil || len(expectedContents) == 0 || worker.options.liveView {
		return
	}
	if postTurnReadingChance <= 0 || rand.IntN(100) >= postTurnReadingChance {
		return
	}
	delay := randomDurationBetween(postTurnReadingMinDelay, postTurnReadingMaxDelay, rand.IntN)
	go worker.runPostTurnReading(tab, expectedContents, delay)
}

func sameContentsSlice(current, expected []json.RawMessage) bool {
	if len(current) == 0 || len(current) != len(expected) {
		return false
	}
	return &current[0] == &expected[0]
}

// isTabIdleForReading 检查标签页在当前时刻是否仍适合执行空闲阅读；调用方须持有 inputMu。
func (worker *Worker) isTabIdleForReading(tab *chatTab, expectedContents []json.RawMessage) (*bidiClient, bool) {
	if worker.inputWaiterCount().Load() > 0 {
		return nil, false
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.closed || worker.client == nil || !slices.Contains(worker.chats, tab) {
		return nil, false
	}
	if use := worker.tabs[tab.contextID]; use != nil && use.retired {
		return nil, false
	}
	if tab.busy || tab.resetting || tab.dirty || !tab.awaitingFunctionUntil.IsZero() {
		return nil, false
	}
	if worker.selected != tab.contextID || !sameContentsSlice(tab.contents, expectedContents) {
		return nil, false
	}
	if worker.inputWaiterCount().Load() > 0 {
		return nil, false
	}
	return worker.client, true
}

func (worker *Worker) runPostTurnReading(tab *chatTab, expectedContents []json.RawMessage, delay time.Duration) {
	if delay > 0 {
		timer := time.NewTimer(delay)
		<-timer.C
		timer.Stop()
	}
	plan, x, y, ok := worker.runPostTurnReadingFirstStep(tab, expectedContents)
	if !ok || plan.SecondDeltaY == 0 {
		return
	}
	if plan.Pause > 0 {
		timer := time.NewTimer(plan.Pause)
		<-timer.C
		timer.Stop()
	}
	worker.runPostTurnReadingSecondStep(tab, expectedContents, x, y, plan.SecondDeltaY, plan.SecondDur)
}

// runPostTurnReadingFirstStep 仅在瞬时无争用时取得 inputMu，完成目标定位、移入阅读区与可选首次轻滚后立刻释锁。
// 跨锁顺序严格遵循 inputMu → frameMu / host.frameMu → mu。
func (worker *Worker) runPostTurnReadingFirstStep(tab *chatTab, expectedContents []json.RawMessage) (postTurnReadingPlan, int, int, bool) {
	if worker.inputWaiterCount().Load() > 0 {
		return postTurnReadingPlan{}, 0, 0, false
	}
	if !worker.inputMutex().TryLock() {
		return postTurnReadingPlan{}, 0, 0, false
	}
	defer worker.unlockInput()

	client, ok := worker.isTabIdleForReading(tab, expectedContents)
	if !ok {
		return postTurnReadingPlan{}, 0, 0, false
	}

	ctx, cancel := context.WithTimeout(context.Background(), postTurnReadingStepTimeout)
	defer cancel()
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return postTurnReadingPlan{}, 0, 0, false
	}
	// defer LIFO：unboost() 在 unlockInput() 之前执行，确保符合 inputMu → frameMu 锁序
	defer unboost()

	located, err := client.callFunctionString(ctx, tab.contextID, readingAreaTargetFunction)
	if err != nil || located == "" || worker.inputWaiterCount().Load() > 0 {
		return postTurnReadingPlan{}, 0, 0, false
	}
	var target readingTarget
	if err := json.Unmarshal([]byte(located), &target); err != nil || target.Width < 40 || target.Height < 24 {
		return postTurnReadingPlan{}, 0, 0, false
	}

	plan := planPostTurnReading(target, rand.IntN)
	if err := client.pointerToRect(ctx, tab.contextID, target.pointerRect, false, false, plan.MoveDuration); err != nil {
		return postTurnReadingPlan{}, 0, 0, false
	}
	worker.mu.Lock()
	tab.runHovered = false
	worker.mu.Unlock()

	pos, hasPos := client.lastPointer(tab.contextID)
	if !hasPos || plan.FirstDeltaY == 0 || worker.inputWaiterCount().Load() > 0 {
		return postTurnReadingPlan{}, 0, 0, false
	}
	if err := client.scrollWheel(ctx, tab.contextID, pos.X, pos.Y, plan.FirstDeltaY, plan.FirstDur); err != nil {
		return postTurnReadingPlan{}, 0, 0, false
	}
	return plan, pos.X, pos.Y, true
}

// runPostTurnReadingSecondStep 在无锁阅读停顿结束后再次瞬时尝试获取 inputMu，若标签页仍完全空闲则轻滚回底部。
func (worker *Worker) runPostTurnReadingSecondStep(tab *chatTab, expectedContents []json.RawMessage, x, y, deltaY, duration int) {
	if worker.inputWaiterCount().Load() > 0 {
		return
	}
	if !worker.inputMutex().TryLock() {
		return
	}
	defer worker.unlockInput()

	client, ok := worker.isTabIdleForReading(tab, expectedContents)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), postTurnReadingStepTimeout)
	defer cancel()
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return
	}
	defer unboost()

	_ = client.scrollWheel(ctx, tab.contextID, x, y, deltaY, duration)
}

func (client *bidiClient) scrollWheel(ctx context.Context, contextID string, x, y, deltaY, duration int) error {
	_, err := client.command(ctx, "input.performActions", map[string]any{
		"context": contextID,
		"actions": []map[string]any{{
			"type": "wheel",
			"id":   "wheel",
			"actions": []map[string]any{
				{"type": "scroll", "x": x, "y": y, "deltaX": 0, "deltaY": deltaY, "duration": duration},
			},
		}},
	})
	return err
}
