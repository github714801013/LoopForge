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

// 不存在的助手目录视为空目录：迁移与校验都不报错，也不中止后续领域。
func TestMigrateAssistantMissingDirectorySucceeds(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	missing := filepath.Join(f.dir, "missing")
	report, err := migrate(ctx, f.store, missing, false, false)
	if err != nil {
		t.Fatalf("不存在的助手目录不应导致失败: %v", err)
	}
	if report.Scanned != 0 || report.Migrated != 0 || report.Skipped != 0 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}

	st, _ := newBlobFixture(t)
	content := []byte("skill payload")
	insertSkillFile(t, st, "skill-1", "a.txt", content, bodySHA(content), "")
	report, err = migrateSelected(ctx, st, migrateOptions{
		AssistantDir: missing,
		BatchSize:    200,
		Only:         map[string]bool{"assistant": true, "skills": true},
	})
	if err != nil {
		t.Fatalf("migrateSelected: %v", err)
	}
	if len(report.domains) != 2 || report.domains[0].name != "assistant" || report.domains[0].Scanned != 0 {
		t.Fatalf("domains=%+v", report.domains)
	}
	if report.domains[1].name != "skills" || report.domains[1].Migrated != 1 {
		t.Fatalf("后续领域未继续迁移: %+v", report.domains)
	}
}

