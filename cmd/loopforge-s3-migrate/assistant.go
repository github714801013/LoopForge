package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agentflow/internal/attachmentstore"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

// assistantAttachmentLimit 与 HTTP 上传层的单附件上限保持一致。
const assistantAttachmentLimit = 10 << 20

// localAssistantAttachment 是本地 sidecar 解析后的一条待迁移附件。
type localAssistantAttachment struct {
	owner     int64
	id        string
	name      string
	mimeType  string
	projectID string
	sha256    string
	data      []byte
	path      string
}

// localAssistantRecord 对应 workbenchAttachmentRecord 的落盘 JSON。
type localAssistantRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MimeType  string `json:"mimeType"`
	ProjectID string `json:"projectId"`
}

// assistantAttachmentKey 标识一条助手附件的 (owner, id)，用于避免本地 sidecar 与数据库行重复校验。
type assistantAttachmentKey struct {
	owner int64
	id    string
}

func migrateAssistant(ctx context.Context, st *repo.Store, assistantDir string, dryRun, verify bool) (migrateReport, error) {
	var report migrateReport
	covered := map[assistantAttachmentKey]bool{}
	owners, err := os.ReadDir(assistantDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return report, fmt.Errorf("读取助手附件目录 %s: %w", assistantDir, err)
	}
	for _, entry := range owners {
		if !entry.IsDir() {
			continue
		}
		owner, err := strconv.ParseInt(entry.Name(), 10, 64)
		if err != nil || owner <= 0 {
			// attachment-gc 等非 owner 目录不属于附件数据。
			continue
		}
		dir := filepath.Join(assistantDir, entry.Name(), "attachments")
		if err := migrateAssistantDir(ctx, st, owner, dir, dryRun, verify, &report, covered); err != nil {
			return report, err
		}
	}
	if verify {
		if err := verifyAssistantMetadataRows(ctx, st, covered, &report); err != nil {
			return report, err
		}
	}
	return report, nil
}

func migrateAssistantDir(ctx context.Context, st *repo.Store, owner int64, dir string, dryRun, verify bool, report *migrateReport, covered map[assistantAttachmentKey]bool) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取附件目录 %s: %w", dir, err)
	}
	sidecars := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			sidecars[strings.TrimSuffix(entry.Name(), ".json")] = true
		}
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		switch {
		case strings.HasSuffix(entry.Name(), ".json"):
			report.Scanned++
			item, ok := loadLocalAssistantAttachment(path, owner, strings.TrimSuffix(entry.Name(), ".json"), report)
			if !ok {
				continue
			}
			if verify {
				covered[assistantAttachmentKey{owner: owner, id: item.id}] = true
			}
			migrateLocalAssistantAttachment(ctx, st, item, dryRun, verify, report)
		case strings.HasSuffix(entry.Name(), ".bin"):
			if !sidecars[strings.TrimSuffix(entry.Name(), ".bin")] {
				report.Scanned++
				report.skip(path, "孤儿 .bin，没有同名 .json")
			}
		}
	}
	return nil
}

// loadLocalAssistantAttachment 校验并读取一对 sidecar；不可迁移的源数据记入 skipped。
func loadLocalAssistantAttachment(path string, owner int64, id string, report *migrateReport) (localAssistantAttachment, bool) {
	item := localAssistantAttachment{owner: owner, id: id, path: path}
	if !validLocalAttachmentID(id) {
		report.skip(path, "附件 ID 必须是 32 位十六进制")
		return item, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		report.fail(path, fmt.Sprintf("读取 .json: %v", err))
		return item, false
	}
	var record localAssistantRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		report.skip(path, fmt.Sprintf("损坏的 .json: %v", err))
		return item, false
	}
	if record.ID != id {
		report.skip(path, fmt.Sprintf(".json 中的 id %q 与文件名不一致", record.ID))
		return item, false
	}
	bin, err := os.Open(strings.TrimSuffix(path, ".json") + ".bin")
	if errors.Is(err, fs.ErrNotExist) {
		report.skip(path, "缺少同名 .bin")
		return item, false
	}
	if err != nil {
		report.fail(path, fmt.Sprintf("打开 .bin: %v", err))
		return item, false
	}
	defer bin.Close()
	data, err := io.ReadAll(io.LimitReader(bin, assistantAttachmentLimit+1))
	if err != nil {
		report.fail(path, fmt.Sprintf("读取 .bin: %v", err))
		return item, false
	}
	if len(data) > assistantAttachmentLimit {
		report.skip(path, "正文超过 10 MB")
		return item, false
	}
	item.name = record.Name
	item.mimeType = record.MimeType
	item.projectID = record.ProjectID
	item.sha256 = bodySHA256(data)
	item.data = data
	return item, true
}

