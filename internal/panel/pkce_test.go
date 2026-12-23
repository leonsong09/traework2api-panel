package panel

import (
	"net/url"
	"strings"
	"testing"
)

func TestNewPKCE(t *testing.T) {
	v, c, err := newPKCE()
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 64 { // 48 bytes → 64 base64url chars（无填充）
		t.Fatalf("verifier len = %d, want 64", len(v))
	}
	if strings.ContainsAny(v, "=+/") || strings.ContainsAny(c, "=+/") {
		t.Fatalf("not raw-url-safe: %q %q", v, c)
	}
	// 两次必须不同（随机性）。
	v2, _, _ := newPKCE()
	if v == v2 {
		t.Fatal("verifier must be random")
	}
}

func TestLoginURLCarriesPKCE(t *testing.T) {
	link, err := loginURL("mid-1", "dev-1", "cn", "CHALLENGE-abc")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge") != "CHALLENGE-abc" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("pkce params missing: %v", q)
	}
	if q.Get("machine_id") != "mid-1" || q.Get("device_id") != "dev-1" {
		t.Fatalf("device params wrong: %v", q)
	}
	// 空 challenge 时不加参数（老流程零变化）。
	link2, _ := loginURL("m", "d", "cn", "")
	if strings.Contains(link2, "code_challenge") {
		t.Fatalf("empty challenge must not add params: %s", link2)
	}
}

func TestParseCallbackAuthCode(t *testing.T) {
	cb, err := parseCallback("http://127.0.0.1:1/authorize?code=AUTHCODE123&host=api.trae.cn")
	if err != nil {
		t.Fatal(err)
	}
	if cb.Code != "AUTHCODE123" {
		t.Fatalf("code = %q", cb.Code)
	}
	cb2, err := parseCallback(`http://127.0.0.1:1/authorize?authCodeInfo=%7B%22Code%22%3A%22C2%22%7D`)
	if err != nil {
		t.Fatal(err)
	}
	if cb2.Code != "C2" {
		t.Fatalf("authCodeInfo code = %q", cb2.Code)
	}
}
