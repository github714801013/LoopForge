package objectstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sync"
	"time"
)

// MemoryStore 是线程安全的进程内对象存储，供测试与 fake 场景使用。
type MemoryStore struct {
	mu      sync.RWMutex
	objects map[string]memoryObject
}

type memoryObject struct {
	data   []byte
	object Object
}

// NewMemoryStore 创建空的线程安全内存存储。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{objects: map[string]memoryObject{}}
}

// Ping 恒返回 nil，内存存储无需连通性检查。
func (m *MemoryStore) Ping(context.Context) error { return nil }

// Put 校验声明长度并保存对象及其 SHA-256。
func (m *MemoryStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (Object, error) {
	if size < 0 {
		return Object{}, fmt.Errorf("objectstore: put %q: negative size %d", key, size)
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return Object{}, fmt.Errorf("objectstore: put %q: read: %w", key, err)
	}
	if int64(len(data)) != size {
		return Object{}, fmt.Errorf("objectstore: put %q: size mismatch: declared %d, read %d", key, size, len(data))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	object := Object{
		Key:         key,
		Size:        size,
		ContentType: contentType,
		SHA256:      sha,
		ETag:        `"` + sha + `"`,
		ModTime:     time.Now().UTC(),
	}
	m.mu.Lock()
	m.objects[key] = memoryObject{data: data, object: object}
	m.mu.Unlock()
	return object, nil
}

// Open 返回可定位读取器；对象缺失时返回 ErrNotFound。
func (m *MemoryStore) Open(ctx context.Context, key string) (Reader, error) {
	m.mu.RLock()
	stored, ok := m.objects[key]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("objectstore: open %q: %w", key, ErrNotFound)
	}
	return &memoryReader{data: stored.data, object: stored.object}, nil
}

// Head 返回对象元数据；对象缺失时返回 ErrNotFound。
func (m *MemoryStore) Head(ctx context.Context, key string) (Object, error) {
	m.mu.RLock()
	stored, ok := m.objects[key]
	m.mu.RUnlock()
	if !ok {
		return Object{}, fmt.Errorf("objectstore: head %q: %w", key, ErrNotFound)
	}
	return stored.object, nil
}

// Delete 删除对象；对象不存在也视为成功。
func (m *MemoryStore) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

type memoryReader struct {
	data   []byte
	pos    int64
	object Object
}

func (r *memoryReader) Read(p []byte) (int, error) {
	if r.pos >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += int64(n)
	return n, nil
}

func (r *memoryReader) Seek(offset int64, whence int) (int64, error) {
	target, err := seekTarget(offset, whence, r.pos, r.object.Size)
	if err != nil {
		return 0, err
	}
	r.pos = target
	return target, nil
}

func (r *memoryReader) Close() error { return nil }

func (r *memoryReader) Stat() (Object, error) { return r.object, nil }

func seekTarget(offset int64, whence int, pos, size int64) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = pos + offset
	case io.SeekEnd:
		target = size + offset
	default:
		return 0, fmt.Errorf("objectstore: invalid whence %d", whence)
	}
	if target < 0 || target > size {
		return 0, fmt.Errorf("objectstore: seek to %d out of range [0,%d]", target, size)
	}
	return target, nil
}
