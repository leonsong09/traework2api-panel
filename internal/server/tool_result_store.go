package server

import (
	"container/list"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// tool_result_store.go 网关内部缓存超长工具结果，供 read_tool_result 分段读取。
//
// 动机（借鉴 taylorpelisse/Trae-mouth 的 tool_result_store）：客户端把 100KB+
// 的工具输出原样塞进请求时，上游要么按上下文超长拒掉（4026），要么把大段 token
// 全价计费。网关把原文留在进程内、出站只发首尾折叠版，模型需要细节时用
// read_tool_result 分段取回——信息不丢，token 可控。
//
// 隔离：每个请求生成独立命名空间 ns，折叠键 = ns-<callID 摘要>，模型只看到这个
// 键。并发请求/多租户用同样的 tool_call_id（call_0 之类）也不会互相覆盖。
//
// 边界：纯内存、单进程；重启即丢（ReadChunk 会明确告诉模型重新调用原工具）。

const (
	readToolResultName   = "read_tool_result"
	defaultChunkMaxChars = 4000
	// defaultChunkMaxBytes 与 Trae-mouth 对齐：一次最多回 12000 字节，避免单个
	// 回读结果本身又撑爆上下文。
	defaultChunkMaxBytes = 12000
)

type toolResultStoreConfig struct {
	MaxEntries     int
	MaxTotalBytes  int64
	MaxSingleBytes int64
	TTL            time.Duration
}

type toolResultEntry struct {
	key   string
	text  string
	bytes int64
	at    time.Time
}

type toolResultStore struct {
	mu         sync.Mutex
	cfg        toolResultStoreConfig
	entries    map[string]*list.Element
	lru        *list.List
	totalBytes int64
	now        func() time.Time
}

func newToolResultStore(cfg toolResultStoreConfig) *toolResultStore {
	return &toolResultStore{
		cfg:     normalizeStoreConfig(cfg),
		entries: make(map[string]*list.Element),
		lru:     list.New(),
		now:     time.Now,
	}
}

func normalizeStoreConfig(cfg toolResultStoreConfig) toolResultStoreConfig {
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = 64
	}
	if cfg.MaxTotalBytes <= 0 {
		cfg.MaxTotalBytes = 32 << 20 // 32 MiB
	}
	if cfg.MaxSingleBytes <= 0 {
		cfg.MaxSingleBytes = 4 << 20 // 4 MiB
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 6 * time.Hour
	}
	return cfg
}

// Put 存入原文；超过单条上限时拒绝（返回 false，调用方仍折叠但提示无法回读）。
func (s *toolResultStore) Put(key, text string) bool {
	if s == nil || key == "" || text == "" {
		return false
	}
	n := int64(len(text))
	if n > s.cfg.MaxSingleBytes {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.entries[key]; ok {
		s.removeLocked(el)
	}
	for len(s.entries) >= s.cfg.MaxEntries || s.totalBytes+n > s.cfg.MaxTotalBytes {
		back := s.lru.Back()
		if back == nil {
			break
		}
		s.removeLocked(back)
	}
	el := s.lru.PushFront(&toolResultEntry{key: key, text: text, bytes: n, at: s.now()})
	s.entries[key] = el
	s.totalBytes += n
	return true
}

func (s *toolResultStore) removeLocked(el *list.Element) {
	e := el.Value.(*toolResultEntry)
	s.lru.Remove(el)
	delete(s.entries, e.key)
	s.totalBytes -= e.bytes
}

// get 取条目（含 TTL 与 LRU 触达）。
func (s *toolResultStore) get(key string) (*toolResultEntry, bool) {
	if s == nil || key == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.entries[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*toolResultEntry)
	if s.now().Sub(e.at) > s.cfg.TTL {
		s.removeLocked(el)
		return nil, false
	}
	s.lru.MoveToFront(el)
	return e, true
}

func (s *toolResultStore) Get(key string) (string, bool) {
	e, ok := s.get(key)
	if !ok {
		return "", false
	}
	return e.text, true
}

func (s *toolResultStore) Has(key string) bool {
	_, ok := s.get(key)
	return ok
}

// ReadChunk 按字符（rune）切一段，返回带页眉页脚的文本。
// offset/limit 以字符计；maxBytes 封顶本次返回的字节数（不切坏 UTF-8）。
func (s *toolResultStore) ReadChunk(key string, offset, limit, maxBytes int) string {
	e, ok := s.get(key)
	if !ok {
		return fmt.Sprintf("[工具结果 %s 未找到或已过期（网关内存缓存 %s）。如需原文请重新调用产生它的工具。]", key, s.cfg.TTL)
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = defaultChunkMaxChars
	}
	if maxBytes <= 0 {
		maxBytes = defaultChunkMaxBytes
	}
	runes := []rune(e.text)
	total := len(runes)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	chunk := runes[offset:end]
	acc := 0
	for i, r := range chunk {
		n := utf8.RuneLen(r)
		if acc+n > maxBytes {
			chunk = chunk[:i]
			break
		}
		acc += n
	}
	if len(chunk) == 0 {
		return fmt.Sprintf("[工具结果 %s 全文 %d 字符，offset=%d 已到结尾]", key, total, offset)
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("[工具结果 %s 全文 %d 字符，本次 offset=%d 返回 %d 字符]\n", key, total, offset, len(chunk)))
	b.WriteString(string(chunk))
	if offset+len(chunk) < total {
		b.WriteString(fmt.Sprintf("\n[还有 %d 字符未读，下一次 offset=%d]", total-offset-len(chunk), offset+len(chunk)))
	} else {
		b.WriteString("\n[已读到结尾]")
	}
	return b.String()
}

func (s *toolResultStore) Stats() (int, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries), s.totalBytes
}

// compactToolResult 把超长工具结果折叠成「首段 + 提示 + 尾段」。
// resultKey 是回读键（含请求命名空间），nextOffset 是首段之后的字符位置。
func compactToolResult(resultKey, raw string, headBytes, tailBytes int) (string, int) {
	if headBytes <= 0 {
		headBytes = 4000
	}
	if tailBytes < 0 {
		tailBytes = 0
	}
	if len(raw) <= headBytes+tailBytes {
		return raw, utf8.RuneCountInString(raw)
	}
	head := raw[:headBytes]
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	tail := ""
	if tailBytes > 0 {
		tail = raw[len(raw)-tailBytes:]
		for len(tail) > 0 && !utf8.ValidString(tail) {
			tail = tail[1:]
		}
	}
	total := utf8.RuneCountInString(raw)
	nextOffset := utf8.RuneCountInString(head)
	var b strings.Builder
	b.WriteString(head)
	b.WriteString(fmt.Sprintf(
		"\n\n…[工具结果过长已折叠：全文 %d 字符，这里只保留首 %d 与尾 %d 字符。]"+
			"需要中间内容时调用 %s(result_key=%q, offset=%d, limit=%d) 分段读取。\n\n",
		total, nextOffset, utf8.RuneCountInString(tail), readToolResultName, resultKey, nextOffset, defaultChunkMaxChars))
	b.WriteString(tail)
	return b.String(), nextOffset
}

// newRequestNS 生成请求级命名空间（8 字节随机 hex）。
func newRequestNS() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ns-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// shortKey 把 callID 压成稳定短摘要（避免超长 ID 塞进提示文案）。
func shortKey(callID string) string {
	if callID == "" {
		return "anon"
	}
	if len(callID) <= 24 {
		return callID
	}
	sum := sha1.Sum([]byte(callID))
	return hex.EncodeToString(sum[:6])
}
