package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// ErrNotFound 表示对象不存在，调用方可用 errors.Is 判断。
var ErrNotFound = errors.New("object not found")

// Object 是对象的元数据；ETag 保持服务端返回的带引号格式。
type Object struct {
	Key         string
	Size        int64
	ContentType string
	SHA256      string
	ETag        string
	ModTime     time.Time
}

// Reader 支持流式读取、定位与元数据查询，可直接交给 http.ServeContent。
type Reader interface {
	io.ReadSeekCloser
	Stat() (Object, error)
}

// Store 是对象存储的最小读写接口。
type Store interface {
	Ping(ctx context.Context) error
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (Object, error)
	Open(ctx context.Context, key string) (Reader, error)
	Head(ctx context.Context, key string) (Object, error)
	Delete(ctx context.Context, key string) error
}

// Settings 是进程级对象存储配置；Store 为 nil 表示未启用。
type Settings struct {
	Store  Store
	Prefix string
}

var (
	settingsMu sync.RWMutex
	settings   Settings
)

// Configure 设置进程级对象存储；启动时调用一次。
func Configure(s Settings) {
	settingsMu.Lock()
	settings = s
	settingsMu.Unlock()
}

// Enabled 报告对象存储是否已配置。
func Enabled() bool {
	settingsMu.RLock()
	defer settingsMu.RUnlock()
	return settings.Store != nil
}

// Current 返回当前对象存储；未启用时为 nil。
func Current() Store {
	settingsMu.RLock()
	defer settingsMu.RUnlock()
	return settings.Store
}

// Key 按当前 prefix 拼接对象 key，并拒绝绝对路径与 ".." 等越界片段。
func Key(parts ...string) (string, error) {
	settingsMu.RLock()
	prefix := settings.Prefix
	settingsMu.RUnlock()

	normalized, err := normalizePrefix(prefix)
	if err != nil {
		return "", err
	}
	segments := make([]string, 0, len(parts)+1)
	if normalized != "" {
		segments = append(segments, normalized)
	}
	for _, part := range parts {
		if err := validateRelativePath(part); err != nil {
			return "", fmt.Errorf("objectstore: key part %q: %w", part, err)
		}
		segments = append(segments, part)
	}
	return strings.Join(segments, "/"), nil
}

func normalizePrefix(raw string) (string, error) {
	prefix := strings.TrimSpace(raw)
	if prefix == "" {
		return "", nil
	}
	if strings.HasPrefix(prefix, "/") || strings.HasPrefix(prefix, `\`) {
		return "", fmt.Errorf("objectstore: prefix %q must be relative", raw)
	}
	prefix = strings.TrimSuffix(prefix, "/")
	if err := validateRelativePath(prefix); err != nil {
		return "", fmt.Errorf("objectstore: prefix %q: %w", raw, err)
	}
	return prefix, nil
}

func validateRelativePath(path string) error {
	if path == "" {
		return errors.New("empty path")
	}
	if strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\`) {
		return errors.New("absolute path")
	}
	if strings.Contains(path, `\`) {
		return errors.New("backslash in path")
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid segment %q", segment)
		}
	}
	return nil
}