// verify 除本地 sidecar 外，还要校验数据库元数据行（包括没有本地 sidecar 的 S3 行）。
func TestVerifyAssistantCoversDatabaseMetadataRows(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()

	goodID := attachmentID("a")
	missingID := attachmentID("b")
	shaID := attachmentID("c")
	sizeID := attachmentID("d")
	deletedID := attachmentID("e")
	emptyKeyID := attachmentID("f")

	if _, err := attachmentstore.Save(ctx, testOwner, goodID, "good.txt", "text/plain", "project-1", []byte("good")); err != nil {
		t.Fatal(err)
	}
	if _, err := attachmentstore.Save(ctx, testOwner, missingID, "missing.txt", "text/plain", "project-1", []byte("missing")); err != nil {
		t.Fatal(err)
	}
	if _, err := attachmentstore.Save(ctx, testOwner, shaID, "sha.txt", "text/plain", "project-1", []byte("original")); err != nil {
		t.Fatal(err)
	}
	if _, err := attachmentstore.Save(ctx, testOwner, sizeID, "size.txt", "text/plain", "project-1", []byte("size-original")); err != nil {
		t.Fatal(err)
	}
	if _, err := attachmentstore.Save(ctx, testOwner, deletedID, "deleted.txt", "text/plain", "project-1", []byte("deleted")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.PutAssistantAttachmentObject(ctx, repo.AssistantAttachmentObject{
		OwnerUserID: testOwner,
		ID:          emptyKeyID,
		Name:        "empty.txt",
		MimeType:    "text/plain",
		SizeBytes:   1,
		SHA256:      bodySHA([]byte("x")),
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SoftDeleteAssistantAttachmentObject(ctx, testOwner, deletedID); err != nil {
		t.Fatal(err)
	}
	if err := f.objects.Delete(ctx, attachmentKey(testOwner, missingID)); err != nil {
		t.Fatal(err)
	}
	// 同长度不同内容暴露 SHA 不一致。
	if _, err := f.objects.Put(ctx, attachmentKey(testOwner, shaID), bytes.NewReader([]byte("tampered")), 8, "text/plain"); err != nil {
		t.Fatal(err)
	}
	// 不同长度暴露 size 不一致。
	short := []byte("short")
	if _, err := f.objects.Put(ctx, attachmentKey(testOwner, sizeID), bytes.NewReader(short), int64(len(short)), "text/plain"); err != nil {
		t.Fatal(err)
	}

	counted := &countingStore{Store: f.objects}
	objectstore.Configure(objectstore.Settings{Store: counted})
	// 使用不存在的助手目录，验证数据库行校验不依赖本地 sidecar。
	report, err := migrate(ctx, f.store, filepath.Join(f.dir, "missing"), false, true)
	if err == nil {
		t.Fatal("verify 发现缺失/不一致时应非 0 退出")
	}
	if report.Scanned != 6 || report.Verified != 1 || report.Missing != 2 || report.Inconsistent != 2 ||
		report.Skipped != 1 || report.Unmigrated != 0 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("verify 写入 %d 次", counted.writes)
	}
	if row, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, goodID); err != nil || !found || row.StorageKey == "" {
		t.Fatalf("verify 修改了元数据: row=%+v found=%v err=%v", row, found, err)
	}
	if row, found, err := f.store.AssistantAttachmentObjectIncludingDeleted(ctx, testOwner, deletedID); err != nil || !found || !row.IsDeleted {
		t.Fatalf("verify 修改了软删除行: row=%+v found=%v err=%v", row, found, err)
	}
}

// 本地 sidecar 已校验过的同一条目不应再被数据库行遍历重复计数。
func TestVerifyAssistantDoesNotDoubleCountSidecarRows(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()
	id := attachmentID("a")
	f.writeAttachment(t, testOwner, id, "note.txt", "text/plain", "", []byte("payload"))
	if report, err := migrate(ctx, f.store, f.dir, false, false); err != nil || report.Migrated != 1 {
		t.Fatalf("准备迁移 report=%+v err=%v", report, err)
	}
	report, err := migrate(ctx, f.store, f.dir, false, true)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if report.Scanned != 1 || report.Verified != 1 || report.Missing != 0 || report.Inconsistent != 0 || report.Failed != 0 {
		t.Fatalf("sidecar 与元数据行被重复校验 report=%+v", report)
	}
}

func TestParseOnlySelectsDomains(t *testing.T) {
	all := []string{"assistant", "skills", "mcp", "artifacts", "previews", "issues"}
	selected, err := parseOnly("")
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != len(all) {
		t.Fatalf("默认应选中全部领域: %v", selected)
	}
	for _, domain := range all {
		if !selected[domain] {
			t.Fatalf("默认缺少领域 %s: %v", domain, selected)
		}
	}

	selected, err = parseOnly(" Skills , MCP ,artifacts ")
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 3 || !selected["skills"] || !selected["mcp"] || !selected["artifacts"] {
		t.Fatalf("--only 解析结果错误: %v", selected)
	}
	if selected["assistant"] || selected["issues"] {
		t.Fatalf("未选中的领域不应出现: %v", selected)
	}

	for _, raw := range []string{"unknown", "skills,unknown", "skills,", ",assistant"} {
		if _, err := parseOnly(raw); err == nil {
			t.Fatalf("parseOnly(%q) 应报错", raw)
		}
	}
}

func TestMigrateOnlySkillsLeavesOtherDomainsUntouched(t *testing.T) {
	st, _ := newBlobFixture(t)
	ctx := context.Background()
	skill := []byte("echo hi")
	mcp := []byte("module.exports = {}")
	insertSkillFile(t, st, "skill-1", "bin/a.sh", skill, bodySHA(skill), "")
	insertMCPFile(t, st, "mcp-1", "index.js", mcp, bodySHA(mcp), "")

	report, err := migrateSelected(ctx, st, migrateOptions{
		// 不存在的助手目录：只选 skills 时不得读取目录。
		AssistantDir: filepath.Join(t.TempDir(), "missing"),
		BatchSize:    200,
		Only:         map[string]bool{"skills": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 1 || report.Migrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if len(report.domains) != 1 || report.domains[0].name != "skills" {
		t.Fatalf("只应执行 skills: %+v", report.domains)
	}
	if row := readSkillRow(t, st, "skill-1", "bin/a.sh"); row.StorageKey == "" {
		t.Fatal("skills 未回填 storage_key")
	}
	if row := readMCPRow(t, st, "mcp-1", "index.js"); row.StorageKey != "" {
		t.Fatalf("未选中的 mcp 被修改: %+v", row)
	}
}

func TestMigrateDefaultRunsDomainsInFixedOrder(t *testing.T) {
	st, _ := newBlobFixture(t)
	selected, err := parseOnly("")
	if err != nil {
		t.Fatal(err)
	}
	report, err := migrateSelected(context.Background(), st, migrateOptions{
		AssistantDir: t.TempDir(),
		BatchSize:    200,
		Only:         selected,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"assistant", "skills", "mcp", "artifacts", "previews", "issues"}
	if len(report.domains) != len(want) {
		t.Fatalf("domains=%+v", report.domains)
	}
	for i, domain := range want {
		if report.domains[i].name != domain {
			t.Fatalf("第 %d 个领域应为 %s，实际 %s", i, domain, report.domains[i].name)
		}
	}
}

func TestMigrateSkillsUploadsAndBackfills(t *testing.T) {
	st, objects := newBlobFixture(t)
	content := []byte("#!/bin/sh\necho hi\n")
	insertSkillFile(t, st, "skill-1", "bin/tool.sh", content, bodySHA(content), "")

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"skills": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 1 || report.Migrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	key := "skills/skill-1/bin/tool.sh"
	if got := readObject(t, objects, key); !bytes.Equal(got, content) {
		t.Fatalf("对象内容=%q", got)
	}
	row := readSkillRow(t, st, "skill-1", "bin/tool.sh")
	if row.StorageKey != key {
		t.Fatalf("storage_key=%q want %q", row.StorageKey, key)
	}
	if !bytes.Equal(row.Content, content) {
		t.Fatal("迁移后 content 被清空")
	}
}

func TestMigrateMCPUploadsAndBackfills(t *testing.T) {
	st, objects := newBlobFixture(t)
	content := []byte("console.log('mcp')")
	insertMCPFile(t, st, "mcp-1", "server/index.js", content, bodySHA(content), "")

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"mcp": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	key := "mcp/mcp-1/server/index.js"
	if got := readObject(t, objects, key); !bytes.Equal(got, content) {
		t.Fatalf("对象内容=%q", got)
	}
	row := readMCPRow(t, st, "mcp-1", "server/index.js")
	if row.StorageKey != key || !bytes.Equal(row.Content, content) {
		t.Fatalf("row=%+v", row)
	}
}

func TestMigrateSkillsRejectsSizeAndSHAMismatch(t *testing.T) {
	st, objects := newBlobFixture(t)
	content := []byte("payload")
	insertSkillFile(t, st, "skill-1", "size.txt", content, bodySHA(content), "")
	if err := st.DB.Table("skill_files").Where("skill_id = ? AND path = ?", "skill-1", "size.txt").
		Update("size", int64(len(content)+1)).Error; err != nil {
		t.Fatal(err)
	}
	insertSkillFile(t, st, "skill-1", "sha.txt", content, strings.Repeat("0", 64), "")

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"skills": true},
	})
	if err == nil {
		t.Fatal("校验失败应汇总为非 0 错误")
	}
	if report.Failed != 2 || report.Migrated != 0 {
		t.Fatalf("report=%+v", report)
	}
	for _, path := range []string{"size.txt", "sha.txt"} {
		row := readSkillRow(t, st, "skill-1", path)
		if row.StorageKey != "" || !bytes.Equal(row.Content, content) {
			t.Fatalf("失败行不应上传或回填: %+v", row)
		}
		if _, err := objects.Head(context.Background(), "skills/skill-1/"+path); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("失败行不应上传对象: %v", err)
		}
	}
}

func TestMigrateSkillsIsIdempotentWithBatchSizeOne(t *testing.T) {
	st, objects := newBlobFixture(t)
	first := []byte("first")
	second := []byte("second")
	insertSkillFile(t, st, "skill-1", "a.txt", first, bodySHA(first), "")
	insertSkillFile(t, st, "skill-1", "b.txt", second, bodySHA(second), "")
	counted := &countingStore{Store: objects}
	objectstore.Configure(objectstore.Settings{Store: counted})

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 1,
		Only:      map[string]bool{"skills": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 2 || report.Migrated != 2 || report.Failed != 0 {
		t.Fatalf("first report=%+v", report)
	}
	writes := counted.writes
	if writes != 2 {
		t.Fatalf("首次写入次数=%d", writes)
	}

	report, err = migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 1,
		Only:      map[string]bool{"skills": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 2 || report.Migrated != 0 || report.Skipped != 2 {
		t.Fatalf("second report=%+v", report)
	}
	if counted.writes != writes {
		t.Fatalf("重复执行写入了 %d 个对象", counted.writes-writes)
	}
}

func TestMigrateSkillsContinuesAfterPutFailure(t *testing.T) {
	st, objects := newBlobFixture(t)
	bad := []byte("bad")
	good := []byte("good")
	insertSkillFile(t, st, "skill-1", "a.txt", bad, bodySHA(bad), "")
	insertSkillFile(t, st, "skill-1", "b.txt", good, bodySHA(good), "")
	objectstore.Configure(objectstore.Settings{Store: failingPutStore{Store: objects, failKey: "skills/skill-1/a.txt"}})

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"skills": true},
	})
	if err == nil {
		t.Fatal("单条失败应汇总为非 0 错误")
	}
	if report.Failed != 1 || report.Migrated != 1 {
		t.Fatalf("report=%+v", report)
	}
	if row := readSkillRow(t, st, "skill-1", "a.txt"); row.StorageKey != "" {
		t.Fatalf("失败行被回填: %+v", row)
	}
	if row := readSkillRow(t, st, "skill-1", "b.txt"); row.StorageKey != "skills/skill-1/b.txt" {
		t.Fatalf("后续行未迁移: %+v", row)
	}
}

