package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestMemoryStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	body := []byte("hello object store")

	obj, err := store.Put(ctx, "a/b.txt", bytes.NewReader(body), int64(len(body)), "text/plain")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if obj.Key != "a/b.txt" || obj.Size != int64(len(body)) {
		t.Fatalf("unexpected object: %+v", obj)
	}
	if obj.SHA256 != sha256Hex(body) {
		t.Fatalf("SHA256 = %q, want %q", obj.SHA256, sha256Hex(body))
	}
	if obj.ContentType != "text/plain" {
		t.Fatalf("ContentType = %q", obj.ContentType)
	}
	if obj.ETag == "" || obj.ModTime.IsZero() {
		t.Fatalf("missing ETag/ModTime: %+v", obj)
	}

	head, err := store.Head(ctx, "a/b.txt")
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head.SHA256 != obj.SHA256 || head.Size != obj.Size || head.ContentType != obj.ContentType {
		t.Fatalf("Head = %+v, want %+v", head, obj)
	}

	reader, err := store.Open(ctx, "a/b.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	stat, err := reader.Stat()
	if err != nil || stat.SHA256 != obj.SHA256 || stat.Size != obj.Size {
		t.Fatalf("Stat = %+v, %v", stat, err)
	}
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("ReadAll = %q, %v", got, err)
	}
	// 读完后 Seek 回开头应能重新读取。
	if pos, err := reader.Seek(0, io.SeekStart); err != nil || pos != 0 {
		t.Fatalf("Seek(0, start) = %d, %v", pos, err)
	}
	got, err = io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("ReadAll after rewind = %q, %v", got, err)
	}

	if pos, err := reader.Seek(6, io.SeekStart); err != nil || pos != 6 {
		t.Fatalf("Seek(6, start) = %d, %v", pos, err)
	}
	got, err = io.ReadAll(reader)
	if err != nil || string(got) != "object store" {
		t.Fatalf("range read = %q, %v", got, err)
	}

	if pos, err := reader.Seek(0, io.SeekEnd); err != nil || pos != int64(len(body)) {
		t.Fatalf("Seek(0, end) = %d, %v", pos, err)
	}
	if pos, err := reader.Seek(-5, io.SeekEnd); err != nil || pos != int64(len(body)-5) {
		t.Fatalf("Seek(-5, end) = %d, %v", pos, err)
	}
	got, err = io.ReadAll(reader)
	if err != nil || string(got) != "store" {
		t.Fatalf("tail read = %q, %v", got, err)
	}
	if _, err := reader.Seek(int64(len(body))+1, io.SeekStart); err == nil {
		t.Fatal("Seek beyond end succeeded")
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMemoryStoreNotFoundAndDelete(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	if _, err := store.Head(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Head missing error = %v, want ErrNotFound", err)
	}
	if _, err := store.Open(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open missing error = %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, "missing"); err != nil {
		t.Fatalf("Delete missing = %v, want nil", err)
	}

	body := []byte("data")
	if _, err := store.Put(ctx, "k", bytes.NewReader(body), int64(len(body)), ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Delete(ctx, "k"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Head(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Head after delete = %v, want ErrNotFound", err)
	}
}

func TestMemoryStoreRejectsSizeMismatch(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	body := []byte("data")
	for _, size := range []int64{int64(len(body)) - 1, int64(len(body)) + 1} {
		if _, err := store.Put(ctx, "k", bytes.NewReader(body), size, ""); err == nil {
			t.Fatalf("Put with size %d succeeded", size)
		}
	}
	if _, err := store.Head(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("object stored despite size mismatch: %v", err)
	}
}

func TestKey(t *testing.T) {
	Configure(Settings{Prefix: "loopforge/"})
	t.Cleanup(func() { Configure(Settings{}) })

	key, err := Key("attachments", "u1", "a.bin")
	if err != nil || key != "loopforge/attachments/u1/a.bin" {
		t.Fatalf("Key = %q, %v", key, err)
	}
	key, err = Key("skills", "s1", "dir/file.txt")
	if err != nil || key != "loopforge/skills/s1/dir/file.txt" {
		t.Fatalf("Key nested = %q, %v", key, err)
	}

	Configure(Settings{})
	key, err = Key("previews", "abc")
	if err != nil || key != "previews/abc" {
		t.Fatalf("Key without prefix = %q, %v", key, err)
	}

	for _, parts := range [][]string{
		{".."},
		{"a", "..", "b"},
		{"a/../b"},
		{"/etc/passwd"},
		{"a//b"},
		{"a/./b"},
		{""},
	} {
		if _, err := Key(parts...); err == nil {
			t.Fatalf("Key(%q) accepted invalid path", parts)
		}
	}

	for _, prefix := range []string{"../evil", "/absolute", "a/../b", "a//b"} {
		Configure(Settings{Prefix: prefix})
		if _, err := Key("x"); err == nil {
			t.Fatalf("Key accepted invalid prefix %q", prefix)
		}
	}
}
