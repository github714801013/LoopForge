package preview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"agentflow/internal/objectstore"
)

const previewContentType = "application/octet-stream"

// S3Store keeps preview bundles as content-addressed S3 objects. The legacy
// store stays readable so bundles archived before the migration still serve.
type S3Store struct {
	objects objectstore.Store
	legacy  Store
}

// NewStore selects the S3-backed store when object storage is configured and
// keeps the legacy store as the fallback for objects written before it was.
func NewStore(objects objectstore.Store, legacy Store) Store {
	if objects == nil {
		return legacy
	}
	return NewS3Store(objects, legacy)
}

// NewS3Store 使用给定对象存储与 legacy 回退构造预览存储。
func NewS3Store(objects objectstore.Store, legacy Store) *S3Store {
	return &S3Store{objects: objects, legacy: legacy}
}

// Put 校验长度与 SHA-256 后写入按内容寻址的预览对象。
func (s *S3Store) Put(ctx context.Context, key string, src io.Reader, size int64, sha256Hex string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var (
		data []byte
		err  error
	)
	if size > 0 {
		data, err = io.ReadAll(io.LimitReader(src, size+1))
	} else {
		data, err = io.ReadAll(src)
	}
	if err != nil {
		return fmt.Errorf("read preview blob: %w", err)
	}
	if size > 0 && int64(len(data)) != size {
		return fmt.Errorf("preview object size mismatch: got %d want %d", len(data), size)
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if sha256Hex != "" && !strings.EqualFold(got, sha256Hex) {
		return errors.New("preview object sha256 mismatch")
	}
	objectKey, err := objectstore.Key("previews", ContentKey(got))
	if err != nil {
		return err
	}
	_, err = s.objects.Put(ctx, objectKey, bytes.NewReader(data), int64(len(data)), previewContentType)
	return err
}

// Open 优先读取对象存储，仅在对象不存在时回退 legacy 存储。
func (s *S3Store) Open(ctx context.Context, key string) (io.ReadSeekCloser, Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, Object{}, err
	}
	contentKey := ContentKey(key)
	objectKey, err := objectstore.Key("previews", contentKey)
	if err != nil {
		return nil, Object{}, err
	}
	reader, err := s.objects.Open(ctx, objectKey)
	if err == nil {
		stat, statErr := reader.Stat()
		if statErr != nil {
			_ = reader.Close()
			return nil, Object{}, statErr
		}
		return reader, Object{Key: key, SHA256: contentKey, Size: stat.Size}, nil
	}
	if !errors.Is(err, objectstore.ErrNotFound) {
		return nil, Object{}, err
	}
	return s.legacy.Open(ctx, key)
}

// Delete 同时删除对象存储与 legacy 中的预览正文。
func (s *S3Store) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	objectKey, err := objectstore.Key("previews", ContentKey(key))
	if err != nil {
		return err
	}
	return errors.Join(s.objects.Delete(ctx, objectKey), s.legacy.Delete(ctx, key))
}
