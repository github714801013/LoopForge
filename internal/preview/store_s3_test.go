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
	"testing"

	"agentflow/internal/objectstore"
)

// s3LegacyStub 模拟 legacy DBStore，并记录调用次数以断言 S3 路径不回写、不误回退。
type s3LegacyStub struct {
	blobs   map[string][]byte
	puts    int
	opens   int
	deletes int
}

func (s *s3LegacyStub) Put(_ context.Context, key string, src io.Reader, _ int64, _ string) error {
	s.puts++
	body, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	s.blobs[key] = body
	return nil
}

func (s *s3LegacyStub) Open(_ context.Context, key string) (io.ReadSeekCloser, Object, error) {
	s.opens++
	body, ok := s.blobs[key]
	if !ok {
		return nil, Object{}, fmt.Errorf("%w: blob %s", ErrPreviewNotFound, key)
	}
	return memBlob{bytes.NewReader(body)}, Object{Key: key, SHA256: ContentKey(key), Size: int64(len(body))}, nil
}

func (s *s3LegacyStub) Delete(_ context.Context, key string) error {
	s.deletes++
	delete(s.blobs, key)
	return nil
}

// s3OpenErrorStore 让 Open 返回任意错误，用于验证非 NotFound 错误不静默回退。
type s3OpenErrorStore struct {
	*objectstore.MemoryStore
	err error
}

func (s *s3OpenErrorStore) Open(context.Context, string) (objectstore.Reader, error) {
	return nil, s.err
}

func TestNewStoreSelectsS3StoreWhenConfigured(t *testing.T) {
	objects := objectstore.NewMemoryStore()
	legacy := &s3LegacyStub{blobs: map[string][]byte{}}
	store := NewStore(objects, legacy)
	if _, ok := store.(*S3Store); !ok {
		t.Fatalf("store type=%T; want *S3Store", store)
	}
}

func TestS3StoreRoundTrip(t *testing.T) {
	objectstore.Configure(objectstore.Settings{Prefix: "loopforge/"})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	objects := objectstore.NewMemoryStore()
	legacy := &s3LegacyStub{blobs: map[string][]byte{}}
	store := NewS3Store(objects, legacy)
	body := []byte("tar.zst preview bundle")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	ctx := context.Background()

	if err := store.Put(ctx, sha, bytes.NewReader(body), int64(len(body)), sha); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if legacy.puts != 0 {
		t.Fatalf("Put wrote legacy store %d times", legacy.puts)
	}
	object, err := objects.Head(ctx, "loopforge/previews/"+sha)
	if err != nil {
		t.Fatalf("S3 object missing: %v", err)
	}
	if object.ContentType != "application/octet-stream" || object.Size != int64(len(body)) {
		t.Fatalf("stored object = %+v", object)
	}

	// S3 命中时优先于 legacy 同 key 内容。
	legacy.blobs[sha] = []byte("legacy copy")
	reader, opened, err := store.Open(ctx, sha)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if opened.Key != sha || opened.SHA256 != sha || opened.Size != int64(len(body)) {
		t.Fatalf("opened object = %+v", opened)
	}
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("ReadAll = %q, %v", got, err)
	}
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	again, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(again, body) {
		t.Fatalf("re-read = %q, %v", again, err)
	}
	_ = reader.Close()
	if legacy.opens != 0 {
		t.Fatalf("Open consulted legacy although S3 had the blob")
	}

	if err := store.Delete(ctx, sha); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := objects.Head(ctx, "loopforge/previews/"+sha); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("S3 object survived delete: %v", err)
	}
	if _, ok := legacy.blobs[sha]; ok {
		t.Fatal("legacy blob survived delete")
	}
	if err := store.Delete(ctx, sha); err != nil {
		t.Fatalf("repeat Delete = %v, want nil", err)
	}
}

func TestS3StorePutValidatesSizeAndSHA256(t *testing.T) {
	objectstore.Configure(objectstore.Settings{})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	objects := objectstore.NewMemoryStore()
	legacy := &s3LegacyStub{blobs: map[string][]byte{}}
	store := NewS3Store(objects, legacy)
	body := []byte("bundle")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		size int64
		sum  string
	}{
		{"short size", int64(len(body)) - 1, sha},
		{"long size", int64(len(body)) + 1, sha},
		{"wrong sha256", int64(len(body)), strings.Repeat("0", 64)},
	} {
		if err := store.Put(ctx, sha, bytes.NewReader(body), tc.size, tc.sum); err == nil {
			t.Fatalf("%s accepted", tc.name)
		}
	}
	if _, err := objects.Head(ctx, "previews/"+sha); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("invalid Put stored an object: %v", err)
	}
	if legacy.puts != 0 {
		t.Fatalf("invalid Put wrote legacy store %d times", legacy.puts)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.Put(canceled, sha, bytes.NewReader(body), int64(len(body)), sha); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Put = %v", err)
	}
}

func TestS3StoreOpenFallsBackOnlyOnNotFound(t *testing.T) {
	objectstore.Configure(objectstore.Settings{})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	objects := objectstore.NewMemoryStore()
	legacy := &s3LegacyStub{blobs: map[string][]byte{"legacy-only": []byte("legacy bundle")}}
	store := NewS3Store(objects, legacy)
	ctx := context.Background()

	reader, opened, err := store.Open(ctx, "legacy-only")
	if err != nil {
		t.Fatalf("Open legacy fallback: %v", err)
	}
	got, err := io.ReadAll(reader)
	if err != nil || string(got) != "legacy bundle" || opened.Size != int64(len("legacy bundle")) {
		t.Fatalf("legacy read = %q, %+v, %v", got, opened, err)
	}
	_ = reader.Close()
	if legacy.opens != 1 {
		t.Fatalf("legacy opens = %d, want 1", legacy.opens)
	}
	if _, _, err := store.Open(ctx, "missing-everywhere"); !errors.Is(err, ErrPreviewNotFound) {
		t.Fatalf("missing in both stores = %v, want ErrPreviewNotFound", err)
	}

	// 非 NotFound 的 S3 错误必须直接返回，不得回退 legacy。
	boom := errors.New("s3 unavailable")
	broken := NewS3Store(&s3OpenErrorStore{MemoryStore: objects, err: boom}, legacy)
	if _, _, err := broken.Open(ctx, "legacy-only"); !errors.Is(err, boom) {
		t.Fatalf("S3 error = %v, want %v", err, boom)
	}
	if legacy.opens != 2 {
		t.Fatalf("legacy consulted on non-NotFound error: opens = %d", legacy.opens)
	}
}

func TestNewStoreKeepsDBStoreWhenObjectStorageDisabled(t *testing.T) {
	objectstore.Configure(objectstore.Settings{})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	legacy := &s3LegacyStub{blobs: map[string][]byte{}}
	if got := NewStore(objectstore.Current(), legacy); got != legacy {
		t.Fatalf("disabled object store selected %T, want legacy store", got)
	}

	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	got := NewStore(objectstore.Current(), legacy)
	store, ok := got.(*S3Store)
	if !ok || store.objects != objects || store.legacy != legacy {
		t.Fatalf("enabled object store selected %T", got)
	}
}
