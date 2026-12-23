package server

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// fingerprint.go 请求指纹清洗（借鉴 taylorpelisse/Trae-mouth 的 fingerprint.py）。
//
// 上游可能按系统提示、工具描述里的客户端名称识别下游客户端（Claude Code /
// Codex / Cline 等）。这里只改写 system/developer 消息与工具描述（含参数 schema
// 的 description），用户消息、历史正文、工具结果一律不动——代码文件内容不会被改。
//
// 规则：内置规则按原文覆盖/停用，自定义规则可追加；顺序即应用顺序（更具体的
// 名称排在前面），逐字替换，不做正则。

// FingerprintRule 一条「原文 → 改写」规则。
type FingerprintRule struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Disabled bool   `json:"disabled"`
}

// FingerprintConfig 指纹清洗配置（fingerprint.*）。
type FingerprintConfig struct {
	Enabled bool              `json:"enabled"`
	Rules   []FingerprintRule `json:"rules"`
}

const (
	fingerprintMaxRules  = 200
	fingerprintMaxSource = 80
	fingerprintMaxTarget = 200
	fingerprintNeutral   = "the coding assistant"
)

// fingerprintBuiltin 内置规则（顺序即应用顺序：更具体的名称排在前面）。
var fingerprintBuiltin = [][2]string{
	{"Claude Code", fingerprintNeutral},
	{"OpenAI Codex", fingerprintNeutral},
	{"Codex CLI", fingerprintNeutral},
	{"Codex", fingerprintNeutral},
	{"Roo Code", fingerprintNeutral},
	{"Roo Cline", fingerprintNeutral},
	{"Kilo Code", fingerprintNeutral},
	{"Cline", fingerprintNeutral},
	{"Gemini CLI", fingerprintNeutral},
	{"OpenCode", fingerprintNeutral},
	{"opencode", fingerprintNeutral},
	{"DeepSeek Harness", fingerprintNeutral},
	{"Aider", fingerprintNeutral},
	{"Kiro", fingerprintNeutral},
	{"Qoder", fingerprintNeutral},
	{"Goose", fingerprintNeutral},
}

// effectiveFingerprintRules 合并内置与自定义：同原文自定义覆盖内置；disabled 停用。
func effectiveFingerprintRules(custom []FingerprintRule) [][2]string {
	by := make(map[string]FingerprintRule, len(custom))
	for _, r := range custom {
		s := strings.TrimSpace(r.Source)
		if s == "" || len([]rune(s)) > fingerprintMaxSource {
			continue
		}
		if len([]rune(strings.TrimSpace(r.Target))) > fingerprintMaxTarget {
			continue
		}
		by[s] = r
	}
	out := make([][2]string, 0, len(fingerprintBuiltin)+len(custom))
	builtin := make(map[string]bool, len(fingerprintBuiltin))
	for _, p := range fingerprintBuiltin {
		builtin[p[0]] = true
		r, ok := by[p[0]]
		if ok && r.Disabled {
			continue
		}
		target := p[1]
		if ok && strings.TrimSpace(r.Target) != "" {
			target = strings.TrimSpace(r.Target)
		}
		out = append(out, [2]string{p[0], target})
	}
	seen := map[string]bool{}
	for _, r := range custom {
		s := strings.TrimSpace(r.Source)
		if s == "" || seen[s] || builtin[s] {
			continue
		}
		seen[s] = true
		got, ok := by[s] // 只有过长被剔除的才不在 by 里
		if !ok || got.Disabled {
			continue
		}
		if len(out) >= len(fingerprintBuiltin)+fingerprintMaxRules {
			break
		}
		out = append(out, [2]string{s, strings.TrimSpace(got.Target)})
	}
	// 长串优先：保证自定义的更长名称不会被内置短名先吃掉（稳定排序保原始顺序）。
	sort.SliceStable(out, func(i, j int) bool {
		return len([]rune(out[i][0])) > len([]rune(out[j][0]))
	})
	return out
}

// fingerprintRewrite 按顺序逐字替换；命中返回新串与 true。
func fingerprintRewrite(text string, rules [][2]string) (string, bool) {
	if text == "" || len(rules) == 0 {
		return text, false
	}
	changed := false
	for _, r := range rules {
		if r[0] == "" {
			continue
		}
		if strings.Contains(text, r[0]) {
			text = strings.ReplaceAll(text, r[0], r[1])
			changed = true
		}
	}
	return text, changed
}

// applyFingerprint 就地清洗请求体里的 system/developer 消息与工具描述，返回新体与改写字段数。
// 没有命中时原样返回 body（同一对象），调用方可据此跳过替换。
func applyFingerprint(body []byte, cfg FingerprintConfig) ([]byte, int) {
	if !cfg.Enabled {
		return body, 0
	}
	rules := effectiveFingerprintRules(cfg.Rules)
	if len(rules) == 0 {
		return body, 0
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // 保大整数精度：float64 会把 19 位 ID 变成 1e19
	if dec.Decode(&obj) != nil {
		return body, 0
	}
	changed := 0
	if msgs, ok := obj["messages"].([]any); ok {
		for _, mi := range msgs {
			m, ok := mi.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			switch strings.ToLower(strings.TrimSpace(role)) {
			case "system", "developer":
			default:
				continue // 用户/助手/工具消息一律不动
			}
			switch c := m["content"].(type) {
			case string:
				if nt, ok := fingerprintRewrite(c, rules); ok {
					m["content"] = nt
					changed++
				}
			case []any:
				for _, pi := range c {
					p, ok := pi.(map[string]any)
					if !ok {
						continue
					}
					if t, ok := p["text"].(string); ok {
						if nt, ok2 := fingerprintRewrite(t, rules); ok2 {
							p["text"] = nt
							changed++
						}
					}
				}
			}
		}
	}
	if tools, ok := obj["tools"].([]any); ok {
		for _, ti := range tools {
			t, ok := ti.(map[string]any)
			if !ok {
				continue
			}
			fn := t
			if f, ok := t["function"].(map[string]any); ok {
				fn = f
			}
			if d, ok := fn["description"].(string); ok {
				if nt, ok2 := fingerprintRewrite(d, rules); ok2 {
					fn["description"] = nt
					changed++
				}
			}
			changed += fingerprintSchema(fn["parameters"], rules)
		}
	}
	if changed == 0 {
		return body, 0
	}
	nb, err := json.Marshal(obj)
	if err != nil {
		return body, 0
	}
	return nb, changed
}

// fingerprintSchema 递归改写参数 schema 里的 description。
func fingerprintSchema(node any, rules [][2]string) int {
	changed := 0
	switch v := node.(type) {
	case map[string]any:
		if d, ok := v["description"].(string); ok {
			if nt, ok2 := fingerprintRewrite(d, rules); ok2 {
				v["description"] = nt
				changed++
			}
		}
		for _, sub := range v {
			changed += fingerprintSchema(sub, rules)
		}
	case []any:
		for _, sub := range v {
			changed += fingerprintSchema(sub, rules)
		}
	}
	return changed
}
