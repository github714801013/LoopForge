package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeS3Object struct {
	data        []byte
	contentType string
	sha256      string
	modTime     time.Time
}

type fakeS3 struct {
	mu        sync.Mutex
	bucket    string
	objects   map[string]fakeS3Object
	gets      int
	lastRange string
}

func newFakeS3(t *testing.T) (*fakeS3, *httptest.Server) {
	t.Helper()
	fake := &fakeS3{bucket: "test-bucket", objects: map[string]fakeS3Object{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return fake, srv
}

func writeObjectHeaders(w http.ResponseWriter, obj fakeS3Object, size int) {
	w.Header().Set("Content-Length", strconv.Itoa(size))
	w.Header().Set("Content-Type", obj.contentType)
	w.Header().Set("ETag", `"`+obj.sha256+`"`)
	w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
	w.Header().Set("x-amz-meta-sha256", obj.sha256)
}

func writeS3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message><RequestId>req</RequestId></Error>`, code, code)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/")
	if p == f.bucket && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if !strings.HasPrefix(p, f.bucket+"/") {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	key := strings.TrimPrefix(p, f.bucket+"/")
	obj, ok := f.objects[key]
	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(data)
		obj = fakeS3Object{
			data:        data,
			contentType: r.Header.Get("Content-Type"),
			sha256:      r.Header.Get("X-Amz-Meta-Sha256"),
			modTime:     time.Now().UTC(),
		}
		if obj.sha256 == "" {
			obj.sha256 = hex.EncodeToString(sum[:])
		}
		f.objects[key] = obj
		w.Header().Set("ETag", `"`+obj.sha256+`"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodHead:
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeObjectHeaders(w, obj, len(obj.data))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		if !ok {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		f.gets++
		f.lastRange = r.Header.Get("Range")
		data := obj.data
		status := http.StatusOK
		if rg := r.Header.Get("Range"); rg != "" {
			start, valid := parseByteRange(rg, int64(len(data)))
			if !valid {
				writeS3Error(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
				return
			}
			data = data[start:]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(obj.data)-1, len(obj.data)))
			status = http.StatusPartialContent
		}
		writeObjectHeaders(w, obj, len(data))
		w.WriteHeader(status)
		w.Write(data)
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func parseByteRange(header string, size int64) (int64, bool) {
	if !strings.HasPrefix(header, "bytes=") || !strings.HasSuffix(header, "-") {
		return 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(header, "bytes="), "-"), 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, false
	}
	return start, true
}

func newTestS3Store(t *testing.T, endpoint string) *S3Store {
	t.Helper()
	store, err := newS3Store(context.Background(), s3Options{
		Bucket:          "test-bucket",
		Region:          "us-east-1",
		Endpoint:        endpoint,
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("newS3Store: %v", err)
	}
	return store
}

func TestS3StoreRoundTrip(t *testing.T) {
	fake, srv := newFakeS3(t)
	store := newTestS3Store(t, srv.URL)
	ctx := context.Background()

	if err := store.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	body := []byte("hello world")
	obj, err := store.Put(ctx, "dir/obj.txt", bytes.NewReader(body), int64(len(body)), "text/plain")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if obj.Key != "dir/obj.txt" || obj.Size != int64(len(body)) || obj.ContentType != "text/plain" {
		t.Fatalf("unexpected object: %+v", obj)
	}
	if obj.SHA256 != sha256Hex(body) || obj.ETag == "" || obj.ModTime.IsZero() {
		t.Fatalf("unexpected object metadata: %+v", obj)
	}
	fake.mu.Lock()
	stored, ok := fake.objects["dir/obj.txt"]
	fake.mu.Unlock()
	if !ok || stored.sha256 != sha256Hex(body) {
		t.Fatalf("stored object metadata = %+v", stored)
	}

	head, err := store.Head(ctx, "dir/obj.txt")
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head.Size != obj.Size || head.SHA256 != obj.SHA256 || head.ContentType != obj.ContentType || head.ModTime.IsZero() {
		t.Fatalf("Head = %+v, want %+v", head, obj)
	}

	reader, err := store.Open(ctx, "dir/obj.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	stat, err := reader.Stat()
	if err != nil || stat.Size != obj.Size || stat.SHA256 != obj.SHA256 {
		t.Fatalf("Stat = %+v, %v", stat, err)
	}
	fake.mu.Lock()
	getsAfterOpen := fake.gets
	fake.mu.Unlock()
	if getsAfterOpen != 0 {
		t.Fatalf("Open issued a GET; body should be lazy")
	}

	if pos, err := reader.Seek(6, io.SeekStart); err != nil || pos != 6 {
		t.Fatalf("Seek(6) = %d, %v", pos, err)
	}
	fake.mu.Lock()
	getsAfterSeek := fake.gets
	fake.mu.Unlock()
	if getsAfterSeek != 0 {
		t.Fatalf("Seek issued a GET; body should be lazy")
	}
	got, err := io.ReadAll(reader)
	if err != nil || string(got) != "world" {
		t.Fatalf("range read = %q, %v", got, err)
	}
	fake.mu.Lock()
	gets, lastRange := fake.gets, fake.lastRange
	fake.mu.Unlock()
	if gets != 1 || lastRange != "bytes=6-" {
		t.Fatalf("GETs = %d, range = %q", gets, lastRange)
	}

	if pos, err := reader.Seek(0, io.SeekEnd); err != nil || pos != int64(len(body)) {
		t.Fatalf("Seek(0, end) = %d, %v", pos, err)
	}
	if n, err := reader.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("Read at end = %d, %v", n, err)
	}
	if pos, err := reader.Seek(-5, io.SeekEnd); err != nil || pos != int64(len(body)-5) {
		t.Fatalf("Seek(-5, end) = %d, %v", pos, err)
	}
	got, err = io.ReadAll(reader)
	if err != nil || string(got) != "world" {
		t.Fatalf("tail read = %q, %v", got, err)
	}
	if pos, err := reader.Seek(0, io.SeekStart); err != nil || pos != 0 {
		t.Fatalf("Seek(0, start) = %d, %v", pos, err)
	}
	got, err = io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("rewind read = %q, %v", got, err)
	}
	if _, err := reader.Seek(int64(len(body))+1, io.SeekStart); err == nil {
		t.Fatal("Seek beyond end succeeded")
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := store.Delete(ctx, "dir/obj.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Head(ctx, "dir/obj.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Head after delete = %v, want ErrNotFound", err)
	}
	if _, err := store.Open(ctx, "dir/obj.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open after delete = %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, "dir/obj.txt"); err != nil {
		t.Fatalf("idempotent Delete = %v", err)
	}
}

func TestS3StoreRejectsSizeMismatch(t *testing.T) {
	fake, srv := newFakeS3(t)
	store := newTestS3Store(t, srv.URL)
	ctx := context.Background()
	body := []byte("data")
	for _, size := range []int64{int64(len(body)) - 1, int64(len(body)) + 1} {
		if _, err := store.Put(ctx, "k", bytes.NewReader(body), size, ""); err == nil {
			t.Fatalf("Put with size %d succeeded", size)
		}
	}
	fake.mu.Lock()
	count := len(fake.objects)
	fake.mu.Unlock()
	if count != 0 {
		t.Fatalf("size mismatch stored %d objects", count)
	}
}

func TestConfigureFromEnvWithFakeS3(t *testing.T) {
	fake, srv := newFakeS3(t)
	setS3Env(t, map[string]string{
		envBucket:          fake.bucket,
		envEndpoint:        srv.URL,
		envAccessKeyID:     "access-key",
		envSecretAccessKey: "secret-key",
		envPrefix:          "loopforge/",
	})
	Configure(Settings{})
	t.Cleanup(func() { Configure(Settings{}) })

	if err := ConfigureFromEnv(context.Background()); err != nil {
		t.Fatalf("ConfigureFromEnv: %v", err)
	}
	if !Enabled() || Current() == nil {
		t.Fatal("object store should be enabled")
	}
	key, err := Key("attachments", "u1", "a.bin")
	if err != nil || key != "loopforge/attachments/u1/a.bin" {
		t.Fatalf("Key = %q, %v", key, err)
	}
}