func TestMigrateArtifactsConcatenatesChunks(t *testing.T) {
	st, objects := newBlobFixture(t)
	chunks := [][]byte{[]byte("hello "), []byte("world")}
	payload := bytes.Join(chunks, nil)
	insertArtifactBlob(t, st, "run-1", "blob-1", chunks, int64(len(payload)), bodySHA(payload))

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"artifacts": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	key := "artifacts/run-1/blob-1"
	if got := readObject(t, objects, key); !bytes.Equal(got, payload) {
		t.Fatalf("对象内容=%q", got)
	}
	row := readArtifactRow(t, st, "run-1", "blob-1")
	if row.StorageKey != key {
		t.Fatalf("storage_key=%q", row.StorageKey)
	}
	if countArtifactChunks(t, st, "run-1", "blob-1") != int64(len(chunks)) {
		t.Fatal("迁移后 chunks 被删除")
	}
}

func TestMigrateArtifactsReportsBadDigestAndMissingChunks(t *testing.T) {
	st, _ := newBlobFixture(t)
	insertArtifactBlob(t, st, "run-1", "bad-digest", [][]byte{[]byte("abc")}, 3, strings.Repeat("0", 64))
	insertArtifactBlob(t, st, "run-1", "no-chunks", nil, 5, bodySHA([]byte("hello")))

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"artifacts": true},
	})
	if err == nil {
		t.Fatal("校验失败应汇总为非 0 错误")
	}
	if report.Failed != 2 || report.Migrated != 0 {
		t.Fatalf("report=%+v", report)
	}
	for _, id := range []string{"bad-digest", "no-chunks"} {
		if row := readArtifactRow(t, st, "run-1", id); row.StorageKey != "" {
			t.Fatalf("失败行被回填: %+v", row)
		}
	}
	if countArtifactChunks(t, st, "run-1", "bad-digest") != 1 {
		t.Fatal("失败后旧 chunks 丢失")
	}
}

