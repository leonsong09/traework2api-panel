package server

import (
	"strings"
	"testing"
)

// 官方 magpie 0.2.84：真名以 -max 结尾的模型（qwen3.8-max）不得被剥成 qwen3.8；
// 而 X-max 作为 X 的 Max 变体时仍要剥（glm-5.1-max → glm-5.1，maxOn=true）。
func TestResolveMaxSuffix(t *testing.T) {
	// 站点表：只有 qwen3.8-max，没有 qwen3.8；同时有 glm-5.1 与 glm-5.1-max 变体场景由下个用例覆盖。
	table := map[string]bool{"qwen3.8-max": true, "glm-5.1": true, "glm-5.2": true}
	known := func(m string) (string, bool) {
		for k := range table {
			if strings.EqualFold(k, m) {
				return k, true
			}
		}
		return "", false
	}
	cases := []struct {
		in     string
		want   string
		wantOn bool
	}{
		{"qwen3.8-max", "qwen3.8-max", false}, // 真名：不剥
		{"glm-5.1-max", "glm-5.1", true},      // Max 变体：剥
		{"glm-5.2", "glm-5.2", false},         // 无后缀
		{"unknown-max", "unknown-max", false}, // 剥完也不是已知模型：不剥
		{"GLM-5.1-MAX", "GLM-5.1", true},      // 大小写不敏感
	}
	for _, c := range cases {
		got, on := resolveMaxSuffix(c.in, known, nil)
		if got != c.want || on != c.wantOn {
			t.Errorf("%s → (%s,%v), want (%s,%v)", c.in, got, on, c.want, c.wantOn)
		}
	}
	// 真名与变体同时存在时，真名仍优先（不剥）。
	both := map[string]bool{"qwen4": true, "qwen4-max": true}
	known2 := func(m string) (string, bool) { return m, both[m] }
	if got, on := resolveMaxSuffix("qwen4-max", known2, nil); got != "qwen4-max" || on {
		t.Errorf("qwen4-max with both listed → (%s,%v), want (qwen4-max,false)", got, on)
	}
	// 孪生名（我们自己发布的 Max 档）即使全名在表里也要剥。
	twin := func(m string) bool { return strings.EqualFold(m, "qwen4-max") }
	if got, on := resolveMaxSuffix("qwen4-max", known2, twin); got != "qwen4" || !on {
		t.Errorf("qwen4-max as twin → (%s,%v), want (qwen4,true)", got, on)
	}
}
