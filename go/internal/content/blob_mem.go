package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"sync"
)

// MemoryStore is the in-memory BlobStore test double. Versions are the content SHA-256.
type MemoryStore struct {
	mu   sync.RWMutex
	objs map[string]memObject
}

type memObject struct {
	data []byte
	info ObjectInfo
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{objs: map[string]memObject{}} }

func memInfo(key string, data []byte) ObjectInfo {
	sum := sha256.Sum256(data)
	return ObjectInfo{Key: key, Version: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}

func (m *MemoryStore) Put(_ context.Context, key string, body io.Reader, opts PutOptions) (ObjectInfo, error) {
	if !ValidKey(key) {
		return ObjectInfo{}, ErrInvalidKey
	}
	data, err := readLimited(body, limitOf(opts))
	if err != nil {
		return ObjectInfo{}, err
	}
	if opts.ExactSize > 0 && int64(len(data)) != opts.ExactSize {
		return ObjectInfo{}, ErrSizeMismatch
	}
	info := memInfo(key, data)
	m.mu.Lock()
	m.objs[key] = memObject{data, info}
	m.mu.Unlock()
	return info, nil
}

func (m *MemoryStore) lookup(key, version string) (memObject, error) {
	if !ValidKey(key) {
		return memObject{}, ErrInvalidKey
	}
	m.mu.RLock()
	o, ok := m.objs[key]
	m.mu.RUnlock()
	if !ok {
		return memObject{}, ErrNotFound
	}
	if version != "" && o.info.Version != version {
		return memObject{}, ErrVersionMismatch
	}
	return o, nil
}

func (m *MemoryStore) Stat(_ context.Context, key, version string) (ObjectInfo, error) {
	o, err := m.lookup(key, version)
	return o.info, err
}

func (m *MemoryStore) Read(_ context.Context, key, version string) (io.ReadCloser, ObjectInfo, error) {
	o, err := m.lookup(key, version)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	return io.NopCloser(bytes.NewReader(o.data)), o.info, nil
}

func (m *MemoryStore) Finalize(_ context.Context, req FinalizeRequest) (ObjectInfo, error) {
	if !ValidKey(req.Dst) || req.SrcVersion == "" {
		return ObjectInfo{}, ErrInvalidKey
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	src, ok := m.objs[req.Src]
	if !ok {
		return ObjectInfo{}, ErrNotFound
	}
	if src.info.Version != req.SrcVersion {
		return ObjectInfo{}, ErrVersionMismatch
	}
	if dst, ok := m.objs[req.Dst]; ok {
		if dst.info.Version == req.SrcVersion {
			return dst.info, nil
		}
		return ObjectInfo{}, ErrExists
	}
	info := src.info
	info.Key = req.Dst
	m.objs[req.Dst] = memObject{append([]byte(nil), src.data...), info}
	return info, nil
}

func (m *MemoryStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.objs, key)
	m.mu.Unlock()
	return nil
}

// Keys lists stored keys (test inspection only).
func (m *MemoryStore) Keys() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for k := range m.objs {
		out = append(out, k)
	}
	return out
}
