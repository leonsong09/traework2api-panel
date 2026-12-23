package aha

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Package aha 复刻 Trae CN 客户端的 AHA 设备注册（借鉴 Trae-mouth 的
// app/upstream/aha_register.py）。
//
// 为什么需要：Trae 的 device_id 由客户端首次启动时向 AHA 注册获得，服务端会把它
// 与账号绑定。我们自造的「形状合法」device_id 只能骗过格式校验；一旦上游做
// 设备-账号一致性校验就会 4011。走一次真实注册拿到的 device_id 才是上游承认的。
//
// 协议（参考实现实测）：
//   - POST https://log.snssdk.com/service/2/desktop/device_register/?aid=787976&…
//   - body 是自研 tc 信封：magic("tc\x05\x10\x00\x00") + random(32)
//     + AES-128-CBC(PKCS7(sha512(gzip(json)) || gzip(json)))
//   - KDF：sha512(random) → sha512(前值 || 固定盐) → 前 32B 切 key[0:16] / iv[16:32]
//   - 响应 JSON 的 device_id_str 即合法设备号（10~16 位十进制）
//
// 注意：这里的盐与 internal/deviceproof 的 pepper 不是同一套（那是 icube 设备
// 凭证信封），不要混用。

const (
	// RegisterURL AHA 设备注册端点。
	RegisterURL = "https://log.snssdk.com/service/2/desktop/device_register/"
	// AID 字节系应用 id（Trae CN）。
	AID = 787976
	// AppName 上报用的展示名。
	AppName = "Trae CN"
	// Package 包名。
	Package = "com.trae.app"
	// Channel 渠道。
	Channel = "stable"
)

// tcMagic tc 信封头。
var tcMagic = []byte{'t', 'c', 0x05, 0x10, 0x00, 0x00}

// tcKDFSalt 固定盐（与应用内常量一致；来自参考实现实测值）。
var tcKDFSalt = func() []byte {
	b, err := hex.DecodeString("4dd4c2e6b83162090e52b3c7a6733ba4" +
		"1cb2462b829ab58a196b39db57177524" +
		"f49baf7f08e8d68d26a72e37c1a95a2f" +
		"1f05a51892aef2949732b62a38aadd58")
	if err != nil {
		panic("aha: bad tc kdf salt")
	}
	return b
}()

// DeviceProfile 参与身份派生的设备档案（空值走缺省）。
type DeviceProfile struct {
	MachineID   string
	DeviceName  string
	DeviceModel string
	AppVersion  string
	OSVersion   string
	Language    string
}

func (p DeviceProfile) withDefaults() DeviceProfile {
	if p.AppVersion == "" {
		p.AppVersion = "3.4.38"
	}
	if p.OSVersion == "" {
		p.OSVersion = "10.0.26300"
	}
	if p.DeviceModel == "" {
		p.DeviceModel = "83DG"
	}
	if p.Language == "" {
		p.Language = "zh-CN"
	}
	return p
}

// Identity 从设备档案派生一套稳定、格式真实的硬件标识（同一档案恒定）。
func Identity(p DeviceProfile) (pcUUID, pcSerial, mac string) {
	p = p.withDefaults()
	seed := strings.Join([]string{p.MachineID, p.DeviceName, p.DeviceModel}, "|")
	sum := sha256.Sum256([]byte(seed))

	raw := make([]byte, 16)
	copy(raw, sum[:16])
	raw[6] = (raw[6] & 0x0F) | 0x40
	raw[8] = (raw[8] & 0x3F) | 0x80
	pcUUID = strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x",
		raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]))

	serialSum := sha256.Sum256([]byte("serial|" + seed))
	hex32 := strings.ToUpper(hex.EncodeToString(serialSum[:16]))
	groups := make([]string, 0, 8)
	for i := 0; i < len(hex32); i += 4 {
		groups = append(groups, hex32[i:i+4])
	}
	pcSerial = strings.Join(groups, "_") + "."

	macSum := sha256.Sum256([]byte("mac|" + seed))
	macBytes := make([]byte, 6)
	copy(macBytes, macSum[:6])
	macBytes[0] = (macBytes[0] & 0xFE) | 0x02
	mac = strings.ToUpper(fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X",
		macBytes[0], macBytes[1], macBytes[2], macBytes[3], macBytes[4], macBytes[5]))
	return
}

// deriveKeys sha512(random) → sha512(前值||salt) → key[0:16], iv[16:32]。
func deriveKeys(random []byte) (key, iv []byte) {
	first := sha512.Sum512(random)
	seed := append(append([]byte(nil), first[:]...), tcKDFSalt...)
	second := sha512.Sum512(seed)
	return second[:16], second[16:32]
}

func pkcs7Pad(data []byte) []byte {
	n := aes.BlockSize - len(data)%aes.BlockSize
	return append(data, bytes.Repeat([]byte{byte(n)}, n)...)
}

func pkcs7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("aha: empty plaintext")
	}
	n := int(data[len(data)-1])
	if n < 1 || n > aes.BlockSize || n > len(data) {
		return nil, errors.New("aha: invalid pkcs7 padding")
	}
	for _, b := range data[len(data)-n:] {
		if int(b) != n {
			return nil, errors.New("aha: invalid pkcs7 padding")
		}
	}
	return data[:len(data)-n], nil
}

