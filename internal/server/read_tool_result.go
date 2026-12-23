package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
)

// read_tool_result.go 出站折叠 + 网关内部回读闭环。
//
// 三个部件：
//   prepareToolResults   入站：把超长 role:"tool" 结果存进 store、替换成首尾折叠版、
//                        按需注入 read_tool_result 工具定义（键含请求级命名空间）。
//   applyToolResultRound 回灌：把一轮内部调用（read_tool_result）的执行结果追加进
//                        messages，供同请求下一轮上游使用。
//   readToolWriter       写出器：正文/推理照常流式下发；内部 read_tool_result 调用
//                        与终态帧（finish_reason/usage/[DONE]）先扣住，等网关判定
//                        是否还要再来一轮。对客户端透明。
//
// 关闭（tool_result.enabled=false）时三者都不参与，行为与旧版逐位一致。

// ToolResultConfig 导出别名：cmd/server 组装配置用（字段未导出类型不能跨包引用）。
type ToolResultConfig = toolResultConfig

// toolResultConfig 折叠与回读策略（配置段 tool_result.*）。
type toolResultConfig struct {
	Enabled               bool
	CompactThresholdBytes int
	HeadBytes             int
	TailBytes             int
	MaxReadRounds         int
	ChunkDefaultChars     int
	ChunkMaxChars         int
	ChunkMaxBytes         int
	StoreMaxEntries       int
	StoreMaxTotalBytes    int64
	StoreMaxSingleBytes   int64
	StoreTTL              time.Duration
}

func (c toolResultConfig) normalize() toolResultConfig {
	if c.CompactThresholdBytes <= 0 {
		c.CompactThresholdBytes = 16000
	}
	if c.HeadBytes <= 0 {
		c.HeadBytes = 8000
	}
	if c.TailBytes < 0 {
		c.TailBytes = 0
	}
	if c.MaxReadRounds <= 0 {
		c.MaxReadRounds = 3
	}
	if c.ChunkDefaultChars <= 0 {
		c.ChunkDefaultChars = defaultChunkMaxChars
	}
	if c.ChunkMaxChars <= 0 {
		c.ChunkMaxChars = 8000
	} else if c.ChunkMaxChars > 64000 {
		c.ChunkMaxChars = 64000
	}
	if c.ChunkMaxBytes <= 0 {
		c.ChunkMaxBytes = defaultChunkMaxBytes
	}
	if c.StoreMaxEntries <= 0 {
		c.StoreMaxEntries = 64
	}
	if c.StoreMaxTotalBytes <= 0 {
		c.StoreMaxTotalBytes = 32 << 20
	}
	if c.StoreMaxSingleBytes <= 0 {
		c.StoreMaxSingleBytes = 4 << 20
	}
	if c.StoreTTL <= 0 {
		c.StoreTTL = 6 * time.Hour
	}
	return c
}

func (c toolResultConfig) storeConfig() toolResultStoreConfig {
	c = c.normalize()
	return toolResultStoreConfig{
		MaxEntries:     c.StoreMaxEntries,
		MaxTotalBytes:  c.StoreMaxTotalBytes,
		MaxSingleBytes: c.StoreMaxSingleBytes,
		TTL:            c.StoreTTL,
	}
}

func readToolResultToolSpec() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": readToolResultName,
			"description": "读取被网关折叠保存的长工具结果片段。当某条 tool 结果里出现" +
				"「工具结果过长已折叠」提示、而你需要中间原文时调用。" +
				"offset 为字符位置（从提示里的下一次 offset 开始），limit 为本次最多返回的字符数。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"result_key":   map[string]any{"type": "string", "description": "折叠提示里给出的回读键（优先使用）"},
					"tool_call_id": map[string]any{"type": "string", "description": "备用：被折叠结果的 tool_call_id"},
					"offset":       map[string]any{"type": "integer", "description": "字符偏移（0 起）"},
					"limit":        map[string]any{"type": "integer", "description": "本次最多返回的字符数，默认 4000"},
				},
			},
		},
	}
}

// toolMessageText 取 role:"tool" 消息的纯文本（字符串或内容块数组）。
func toolMessageText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, item := range x {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch strings.ToLower(fmt.Sprint(m["type"])) {
			case "text", "":
				if s, ok := m["text"].(string); ok {
					b.WriteString(s)
				}
			}
		}
		return b.String()
	}
	return ""
}

