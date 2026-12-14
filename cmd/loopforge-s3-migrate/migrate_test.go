package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"agentflow/internal/attachmentstore"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

const testOwner = int64(42)

type migrateFixture struct {
	store   *repo.Store
	objects *objectstore.MemoryStore
	dir     string
}

func newMigrateFixture(t *testing.T) *migrateFixture {
	t.Helper()
	st, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	attachmentstore.Configure(st)
	t.Cleanup(func() {
		attachmentstore.Configure(nil)
		objectstore.Configure(objectstore.Settings{})
		st.Close()
	})
	return &migrateFixture{store: st, objects: objects, dir: t.TempDir()}
}

func attachmentID(seed string) string { return strings.Repeat(seed, 32) }

func (f *migrateFixture) attachmentsDir(t *testing.T, owner int64) string {
	t.Helper()
	dir := filepath.Join(f.dir, strconv.FormatInt(owner, 10), "attachments")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeAttachment 按线上 sidecar 格式写入一对 <id>.json + <id>.bin。
func (f *migrateFixture) writeAttachment(t *testing.T, owner int64, id, name, mimeType, projectID string, data []byte) {
	t.Helper()
	dir := f.attachmentsDir(t, owner)
	record, err := json.Marshal(map[string]any{
		"id":        id,
		"name":      name,
		"mimeType":  mimeType,
		"size":      len(data),
		"projectId": projectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, id+".bin"), data)
	writeTestFile(t, filepath.Join(dir, id+".json"), record)
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func attachmentKey(owner int64, id string) string {
	return "assistant/" + strconv.FormatInt(owner, 10) + "/" + id + "/content"
}

func bodySHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// countingStore 统计写入次数，用来证明 dry-run/verify 不写 S3。
type countingStore struct {
	objectstore.Store
	writes int
}

func (s *countingStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (objectstore.Object, error) {
	s.writes++
	return s.Store.Put(ctx, key, r, size, contentType)
}

func (s *countingStore) Delete(ctx context.Context, key string) error {
	s.writes++
	return s.Store.Delete(ctx, key)
}

// failingPutStore 让指定 key 的上传失败，验证单条失败后其余条目继续。
type failingPutStore struct {
	objectstore.Store
	failKey string
}

func (s failingPutStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (objectstore.Object, error) {
	if key == s.failKey {
		return objectstore.Object{}, errors.New("injected put failure")
	}
	return s.Store.Put(ctx, key, r, size, contentType)
}

// noMetadataStore 隐藏对象 sha256 metadata，模拟 S3 服务端未回传该字段。
type noMetadataStore struct {
	objectstore.Store
}

func (s noMetadataStore) Head(ctx context.Context, key string) (objectstore.Object, error) {
	object, err := s.Store.Head(ctx, key)
	object.SHA256 = ""
	return object, err
}

func TestMigrateAssistantDryRunWritesNothing(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	valid := attachmentID("a")
	f.writeAttachment(t, testOwner, valid, "note.txt", "text/plain", "project-1", []byte("hello"))
	dir := f.attachmentsDir(t, testOwner)

	missingBin := attachmentID("b")
	writeTestFile(t, filepath.Join(dir, missingBin+".json"), []byte(`{"id":"`+missingBin+`","name":"x","mimeType":"text/plain","size":1}`))
	writeTestFile(t, filepath.Join(dir, attachmentID("c")+".json"), []byte("{broken"))
	writeTestFile(t, filepath.Join(dir, attachmentID("d")+".bin"), []byte("orphan"))

	counted := &countingStore{Store: f.objects}
	objectstore.Configure(objectstore.Settings{Store: counted})

	report, err := migrate(ctx, f.store, f.dir, true, false)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if report.Scanned != 4 || report.Planned != 1 || report.Skipped != 3 || report.Migrated != 0 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("dry-run 写入了 %d 个对象", counted.writes)
	}
	if _, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, valid); err != nil || found {
		t.Fatalf("dry-run 写入元数据: found=%v err=%v", found, err)
	}
}

func TestMigrateAssistantUploadsPayloadAndMetadata(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	id := attachmentID("a")
	data := []byte("hello attachment")
	f.writeAttachment(t, testOwner, id, "note.txt", "text/plain", "project-1", data)

	report, err := migrate(ctx, f.store, f.dir, false, false)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if report.Scanned != 1 || report.Migrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}

	row, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, id)
	if err != nil || !found {
		t.Fatalf("metadata found=%v err=%v", found, err)
	}
	wantKey := attachmentKey(testOwner, id)
	if row.Name != "note.txt" || row.MimeType != "text/plain" || row.ProjectID != "project-1" {
		t.Fatalf("metadata=%+v", row)
	}
	if row.SizeBytes != int64(len(data)) || row.SHA256 != bodySHA(data) || row.StorageKey != wantKey {
		t.Fatalf("metadata=%+v", row)
	}

	object, err := f.objects.Head(ctx, wantKey)
	if err != nil {
		t.Fatal(err)
	}
	if object.Size != int64(len(data)) || object.SHA256 != row.SHA256 {
		t.Fatalf("object=%+v", object)
	}

	// 迁移不删除旧文件。
	dir := f.attachmentsDir(t, testOwner)
	for _, suffix := range []string{".bin", ".json"} {
		if _, err := os.Stat(filepath.Join(dir, id+suffix)); err != nil {
			t.Fatalf("旧文件 %s 丢失: %v", id+suffix, err)
		}
	}
}