func TestMigratePreviewsSkipsExistingObjects(t *testing.T) {
	st, objects := newBlobFixture(t)
	content := []byte("preview-bundle")
	sha := bodySHA(content)
	insertPreviewBlob(t, st, sha, content)
	key := "previews/" + sha
	if _, err := objects.Put(context.Background(), key, bytes.NewReader(content), int64(len(content)), "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	counted := &countingStore{Store: objects}
	objectstore.Configure(objectstore.Settings{Store: counted})

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"previews": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 1 || report.Skipped != 1 || report.Migrated != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("已存在的对象被重复上传 %d 次", counted.writes)
	}
}

func TestMigratePreviewsUploadsMissingAndKeepsDB(t *testing.T) {
	st, objects := newBlobFixture(t)
	content := []byte("preview-bundle")
	sha := bodySHA(content)
	insertPreviewBlob(t, st, sha, content)
	key := "previews/" + sha

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"previews": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if got := readObject(t, objects, key); !bytes.Equal(got, content) {
		t.Fatalf("对象内容=%q", got)
	}
	var row struct {
		SHA256 string `gorm:"column:sha256"`
		Size   int64  `gorm:"column:size"`
	}
	if err := st.DB.Table("preview_blobs").Where("sha256 = ?", sha).Take(&row).Error; err != nil {
		t.Fatalf("preview_blobs 行丢失: %v", err)
	}
	if row.Size != int64(len(content)) {
		t.Fatalf("preview_blobs 被修改: %+v", row)
	}
}

