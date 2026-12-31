package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
	"agentflow/internal/preview"
	"agentflow/internal/repo"

	"gorm.io/gorm"
)

// trackDBWrites 注册 gorm 写回调，统计 Create/Update/Delete 次数。
func trackDBWrites(t *testing.T, st *repo.Store) *int {
	t.Helper()
	writes := new(int)
	inc := func(*gorm.DB) { *writes++ }
	if err := st.DB.Callback().Create().After("gorm:create").Register("s3_acceptance_db_writes_create", inc); err != nil {
		t.Fatal(err)
	}
	if err := st.DB.Callback().Update().After("gorm:update").Register("s3_acceptance_db_writes_update", inc); err != nil {
		t.Fatal(err)
	}
	if err := st.DB.Callback().Delete().After("gorm:delete").Register("s3_acceptance_db_writes_delete", inc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = st.DB.Callback().Create().Remove("s3_acceptance_db_writes_create")
		_ = st.DB.Callback().Update().Remove("s3_acceptance_db_writes_update")
		_ = st.DB.Callback().Delete().Remove("s3_acceptance_db_writes_delete")
	})
	return writes
}

type previewRowState struct {
	SHA256  string `gorm:"column:sha256"`
	Size    int64  `gorm:"column:size"`
	Content []byte `gorm:"column:content"`
}

func readPreviewRow(t *testing.T, st *repo.Store, sha string) previewRowState {
	t.Helper()
	var row previewRowState
	if err := st.DB.Table("preview_blobs").Where("sha256 = ?", sha).Take(&row).Error; err != nil {
		t.Fatalf("读取 preview_blobs: %v", err)
	}
	return row
}

func assertStoredObject(t *testing.T, objects *objectstore.MemoryStore, key string, want []byte) {
	t.Helper()
	object, err := objects.Head(context.Background(), key)
	if err != nil {
		t.Fatalf("对象 %s 不存在: %v", key, err)
	}
	if object.Size != int64(len(want)) || object.SHA256 != bodySHA(want) {
		t.Fatalf("对象 %s size=%d sha=%s，期望 size=%d sha=%s", key, object.Size, object.SHA256, len(want), bodySHA(want))
	}
	if got := readObject(t, objects, key); !bytes.Equal(got, want) {
		t.Fatalf("对象 %s 内容不一致: %q", key, got)
	}
}

