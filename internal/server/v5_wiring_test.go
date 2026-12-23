package server

import (
	"testing"
	"time"
)

func TestV5BodyCapable(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"plain", `{"model":"glm-5.1","messages":[{"role":"user","content":"hi"}]}`, true},
		{"tools", `{"model":"glm-5.1","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function"}]}`, false},
		{"functions", `{"model":"glm-5.1","messages":[{"role":"user","content":"hi"}],"functions":[]}`, false},
		{"tool hist", `{"model":"glm-5.1","messages":[{"role":"tool","content":"x"}]}`, false},
		{"anthropic", `{"model":"glm-5.1","system":"s","messages":[{"role":"user","content":"hi"}]}`, false},
		{"image", `{"model":"glm-5.1","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := v5BodyCapable([]byte(tt.body), "glm-5.1", false, []string{"*"}); got != tt.want {
				t.Fatalf("v5BodyCapable=%v want %v", got, tt.want)
			}
		})
	}
}

func TestRoutePriorityV5ThreeBucketsAndProbeGuard(t *testing.T) {
	now := time.Unix(1798000000, 0)
	cfg := DefaultCircuitConfig()
	cfg.Now = func() time.Time { return now }
	cb := NewPoolCircuitBreaker(&cfg)
	// 打开 V5 桶：4 个不同账号 4011。
	for i := 0; i < 4; i++ {
		cb.Record4011T(TransportV5, "glm-5.1", "u"+string(rune('a'+i)))
	}
	// 大请求（canProbe=false）在 V5 OPEN 期间必须退到 T2 桶，不占 V5 探针。
	d := cb.RoutePriorityV5(TransportPriorityV5First, "glm-5.1", true, true, false)
	if d.Transport != TransportT2 || !d.Allow || d.Probe {
		t.Fatalf("expect T2 non-probe fallback, got %+v", d)
	}
	// V5/T2 桶独立：此时 T2 桶应为 CLOSED 而 V5 桶 OPEN。
	if cb.bucket(circuitBucketKey(TransportV5, "glm-5.1")).state != circuitOpen {
		t.Fatal("V5 bucket should be OPEN")
	}
	// 让 V5 OPEN 到期：大请求仍应走 T2 而非占 V5 单飞探针。
	now = now.Add(2 * time.Hour)
	d2 := cb.RoutePriorityV5(TransportPriorityV5First, "glm-5.1", true, true, false)
	if d2.Transport != TransportT2 {
		t.Fatalf("expired V5 OPEN must not take probe for oversized request, got %+v", d2)
	}
	// 小请求（canProbe=true）应能放行 V5 单飞探测。
	d3 := cb.RoutePriorityV5(TransportPriorityV5First, "glm-5.1", true, true, true)
	if d3.Transport != TransportV5 || !d3.Probe {
		t.Fatalf("eligible request should probe V5, got %+v", d3)
	}
}
