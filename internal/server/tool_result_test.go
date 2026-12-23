package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func testToolResultConfig() toolResultConfig {
	return toolResultConfig{
		Enabled:               true,
		CompactThresholdBytes: 200,
		HeadBytes:             100,
		TailBytes:             50,
		MaxReadRounds:         3,
		ChunkDefaultChars:     100,
		ChunkMaxChars:         200,
		ChunkMaxBytes:         400,
		StoreMaxEntries:       4,
		StoreMaxTotalBytes:    1 << 20,
		StoreMaxSingleBytes:   1 << 20,
		StoreTTL:              time.Hour,
	}
}

func TestToolResultStoreLRU(t *testing.T) {
	s := newToolResultStore(toolResultStoreConfig{MaxEntries: 2, MaxTotalBytes: 1 << 20, MaxSingleBytes: 1 << 20, TTL: time.Hour})
	if !s.Put("a", "AAA") || !s.Put("b", "BBB") {
		t.Fatal("put failed")
	}
	if _, ok := s.Get("a"); !ok { // 触达 a，让 b 成为最久未用
		t.Fatal("a missing")
	}
	s.Put("c", "CCC") // 触发淘汰：应淘汰 b
	if s.Has("b") {
		t.Error("b should be evicted (LRU)")
	}
	if !s.Has("a") || !s.Has("c") {
		t.Error("a/c should survive")
	}
	// 超单条上限不入库
	small := newToolResultStore(toolResultStoreConfig{MaxEntries: 4, MaxTotalBytes: 1 << 20, MaxSingleBytes: 1024, TTL: time.Hour})
	if small.Put("big", strings.Repeat("x", 2048)) {
		t.Error("oversize entry should be rejected")
	}
}

func TestToolResultStoreTTL(t *testing.T) {
	s := newToolResultStore(toolResultStoreConfig{TTL: time.Minute})
	now := time.Now()
	s.now = func() time.Time { return now }
	s.Put("a", "hello")
	if !s.Has("a") {
		t.Fatal("should exist")
	}
	now = now.Add(2 * time.Minute)
	if s.Has("a") {
		t.Error("expired entry should be gone")
	}
}

func TestCompactToolResultUTF8(t *testing.T) {
	cfg := testToolResultConfig()
	// 中文 3 字节/rune，总量远超阈值
	raw := strings.Repeat("中文内容", 400)
	got, next := compactToolResult("rk-1", raw, cfg.HeadBytes, cfg.TailBytes)
	if !utf8.ValidString(got) {
		t.Fatal("compacted text must be valid UTF-8")
	}
	if next <= 0 {
		t.Error("next offset should be positive")
	}
	if !strings.Contains(got, readToolResultName) {
		t.Error("compacted text should mention read_tool_result")
	}
	if !strings.HasPrefix(got, "中文内容") {
		t.Error("head should be preserved")
	}
	if !strings.HasSuffix(got, "中文内容") {
		t.Error("tail should be preserved")
	}
	// 短文本不折叠
	short := "短结果"
	if out, _ := compactToolResult("rk-c", short, 100, 50); out != short {
		t.Errorf("short text should be unchanged, got %q", out)
	}
}

func TestReadChunk(t *testing.T) {
	s := newToolResultStore(toolResultStoreConfig{})
	s.Put("c1", "abcdefghij")
	out := s.ReadChunk("c1", 0, 3, 1000)
	if !strings.Contains(out, "abc") || !strings.Contains(out, "全文 10 字符") {
		t.Errorf("unexpected chunk: %q", out)
	}
	if !strings.Contains(out, "offset=3") {
		t.Errorf("should hint next offset 3: %q", out)
	}
	// 越界收敛
	out = s.ReadChunk("c1", 99, 10, 1000)
	if !strings.Contains(out, "已到结尾") {
		t.Errorf("should clamp to end: %q", out)
	}
	// 缺失
	out = s.ReadChunk("nope", 0, 10, 1000)
	if !strings.Contains(out, "未找到或已过期") {
		t.Errorf("missing id should explain: %q", out)
	}
}