// prepareToolResults 折叠超长工具结果并注入 read_tool_result。
// 返回新 body、是否注入、折叠条数、本请求命名空间。folded==0 时 body 原样返回。
func prepareToolResults(body []byte, store *toolResultStore, cfg toolResultConfig) ([]byte, bool, int, string, map[string]string) {
	cfg = cfg.normalize()
	if !cfg.Enabled || store == nil || len(body) == 0 {
		return body, false, 0, "", nil
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, false, 0, "", nil
	}
	msgs, _ := obj["messages"].([]any)
	if len(msgs) == 0 {
		return body, false, 0, "", nil
	}
	ns := newRequestNS()
	folded := 0
	aliases := make(map[string]string, 4)
	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		if role := strings.ToLower(fmt.Sprint(m["role"])); role != "tool" {
			continue
		}
		text := toolMessageText(m["content"])
		if len(text) <= cfg.CompactThresholdBytes {
			continue
		}
		callID := strings.TrimSpace(fmt.Sprint(m["tool_call_id"]))
		if callID == "" {
			callID = shortKey(text)
		}
		resultKey := ns + "-" + shortKey(callID)
		store.Put(resultKey, text)
		aliases[callID] = resultKey
		compacted, _ := compactToolResult(resultKey, text, cfg.HeadBytes, cfg.TailBytes)
		m["content"] = compacted
		folded++
	}
	if folded == 0 {
		return body, false, 0, "", nil
	}
	injected := injectReadToolResult(obj)
	nb, err := json.Marshal(obj)
	if err != nil {
		return body, false, 0, "", nil
	}
	return nb, injected, folded, ns, aliases
}

// injectReadToolResult 把 read_tool_result 追加到 tools（客户端已声明同名则不动）。
func injectReadToolResult(obj map[string]any) bool {
	tools, _ := obj["tools"].([]any)
	for _, ti := range tools {
		t, ok := ti.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := t["function"].(map[string]any)
		if strings.EqualFold(fmt.Sprint(fn["name"]), readToolResultName) {
			return false
		}
	}
	obj["tools"] = append(tools, readToolResultToolSpec())
	return true
}

// dropReadTool 最后一轮收尾：把 read_tool_result 从 tools 摘掉，逼模型给最终答复。
func dropReadTool(obj map[string]any) {
	tools, _ := obj["tools"].([]any)
	if len(tools) == 0 {
		return
	}
	kept := make([]any, 0, len(tools))
	for _, ti := range tools {
		t, ok := ti.(map[string]any)
		if !ok {
			kept = append(kept, ti)
			continue
		}
		fn, _ := t["function"].(map[string]any)
		if strings.EqualFold(fmt.Sprint(fn["name"]), readToolResultName) {
			continue
		}
		kept = append(kept, ti)
	}
	obj["tools"] = kept
}

// partitionReadToolCalls 把调用拆成「网关内部」与「客户端」两组。
func partitionReadToolCalls(calls []map[string]any) (internal, client []map[string]any) {
	for _, c := range calls {
		fn, _ := c["function"].(map[string]any)
		if strings.EqualFold(fmt.Sprint(fn["name"]), readToolResultName) {
			internal = append(internal, c)
		} else {
			client = append(client, c)
		}
	}
	return internal, client
}

// executeReadToolCalls 逐条执行内部回读，返回与 calls 等长的结果文本。
func executeReadToolCalls(store *toolResultStore, cfg toolResultConfig, calls []map[string]any, lastRound bool, aliases map[string]string) []string {
	cfg = cfg.normalize()
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		fn, _ := c["function"].(map[string]any)
		raw, _ := fn["arguments"].(string)
		var args struct {
			ResultKey  string `json:"result_key"`
			ToolCallID string `json:"tool_call_id"`
			Offset     int    `json:"offset"`
			Limit      int    `json:"limit"`
		}
		_ = json.Unmarshal([]byte(raw), &args)
		key := strings.TrimSpace(args.ResultKey)
		if key == "" {
			// 备用：模型只给了 tool_call_id 时，用本请求的别名表映射回 result_key
			// （直接拿 callID 查 store 永远查不到——键含请求命名空间）。
			id := strings.TrimSpace(args.ToolCallID)
			if v, ok := aliases[id]; ok {
				key = v
			} else {
				key = id
			}
		}
		limit := args.Limit
		if limit <= 0 {
			limit = cfg.ChunkDefaultChars
		}
		if limit > cfg.ChunkMaxChars {
			limit = cfg.ChunkMaxChars
		}
		text := store.ReadChunk(key, args.Offset, limit, cfg.ChunkMaxBytes)
		if lastRound {
			text += "\n[这是最后一次回读机会：如果仍需要更多内容，请基于已读到的部分作答，或说明还缺什么。]"
		}
		out = append(out, text)
	}
	return out
}

