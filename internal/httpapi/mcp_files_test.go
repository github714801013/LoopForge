package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
)

func TestMCPFileUploadDownloadDelete(t *testing.T) {
	store := newSkillFileServer(t)
	server := domain.MCPServerDefinition{ID: "custom", Name: "Custom", Scope: "project", ProjectID: "platform", Transport: "stdio", Command: "python3"}
	if err := store.PutMCPServer(server); err != nil {
		t.Fatal(err)
	}
	h := skillFileHandler(t, store)
	rec := requestMultipart(t, h, http.MethodPost, "/api/mcp-servers/custom/files", func(w *multipart.Writer) { addFilePartWithPath(w, "my-mcp/src/server.py", []byte("print('ok')")) })
	if rec.Code != http.StatusOK {
		t.Fatalf("upload=%d %s", rec.Code, rec.Body.String())
	}
	var saved domain.MCPServerDefinition
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.FileRefs) != 1 || saved.FileRefs[0].Path != "src/server.py" {
		t.Fatalf("refs=%#v", saved.FileRefs)
	}
	large := strings.Repeat("x", (1<<20)+1)
	for _, upload := range []struct {
		name    string
		content []byte
	}{
		{"large.txt", []byte(large)},
		{"bundle.zip", zipBytes(t, map[string]string{"large.txt": large}, nil)},
	} {
		rec := requestMultipart(t, h, http.MethodPost, "/api/mcp-servers/custom/files", func(w *multipart.Writer) {
			addFilePart(w, "files", upload.name, upload.content)
		})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "1MB") {
			t.Fatalf("MCP per-file limit not enforced for %s: %d %s", upload.name, rec.Code, rec.Body.String())
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/mcp-servers/custom/files/src/server.py", nil)
	dl := httptest.NewRecorder()
	h.ServeHTTP(dl, req)
	if dl.Code != 200 || !bytes.Equal(dl.Body.Bytes(), []byte("print('ok')")) {
		t.Fatalf("download=%d %q", dl.Code, dl.Body.Bytes())
	}
	req = httptest.NewRequest(http.MethodDelete, "/api/mcp-servers/custom/files/src/server.py", nil)
	del := httptest.NewRecorder()
	h.ServeHTTP(del, req)
	if del.Code != 200 {
		t.Fatalf("delete=%d %s", del.Code, del.Body.String())
	}
}

type storedMCPFileRow struct {
	Path       string
	Content    []byte
	Size       int64
	SHA256     string
	StorageKey string
}

func TestMCPFileUploadUsesObjectStorage(t *testing.T) {
	store := newSkillFileServer(t)
	server := domain.MCPServerDefinition{ID: "s3-mcp", Name: "S3 MCP", Scope: "project", ProjectID: "platform", Transport: "stdio", Command: "python3"}
	if err := store.PutMCPServer(server); err != nil {
		t.Fatal(err)
	}
	objects := enableSkillFileStorage(t)
	ctx := context.Background()
	h := skillFileHandler(t, store)

	rec := requestMultipart(t, h, http.MethodPost, "/api/mcp-servers/s3-mcp/files", func(w *multipart.Writer) {
		addFilePartWithPath(w, "my-mcp/src/server.py", []byte("print('ok')"))
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload=%d %s", rec.Code, rec.Body.String())
	}
	var saved domain.MCPServerDefinition
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.FileRefs) != 1 || saved.FileRefs[0].Path != "src/server.py" {
		t.Fatalf("refs=%#v", saved.FileRefs)
	}
	var rows []storedMCPFileRow
	if err := store.DB.Table("mcp_files").Where("mcp_id = ?", "s3-mcp").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows=%#v", rows)
	}
	row := rows[0]
	if row.StorageKey != testObjectStorageKey("mcp", "s3-mcp", "src/server.py", []byte("print('ok')")) || len(row.Content) != 0 {
		t.Fatalf("unexpected row: %#v", row)
	}
	if head, err := objects.Head(ctx, row.StorageKey); err != nil || head.Size != row.Size || head.SHA256 != row.SHA256 {
		t.Fatalf("object metadata %#v err=%v", head, err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/mcp-servers/s3-mcp/files/src/server.py", nil)
	dl := httptest.NewRecorder()
	h.ServeHTTP(dl, req)
	if dl.Code != 200 || dl.Body.String() != "print('ok')" {
		t.Fatalf("download=%d %q", dl.Code, dl.Body.String())
	}

	// 替换会删除旧对象并能读取新对象。
	rec = requestMultipart(t, h, http.MethodPost, "/api/mcp-servers/s3-mcp/files", func(w *multipart.Writer) {
		addFilePartWithPath(w, "b/main.py", []byte("print('new')"))
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("replace=%d %s", rec.Code, rec.Body.String())
	}
	if _, err := objects.Head(ctx, testObjectStorageKey("mcp", "s3-mcp", "src/server.py", []byte("print('ok')"))); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("replaced object still exists: %v", err)
	}
	newKey := testObjectStorageKey("mcp", "s3-mcp", "main.py", []byte("print('new')"))
	if _, err := objects.Head(ctx, newKey); err != nil {
		t.Fatalf("new object missing: %v", err)
	}

	// 对象存储启用时 MCP 单文件大小限制保持不变。
	large := strings.Repeat("x", (1<<20)+1)
	rec = requestMultipart(t, h, http.MethodPost, "/api/mcp-servers/s3-mcp/files", func(w *multipart.Writer) {
		addFilePart(w, "files", "large.txt", []byte(large))
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "1MB") {
		t.Fatalf("MCP per-file limit not enforced: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := objects.Head(ctx, newKey); err != nil {
		t.Fatalf("rejected upload removed the current object: %v", err)
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/mcp-servers/s3-mcp/files/main.py", nil)
	del := httptest.NewRecorder()
	h.ServeHTTP(del, req)
	if del.Code != 200 {
		t.Fatalf("delete=%d %s", del.Code, del.Body.String())
	}
	if _, err := objects.Head(ctx, newKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("deleted object still exists: %v", err)
	}
}
