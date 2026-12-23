package upstream

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// V5 单帧上限：限制异常上游无限行/无限 data 导致的 OOM（实测整流 17.8KB，留 256x 余量）。
const v5MaxFrameBytes = 4 << 20

// agent_v5_decoder.go 把 V5 generate 的 SSE 事件映射成统一 SOLOEvent，
// 供 streamOptsDec / AggregateDecoderStat 复用（与 V3 同一套下游）。
//
// 事件模型（2026-12-23 实测，见 V5_ANALYSIS.md §6）：
//
//	context_config / tool_schema_snapshot / context_usage / timing_cost  —— 忽略
//	history          携带 session_id（账单键）与 history_id（续轮键）
//	metadata         allowed_tool_names（本实现恒为空：不声明工具）
//	reasoning_delta  思考增量
//	output_text_delta 正文增量
//	token_usage      usage
//	request_completion 终止（status/finish_reason）
//	error            业务错误（4011 等也在流内）
//
// 一期只跑纯文本：一旦出现 tool_call_* 事件即为不合约输入，按错误上报，绝不静默丢。
var ErrAgentV5Truncated = errors.New("agent-v5 stream ended before request_completion")

type AgentV5Decoder struct {
	br      *bufio.Reader
	closer  io.Closer
	pending []*SOLOEvent

	done          bool
	eof           bool
	sawCompletion bool
	hasText       bool
	hasReason     bool
	finishReason  string
	lastSessionID string
	terminalErr   error
}

func NewAgentV5Decoder(r io.Reader) *AgentV5Decoder {
	d := &AgentV5Decoder{br: bufio.NewReaderSize(r, 64*1024)}
	if c, ok := r.(io.Closer); ok {
		d.closer = c
	}
	return d
}

func (d *AgentV5Decoder) Close() error {
	if d.closer != nil {
		return d.closer.Close()
	}
	return nil
}

// Next 返回下一条统一事件；io.EOF 表示结束。
func (d *AgentV5Decoder) Next() (*SOLOEvent, error) {
	for {
		if len(d.pending) > 0 {
			ev := d.pending[0]
			d.pending = d.pending[1:]
			return ev, nil
		}
		if d.terminalErr != nil {
			err := d.terminalErr
			d.terminalErr = nil
			d.done = true
			return nil, err
		}
		if d.done {
			return nil, io.EOF
		}
		name, data, err := d.nextRawEvent()
		if err == io.EOF {
			d.done = true
			d.finalize()
			continue
		}
		if err != nil {
			d.done = true
			return nil, err
		}
		d.handleEvent(name, data)
	}
}

