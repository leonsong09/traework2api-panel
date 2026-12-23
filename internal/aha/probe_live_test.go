package aha

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestLiveRegister 真机注册一次（默认跳过；AHA_LIVE=1 时执行）。
// 只打一次上游：设备注册可能计风控次数，禁止循环调用。
func TestLiveRegister(t *testing.T) {
	if os.Getenv("AHA_LIVE") != "1" {
		t.Skip("set AHA_LIVE=1 to hit the real AHA endpoint once")
	}
	p := DeviceProfile{
		MachineID:  "probe-" + time.Now().Format("20060102-150405"),
		DeviceName: "DESKTOP-PROBE",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id, err := Register(ctx, nil, p)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if len(id) < 10 || len(id) > 16 {
		t.Fatalf("unexpected device id: %q", id)
	}
	t.Logf("AHA device_id = %s", id)
}