func TestMigrateAssistantIsIdempotent(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	id := attachmentID("a")
	data := []byte("version one")
	f.writeAttachment(t, testOwner, id, "note.txt", "text/plain", "", data)

	if report, err := migrate(ctx, f.store, f.dir, false, false); err != nil || report.Migrated != 1 {
		t.Fatalf("first migrate report=%+v err=%v", report, err)
	}

	report, err := migrate(ctx, f.store, f.dir, false, false)
	if err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if report.Migrated != 0 || report.Skipped != 1 || report.Failed != 0 {
		t.Fatalf("repeat report=%+v", report)
	}

	// 同 ID 不同 SHA 视为冲突：失败且不覆盖既有对象与元数据。
	dir := f.attachmentsDir(t, testOwner)
	writeTestFile(t, filepath.Join(dir, id+".bin"), []byte("version two"))
	report, err = migrate(ctx, f.store, f.dir, false, false)
	if err == nil {
		t.Fatal("期望 SHA 冲突返回错误")
	}
	if report.Migrated != 0 || report.Failed != 1 {
		t.Fatalf("conflict report=%+v", report)
	}
	row, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, id)
	if err != nil || !found {
		t.Fatalf("metadata found=%v err=%v", found, err)
	}
	if row.SHA256 != bodySHA(data) {
		t.Fatalf("元数据被覆盖: %+v", row)
	}
	object, err := f.objects.Head(ctx, row.StorageKey)
	if err != nil {
		t.Fatal(err)
	}
	if object.SHA256 != bodySHA(data) {
		t.Fatalf("对象被覆盖: %+v", object)
	}
}