// applyToolResultRound 把一轮内部调用与结果追加进 messages（OpenAI 消息形状）。
func applyToolResultRound(body []byte, assistantText string, internal []map[string]any, results []string, drop bool) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	msgs, _ := obj["messages"].([]any)
	asst := map[string]any{"role": "assistant"}
	if assistantText != "" {
		asst["content"] = assistantText
	} else {
		asst["content"] = ""
	}
	calls := make([]any, 0, len(internal))
	for _, c := range internal {
		fn, _ := c["function"].(map[string]any)
		calls = append(calls, map[string]any{
			"id":       fmt.Sprint(c["id"]),
			"type":     "function",
			"function": map[string]any{"name": fn["name"], "arguments": fn["arguments"]},
		})
	}
	asst["tool_calls"] = calls
	msgs = append(msgs, asst)
	for i, c := range internal {
		res := ""
		if i < len(results) {
			res = results[i]
		}
		msgs = append(msgs, map[string]any{
			"role":         "tool",
			"tool_call_id": fmt.Sprint(c["id"]),
			"content":      res,
		})
	}
	obj["messages"] = msgs
	if drop {
		dropReadTool(obj)
	}
	return json.Marshal(obj)
}

func logReadRound(rounds int, calls []map[string]any, results []string) {
	names := make([]string, 0, len(calls))
	nbytes := 0
	for i, c := range calls {
		fn, _ := c["function"].(map[string]any)
		names = append(names, fmt.Sprint(fn["name"]))
		if i < len(results) {
			nbytes += len(results[i])
		}
	}
	log.Printf("[read_tool_result] round=%d calls=%v results=%dB", rounds, names, nbytes)
}

// ---------- 写出器 ----------

type pendingToolCall struct {
	id   string
	name string
	args strings.Builder
}

const maxWriterBuffer = 8 << 20 // 8 MiB：异常上游缓冲上限，超过就放弃过滤直通

type readToolWriter struct {
	inner     http.ResponseWriter
	flusher   http.Flusher
	expectSSE bool

	status      int  // WriteHeader 记录的状态（0=未调用）
	headerSent  bool // 已向下游 WriteHeader
	passthrough bool // 错误体直通（不再解析）

	partial []byte
	jsonBuf []byte

	pending   map[int]*pendingToolCall
	text      strings.Builder
	finish    string
	usage     map[string]any
	sawDone   bool
	wroteData bool
	id        string
	model     string
	created   int64

	rounds    int
	maxRounds int
	closed    bool
	wroteAny  bool
}

func newReadToolWriter(w http.ResponseWriter, cfg toolResultConfig, expectSSE bool) *readToolWriter {
	cfg = cfg.normalize()
	fl, _ := w.(http.Flusher)
	return &readToolWriter{
		inner:     w,
		flusher:   fl,
		expectSSE: expectSSE,
		pending:   make(map[int]*pendingToolCall),
		maxRounds: cfg.MaxReadRounds,
	}
}

// Header 直接透传下游头（Content-Type/Cache-Control 等不能丢）。
func (w *readToolWriter) Header() http.Header { return w.inner.Header() }

// WriteHeader 只记录状态，不立即下发：多轮回读/换号重试会重复调用，
// 过早写死状态与 Content-Length 会把第二轮的响应截断。真正下发见 flushHeader。
func (w *readToolWriter) WriteHeader(status int) {
	if w.status != 0 || w.headerSent {
		return
	}
	w.status = status
	if status >= 400 {
		w.passthrough = true
		w.flushHeader(status)
	}
}

// flushHeader 首次真正向客户端写字节时下发状态码。
func (w *readToolWriter) flushHeader(status int) {
	if w.headerSent {
		return
	}
	w.headerSent = true
	w.inner.WriteHeader(status)
}