func migrateLocalAssistantAttachment(ctx context.Context, st *repo.Store, item localAssistantAttachment, dryRun, verify bool, report *migrateReport) {
	switch {
	case verify:
		verifyLocalAssistantAttachment(ctx, st, item, report)
	case dryRun:
		report.Planned++
	default:
		applyLocalAssistantAttachment(ctx, st, item, report)
	}
}

func applyLocalAssistantAttachment(ctx context.Context, st *repo.Store, item localAssistantAttachment, report *migrateReport) {
	row, found, err := st.AssistantAttachmentObjectIncludingDeleted(ctx, item.owner, item.id)
	if err != nil {
		report.fail(item.path, fmt.Sprintf("查询元数据: %v", err))
		return
	}
	if found && row.IsDeleted {
		report.skip(item.path, "元数据已软删除，跳过")
		return
	}
	if found {
		if row.SHA256 == item.sha256 {
			report.Skipped++
			return
		}
		report.fail(item.path, fmt.Sprintf("元数据 sha256=%s 与本地正文 %s 不一致，拒绝覆盖", row.SHA256, item.sha256))
		return
	}
	if _, err := attachmentstore.Save(ctx, item.owner, item.id, item.name, item.mimeType, item.projectID, item.data); err != nil {
		report.fail(item.path, fmt.Sprintf("上传并写入元数据: %v", err))
		return
	}
	report.Migrated++
}

func verifyLocalAssistantAttachment(ctx context.Context, st *repo.Store, item localAssistantAttachment, report *migrateReport) {
	row, found, err := st.AssistantAttachmentObjectIncludingDeleted(ctx, item.owner, item.id)
	if err != nil {
		report.fail(item.path, fmt.Sprintf("查询元数据: %v", err))
		return
	}
	if !found {
		report.Unmigrated++
		return
	}
	if row.IsDeleted {
		report.skip(item.path, "元数据已软删除，跳过")
		return
	}
	verifyAssistantObject(ctx, item.path, row, objectstore.Current(), report)
}

// verifyAssistantMetadataRows 校验未被本地 sidecar 覆盖的元数据行（含迁移后新写的 S3 行）。
func verifyAssistantMetadataRows(ctx context.Context, st *repo.Store, covered map[assistantAttachmentKey]bool, report *migrateReport) error {
	rows, err := st.ListAssistantAttachmentObjects(ctx)
	if err != nil {
		return fmt.Errorf("查询 assistant_attachment_objects: %w", err)
	}
	objects := objectstore.Current()
	for _, row := range rows {
		if covered[assistantAttachmentKey{owner: row.OwnerUserID, id: row.ID}] {
			continue
		}
		report.Scanned++
		label := fmt.Sprintf("assistant_attachment_objects:%d/%s", row.OwnerUserID, row.ID)
		if row.IsDeleted {
			report.skip(label, "元数据已软删除，跳过")
			continue
		}
		verifyAssistantObject(ctx, label, row, objects, report)
	}
	return nil
}

// verifyAssistantObject 按元数据校验单个对象的大小与 SHA-256；缺少 SHA metadata 时下载计算。
func verifyAssistantObject(ctx context.Context, label string, row repo.AssistantAttachmentObject, objects objectstore.Store, report *migrateReport) {
	if objects == nil {
		report.fail(label, "对象存储未配置")
		return
	}
	if row.StorageKey == "" {
		report.Missing++
		report.problem(fmt.Sprintf("missing %s: 元数据没有 storage_key", label))
		return
	}
	object, err := objects.Head(ctx, row.StorageKey)
	if errors.Is(err, objectstore.ErrNotFound) {
		report.Missing++
		report.problem(fmt.Sprintf("missing %s: 对象 %s 不存在", label, row.StorageKey))
		return
	}
	if err != nil {
		report.fail(label, fmt.Sprintf("Head %s: %v", row.StorageKey, err))
		return
	}
	sha := object.SHA256
	if sha == "" {
		sha, err = objectSHA256(ctx, objects, row.StorageKey)
		if err != nil {
			report.fail(label, fmt.Sprintf("下载校验 %s: %v", row.StorageKey, err))
			return
		}
	}
	if object.Size != row.SizeBytes || !strings.EqualFold(sha, row.SHA256) {
		report.Inconsistent++
		report.problem(fmt.Sprintf("inconsistent %s: 对象 size=%d sha=%s，元数据 size=%d sha=%s",
			label, object.Size, sha, row.SizeBytes, row.SHA256))
		return
	}
	report.Verified++
}

func objectSHA256(ctx context.Context, objects objectstore.Store, key string) (string, error) {
	reader, err := objects.Open(ctx, key)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, reader); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func validLocalAttachmentID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func bodySHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