// nextRawEvent 读一帧 SSE（event: / data:），data 可能是多行拼接。
func (d *AgentV5Decoder) nextRawEvent() (string, string, error) {
	if d.eof {
		return "", "", io.EOF
	}
	var event string
	var data strings.Builder
	total := 0
	for {
		// 带上限读一行：避免无换行巨行撑爆内存。
		line, err := d.readLine()
		total += len(line)
		if err != nil && err != io.EOF {
			d.eof = true
			return "", "", err // 空闲超时/断流/行超限等非 EOF 错误必须透传，且保留精确报错
		}
		if total > v5MaxFrameBytes {
			d.eof = true
			return "", "", fmt.Errorf("agent-v5: SSE frame exceeds %d bytes", v5MaxFrameBytes)
		}
		if err == io.EOF && line == "" {
			d.eof = true
			if event != "" || data.Len() > 0 {
				return event, strings.TrimSpace(data.String()), nil
			}
			return "", "", io.EOF
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event != "" || data.Len() > 0 {
				return event, strings.TrimSpace(data.String()), nil
			}
			if err == io.EOF {
				d.eof = true
				return "", "", io.EOF
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
		if err == io.EOF {
			d.eof = true
			return event, strings.TrimSpace(data.String()), nil
		}
	}
}

// readLine 逐块读一行，超过 v5MaxFrameBytes 直接报错。
func (d *AgentV5Decoder) readLine() (string, error) {
	var b strings.Builder
	for {
		chunk, err := d.br.ReadSlice('\n')
		b.Write(chunk)
		if b.Len() > v5MaxFrameBytes {
			return b.String(), fmt.Errorf("agent-v5: SSE line exceeds %d bytes", v5MaxFrameBytes)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return b.String(), err
	}
}

func (d *AgentV5Decoder) handleEvent(event, raw string) {
	if strings.TrimSpace(raw) == "" {
		return
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return // 非 JSON 帧（心跳/注释）忽略
	}
	if event == "" {
		// 无 event: 行时从 JSON 顶层兜底（部分网关只写 data）。
		if t := asString(m["type"]); t != "" {
			event = t
		} else if t := asString(m["event"]); t != "" {
			event = t
		}
	}
	if event == "" {
		// 4011/业务错误可能藏在无 event: 的 JSON 帧里；code:0 / error:"" 等成功哨兵不算错误。
		if code, msg := v5ErrorFields(m); av3ToInt64(code) != 0 || msg != "" {
			event = "error"
		}
	}
	switch event {
	case "output_text_delta":
		delta := asString(m["delta"])
		if delta == "" {
			delta = asString(m["text"])
		}
		if delta == "" {
			return
		}
		d.hasText = true
		d.pending = append(d.pending, &SOLOEvent{Event: "output", Response: delta})
	case "reasoning_delta":
		delta := asString(m["delta"])
		if delta == "" {
			delta = asString(m["text"])
		}
		if delta == "" {
			return
		}
		d.hasReason = true
		d.pending = append(d.pending, &SOLOEvent{Event: "output", Reasoning: delta})
	case "history":
		// history 帧自带会话键：V5 的账单聚合键就是 session_id；两帧相同只发一次。
		h, _ := m["history"].(map[string]any)
		if h == nil {
			h = m
		}
		if sid := asString(h["session_id"]); sid != "" && sid != d.lastSessionID {
			d.lastSessionID = sid
			d.pending = append(d.pending, &SOLOEvent{Event: "metadata", SessionID: sid})
		}
	case "token_usage":
		if u, ok := v5Usage(m); ok {
			d.pending = append(d.pending, &SOLOEvent{Event: "token_usage", Usage: u})
		}
	case "request_completion":
		d.sawCompletion = true
		status := strings.ToLower(asString(m["status"]))
		fr := strings.ToLower(asString(m["finish_reason"]))
		// finish_reason 明确失败态时就算 status=completed 也要报错（避免把拒绝当正常回答）。
		if status != "" && status != "completed" && status != "success" {
			code, msg := v5ErrorFields(m)
			if msg == "" {
				msg = "agent-v5 request_completion status=" + status
			}
			d.emitError(code, msg)
			return
		}
		switch fr {
		case "", "stop", "end_turn":
			fr = "stop"
		case "length":
			fr = "length"
		default:
			// tool_calls / error / cancelled / content_filter 等一律视为协议外终止，
			// 转成错误让 attempt 换号/兜底，而不是谎报 stop。
			code, msg := v5ErrorFields(m)
			if msg == "" {
				msg = "agent-v5 request_completion finish_reason=" + fr
			}
			d.emitError(code, msg)
			return
		}
		d.finishReason = fr
		d.pending = append(d.pending, &SOLOEvent{Event: "done", FinishReason: fr})
		d.done = true
	case "error":
		code, msg := v5ErrorFields(m)
		d.emitError(code, msg)
	default:
		if strings.HasPrefix(event, "tool_call") || event == "arguments_delta" ||
			event == "function_call" || event == "tool_use" {
			d.emitError(0, "agent-v5: unexpected tool_call event in text-only request")
		}
	}
}

// v5ErrorFields 兼容顶层 code/message、嵌套 error{code,message} 与 error_code/error_message。
func v5ErrorFields(m map[string]any) (any, string) {
	code := m["code"]
	if code == nil {
		code = m["error_code"]
	}
	msg := asString(m["message"])
	if msg == "" {
		msg = asString(m["error_message"])
	}
	if sub, ok := m["error"].(map[string]any); ok {
		if code == nil {
			code = sub["code"]
		}
		if msg == "" {
			msg = asString(sub["message"])
		}
	}
	if msg == "" && m["error"] != nil {
		msg = asString(m["error"])
	}
	return code, msg
}

func (d *AgentV5Decoder) emitError(code any, msg string) {
	d.pending = append(d.pending, &SOLOEvent{
		Event:        "error",
		ErrorCode:    av3ToInt64(code),
		ErrorMessage: msg,
	})
	d.done = true
}

// finalize 流在没有 request_completion 的情况下结束：有正文按截断、无正文按空流。
func (d *AgentV5Decoder) finalize() {
	if d.sawCompletion {
		return
	}
	if d.hasText || d.hasReason {
		d.terminalErr = ErrAgentV5Truncated
		return
	}
	d.terminalErr = ErrEmptyStream
}

// v5Usage 把 V5 的 usage 字段映射成下游沿用的一组键（与 V3 同口径）。
func v5Usage(src map[string]any) (map[string]any, bool) {
	// 兼容 usage/token_usage 嵌套对象。
	if nested, ok := src["usage"].(map[string]any); ok {
		return v5Usage(nested)
	}
	if nested, ok := src["token_usage"].(map[string]any); ok {
		return v5Usage(nested)
	}
	keys := []string{
		"prompt_tokens", "completion_tokens", "total_tokens", "reasoning_tokens",
		"cache_creation_input_tokens", "cache_read_input_tokens", "cached_tokens",
		"prompt_cache_hit_tokens", "prompt_cache_miss_tokens",
	}
	out := map[string]any{}
	for _, k := range keys {
		n, ok := av3NonNegInt(src[k]) // 单字段格式异常/负哨兵仅跳过该字段，不丢整条 usage
		if ok {
			out[k] = float64(n)
		}
	}
	if _, ok := out["prompt_tokens"]; !ok {
		if n, ok := av3NonNegInt(src["input_tokens"]); ok {
			out["prompt_tokens"] = float64(n)
		}
	}
	if _, ok := out["completion_tokens"]; !ok {
		if n, ok := av3NonNegInt(src["output_tokens"]); ok {
			out["completion_tokens"] = float64(n)
		}
	}
	return out, len(out) > 0
}
