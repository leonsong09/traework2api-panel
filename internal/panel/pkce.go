package panel

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

// newPKCE 生成 RFC 7636 S256 的 verifier/challenge。
//
// 口径对齐官方客户端（参考 Trae-mouth login_helper.make_pkce）：verifier = 48 字节
// 随机 → base64url 无填充；challenge = base64url(sha256(verifier))。
// 授权码换票时上游要求回传 CodeVerifier（ExchangeToken 的 AuthCode 分支）。
func newPKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 48)
	if _, err = rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}
