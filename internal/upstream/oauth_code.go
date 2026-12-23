package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	"traework2api/internal/auth"
)

// ExchangeAuthCode 用 PKCE 授权码换 Cloud-IDE-JWT（登录回调只有 authCodeInfo 的新流程）。
//
// 口径来自官方客户端实测（参考 Trae-mouth oauth.exchange_auth_code）：
//
//	POST {host}/trae/api/v3/oauth/ExchangeToken
//	{"ClientID":…,"AuthCode":…,"CodeVerifier":…,"IDEVersion":…}
//	header x-cloudide-token: ""（缺失会被判 20403）
//
// 与 refresh 的 v3 换票不同：这条**不发 DeviceProof**（DevicProinfo 仅作元数据）。
func (c *Client) ExchangeAuthCode(a *auth.Auth, authCode, codeVerifier string) error {
	if authCode == "" || codeVerifier == "" {
		return fmt.Errorf("auth code / verifier empty")
	}
	a.Lock()
	defer a.Unlock()
	host := a.ApiHost
	if host == "" {
		host = c.oauthBase()
	}
	body := map[string]any{
		"ClientID":     c.ClientID,
		"AuthCode":     authCode,
		"CodeVerifier": codeVerifier,
		"IDEVersion":   IdeVersion,
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, host+"/trae/api/v3/oauth/ExchangeToken", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req = tagEgress(req, a)
	OAuthHeaders(req)
	req.Header.Set("x-cloudide-token", "")
	data, err := c.doJSON(req)
	if err != nil {
		return exchangeReject(err)
	}
	return applyExchangeResult(a, data)
}