// Flush 只有已经下发过头时才真正 flush：net/http 的 Flush 会隐式写 200 与当前响应头，
// 在延迟下发的设计里提前 flush 等于把状态码/Content-Length 锁死。
func (w *readToolWriter) Flush() {
	if !w.headerSent {
		return
	}
	if w.flusher != nil {
		w.flusher.Flush()
	}
}

// dataCommitted 供 handler 换号判定：正文数据帧是否已下发。
func (w *readToolWriter) dataCommitted() bool { return w.headerSent || w.wroteData }

func (w *readToolWriter) Write(p []byte) (int, error) {
	if w.passthrough {
		if !w.headerSent {
			st := w.status
			if st == 0 {
				st = http.StatusOK
			}
			w.flushHeader(st)
		}
		return w.inner.Write(p)
	}
	if !w.expectSSE {
		if len(w.jsonBuf)+len(p) > maxWriterBuffer {
			w.passthrough = true
			return w.inner.Write(append(w.jsonBuf, p...))
		}
		w.jsonBuf = append(w.jsonBuf, p...)
		return len(p), nil
	}
	if !w.wroteAny {
		w.wroteAny = true
		// 首次写若是 JSON 错误体（流式请求走到错误路径），直接透传，别当帧解析。
		if t := bytes.TrimSpace(p); len(t) > 0 && t[0] == '{' {
			w.passthrough = true
			if !w.headerSent {
				st := w.status
				if st == 0 {
					st = http.StatusOK
				}
				w.flushHeader(st)
			}
			return w.inner.Write(p)
		}
	}
	w.partial = append(w.partial, p...)
	if len(w.partial) > maxWriterBuffer {
		w.passthrough = true
		w.ensureHeader()
		prev := len(w.partial) - len(p)
		n, err := w.inner.Write(w.partial)
		w.partial = nil
		if n > prev {
			n -= prev
		} else {
			n = 0
		}
		if n > len(p) {
			n = len(p)
		}
		return n, err
	}
	w.drainFrames()
	return len(p), nil
}

// ensureHeader 在首次真正写字节前下发已记录的状态码（缺省 200）。
func (w *readToolWriter) ensureHeader() {
	if w.headerSent {
		return
	}
	st := w.status
	if st == 0 {
		st = http.StatusOK
	}
	w.flushHeader(st)
}

func (w *readToolWriter) writeRaw(s string) {
	w.ensureHeader()
	_, _ = w.inner.Write([]byte(s))
}

// drainFrames 按空行切帧（兼容 CRLF）。
func (w *readToolWriter) drainFrames() {
	w.partial = bytes.ReplaceAll(w.partial, []byte("\r\n"), []byte("\n"))
	for {
		i := bytes.Index(w.partial, []byte("\n\n"))
		if i < 0 {
			return
		}
		frame := string(w.partial[:i+1])
		w.partial = w.partial[i+2:]
		w.handleFrame(frame)
	}
}

// handleFrame 解析一帧：正文下发，内部调用与终态扣住。
func (w *readToolWriter) handleFrame(frame string) {
	body := strings.TrimRight(frame, "\n")
	if strings.TrimSpace(body) == "" {
		return
	}
	if strings.HasPrefix(strings.TrimSpace(body), ":") {
		w.writeRaw(frame + "\n")
		return
	}
	var payload strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		v := strings.TrimPrefix(line, "data:")
		v = strings.TrimPrefix(v, " ")
		if payload.Len() > 0 {
			payload.WriteString("\n")
		}
		payload.WriteString(v)
	}
	data := strings.TrimSpace(payload.String())
	if data == "" {
		return
	}
	if data == "[DONE]" {
		w.sawDone = true
		return
	}
	var chunk map[string]any
	if json.Unmarshal([]byte(data), &chunk) != nil {
		w.writeRaw(frame + "\n")
		return
	}
	if s, ok := chunk["id"].(string); ok && s != "" {
		w.id = s
	}
	if s, ok := chunk["model"].(string); ok && s != "" {
		w.model = s
	}
	if f, ok := chunk["created"].(float64); ok {
		w.created = int64(f)
	}
	if u, ok := chunk["usage"].(map[string]any); ok && len(u) > 0 {
		w.usage = u
	}
	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return // usage-only 帧：扣住，收尾统一发
	}
	ch, _ := choices[0].(map[string]any)
	if ch == nil {
		return
	}
	if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
		w.finish = fr
	}
	delta, _ := ch["delta"].(map[string]any)
	if delta == nil {
		return
	}
	// 先处理 delta（终帧也可能带末段正文/工具增量）。
	if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
		w.accumulateToolCalls(tcs)
		delete(delta, "tool_calls")
	}
	content, _ := delta["content"].(string)
	reasoning, _ := delta["reasoning_content"].(string)
	role, _ := delta["role"].(string)
	if content == "" && reasoning == "" && role == "" {
		return
	}
	if content != "" {
		w.text.WriteString(content)
		w.wroteData = true
	}
	out := map[string]any{}
	for k, v := range delta {
		out[k] = v
	}
	w.writeChunkFrame(out, "")
}