// EncryptTC 把明文 JSON 包成 tc 信封；random32 为空时内部随机（测试可传固定值）。
func EncryptTC(raw []byte, random32 []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	compressed := buf.Bytes()
	digest := sha512.Sum512(compressed)
	payload := append(append([]byte(nil), digest[:]...), compressed...)

	if len(random32) == 0 {
		random32 = make([]byte, 32)
		if _, err := rand.Read(random32); err != nil {
			return nil, err
		}
	}
	if len(random32) != 32 {
		return nil, errors.New("aha: random32 must be 32 bytes")
	}
	key, iv := deriveKeys(random32)
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	pt := pkcs7Pad(payload)
	ct := make([]byte, len(pt))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, pt)

	out := make([]byte, 0, len(tcMagic)+32+len(ct))
	out = append(out, tcMagic...)
	out = append(out, random32...)
	out = append(out, ct...)
	return out, nil
}

// DecryptTC 解开 tc 信封（单测自证与排障用）。
func DecryptTC(body []byte) ([]byte, error) {
	if len(body) < len(tcMagic)+32+aes.BlockSize {
		return nil, errors.New("aha: tc envelope too short")
	}
	if !bytes.Equal(body[:len(tcMagic)], tcMagic) {
		return nil, errors.New("aha: unexpected tc magic")
	}
	random := body[len(tcMagic) : len(tcMagic)+32]
	ct := body[len(tcMagic)+32:]
	key, iv := deriveKeys(random)
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("aha: ciphertext not block aligned")
	}
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(blk, iv).CryptBlocks(pt, ct)
	pt, err = pkcs7Unpad(pt)
	if err != nil {
		return nil, err
	}
	if len(pt) < sha512.Size {
		return nil, errors.New("aha: truncated tc payload")
	}
	digest, compressed := pt[:sha512.Size], pt[sha512.Size:]
	want := sha512.Sum512(compressed)
	if !bytes.Equal(digest, want[:]) {
		return nil, errors.New("aha: tc digest mismatch")
	}
	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(io.LimitReader(zr, 1<<20))
}

// BuildRegisterPayload 组装注册请求（query/headers/body）。
func BuildRegisterPayload(p DeviceProfile, now time.Time) (url.Values, map[string]string, []byte, error) {
	p = p.withDefaults()
	pcUUID, pcSerial, mc := Identity(p)

	header := map[string]any{
		"device_id":       0,
		"install_id":      0,
		"aid":             AID,
		"os":              "Windows",
		"device_platform": "PC",
		"mc":              mc,
		"channel":         Channel,
		"package":         Package,
		"language":        p.Language,
		"app_version":     p.AppVersion,
		"os_version":      p.OSVersion,
		"device_model":    p.DeviceModel,
		"time_zone":       8,
		"tz_name":         "Asia/Shanghai",
		"tz_offset":       28800,
		"app_region":      "cn",
		"app_language":    p.Language,
		"display_name":    AppName,
		"pc_uuid":         pcUUID,
		"pc_serial":       pcSerial,
	}
	body := map[string]any{
		"header":    header,
		"_gen_time": float64(now.UnixMilli()) / 1000.0,
		"magic_tag": "ss_app_log",
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, nil, nil, err
	}
	enc, err := EncryptTC(raw, nil)
	if err != nil {
		return nil, nil, nil, err
	}

	q := url.Values{}
	q.Set("aid", fmt.Sprint(AID))
	q.Set("channel", Channel)
	q.Set("os", "Windows")
	q.Set("os_version", p.OSVersion)
	q.Set("device_platform", "PC")
	q.Set("version_code", p.AppVersion)
	q.Set("pc_uuid", pcUUID)
	q.Set("pc_serial", pcSerial)
	q.Set("tt_data", "a")

	// 不手写 Accept-Encoding：Go 只有在该头**未设置**时才自动协商并透明解压响应；
	// 手写会让 gzip 响应直接进 json.Unmarshal（复审 P0）。
	h := map[string]string{
		"Content-Type": "application/octet-stream;tt-data=a",
		"User-Agent":   "",
	}
	return q, h, enc, nil
}

var deviceIDPattern = regexp.MustCompile(`^\d{10,16}$`)

// Register 向 AHA 注册设备，返回合法 device_id。
func Register(ctx context.Context, hc *http.Client, p DeviceProfile) (string, error) {
	return registerAt(ctx, hc, p, RegisterURL)
}

// registerAt 与 Register 相同，但可指定端点（单测用）。
func registerAt(ctx context.Context, hc *http.Client, p DeviceProfile, endpoint string) (string, error) {
	q, headers, body, err := BuildRegisterPayload(p, time.Now())
	if err != nil {
		return "", err
	}
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("aha: http %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	var out struct {
		DeviceIDStr string      `json:"device_id_str"`
		DeviceID    json.Number `json:"device_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("aha: bad json: %s", truncate(string(raw), 200))
	}
	id := strings.TrimSpace(out.DeviceIDStr)
	if id == "" {
		id = strings.TrimSpace(out.DeviceID.String())
	}
	if !deviceIDPattern.MatchString(id) {
		return "", fmt.Errorf("aha: upstream rejected device register: %s", truncate(string(raw), 300))
	}
	return id, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