func TestMigratePreviewsDryRunHeadsOnly(t *testing.T) {
	st, objects := newBlobFixture(t)
	content := []byte("preview-bundle")
	sha := bodySHA(content)
	insertPreviewBlob(t, st, sha, content)
	counted := &countingStore{Store: objects}
	objectstore.Configure(objectstore.Settings{Store: counted})

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		DryRun:    true,
		BatchSize: 200,
		Only:      map[string]bool{"previews": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 1 || report.Planned != 1 || report.Skipped != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("dry-run 写入 %d 个对象", counted.writes)
	}
	if _, err := objects.Head(context.Background(), "previews/"+sha); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("dry-run 不应上传对象: %v", err)
	}
}

func TestVerifyPreviewsReportsMissingAndInconsistent(t *testing.T) {
	st, objects := newBlobFixture(t)
	missing := []byte("missing-bundle")
	bad := []byte("bad-bundle")
	missingSHA := bodySHA(missing)
	badSHA := bodySHA(bad)
	insertPreviewBlob(t, st, missingSHA, missing)
	insertPreviewBlob(t, st, badSHA, bad)
	if report, err := migrateSelected(context.Background(), st, migrateOptions{
		BatchSize: 200,
		Only:      map[string]bool{"previews": true},
	}); err != nil || report.Migrated != 2 {
		t.Fatalf("准备迁移 report=%+v err=%v", report, err)
	}
	if err := objects.Delete(context.Background(), "previews/"+missingSHA); err != nil {
		t.Fatal(err)
	}
	tampered := []byte("bad-bundlE")
	if _, err := objects.Put(context.Background(), "previews/"+badSHA, bytes.NewReader(tampered), int64(len(tampered)), "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	counted := &countingStore{Store: objects}
	objectstore.Configure(objectstore.Settings{Store: counted})

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		Verify:    true,
		BatchSize: 200,
		Only:      map[string]bool{"previews": true},
	})
	if err == nil {
		t.Fatal("verify 发现缺失/不一致时应非 0")
	}
	if report.Verified != 0 || report.Missing != 1 || report.Inconsistent != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("verify 写入 %d 次", counted.writes)
	}
}

