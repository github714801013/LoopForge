package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/attachmentstore"
	"agentflow/internal/domain"
)

// TestS3AcceptanceAssistantAttachmentRollback 验证助手附件在完成 S3 上传/迁移元数据后，
// 软删或硬删 assistant_attachment_objects 行仍能回退读取本地 .bin/.json 正文。
func TestS3AcceptanceAssistantAttachmentRollback(t *testing.T) {
	h, owner := workbenchFixture(t)
	objects := enableS3WorkbenchAttachments(t, h.repo)
	ctx := context.Background()

	id := strings.Repeat("c", 32)
	data := []byte("legacy local attachment body")
	name, mimeType, projectID := "local.txt", "text/plain", "workbench"
	dir := workbenchAttachmentDir(owner.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	legacy := workbenchAttachmentRecord{
		AssistantAttachment: domain.AssistantAttachment{ID: id, Name: name, MimeType: mimeType, Size: int64(len(data))},
		ProjectID:           projectID,
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(dir, id+".bin")
	jsonPath := filepath.Join(dir, id+".json")
	if err := os.WriteFile(binPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jsonPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	// 模拟迁移工具：同一 id 上传 S3 并写入元数据，本地 sidecar 保留。
	object, err := attachmentstore.Save(ctx, owner.ID, id, name, mimeType, projectID, data)
	if err != nil {
		t.Fatalf("上传并写入迁移元数据: %v", err)
	}
	row, found, err := h.repo.AssistantAttachmentObject(ctx, owner.ID, id)
	if err != nil || !found {
		t.Fatalf("迁移元数据 found=%v err=%v", found, err)
	}
	if row.StorageKey != object.StorageKey {
		t.Fatalf("元数据 storage_key=%q，期望 %q", row.StorageKey, object.StorageKey)
	}
	if _, err := objects.Head(ctx, row.StorageKey); err != nil {
		t.Fatalf("S3 对象不存在: %v", err)
	}
	sum := sha256.Sum256(data)
	wantSHA := hex.EncodeToString(sum[:])
	rec := downloadWorkbenchFile(t, h, owner, id, "")
	if rec.Code != http.StatusOK || rec.Body.String() != string(data) {
		t.Fatalf("迁移后下载 status=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != `"`+wantSHA+`"` {
		t.Fatalf("迁移后 ETag=%q，期望 %q", got, `"`+wantSHA+`"`)
	}

	// 软删元数据行：读取回退本地 sidecar。
	if err := h.repo.SoftDeleteAssistantAttachmentObject(ctx, owner.ID, id); err != nil {
		t.Fatal(err)
	}
	if _, found, err := h.repo.AssistantAttachmentObject(ctx, owner.ID, id); err != nil || found {
		t.Fatalf("软删后仍查到活跃元数据: found=%v err=%v", found, err)
	}
	rec = downloadWorkbenchFile(t, h, owner, id, "")
	if rec.Code != http.StatusOK || rec.Body.String() != string(data) {
		t.Fatalf("软删回退下载 status=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != "" {
		t.Fatalf("回退本地 sidecar 后不应设置 S3 元数据 ETag: %q", got)
	}

	// 恢复后硬删元数据行：下载同样回退本地正文。
	if err := h.repo.RestoreAssistantAttachmentObject(ctx, owner.ID, id); err != nil {
		t.Fatal(err)
	}
	if err := h.repo.DeleteAssistantAttachmentObject(ctx, owner.ID, id); err != nil {
		t.Fatal(err)
	}
	if _, found, err := h.repo.AssistantAttachmentObjectIncludingDeleted(ctx, owner.ID, id); err != nil || found {
		t.Fatalf("硬删后元数据仍存在: found=%v err=%v", found, err)
	}
	rec = downloadWorkbenchFile(t, h, owner, id, "")
	if rec.Code != http.StatusOK || rec.Body.String() != string(data) {
		t.Fatalf("硬删回退下载 status=%d body=%q", rec.Code, rec.Body.String())
	}

	// 本地 sidecar 保持原样，未被迁移或回滚删除。
	gotBin, err := os.ReadFile(binPath)
	if err != nil || !bytes.Equal(gotBin, data) {
		t.Fatalf("本地 .bin 丢失或被修改: len=%d err=%v", len(gotBin), err)
	}
	gotJSON, err := os.ReadFile(jsonPath)
	if err != nil || !bytes.Equal(gotJSON, raw) {
		t.Fatalf("本地 .json 丢失或被修改: len=%d err=%v", len(gotJSON), err)
	}
}