// TestS3AcceptanceMigrationAndRollback 在同一 repo 与 MemoryStore 下覆盖五条链路
// 的 dry-run、正式迁移、重复执行、verify、旧数据保留与回滚读取回退。
func TestS3AcceptanceMigrationAndRollback(t *testing.T) {
	f := newMigrateFixture(t)
	ctx := context.Background()

	// 准备历史数据：助手本地 sidecar、技能/MCP 文件、artifact chunks、preview_blobs、issue_images。
	assistantID := attachmentID("a")
	assistantData := []byte("acceptance assistant attachment payload")
	assistantName, assistantMime, assistantProject := "acceptance.txt", "text/plain", "acceptance-project"
	f.writeAttachment(t, testOwner, assistantID, assistantName, assistantMime, assistantProject, assistantData)

	skillID, skillPath := "acceptance-skill", "bin/run.sh"
	skillContent := []byte("#!/bin/sh\necho acceptance\n")
	if err := f.store.PutSkill(domain.SkillDefinition{ID: skillID, Name: "Acceptance Skill"}); err != nil {
		t.Fatal(err)
	}
	insertSkillFile(t, f.store, skillID, skillPath, skillContent, bodySHA(skillContent), "")

	mcpID, mcpPath := "acceptance-mcp", "server/index.js"
	mcpContent := []byte("export default { name: 'acceptance' }")
	if err := f.store.PutMCPServer(domain.MCPServerDefinition{ID: mcpID, Name: "Acceptance MCP", Transport: "stdio", Command: "node"}); err != nil {
		t.Fatal(err)
	}
	insertMCPFile(t, f.store, mcpID, mcpPath, mcpContent, bodySHA(mcpContent), "")

	runID, blobID := "acceptance-run", "acceptance-blob"
	artifactChunks := [][]byte{[]byte("chunk-one-"), []byte("chunk-two-"), []byte("chunk-three")}
	artifactPayload := bytes.Join(artifactChunks, nil)
	insertArtifactBlob(t, f.store, runID, blobID, artifactChunks, int64(len(artifactPayload)), bodySHA(artifactPayload))

	previewContent := []byte("acceptance preview bundle")
	previewSHA := bodySHA(previewContent)
	insertPreviewBlob(t, f.store, previewSHA, previewContent)

	issueID, imageID := "acceptance-issue", "acceptance-image"
	issueData := []byte("\x89PNG\r\n\x1a\nacceptance-image-payload")
	insertIssueImage(t, f.store, issueID, imageID, "image/png", issueData)

	counted := &countingStore{Store: f.objects}
	objectstore.Configure(objectstore.Settings{Store: counted})
	dbWrites := trackDBWrites(t, f.store)
	selected, err := parseOnly("")
	if err != nil {
		t.Fatal(err)
	}
	opts := migrateOptions{AssistantDir: f.dir, BatchSize: 200, Only: selected}

	// 1. dry-run：零 S3 写入、零 DB 写入。
	dryOpts := opts
	dryOpts.DryRun = true
	report, err := migrateSelected(ctx, f.store, dryOpts)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if report.Scanned != 6 || report.Planned != 6 || report.Skipped != 0 || report.Migrated != 0 || report.Failed != 0 {
		t.Fatalf("dry-run report=%+v", report)
	}
	if counted.writes != 0 {
		t.Fatalf("dry-run 写入 S3 %d 次", counted.writes)
	}
	if *dbWrites != 0 {
		t.Fatalf("dry-run 写入 DB %d 次", *dbWrites)
	}
	if _, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, assistantID); err != nil || found {
		t.Fatalf("dry-run 写入助手元数据: found=%v err=%v", found, err)
	}
	if row := readSkillRow(t, f.store, skillID, skillPath); row.StorageKey != "" {
		t.Fatalf("dry-run 回填 skill storage_key=%q", row.StorageKey)
	}
	if row := readMCPRow(t, f.store, mcpID, mcpPath); row.StorageKey != "" {
		t.Fatalf("dry-run 回填 mcp storage_key=%q", row.StorageKey)
	}
	if row := readArtifactRow(t, f.store, runID, blobID); row.StorageKey != "" {
		t.Fatalf("dry-run 回填 artifact storage_key=%q", row.StorageKey)
	}
	if row := readIssueImageRow(t, f.store, issueID, imageID); row.StorageKey != "" || row.SizeBytes != 0 || row.SHA256 != "" {
		t.Fatalf("dry-run 回填 issue_images 行=%+v", row)
	}
	if _, err := f.objects.Head(ctx, "previews/"+previewSHA); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("dry-run 上传了 preview 对象: %v", err)
	}

	// 2. 正式迁移：每个领域上传一个对象并回填定位信息。
	writesBefore := counted.writes
	report, err = migrateSelected(ctx, f.store, opts)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if report.Scanned != 6 || report.Migrated != 6 || report.Skipped != 0 || report.Failed != 0 {
		t.Fatalf("migrate report=%+v", report)
	}
	if got := counted.writes - writesBefore; got != 6 {
		t.Fatalf("正式迁移写入 S3 %d 次，期望 6", got)
	}
	if *dbWrites == 0 {
		t.Fatal("正式迁移未写入 DB")
	}

	// 对象 key/size/SHA 与 DB 回填断言。
	assistantKey := attachmentKey(testOwner, assistantID)
	assertStoredObject(t, f.objects, assistantKey, assistantData)
	assistantRow, found, err := f.store.AssistantAttachmentObject(ctx, testOwner, assistantID)
	if err != nil || !found {
		t.Fatalf("助手元数据 found=%v err=%v", found, err)
	}
	if assistantRow.Name != assistantName || assistantRow.MimeType != assistantMime || assistantRow.ProjectID != assistantProject ||
		assistantRow.SizeBytes != int64(len(assistantData)) || assistantRow.SHA256 != bodySHA(assistantData) || assistantRow.StorageKey != assistantKey {
		t.Fatalf("助手元数据=%+v", assistantRow)
	}

	skillKey := "skills/" + skillID + "/" + skillPath
	assertStoredObject(t, f.objects, skillKey, skillContent)
	skillRow := readSkillRow(t, f.store, skillID, skillPath)
	if skillRow.StorageKey != skillKey || skillRow.Size != int64(len(skillContent)) || skillRow.SHA256 != bodySHA(skillContent) || !bytes.Equal(skillRow.Content, skillContent) {
		t.Fatalf("skill 行=%+v", skillRow)
	}

	mcpKey := "mcp/" + mcpID + "/" + mcpPath
	assertStoredObject(t, f.objects, mcpKey, mcpContent)
	mcpRow := readMCPRow(t, f.store, mcpID, mcpPath)
	if mcpRow.StorageKey != mcpKey || mcpRow.Size != int64(len(mcpContent)) || mcpRow.SHA256 != bodySHA(mcpContent) || !bytes.Equal(mcpRow.Content, mcpContent) {
		t.Fatalf("mcp 行=%+v", mcpRow)
	}

	artifactKey := "artifacts/" + runID + "/" + blobID
	assertStoredObject(t, f.objects, artifactKey, artifactPayload)
	artifactRow := readArtifactRow(t, f.store, runID, blobID)
	if artifactRow.StorageKey != artifactKey || artifactRow.Size != int64(len(artifactPayload)) || artifactRow.Digest != bodySHA(artifactPayload) {
		t.Fatalf("artifact 行=%+v", artifactRow)
	}
	if chunks := countArtifactChunks(t, f.store, runID, blobID); chunks != int64(len(artifactChunks)) {
		t.Fatalf("迁移后 chunks 数量=%d，期望 %d", chunks, len(artifactChunks))
	}
	if payload, err := loadArtifactPayload(f.store, runID, blobID); err != nil || !bytes.Equal(payload, artifactPayload) {
		t.Fatalf("迁移后 chunks 内容不一致: len=%d err=%v", len(payload), err)
	}

	previewKey := "previews/" + previewSHA
	assertStoredObject(t, f.objects, previewKey, previewContent)
	previewRow := readPreviewRow(t, f.store, previewSHA)
	if previewRow.Size != int64(len(previewContent)) || previewRow.SHA256 != previewSHA || !bytes.Equal(previewRow.Content, previewContent) {
		t.Fatalf("preview_blobs 行被修改: %+v", previewRow)
	}

	issueKey := "issues/" + issueID + "/" + imageID
	assertStoredObject(t, f.objects, issueKey, issueData)
	issueRow := readIssueImageRow(t, f.store, issueID, imageID)
	if issueRow.StorageKey != issueKey || issueRow.SizeBytes != int64(len(issueData)) || issueRow.SHA256 != bodySHA(issueData) || !bytes.Equal(issueRow.Data, issueData) {
		t.Fatalf("issue_images 行=%+v", issueRow)
	}

	// 旧数据全部保留：本地 .bin/.json 与各表旧正文。
	dir := f.attachmentsDir(t, testOwner)
	binData, err := os.ReadFile(filepath.Join(dir, assistantID+".bin"))
	if err != nil || !bytes.Equal(binData, assistantData) {
		t.Fatalf("本地 .bin 丢失或被修改: len=%d err=%v", len(binData), err)
	}
	rawRecord, err := os.ReadFile(filepath.Join(dir, assistantID+".json"))
	if err != nil {
		t.Fatalf("本地 .json 丢失: %v", err)
	}
	var record localAssistantRecord
	if err := json.Unmarshal(rawRecord, &record); err != nil {
		t.Fatalf("本地 .json 损坏: %v", err)
	}
	if record.ID != assistantID || record.Name != assistantName || record.MimeType != assistantMime || record.ProjectID != assistantProject {
		t.Fatalf("本地 .json 内容=%+v", record)
	}

	// 3. 重复迁移：幂等，不再上传对象、不再写 DB。
	writesBefore = counted.writes
	dbBefore := *dbWrites
	report, err = migrateSelected(ctx, f.store, opts)
	if err != nil {
		t.Fatalf("repeat migrate: %v", err)
	}
	if report.Scanned != 6 || report.Migrated != 0 || report.Skipped != 6 || report.Failed != 0 {
		t.Fatalf("repeat report=%+v", report)
	}
	if counted.writes != writesBefore {
		t.Fatalf("重复执行写入 S3 %d 次", counted.writes-writesBefore)
	}
	if *dbWrites != dbBefore {
		t.Fatalf("重复执行写入 DB %d 次", *dbWrites-dbBefore)
	}

	// 4. --verify：全部 verified，且只读。
	writesBefore = counted.writes
	dbBefore = *dbWrites
	verifyOpts := opts
	verifyOpts.Verify = true
	report, err = migrateSelected(ctx, f.store, verifyOpts)
	if err != nil {
		t.Fatalf("verify: %v (problems=%v)", err, report.problems)
	}
	if report.Scanned != 6 || report.Verified != 6 || report.Unmigrated != 0 || report.Missing != 0 || report.Inconsistent != 0 || report.Skipped != 0 || report.Failed != 0 {
		t.Fatalf("verify report=%+v", report)
	}
	if len(report.problems) != 0 {
		t.Fatalf("verify problems=%v", report.problems)
	}
	if counted.writes != writesBefore {
		t.Fatalf("verify 写入 S3 %d 次", counted.writes-writesBefore)
	}
	if *dbWrites != dbBefore {
		t.Fatalf("verify 写入 DB %d 次", *dbWrites-dbBefore)
	}

	// 5. 回滚演练（仅测试内模拟，不删除旧正文）：
	// skills/mcp/artifact/issue 置空 storage_key 后应回退旧列读取。
	if err := f.store.DB.Table("skill_files").Where("skill_id = ? AND path = ?", skillID, skillPath).Update("storage_key", "").Error; err != nil {
		t.Fatal(err)
	}
	if got := f.store.SkillFileContents(skillID); !bytes.Equal(got[skillPath], skillContent) {
		t.Fatalf("skill 回退读取=%q", got[skillPath])
	}
	if err := f.store.DB.Table("mcp_files").Where("mcp_id = ? AND path = ?", mcpID, mcpPath).Update("storage_key", "").Error; err != nil {
		t.Fatal(err)
	}
	if got := f.store.MCPFileContents(mcpID); !bytes.Equal(got[mcpPath], mcpContent) {
		t.Fatalf("mcp 回退读取=%q", got[mcpPath])
	}
	if err := f.store.DB.Table("run_artifact_blobs").Where("run_id = ? AND id = ?", runID, blobID).Update("storage_key", "").Error; err != nil {
		t.Fatal(err)
	}
	blob, body, err := f.store.OpenArtifactBlob(ctx, runID, blobID)
	if err != nil {
		t.Fatalf("artifact 回退打开: %v", err)
	}
	gotArtifact, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || !bytes.Equal(gotArtifact, artifactPayload) || blob.Size != int64(len(artifactPayload)) || blob.SHA256 != bodySHA(artifactPayload) {
		t.Fatalf("artifact 回退读取 len=%d size=%d err=%v", len(gotArtifact), blob.Size, err)
	}
	if err := f.store.DB.Table("issue_images").Where("issue_id = ? AND id = ?", issueID, imageID).Update("storage_key", "").Error; err != nil {
		t.Fatal(err)
	}
	image, err := f.store.IssueImage(issueID, imageID)
	if err != nil || !bytes.Equal(image.Data, issueData) {
		t.Fatalf("issue 回退读取 len=%d err=%v", len(image.Data), err)
	}

	// preview：删除 S3 对象后 S3Store.Open 回退 legacy DBStore；未启用对象存储时 NewStore 返回 legacy。
	if err := f.objects.Delete(ctx, previewKey); err != nil {
		t.Fatal(err)
	}
	if _, err := f.objects.Head(ctx, previewKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("preview S3 对象未删除: %v", err)
	}
	legacy := preview.NewDBStore(f.store)
	reader, opened, err := preview.NewS3Store(f.objects, legacy).Open(ctx, previewSHA)
	if err != nil {
		t.Fatalf("preview S3Store 回退失败: %v", err)
	}
	gotPreview, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || !bytes.Equal(gotPreview, previewContent) || opened.Size != int64(len(previewContent)) {
		t.Fatalf("preview 回退读取 len=%d size=%d err=%v", len(gotPreview), opened.Size, err)
	}
	if got := preview.NewStore(nil, legacy); got != legacy {
		t.Fatalf("未启用对象存储时应返回 legacy store，实际 %T", got)
	}
	if previewRow = readPreviewRow(t, f.store, previewSHA); !bytes.Equal(previewRow.Content, previewContent) {
		t.Fatalf("回滚后 preview_blobs 旧正文丢失")
	}
}