func TestMigrateAssistantSkipsSoftDeletedMetadata(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	id := attachmentID("a")
	data := []byte("deleted attachment")
	f.writeAttachment(t, testOwner, id, "note.txt", "text/plain", "", data)
	if err := f.store.PutAssistantAttachmentObject(ctx, repo.AssistantAttachmentObject{
		OwnerUserID: testOwner,
		ID:          id,
		Name:        "note.txt",
		MimeType:    "text/plain",
		SizeBytes:   int64(len(data)),
		SHA256:      bodySHA(data),
		StorageKey:  attachmentKey(testOwner, id),
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SoftDeleteAssistantAttachmentObject(ctx, testOwner, id); err != nil {
		t.Fatal(err)
	}

	counted := &countingStore{Store: f.objects}
	objectstore.Configure(objectstore.Settings{Store: counted})
	report, err := migrate(ctx, f.store, f.dir, false, false)
	if err != nil {
		t.Fatalf("软删元数据不应导致迁移失败: %v", err)
	}
	if report.Scanned != 1 || report.Skipped != 1 || report.Migrated != 0 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("不应重新上传对象，写入 %d 次", counted.writes)
	}
	row, found, err := f.store.AssistantAttachmentObjectIncludingDeleted(ctx, testOwner, id)
	if err != nil || !found {
		t.Fatalf("元数据行丢失: found=%v err=%v", found, err)
	}
	if !row.IsDeleted {
		t.Fatalf("元数据行被复活: %+v", row)
	}
	if row.SHA256 != bodySHA(data) || row.Name != "note.txt" {
		t.Fatalf("元数据行被改写: %+v", row)
	}
	if _, err := f.objects.Head(ctx, attachmentKey(testOwner, id)); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("对象不应存在: %v", err)
	}

	// verify 同样把软删行视为已删除的源数据，不计 unmigrated/missing。
	report, err = migrate(ctx, f.store, f.dir, false, true)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if report.Unmigrated != 0 || report.Missing != 0 || report.Inconsistent != 0 || report.Verified != 0 {
		t.Fatalf("verify report=%+v", report)
	}
	if report.Skipped != 1 {
		t.Fatalf("verify 应把软删行计为 skipped: %+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("verify 不应写对象，写入 %d 次", counted.writes)
	}
}

func TestMigrateAssistantSkipsInvalidSources(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	dir := f.attachmentsDir(t, testOwner)

	missingBin := attachmentID("b")
	writeTestFile(t, filepath.Join(dir, missingBin+".json"), []byte(`{"id":"`+missingBin+`"}`))

	corrupt := attachmentID("c")
	writeTestFile(t, filepath.Join(dir, corrupt+".json"), []byte("{broken"))
	writeTestFile(t, filepath.Join(dir, corrupt+".bin"), []byte("x"))

	orphan := attachmentID("d")
	writeTestFile(t, filepath.Join(dir, orphan+".bin"), []byte("x"))

	invalid := "not-hex"
	writeTestFile(t, filepath.Join(dir, invalid+".json"), []byte(`{"id":"not-hex"}`))
	writeTestFile(t, filepath.Join(dir, invalid+".bin"), []byte("x"))

	mismatch := attachmentID("f")
	writeTestFile(t, filepath.Join(dir, mismatch+".json"), []byte(`{"id":"`+attachmentID("e")+`"}`))
	writeTestFile(t, filepath.Join(dir, mismatch+".bin"), []byte("x"))

	oversize := attachmentID("9")
	writeTestFile(t, filepath.Join(dir, oversize+".json"), []byte(`{"id":"`+oversize+`"}`))
	writeTestFile(t, filepath.Join(dir, oversize+".bin"), make([]byte, assistantAttachmentLimit+1))

	// 非数字 owner 目录（如 attachment-gc）不是附件，不得计入扫描结果。
	if err := os.MkdirAll(filepath.Join(f.dir, "attachment-gc"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(f.dir, "attachment-gc", "marker"), []byte("x"))
	if err := os.MkdirAll(filepath.Join(f.dir, "notes", "attachments"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(f.dir, "notes", "attachments", "stray.bin"), []byte("x"))

	report, err := migrate(ctx, f.store, f.dir, false, false)
	if err != nil {
		t.Fatalf("invalid sources 不应导致命令失败: %v", err)
	}
	if report.Scanned != 6 || report.Skipped != 6 || report.Migrated != 0 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if _, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, mismatch); err != nil || found {
		t.Fatalf("不应写入元数据: found=%v err=%v", found, err)
	}
	if _, err := f.objects.Head(ctx, attachmentKey(testOwner, mismatch)); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("不应上传对象: %v", err)
	}
}

func TestMigrateAssistantContinuesAfterFailure(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	bad := attachmentID("a")
	good := attachmentID("b")
	f.writeAttachment(t, testOwner, bad, "bad.txt", "text/plain", "", []byte("bad"))
	f.writeAttachment(t, testOwner, good, "good.txt", "text/plain", "", []byte("good"))

	objectstore.Configure(objectstore.Settings{Store: failingPutStore{Store: f.objects, failKey: attachmentKey(testOwner, bad)}})
	report, err := migrate(ctx, f.store, f.dir, false, false)
	if err == nil {
		t.Fatal("期望失败计数汇总为非 0 退出")
	}
	if report.Scanned != 2 || report.Failed != 1 || report.Migrated != 1 {
		t.Fatalf("report=%+v", report)
	}
	if _, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, bad); err != nil || found {
		t.Fatalf("失败项不应写元数据: found=%v err=%v", found, err)
	}
	if _, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, good); err != nil || !found {
		t.Fatalf("后续条目应继续迁移: found=%v err=%v", found, err)
	}

	dir := f.attachmentsDir(t, testOwner)
	for _, id := range []string{bad, good} {
		for _, suffix := range []string{".bin", ".json"} {
			if _, err := os.Stat(filepath.Join(dir, id+suffix)); err != nil {
				t.Fatalf("失败后旧文件 %s%s 丢失: %v", id, suffix, err)
			}
		}
	}
}

