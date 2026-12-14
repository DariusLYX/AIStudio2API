package camoufoxnative

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

// visibleContentText 提取 wire 轮次中的可见文本（跳过 part[12] 思考块）并无空格拼接，
// 使流式分块回复与客户端回传的合并后单段文本能够精确匹配。
func visibleContentText(content json.RawMessage) string {
	fields, ok := jsonscan.SplitArray(content)
	if !ok || len(fields) == 0 {
		return ""
	}
	rawParts, ok := jsonscan.SplitArray(fields[0])
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, rawPart := range rawParts {
		part, ok := jsonscan.SplitArray(rawPart)
		if !ok || len(part) <= 1 || bytes.Equal(part[1], []byte("null")) {
			continue
		}
		// part[12] 非空/非 null/非 false/非 0 时为模型思考块，回传历史通常不含思考过程
		if len(part) > 12 && !isEmptyJSONField(part[12]) {
			continue
		}
		var text string
		if json.Unmarshal(part[1], &text) == nil {
			if text = strings.ReplaceAll(text, "\x00", ""); text != "" {
				b.WriteString(text)
			}
		}
	}
	return b.String()
}

func isEmptyJSONField(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 ||
		bytes.Equal(trimmed, []byte("null")) ||
		bytes.Equal(trimmed, []byte("false")) ||
		bytes.Equal(trimmed, []byte("0"))
}

// nonTextTurnParts 提取轮次中除文本（part[1]）、思考标记（part[12]）与思考签名（part[14]）外的非文本 Part
// （如内联媒体 part[2]、Drive 文件 part[5]、外部媒体 part[6]、函数调用 part[10]、函数结果 part[11]）。
func nonTextTurnParts(content json.RawMessage) []json.RawMessage {
	fields, ok := jsonscan.SplitArray(content)
	if !ok || len(fields) == 0 {
		return nil
	}
	rawParts, ok := jsonscan.SplitArray(fields[0])
	if !ok {
		return nil
	}
	var result []json.RawMessage
	for _, rawPart := range rawParts {
		part, ok := jsonscan.SplitArray(rawPart)
		if !ok {
			result = append(result, bytes.TrimSpace(rawPart))
			continue
		}
		// 跳过纯思考块（part[12] 为真且无非文本负载）
		isThought := len(part) > 12 && !isEmptyJSONField(part[12])
		hasPayload := false
		cleaned := make([]json.RawMessage, len(part))
		for i, elem := range part {
			if i == 1 || i == 12 || i == 14 {
				cleaned[i] = json.RawMessage("null")
				continue
			}
			trimmed := bytes.TrimSpace(elem)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				cleaned[i] = json.RawMessage("null")
				continue
			}
			cleaned[i] = trimmed
			hasPayload = true
		}
		if !hasPayload || (isThought && !hasNonThoughtPayload(cleaned)) {
			continue
		}
		for len(cleaned) > 0 && bytes.Equal(cleaned[len(cleaned)-1], []byte("null")) {
			cleaned = cleaned[:len(cleaned)-1]
		}
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, elem := range cleaned {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(elem)
		}
		buf.WriteByte(']')
		result = append(result, buf.Bytes())
	}
	return result
}

func hasNonThoughtPayload(cleaned []json.RawMessage) bool {
	for _, elem := range cleaned {
		if !bytes.Equal(elem, []byte("null")) {
			return true
		}
	}
	return false
}

// sameTurnContent 判断两个 wire 轮次在语义上是否一致：角色、可见文本拼接结果及非文本 Part 序列均一致。
func sameTurnContent(left, right json.RawMessage) bool {
	if bytes.Equal(left, right) {
		return true
	}
	if contentRole(left) != contentRole(right) {
		return false
	}
	if visibleContentText(left) != visibleContentText(right) {
		return false
	}
	leftParts := nonTextTurnParts(left)
	rightParts := nonTextTurnParts(right)
	if len(leftParts) != len(rightParts) {
		return false
	}
	for i := range leftParts {
		if !bytes.Equal(leftParts[i], rightParts[i]) {
			return false
		}
	}
	return true
}

func sameTurnSequence(left, right []json.RawMessage) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !sameTurnContent(left[i], right[i]) {
			return false
		}
	}
	return true
}

// nextTabAction 结合标签页上一轮对话所使用的模型与轮次内容，决定本轮原地续聊、Rerun 或新开对话。
// 切换模型时即使内容相同也返回 chatNew，避免在旧模型对话上误触 Rerun。
func nextTabAction(tabModel string, previous []json.RawMessage, model string, contents []json.RawMessage) chatAction {
	if previous == nil {
		return chatContinue
	}
	tabModel = fullModelName(strings.TrimSpace(tabModel))
	model = fullModelName(strings.TrimSpace(model))
	if tabModel != "" && model != "" && tabModel != model {
		return chatNew
	}
	return nextChatAction(previous, contents)
}

// selectTabInPool 按优先级从标签页池中挑选空闲标签页：
//  1. matched：健康（非 busy / 非 dirty / 不在函数结果预留期）且可原地续聊或 Rerun 当前对话的标签页；
//  2. empty：健康空白页（优先同模型页面）；
//  3. fallback：其余空闲页（优先同模型），供 startTurn 自愈清空后复用。
func selectTabInPool(chats []*chatTab, model string, contents []json.RawMessage) *chatTab {
	now := time.Now()
	model = fullModelName(strings.TrimSpace(model))
	var matched, emptySame, empty, fallbackSame, fallback *chatTab
	for _, tab := range chats {
		if tab.busy || now.Before(tab.awaitingFunctionUntil) {
			continue
		}
		sameModel := model != "" && (tab.model == model || tab.chatModel == model)
		if !tab.dirty && len(tab.contents) > 0 {
			action := nextTabAction(tab.effectiveChatModel(), tab.contents, model, contents)
			if (action == chatContinue || action == chatRerun) && matched == nil {
				matched = tab
			}
		}
		if !tab.dirty && !tab.unsent && len(tab.contents) == 0 {
			if sameModel && emptySame == nil {
				emptySame = tab
			}
			if empty == nil {
				empty = tab
			}
		}
		if sameModel && fallbackSame == nil {
			fallbackSame = tab
		}
		if fallback == nil {
			fallback = tab
		}
	}
	if matched != nil {
		return matched
	}
	if emptySame != nil {
		return emptySame
	}
	if empty != nil {
		return empty
	}
	if fallbackSame != nil {
		return fallbackSame
	}
	return fallback
}

func (tab *chatTab) effectiveChatModel() string {
	if tab.chatModel != "" {
		return tab.chatModel
	}
	return tab.model
}

// ContinuesChat 判断本 Worker 是否持有与 (model, contents) 匹配的健康空闲多轮对话标签页，供多号调度保持活跃会话粘性。
func (worker *Worker) ContinuesChat(model string, contents []json.RawMessage) bool {
	if len(contents) == 0 {
		return false
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.closed {
		return false
	}
	for _, tab := range worker.chats {
		if !tab.busy && !tab.dirty && len(tab.contents) > 0 {
			action := nextTabAction(tab.effectiveChatModel(), tab.contents, model, contents)
			if action == chatContinue || action == chatRerun {
				return true
			}
		}
	}
	return false
}
