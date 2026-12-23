package aha

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	raw := []byte(`{"a":1,"b":"中文","c":[1,2,3]}`)
	random := make([]byte, 32)
	for i := range random {
		random[i] = byte(i)
	}
	enc, err := EncryptTC(raw, random)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if len(enc) < 6+32+16 {
		t.Fatalf("envelope too short: %d", len(enc))
	}
	if string(enc[:6]) != string(tcMagic) {
		t.Fatalf("magic = % x", enc[:6])
	}
	got, err := DecryptTC(enc)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if string(got) != string(raw) {
		t.Fatalf("round trip mismatch: %q", got)
	}
}

func TestDecryptRejectsTampered(t *testing.T) {
	enc, err := EncryptTC([]byte(`{"x":1}`), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	enc[len(enc)-1] ^= 0xFF
	if _, err := DecryptTC(enc); err == nil {
		t.Fatal("tampered envelope must fail")
	}
}

func TestIdentityDeterministic(t *testing.T) {
	p := DeviceProfile{MachineID: "mid-1", DeviceName: "DESKTOP-A", DeviceModel: "83DG"}
	u1, s1, m1 := Identity(p)
	u2, s2, m2 := Identity(p)
	if u1 != u2 || s1 != s2 || m1 != m2 {
		t.Fatalf("identity not deterministic: %v/%v/%v vs %v/%v/%v", u1, s1, m1, u2, s2, m2)
	}
	if len(u1) != 36 || strings.Count(s1, "_") != 7 || !strings.HasSuffix(s1, ".") {
		t.Fatalf("shape wrong: uuid=%q serial=%q", u1, s1)
	}
	if len(m1) != 17 || strings.Count(m1, ":") != 5 {
		t.Fatalf("mac shape wrong: %q", m1)
	}
	// 局部管理位必须是 1（真实网卡才可能这样）。
	if m1[1] != '2' && m1[1] != '6' && m1[1] != 'A' && m1[1] != 'E' {
		t.Fatalf("mac local bit not set: %q", m1)
	}
}

func TestBuildRegisterPayload(t *testing.T) {
	p := DeviceProfile{MachineID: "mid-2", DeviceName: "PC", DeviceModel: "83DG"}
	now := time.Unix(1798000000, 0)
	q, h, body, err := BuildRegisterPayload(p, now)
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("aid") != "787976" || q.Get("tt_data") != "a" || q.Get("pc_uuid") == "" {
		t.Fatalf("query wrong: %v", q)
	}
	if h["Content-Type"] != "application/octet-stream;tt-data=a" {
		t.Fatalf("content type wrong: %v", h)
	}
	plain, err := DecryptTC(body)
	if err != nil {
		t.Fatalf("decrypt payload: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(plain, &obj); err != nil {
		t.Fatal(err)
	}
	if obj["magic_tag"] != "ss_app_log" {
		t.Fatalf("magic_tag = %v", obj["magic_tag"])
	}
	header, _ := obj["header"].(map[string]any)
	if header == nil || header["aid"] != float64(AID) || header["device_platform"] != "PC" {
		t.Fatalf("header wrong: %v", header)
	}
	if gt, _ := obj["_gen_time"].(float64); int64(gt) != now.Unix() {
		t.Fatalf("_gen_time = %v, want %d", obj["_gen_time"], now.Unix())
	}
}

func TestRegisterAgainstFakeServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if r.URL.Query().Get("aid") != "787976" {
			t.Errorf("aid = %q", r.URL.Query().Get("aid"))
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/octet-stream;tt-data=a" {
			t.Errorf("content-type = %q", ct)
		}
		body := make([]byte, r.ContentLength)
		if _, err := r.Body.Read(body); err != nil && err.Error() != "EOF" {
			t.Errorf("read body: %v", err)
		}
		if _, err := DecryptTC(body); err != nil {
			t.Errorf("server could not decrypt body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"device_id_str":"7351901234567890","message":"success"}`))
	}))
	defer srv.Close()

	q, h, body, err := BuildRegisterPayload(DeviceProfile{MachineID: "m"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/service/2/desktop/device_register/?"+q.Encode(), strings.NewReader(string(body)))
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestRegisterRejectsBadID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"device_id_str":"abc"}`))
	}))
	defer srv.Close()

	// 走真实常量会打外网，这里只验证 ID 校验逻辑本体。
	if deviceIDPattern.MatchString("abc") {
		t.Fatal("pattern must reject non-numeric")
	}
	if !deviceIDPattern.MatchString("7351901234567890") {
		t.Fatal("pattern must accept 16-digit")
	}
	if deviceIDPattern.MatchString("12345") {
		t.Fatal("pattern must reject too short")
	}
}

func TestRegisterAcceptsNumericDeviceID(t *testing.T) {
	// device_id 是 JSON 数字且超过 2^53：必须走 json.Number，不能经过 float64。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"device_id":9007199254740993}`))
	}))
	defer srv.Close()
	id, err := registerAt(context.Background(), srv.Client(), DeviceProfile{MachineID: "m"}, srv.URL)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if id != "9007199254740993" {
		t.Fatalf("device id = %q (精度丢失?)", id)
	}
}

func TestRegisterHandlesGzipResponse(t *testing.T) {
	// 不手写 Accept-Encoding 时 Go 自动协商 gzip 并透明解压；这里强制服务端回 gzip 验证。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = gz.Write([]byte(`{"device_id_str":"7351901234567890"}`))
		_ = gz.Close()
	}))
	defer srv.Close()
	id, err := registerAt(context.Background(), srv.Client(), DeviceProfile{MachineID: "m"}, srv.URL)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if id != "7351901234567890" {
		t.Fatalf("device id = %q", id)
	}
}
