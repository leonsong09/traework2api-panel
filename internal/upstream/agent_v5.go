package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/egresslimit"
)

// agent_v5.go V5 通道（POST /api/agent/v5/generate，SSE）。
//
// 与 V3 的关系：加密（masticate）、请求头、超时/空闲读、错误分类全部复用；
// 差异只在端点、请求体骨架与事件模型（见 agent_v5_decoder.go）。
//
// 一期范围（本次）：纯文本单轮/多轮（无 tools、无图片）。带 tools 的请求一律不选
// V5——V5 的工具协议是 tool_call_start/arguments_delta + invoke + history_id_list
// 回灌，需要跨轮持久化 history_id，属于二期，不能把工具静默丢掉。
const EpAgentV5Generate = "/api/agent/v5/generate"

// AgentV5Request 构造好的 V5 generate 请求。
type AgentV5Request struct {
	Body     []byte // 明文 JSON（交给 AgentV5Stream 加密发送）
	ModelKey string
	Prompt   int // 提示字符数（日志/测试用）
}

// AgentV5Options 构造参数。
type AgentV5Options struct {
	ModelKey string // 出站 config_name/model_name（裸模型名）
	Effort   string // options.reasoning_effort_level（空 = 不写）
}

// BuildAgentV5Request 把 OpenAI chat payload 压成 V5 的单轮 prompt。
//
// V5 的 input 是「本轮输入」而非消息数组：历史由 history_id_list 指向的服务端
// 上下文承担。我们是无状态网关，因此把整段对话（含 system）压成一段文本，语义与
// V3 的 flatten_messages 一致，避免两套对话理解。
func BuildAgentV5Request(acct *auth.Auth, payload map[string]any, opts AgentV5Options) (*AgentV5Request, error) {
	if acct == nil {
		return nil, agentV3Err("agent-v5: nil account")
	}
	model := strings.TrimSpace(opts.ModelKey)
	if model == "" {
		model = strings.TrimSpace(asString(payload["model"]))
	}
	if model == "" {
		return nil, agentV3Err("agent-v5: empty model")
	}
	// 一期只支持纯文本无工具：任何工具声明/历史工具上下文/图片都显式拒绝，
	// 让上游 transport 路由留在 T2/T1，绝不静默丢工具或图片。
	if rawTools, ok := payload["tools"].([]any); ok && len(rawTools) > 0 {
		return nil, agentV3Err("agent-v5: tools are not supported yet")
	}
	if payload["functions"] != nil || payload["function_call"] != nil || payload["system"] != nil {
		return nil, agentV3Err("agent-v5: legacy functions/system are not supported")
	}
	msgs, _ := payload["messages"].([]any)
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if asString(m["role"]) == "tool" || m["tool_calls"] != nil || m["function_call"] != nil {
			return nil, agentV3Err("agent-v5: tool history is not supported")
		}
	}
	prompt, systemPrompt, err := FlattenAgentV3Messages(msgs)
	if err != nil {
		return nil, agentV3Err("agent-v5: %v", err)
	}
	if s := strings.TrimSpace(systemPrompt); s != "" {
		prompt = s + "\n\n" + prompt
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, agentV3Err("agent-v5: empty prompt")
	}
	if pb, perr := marshalNoEscape(payload); perr == nil && ChatBodyHasImages(pb) {
		return nil, agentV3Err("agent-v5: images are not supported")
	}

	body := map[string]any{
		"history_id_list": []any{},
		"input": map[string]any{
			"user_message": map[string]any{
				"messages": []any{map[string]any{"type": "text", "text_content": prompt}},
			},
		},
		"turn": map[string]any{
			"user_message_id": v5UUID(),
			"conversation_id": v5UUID(),
			"agent_run_id":    v5UUID(),
		},
		"run_context": map[string]any{
			"agent": map[string]any{
				"agent_type":  "solo_agent",
				"model_name":  model,
				"config_name": model,
				"mode_type":   2,
			},
			"capabilities": map[string]any{
				// 不声明任何工具：allowed_tool_names 观测为空，服务端不会注入 MCP。
				"available_tool_list": []any{},
				"mcp_tool_names":      map[string]any{},
				"mcp_tools":           []any{},
			},
		},
		"output_length_recovery_supported": true,
	}
	if e := strings.TrimSpace(opts.Effort); e != "" {
		body["options"] = map[string]any{"reasoning_effort_level": e}
	}
	raw, err := marshalNoEscape(body)
	if err != nil {
		return nil, agentV3Err("agent-v5: marshal: %v", err)
	}
	return &AgentV5Request{Body: raw, ModelKey: model, Prompt: len(prompt)}, nil
}

