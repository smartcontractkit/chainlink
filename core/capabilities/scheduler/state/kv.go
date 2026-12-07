package state

// KV is the key-value store the scheduling state transition runs over. It has
// the same signatures and nil semantics as libocr's
// ocr3_1types.KeyValueStateReadWriter, so the Phase 1 OCR3.1 plugin can pass
// its store in unchanged. Read returns (nil, nil) for a missing key.
type KV interface {
	Read(key []byte) ([]byte, error)
	Write(key, value []byte) error
	Delete(key []byte) error
}

// MemoryKV is an in-memory KV for Phase 0 and tests. It is not safe for
// concurrent use.
type MemoryKV struct {
	m map[string][]byte
}

func NewMemoryKV() *MemoryKV {
	return &MemoryKV{m: make(map[string][]byte)}
}

func (kv *MemoryKV) Read(key []byte) ([]byte, error) {
	v, ok := kv.m[string(key)]
	if !ok {
		return nil, nil
	}
	out := make([]byte, len(v))
	copy(out, v)
	return out, nil
}

func (kv *MemoryKV) Write(key, value []byte) error {
	v := make([]byte, len(value))
	copy(v, value)
	kv.m[string(key)] = v
	return nil
}

func (kv *MemoryKV) Delete(key []byte) error {
	delete(kv.m, string(key))
	return nil
}

// Keys returns a snapshot of all keys, for tests.
func (kv *MemoryKV) Keys() []string {
	keys := make([]string, 0, len(kv.m))
	for k := range kv.m {
		keys = append(keys, k)
	}
	return keys
}