func TestVerifyAssistantReportsMissingInconsistentAndUnmigrated(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	missingID := attachmentID("a")
	badID := attachmentID("b")
	goodID := attachmentID("c")
	f.writeAttachment(t, testOwner, missingID, "missing.txt", "text/plain", "", []byte("missing"))
	f.writeAttachment(t, testOwner, badID, "bad.txt", "text/plain", "", []byte("bad"))
	f.writeAttachment(t, testOwner, goodID, "good.txt", "text/plain", "", []byte("good"))
	if report, err := migrate(ctx, f.store, f.dir, false, false); err != nil || report.Migrated != 3 {
		t.Fatalf("准备迁移 report=%+v err=%v", report, err)
	}

	if err := f.objects.Delete(ctx, attachmentKey(testOwner, missingID)); err != nil {
		t.Fatal(err)
	}
	tampered := []byte("tampered payload")
	if _, err := f.objects.Put(ctx, attachmentKey(testOwner, badID), bytes.NewReader(tampered), int64(len(tampered)), "text/plain"); err != nil {
		t.Fatal(err)
	}
	unmigratedID := attachmentID("d")
	f.writeAttachment(t, testOwner, unmigratedID, "late.txt", "text/plain", "", []byte("late"))

	counted := &countingStore{Store: f.objects}
	objectstore.Configure(objectstore.Settings{Store: counted})
	report, err := migrate(ctx, f.store, f.dir, false, true)
	if err == nil {
		t.Fatal("verify 发现缺失/不一致时应非 0 退出")
	}
	if report.Scanned != 4 || report.Verified != 1 || report.Missing != 1 || report.Inconsistent != 1 || report.Unmigrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("verify 写入了 %d 个对象", counted.writes)
	}
	if _, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, missingID); err != nil || !found {
		t.Fatalf("verify 删除了元数据: found=%v err=%v", found, err)
	}
}

func TestVerifyAssistantHashesPayloadWhenObjectMetadataIsMissing(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	id := attachmentID("a")
	f.writeAttachment(t, testOwner, id, "note.txt", "text/plain", "", []byte("payload"))
	if _, err := migrate(ctx, f.store, f.dir, false, false); err != nil {
		t.Fatal(err)
	}

	objectstore.Configure(objectstore.Settings{Store: noMetadataStore{Store: f.objects}})
	report, err := migrate(ctx, f.store, f.dir, false, true)
	if err != nil {
		t.Fatalf("metadata 缺失时应下载校验: %v", err)
	}
	if report.Verified != 1 || report.Inconsistent != 0 || report.Missing != 0 {
		t.Fatalf("report=%+v", report)
	}

	tampered := []byte("different")
	if _, err := f.objects.Put(ctx, attachmentKey(testOwner, id), bytes.NewReader(tampered), int64(len(tampered)), "text/plain"); err != nil {
		t.Fatal(err)
	}
	report, err = migrate(ctx, f.store, f.dir, false, true)
	if err == nil || report.Inconsistent != 1 {
		t.Fatalf("篡改后应报告不一致 report=%+v err=%v", report, err)
	}
}

func TestValidateOnlyAcceptsAssistantAndRejectsOtherDomains(t *testing.T) {
	for _, raw := range []string{"", "assistant", " assistant "} {
		if err := validateOnly(raw); err != nil {
			t.Fatalf("validateOnly(%q)=%v", raw, err)
		}
	}
	for _, raw := range []string{"skills", "assistant,previews", "unknown"} {
		if err := validateOnly(raw); err == nil || !strings.Contains(err.Error(), "not implemented") {
			t.Fatalf("validateOnly(%q) 应报告未实现: %v", raw, err)
		}
	}
}