func (w *readToolWriter) accumulateToolCalls(tcs []any) {
	for _, ti := range tcs {
		m, ok := ti.(map[string]any)
		if !ok {
			continue
		}
		idx := 0
		if f, ok := m["index"].(float64); ok {
			idx = int(f)
		}
		pc, ok := w.pending[idx]
		if !ok {
			pc = &pendingToolCall{}
			w.pending[idx] = pc
		}
		if s, ok := m["id"].(string); ok && s != "" {
			pc.id = s
		}
		if fn, ok := m["function"].(map[string]any); ok {
			if s, ok := fn["name"].(string); ok && s != "" {
				pc.name = s
			}
			if s, ok := fn["arguments"].(string); ok {
				pc.args.WriteString(s)
			}
		}
	}
}

// roundCalls 汇总本轮工具调用（按 index 排序，缺 id 时补占位）。
func (w *readToolWriter) roundCalls() []map[string]any {
	if len(w.pending) == 0 {
		return nil
	}
	idxs := make([]int, 0, len(w.pending))
	for i := range w.pending {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	out := make([]map[string]any, 0, len(idxs))
	for _, i := range idxs {
		pc := w.pending[i]
		id := pc.id
		if id == "" {
			id = fmt.Sprintf("call_read_%d_%d", w.rounds, i)
		}
		out = append(out, map[string]any{
			"id":   id,
			"type": "function",
			"function": map[string]any{
				"name":      pc.name,
				"arguments": pc.args.String(),
			},
		})
	}
	return out
}

// takeInternalRound 判定本轮是否「只调 read_tool_result」；是则取出并消耗。
func (w *readToolWriter) takeInternalRound() ([]map[string]any, bool) {
	calls := w.roundCalls()
	if len(calls) == 0 {
		return nil, false
	}
	internal, client := partitionReadToolCalls(calls)
	if len(client) > 0 || len(internal) == 0 {
		return nil, false
	}
	if w.rounds >= w.maxRounds {
		return nil, false
	}
	w.rounds++
	return internal, true
}

// takeInternalRoundJSON 非流式路径：从暂存响应体里判定并取出内部调用。
func (w *readToolWriter) takeInternalRoundJSON() ([]map[string]any, bool) {
	if len(w.jsonBuf) == 0 || w.rounds >= w.maxRounds {
		return nil, false
	}
	var resp map[string]any
	if json.Unmarshal(w.jsonBuf, &resp) != nil {
		return nil, false
	}
	if u, ok := resp["usage"].(map[string]any); ok {
		w.usage = u
	}
	choices, _ := resp["choices"].([]any)
	if len(choices) == 0 {
		return nil, false
	}
	ch, _ := choices[0].(map[string]any)
	msg, _ := ch["message"].(map[string]any)
	if msg == nil {
		return nil, false
	}
	if c, _ := msg["content"].(string); c != "" {
		w.text.WriteString(c)
	}
	tcs, _ := msg["tool_calls"].([]any)
	calls := make([]map[string]any, 0, len(tcs))
	for i, ti := range tcs {
		m, ok := ti.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := m["function"].(map[string]any)
		id := fmt.Sprint(m["id"])
		if id == "" || id == "<nil>" {
			id = fmt.Sprintf("call_read_%d_%d", w.rounds, i)
		}
		calls = append(calls, map[string]any{
			"id": id, "type": "function",
			"function": map[string]any{"name": fn["name"], "arguments": fn["arguments"]},
		})
	}
	if len(calls) == 0 {
		return nil, false
	}
	internal, client := partitionReadToolCalls(calls)
	if len(client) > 0 || len(internal) == 0 {
		return nil, false
	}
	w.rounds++
	return internal, true
}

func (w *readToolWriter) currentText() string { return w.text.String() }

// resetRound 清掉本轮缓冲（换号重试/进入下一轮前调用）。
func (w *readToolWriter) resetRound() {
	w.partial = nil
	w.jsonBuf = nil
	w.pending = make(map[int]*pendingToolCall)
	w.text.Reset()
	w.finish = ""
	w.sawDone = false
	w.wroteData = false
	w.wroteAny = false
	w.usage = nil
	w.status = 0
	if !w.headerSent {
		w.inner.Header().Del("Content-Length")
	}
}

// finishRound 收尾：final=true 时补发工具调用/终态帧并落盘，之后不可再写；
// final=false 表示进入下一轮（丢弃本轮终态）。
func (w *readToolWriter) finishRound(final bool) {
	if w.closed {
		return
	}
	if w.passthrough {
		if final {
			w.closed = true
		}
		return
	}
	if !w.expectSSE {
		if final && len(w.jsonBuf) == 0 && !w.headerSent && w.status != 0 {
			// 空响应体（204/空 200）也要把记录的状态码发出去。
			w.flushHeader(w.status)
		}
		if final && len(w.jsonBuf) > 0 {
			// 多轮时上一轮可能带了 Content-Length，长度对不上会截断本轮响应。
			w.inner.Header().Del("Content-Length")
			if !w.headerSent {
				st := w.status
				if st == 0 {
					st = http.StatusOK
				}
				w.flushHeader(st)
			}
			_, _ = w.inner.Write(w.jsonBuf)
		}
		if final {
			w.closed = true
		}
		w.resetRound()
		return
	}
	if final {
		has := w.wroteData || len(w.pending) > 0 || w.finish != "" || w.sawDone || len(w.partial) > 0 || w.rounds > 0
		if len(w.partial) > 0 {
			w.drainFrames()
		}
		if has {
			if calls := w.roundCalls(); len(calls) > 0 {
				// 客户端不能看到内部工具名：混合/超限轮里剔除 read_tool_result。
				internal, client := partitionReadToolCalls(calls)
				if len(internal) > 0 {
					log.Printf("[read_tool_result] 丢弃 %d 个未执行的内部调用（轮次用尽或与客户端工具混用）", len(internal))
				}
				if len(client) > 0 {
					w.writeToolCallFrame(client)
				}
				if len(client) == 0 && w.finish == "" {
					w.finish = "stop"
				}
			}
			w.writeFinishFrame()
		}
		w.closed = true
	}
	w.resetRound()
}

func (w *readToolWriter) writeChunkFrame(delta map[string]any, finishReason string) {
	chunk := map[string]any{
		"id":      w.id,
		"object":  "chat.completion.chunk",
		"created": w.created,
		"model":   w.model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finishReason,
		}},
	}
	b, err := json.Marshal(chunk)
	if err != nil {
		return
	}
	w.writeRaw("data: " + string(b) + "\n\n")
}

func (w *readToolWriter) writeToolCallFrame(calls []map[string]any) {
	deltas := make([]any, 0, len(calls))
	for i, c := range calls {
		fn, _ := c["function"].(map[string]any)
		deltas = append(deltas, map[string]any{
			"index": i,
			"id":    fmt.Sprint(c["id"]),
			"type":  "function",
			"function": map[string]any{
				"name":      fn["name"],
				"arguments": fmt.Sprint(fn["arguments"]),
			},
		})
	}
	w.writeChunkFrame(map[string]any{"tool_calls": deltas}, "")
}

func (w *readToolWriter) writeFinishFrame() {
	fr := w.finish
	if fr == "" {
		fr = "stop"
	}
	chunk := map[string]any{
		"id":      w.id,
		"object":  "chat.completion.chunk",
		"created": w.created,
		"model":   w.model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{},
			"finish_reason": fr,
		}},
	}
	if w.usage != nil {
		chunk["usage"] = w.usage
	}
	if b, err := json.Marshal(chunk); err == nil {
		w.writeRaw("data: " + string(b) + "\n\n")
	}
	w.writeRaw("data: [DONE]\n\n")
}