// AgentV5Stream 发一次 generate（流式）。语义与 AgentV3Stream 一致：
// 非 2xx 返回 (nil, status, body, nil)，由调用方 Classify。
func (c *Client) AgentV5Stream(a *auth.Auth, body []byte, modelKey string) (rc io.ReadCloser, status int, respBody []byte, err error) {
	return c.agentV5Stream(a, body, c.HeaderTimeoutFor(modelKey))
}

// AgentV5StreamWithHeaderTimeout 同 AgentV5Stream，首包超时可被探针收紧。
func (c *Client) AgentV5StreamWithHeaderTimeout(a *auth.Auth, body []byte, modelKey string, header time.Duration) (rc io.ReadCloser, status int, respBody []byte, err error) {
	if header <= 0 {
		return c.AgentV5Stream(a, body, modelKey)
	}
	return c.agentV5Stream(a, body, header)
}

func (c *Client) agentV5Stream(a *auth.Auth, body []byte, header time.Duration) (rc io.ReadCloser, status int, respBody []byte, err error) {
	encBody, pin, requestedAt, encErr := EncryptChatBody(body)
	if encErr != nil {
		return nil, 0, nil, encErr
	}
	endpoint := strings.TrimRight(c.agentBaseFor(a), "/") + EpAgentV5Generate
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader([]byte(encBody)))
	if err != nil {
		return nil, 0, nil, err
	}
	req = tagEgress(req, a)
	req.Header = BuildAgentV3Headers(a, pin, requestedAt)
	if c.t2NormalizeDeviceHeaders.Load() && a != nil {
		if dev := req.Header.Get("X-Device-Id"); dev != "" {
			req.Header.Set("X-Device-Id", NormalizeDeviceID(dev))
		}
		if mid := req.Header.Get("X-Machine-Id"); mid != "" {
			req.Header.Set("X-Machine-Id", NormalizeMachineID(mid))
		}
	}

	reqCtx, cancel := context.WithCancel(context.Background())
	req = req.WithContext(reqCtx)
	var hdrState atomic.Int32
	var hdrTimer *time.Timer
	if header > 0 {
		hdrTimer = time.AfterFunc(header, func() {
			if hdrState.CompareAndSwap(0, 2) {
				cancel()
			}
		})
	}
	c.timeoutMu.RLock()
	hc := c.HTTP
	if c.StreamHTTP != nil {
		hc = c.StreamHTTP
	}
	idle := c.idleTimeout
	c.timeoutMu.RUnlock()

	resp, err := hc.Do(req)
	timedOut := false
	if hdrTimer != nil {
		hdrTimer.Stop()
		if !hdrState.CompareAndSwap(0, 1) {
			timedOut = true
		}
	}
	if timedOut {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		cancel()
		herr := fmt.Errorf("agent_v5 header timeout after %s", header)
		log.Printf("agent_v5_stream uid=%s: %v", authUID(a), herr)
		return nil, 0, nil, herr
	}
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		cancel()
		if errors.Is(err, egresslimit.ErrLimited) {
			log.Printf("agent_v5_stream uid=%s: egress rate limited (waited %v)", authUID(a), egresslimit.WaitCap)
			return nil, 0, nil, ErrEgressLimited
		}
		log.Printf("agent_v5_stream uid=%s: transport error: %v", authUID(a), err)
		return nil, 0, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		kind := Classify(resp.StatusCode, string(raw))
		log.Printf("agent_v5_stream uid=%s: upstream %d %s body=%s",
			authUID(a), resp.StatusCode, kind, truncate(string(raw), 200))
		return nil, resp.StatusCode, raw, nil
	}
	streamBody := resp.Body
	if idle > 0 {
		streamBody = &idleTimeoutReader{rc: streamBody, idle: idle}
	}
	return &cancelReadCloser{ReadCloser: streamBody, cancel: cancel}, resp.StatusCode, nil, nil
}

// v5UUID 生成 v4 UUID（turn 三键只需唯一，无语义要求）。
func v5UUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("00000000-0000-4000-8000-%012x", time.Now().UnixNano()&0xffffffffffff)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// V5BodyHasImages 含图请求不进 V5（与 V3 同口径，图片会被静默丢）。
func V5BodyHasImages(body []byte) bool { return ChatBodyHasImages(body) }