func TestMigrateIssuesUploadsAndBackfills(t *testing.T) {
	st, objects := newBlobFixture(t)
	data := []byte("fake-png-bytes")
	insertIssueImage(t, st, "issue-1", "image-1", "image/png", data)

	opts := migrateOptions{BatchSize: 200, Only: map[string]bool{"issues": true}}
	report, err := migrateSelected(context.Background(), st, opts)
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	key := "issues/issue-1/image-1"
	if got := readObject(t, objects, key); !bytes.Equal(got, data) {
		t.Fatalf("对象内容=%q", got)
	}
	row := readIssueImageRow(t, st, "issue-1", "image-1")
	if row.StorageKey != key || row.SizeBytes != int64(len(data)) || row.SHA256 != bodySHA(data) {
		t.Fatalf("row=%+v", row)
	}
	if !bytes.Equal(row.Data, data) {
		t.Fatal("迁移后 data 被清空")
	}

	counted := &countingStore{Store: objects}
	objectstore.Configure(objectstore.Settings{Store: counted})
	report, err = migrateSelected(context.Background(), st, opts)
	if err != nil {
		t.Fatal(err)
	}
	if report.Skipped != 1 || report.Migrated != 0 {
		t.Fatalf("repeat report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("重复执行写入 %d 次", counted.writes)
	}
}

func TestMigrateDryRunWritesNothingAcrossDomains(t *testing.T) {
	st, objects := newBlobFixture(t)
	skill := []byte("skill")
	artifact := []byte("artifact")
	preview := []byte("preview")
	issue := []byte("issue")
	insertSkillFile(t, st, "skill-1", "a.txt", skill, bodySHA(skill), "")
	insertArtifactBlob(t, st, "run-1", "blob-1", [][]byte{artifact}, int64(len(artifact)), bodySHA(artifact))
	insertPreviewBlob(t, st, bodySHA(preview), preview)
	insertIssueImage(t, st, "issue-1", "image-1", "image/png", issue)
	counted := &countingStore{Store: objects}
	objectstore.Configure(objectstore.Settings{Store: counted})

	selected, err := parseOnly("")
	if err != nil {
		t.Fatal(err)
	}
	report, err := migrateSelected(context.Background(), st, migrateOptions{
		AssistantDir: t.TempDir(),
		DryRun:       true,
		BatchSize:    200,
		Only:         selected,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Planned != 4 || report.Skipped != 0 || report.Migrated != 0 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("dry-run 写入 %d 次", counted.writes)
	}
	if row := readSkillRow(t, st, "skill-1", "a.txt"); row.StorageKey != "" {
		t.Fatal("dry-run 回填了 skills")
	}
	if row := readArtifactRow(t, st, "run-1", "blob-1"); row.StorageKey != "" {
		t.Fatal("dry-run 回填了 artifacts")
	}
	if row := readIssueImageRow(t, st, "issue-1", "image-1"); row.StorageKey != "" || row.SizeBytes != 0 || row.SHA256 != "" {
		t.Fatal("dry-run 回填了 issues")
	}
	if _, err := objects.Head(context.Background(), "previews/"+bodySHA(preview)); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("dry-run 上传了 preview: %v", err)
	}
}

func TestVerifyDatabaseDomainsReportsProblems(t *testing.T) {
	st, objects := newBlobFixture(t)
	skill := []byte("hello")
	artifact := []byte("artifact")
	issue := []byte("issue-image")
	insertSkillFile(t, st, "skill-1", "a.txt", skill, bodySHA(skill), "")
	insertArtifactBlob(t, st, "run-1", "blob-1", [][]byte{artifact}, int64(len(artifact)), bodySHA(artifact))
	insertIssueImage(t, st, "issue-1", "image-1", "image/png", issue)
	only := map[string]bool{"skills": true, "artifacts": true, "issues": true}
	if report, err := migrateSelected(context.Background(), st, migrateOptions{BatchSize: 200, Only: only}); err != nil || report.Migrated != 3 {
		t.Fatalf("准备迁移 report=%+v err=%v", report, err)
	}
	tampered := []byte("jello") // 与原文同长，只破坏 SHA。
	if _, err := objects.Put(context.Background(), "skills/skill-1/a.txt", bytes.NewReader(tampered), int64(len(tampered)), "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	if err := objects.Delete(context.Background(), "artifacts/run-1/blob-1"); err != nil {
		t.Fatal(err)
	}
	mcp := []byte("unmigrated")
	insertMCPFile(t, st, "mcp-1", "index.js", mcp, bodySHA(mcp), "")
	// metadata 缺失 SHA 时 verify 必须下载计算；counting 证明 verify 零写入。
	counted := &countingStore{Store: noMetadataStore{Store: objects}}
	objectstore.Configure(objectstore.Settings{Store: counted})

	only = map[string]bool{"skills": true, "mcp": true, "artifacts": true, "issues": true}
	report, err := migrateSelected(context.Background(), st, migrateOptions{
		Verify: true, BatchSize: 1, Only: only,
	})
	if err == nil {
		t.Fatal("verify 应因缺失/不一致非 0")
	}
	if report.Verified != 1 || report.Missing != 1 || report.Inconsistent != 1 || report.Unmigrated != 1 || report.Failed != 0 {
		t.Fatalf("report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("verify 写入 %d 次", counted.writes)
	}
	if row := readMCPRow(t, st, "mcp-1", "index.js"); row.StorageKey != "" {
		t.Fatal("verify 回填了未迁移行")
	}
	if got := readObject(t, objects, "skills/skill-1/a.txt"); !bytes.Equal(got, tampered) {
		t.Fatal("verify 修改了对象")
	}
}

func newBlobFixture(t *testing.T) (*repo.Store, *objectstore.MemoryStore) {
	t.Helper()
	st, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	t.Cleanup(func() {
		objectstore.Configure(objectstore.Settings{})
		st.Close()
	})
	return st, objects
}

type fileRowState struct {
	StorageKey string `gorm:"column:storage_key"`
	Content    []byte `gorm:"column:content"`
	Size       int64  `gorm:"column:size"`
	SHA256     string `gorm:"column:sha256"`
}

func insertSkillFile(t *testing.T, st *repo.Store, skillID, path string, content []byte, sha, storageKey string) {
	t.Helper()
	insertRow(t, st, "skill_files", map[string]any{
		"skill_id": skillID, "path": path, "content": content, "size": int64(len(content)),
		"sha256": sha, "unix_mode": uint32(0o644), "storage_key": storageKey,
	})
}

func insertMCPFile(t *testing.T, st *repo.Store, mcpID, path string, content []byte, sha, storageKey string) {
	t.Helper()
	insertRow(t, st, "mcp_files", map[string]any{
		"mcp_id": mcpID, "path": path, "content": content, "size": int64(len(content)),
		"sha256": sha, "unix_mode": uint32(0o644), "storage_key": storageKey,
	})
}

func insertArtifactBlob(t *testing.T, st *repo.Store, runID, blobID string, chunks [][]byte, size int64, digest string) {
	t.Helper()
	for i, chunk := range chunks {
		insertRow(t, st, "run_artifact_blob_chunks", map[string]any{
			"run_id": runID, "blob_id": blobID, "sequence": i, "data": chunk,
		})
	}
	insertRow(t, st, "run_artifact_blobs", map[string]any{
		"run_id": runID, "id": blobID, "size": size, "digest": digest, "storage_key": "",
	})
}

func insertPreviewBlob(t *testing.T, st *repo.Store, sha string, content []byte) {
	t.Helper()
	insertRow(t, st, "preview_blobs", map[string]any{
		"sha256": sha, "content": content, "size": int64(len(content)),
	})
}

func insertIssueImage(t *testing.T, st *repo.Store, issueID, imageID, mediaType string, data []byte) {
	t.Helper()
	insertRow(t, st, "issue_images", map[string]any{
		"issue_id": issueID, "id": imageID, "name": imageID + ".png", "media_type": mediaType,
		"data": data, "storage_key": "", "size_bytes": int64(0), "sha256": "", "position": 0,
	})
}

func insertRow(t *testing.T, st *repo.Store, table string, values map[string]any) {
	t.Helper()
	if err := st.DB.Table(table).Create(values).Error; err != nil {
		t.Fatalf("插入 %s: %v", table, err)
	}
}

func readSkillRow(t *testing.T, st *repo.Store, skillID, path string) fileRowState {
	t.Helper()
	var row fileRowState
	if err := st.DB.Table("skill_files").Where("skill_id = ? AND path = ?", skillID, path).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func readMCPRow(t *testing.T, st *repo.Store, mcpID, path string) fileRowState {
	t.Helper()
	var row fileRowState
	if err := st.DB.Table("mcp_files").Where("mcp_id = ? AND path = ?", mcpID, path).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

type artifactRowState struct {
	StorageKey string `gorm:"column:storage_key"`
	Size       int64  `gorm:"column:size"`
	Digest     string `gorm:"column:digest"`
}

func readArtifactRow(t *testing.T, st *repo.Store, runID, blobID string) artifactRowState {
	t.Helper()
	var row artifactRowState
	if err := st.DB.Table("run_artifact_blobs").Where("run_id = ? AND id = ?", runID, blobID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func countArtifactChunks(t *testing.T, st *repo.Store, runID, blobID string) int64 {
	t.Helper()
	var count int64
	if err := st.DB.Table("run_artifact_blob_chunks").Where("run_id = ? AND blob_id = ?", runID, blobID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

type issueRowState struct {
	StorageKey string `gorm:"column:storage_key"`
	SizeBytes  int64  `gorm:"column:size_bytes"`
	SHA256     string `gorm:"column:sha256"`
	Data       []byte `gorm:"column:data"`
}

func readIssueImageRow(t *testing.T, st *repo.Store, issueID, imageID string) issueRowState {
	t.Helper()
	var row issueRowState
	if err := st.DB.Table("issue_images").Where("issue_id = ? AND id = ?", issueID, imageID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func readObject(t *testing.T, objects *objectstore.MemoryStore, key string) []byte {
	t.Helper()
	reader, err := objects.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("打开对象 %s: %v", key, err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// migrate 保留 ticket 09 的助手迁移入口（测试使用），只处理 assistant。
func migrate(ctx context.Context, st *repo.Store, assistantDir string, dryRun, verify bool) (migrateReport, error) {
	return migrateSelected(ctx, st, migrateOptions{
		AssistantDir: assistantDir,
		DryRun:       dryRun,
		Verify:       verify,
		BatchSize:    200,
		Only:         map[string]bool{"assistant": true},
	})
}
