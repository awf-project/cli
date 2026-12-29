package eval

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"maps"
	"sync"
)

type evaluationCacheKey string

func newEvaluationCacheKey(operation string, inputs map[string]any, provider, model, revision string) evaluationCacheKey {
	fields := []any{operation, inputs, provider, model, revision}
	hash := sha256.New()
	for _, field := range fields {
		encoded, err := json.Marshal(field)
		if err != nil {
			encoded = []byte("null")
		}
		writeLengthDelimited(hash, encoded)
	}
	return evaluationCacheKey(hex.EncodeToString(hash.Sum(nil)))
}

type byteWriter interface {
	Write([]byte) (int, error)
}

func writeLengthDelimited(writer byteWriter, value []byte) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = writer.Write(size[:]) //nolint:errcheck // Hash writers cannot return write errors.
	_, _ = writer.Write(value)   //nolint:errcheck // Hash writers cannot return write errors.
}

type evaluationMemo struct {
	mu      sync.RWMutex
	entries map[evaluationCacheKey]map[string]any
}

func newEvaluationMemo() *evaluationMemo {
	return &evaluationMemo{entries: make(map[evaluationCacheKey]map[string]any)}
}

func (m *evaluationMemo) Get(key evaluationCacheKey) (map[string]any, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.RLock()
	value, ok := m.entries[key]
	m.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return cloneEvaluationData(value), true
}

func (m *evaluationMemo) Put(key evaluationCacheKey, data map[string]any) {
	if m == nil || data == nil {
		return
	}
	m.mu.Lock()
	m.entries[key] = cloneEvaluationData(data)
	m.mu.Unlock()
}

const evaluationCacheCapacity = 256

type evaluationCache struct {
	mu      sync.RWMutex
	entries map[evaluationCacheKey]map[string]any
	order   []evaluationCacheKey
}

func (c *evaluationCache) Get(key evaluationCacheKey) (map[string]any, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	value, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return maps.Clone(value), true
}

func (c *evaluationCache) Put(key evaluationCacheKey, data map[string]any) {
	if c == nil || data == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[evaluationCacheKey]map[string]any)
	}
	if _, exists := c.entries[key]; !exists {
		if len(c.order) == evaluationCacheCapacity {
			delete(c.entries, c.order[0])
			c.order = c.order[1:]
		}
		c.order = append(c.order, key)
	}
	c.entries[key] = maps.Clone(data)
}

func cloneEvaluationData(data map[string]any) map[string]any {
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	var cloned map[string]any
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		return nil
	}
	return cloned
}
