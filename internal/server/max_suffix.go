package server

import "strings"

// maxSuffix 的语义判定抽成纯函数，便于回归测试（官方 0.2.84）：
// 模型全名本身在模型表里（如 qwen3.8-max）时严禁剥 -max；只有「全名不在表、
// 去掉后缀是已知模型」才按 Max 变体处理（glm-5.1-max 的上游名是 glm-5.1）。
func resolveMaxSuffix(bareModel string, known func(string) (string, bool), isTwin func(string) bool) (string, bool) {
	low := strings.ToLower(strings.TrimSpace(bareModel))
	if !strings.HasSuffix(low, maxSuffix) {
		return bareModel, false
	}
	if _, exact := known(bareModel); exact && (isTwin == nil || !isTwin(bareModel)) {
		return bareModel, false
	}
	stripped := strings.TrimSpace(bareModel[:len(bareModel)-len(maxSuffix)])
	if _, ok := known(stripped); ok {
		return stripped, true
	}
	return bareModel, false
}

// isMaxTwinName 报告 name 是否是我们自己发布出来的 Max 档孪生名（<模型>-max）：
// 这类 id 的模型行带 "max": true，必须剥掉后缀按 Max 变体处理；
// 而真名自带 -max 的原生模型行没有这个标记，不得剥。
func (h *Handler) isMaxTwinName(name string) bool {
	for _, m := range h.modelList() {
		id, _ := m["id"].(string)
		if _, bare := resolveModel(id); !strings.EqualFold(bare, name) {
			continue
		}
		if v, ok := m["max"].(bool); ok && v {
			return true
		}
	}
	return false
}