func TestPrepareToolResultsFoldsAndInjects(t *testing.T) {
	cfg := testToolResultConfig()
	s := newToolResultStore(cfg.storeConfig())
	long := strings.Repeat("数据", 300) // 1800B > 200B 阈值
	body, _ := json.Marshal(map[string]any{
		"model": "glm-5.2",
		"messages": []any{
			map[string]any{"role": "user", "content": "读文件"},
			map[string]any{"role": "tool", "tool_call_id": "call_9", "content": long},
		},
	})
	nb, injected, folded, ns, _ := prepareToolResults(body, s, cfg)
	if ns == "" {
		t.Error("ns should not be empty when folded")
	}
	if folded != 1 || !injected {
		t.Fatalf("folded=%d injected=%v", folded, injected)
	}
	var obj map[string]any
	if err := json.Unmarshal(nb, &obj); err != nil {
		t.Fatal(err)
	}
	msgs := obj["messages"].([]any)
	content := msgs[1].(map[string]any)["content"].(string)
	if len(content) >= len(long) {
		t.Error("tool content should be compacted")
	}
	if !strings.Contains(content, readToolResultName) {
		t.Error("compacted content should point at read_tool_result")
	}
	tools, _ := obj["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools=%d, want 1", len(tools))
	}
	// 原文可从 store 取回
	if got, ok := s.Get(ns + "-" + shortKey("call_9")); !ok || got != long {
		t.Error("store should keep full text")
	}
	// 客户端已声明同名工具时不注入
	body2, _ := json.Marshal(map[string]any{
		"messages": []any{map[string]any{"role": "tool", "tool_call_id": "call_9", "content": long}},
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": readToolResultName}}},
	})
	_, injected2, _, _, _ := prepareToolResults(body2, s, cfg)
	if injected2 {
		t.Error("client-declared tool must not be duplicated")
	}
	// 关闭时零侵入
	off := cfg
	off.Enabled = false
	nb3, injected3, folded3, _, _ := prepareToolResults(body, s, off)
	if injected3 || folded3 != 0 || string(nb3) != string(body) {
		t.Error("disabled must be a no-op")
	}
}

func TestApplyToolResultRound(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    []any{readToolResultToolSpec()},
	})
	calls := []map[string]any{{
		"id":       "call_1",
		"type":     "function",
		"function": map[string]any{"name": readToolResultName, "arguments": `{"tool_call_id":"c1","offset":0}`},
	}}
	nb, err := applyToolResultRound(body, "已读到", calls, []string{"CHUNK"}, true)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	_ = json.Unmarshal(nb, &obj)
	msgs := obj["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("msgs=%d want 3", len(msgs))
	}
	asst := msgs[1].(map[string]any)
	if asst["role"] != "assistant" || asst["content"] != "已读到" {
		t.Errorf("assistant message wrong: %v", asst)
	}
	toolMsg := msgs[2].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["content"] != "CHUNK" || toolMsg["tool_call_id"] != "call_1" {
		t.Errorf("tool message wrong: %v", toolMsg)
	}
	if tools, _ := obj["tools"].([]any); len(tools) != 0 {
		t.Error("drop=true should remove read_tool_result from tools")
	}
}

// fakeSSE 生成与面板一致的 OpenAI SSE 帧。
func fakeSSE(body string) string {
	return "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n" +
		body
}

func TestReadToolWriterStreamsAndBuffers(t *testing.T) {
	rec := httptest.NewRecorder()
	w := newReadToolWriter(rec, testToolResultConfig(), true)
	stream := fakeSSE("") +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read_tool_result\",\"arguments\":\"{\\\"tool_call_id\\\":\\\"c1\\\"\"}}]}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\",\\\"offset\\\":0}\"}}]}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n" +
		"data: [DONE]\n\n"
	if _, err := w.Write([]byte(stream)); err != nil {
		t.Fatal(err)
	}
	// 正文必须已经下发（TTFT 不受影响）；tool_calls 不应出现在客户端输出里
	got := rec.Body.String()
	if !strings.Contains(got, "你好") {
		t.Error("content should stream immediately")
	}
	if strings.Contains(got, "read_tool_result") {
		t.Error("tool_calls must be buffered, not streamed")
	}
	if strings.Contains(got, "[DONE]") {
		t.Error("DONE must be withheld until finishRound")
	}
	// 内部轮：判定成立并取出调用
	calls, ok := w.takeInternalRound()
	if !ok || len(calls) != 1 {
		t.Fatalf("takeInternalRound=%v calls=%d", ok, len(calls))
	}
	fn := calls[0]["function"].(map[string]any)
	if fn["name"] != readToolResultName {
		t.Errorf("name=%v", fn["name"])
	}
	if fn["arguments"] != `{"tool_call_id":"c1","offset":0}` {
		t.Errorf("args=%v", fn["arguments"])
	}
	// 中间轮收尾：不写终态帧
	before := rec.Body.Len()
	w.finishRound(false)
	if rec.Body.Len() != before {
		t.Error("intermediate round must not emit finish/DONE")
	}
	// 最终轮收尾：补 finish + DONE
	w.finishRound(true)
	after := rec.Body.String()[before:]
	if !strings.Contains(after, "[DONE]") {
		t.Error("final round should emit DONE")
	}
}

func TestReadToolWriterPassesClientToolCalls(t *testing.T) {
	rec := httptest.NewRecorder()
	w := newReadToolWriter(rec, testToolResultConfig(), true)
	stream := fakeSSE("") +
		"data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_x\",\"function\":{\"name\":\"bash\",\"arguments\":\"{}\"}}]}}]}\n\n" +
		"data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	_, _ = w.Write([]byte(stream))
	if _, ok := w.takeInternalRound(); ok {
		t.Fatal("client tool call must not be taken as internal round")
	}
	w.finishRound(true)
	got := rec.Body.String()
	if !strings.Contains(got, "bash") || !strings.Contains(got, "[DONE]") || !strings.Contains(got, "tool_calls") {
		t.Errorf("client tool calls should be forwarded at finish; got %q", got)
	}
}
