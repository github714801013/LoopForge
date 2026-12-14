package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

var allMigrationDomains = []string{"assistant", "skills", "mcp", "artifacts", "previews", "issues"}

type migrateOptions struct {
	AssistantDir string
	DryRun       bool
	Verify       bool
	BatchSize    int
	Only         map[string]bool
}

func parseOnly(raw string) (map[string]bool, error) {
	selected := make(map[string]bool, len(allMigrationDomains))
	if strings.TrimSpace(raw) == "" {
		for _, domain := range allMigrationDomains {
			selected[domain] = true
		}
		return selected, nil
	}
	for _, part := range strings.Split(raw, ",") {
		domain := strings.ToLower(strings.TrimSpace(part))
		known := false
		for _, candidate := range allMigrationDomains {
			if domain == candidate {
				known = true
				break
			}
		}
		if !known {
			return nil, fmt.Errorf("--only 含未知领域 %q", strings.TrimSpace(part))
		}
		selected[domain] = true
	}
	return selected, nil
}

func migrateSelected(ctx context.Context, st *repo.Store, opts migrateOptions) (migrateReport, error) {
	if opts.Verify {
		// --verify 只读且优先于 --dry-run。
		opts.DryRun = false
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 200
	}
	if opts.Only["assistant"] && strings.TrimSpace(opts.AssistantDir) == "" {
		opts.AssistantDir = defaultAssistantDir()
	}
	objects := objectstore.Current()
	if objects == nil {
		return migrateReport{}, errors.New("对象存储未配置")
	}
	steps := []struct {
		name string
		run  func() (migrateReport, error)
	}{
		{"assistant", func() (migrateReport, error) {
			return migrateAssistant(ctx, st, opts.AssistantDir, opts.DryRun, opts.Verify)
		}},
		{"skills", func() (migrateReport, error) {
			return migrateFileTable(ctx, st, objects, skillFilesSpec, opts)
		}},
		{"mcp", func() (migrateReport, error) {
			return migrateFileTable(ctx, st, objects, mcpFilesSpec, opts)
		}},
		{"artifacts", func() (migrateReport, error) {
			return migrateArtifacts(ctx, st, objects, opts)
		}},
		{"previews", func() (migrateReport, error) {
			return migratePreviews(ctx, st, objects, opts)
		}},
		{"issues", func() (migrateReport, error) {
			return migrateIssues(ctx, st, objects, opts)
		}},
	}

	var total migrateReport
	for _, step := range steps {
		if !opts.Only[step.name] {
			continue
		}
		sub, err := step.run()
		sub.name = step.name
		total.merge(sub)
		if err != nil {
			return total, err
		}
	}
	switch {
	case opts.Verify:
		if total.Failed > 0 || total.Missing > 0 || total.Inconsistent > 0 {
			return total, fmt.Errorf("verify: %d failed, %d missing, %d inconsistent",
				total.Failed, total.Missing, total.Inconsistent)
		}
	case !opts.DryRun && total.Failed > 0:
		return total, fmt.Errorf("migration: %d item(s) failed", total.Failed)
	}
	return total, nil
}

// merge 把一个领域的报告并入总报告，同时保留逐领域汇总行。
func (r *migrateReport) merge(sub migrateReport) {
	r.Scanned += sub.Scanned
	r.Planned += sub.Planned
	r.Migrated += sub.Migrated
	r.Skipped += sub.Skipped
	r.Failed += sub.Failed
	r.Verified += sub.Verified
	r.Unmigrated += sub.Unmigrated
	r.Missing += sub.Missing
	r.Inconsistent += sub.Inconsistent
	r.problems = append(r.problems, sub.problems...)
	r.domains = append(r.domains, migrateReport{
		name:         sub.name,
		Scanned:      sub.Scanned,
		Planned:      sub.Planned,
		Migrated:     sub.Migrated,
		Skipped:      sub.Skipped,
		Failed:       sub.Failed,
		Verified:     sub.Verified,
		Unmigrated:   sub.Unmigrated,
		Missing:      sub.Missing,
		Inconsistent: sub.Inconsistent,
	})
}

type fileTableSpec struct {
	name     string
	table    string
	idColumn string
	keyForm  string
}

var (
	skillFilesSpec = fileTableSpec{name: "skills", table: "skill_files", idColumn: "skill_id", keyForm: "skills"}
	mcpFilesSpec   = fileTableSpec{name: "mcp", table: "mcp_files", idColumn: "mcp_id", keyForm: "mcp"}
)

type storageFileSource struct {
	ID         string `gorm:"column:id"`
	Path       string `gorm:"column:path"`
	Size       int64  `gorm:"column:size"`
	SHA256     string `gorm:"column:sha256"`
	StorageKey string `gorm:"column:storage_key"`
}

func migrateFileTable(ctx context.Context, st *repo.Store, objects objectstore.Store, spec fileTableSpec, opts migrateOptions) (migrateReport, error) {
	var report migrateReport
	lastID, lastPath := "", ""
	for {
		var rows []storageFileSource
		err := st.DB.Table(spec.table).
			Select(spec.idColumn+" AS id, path, size, sha256, storage_key").
			Where("("+spec.idColumn+" > ? OR ("+spec.idColumn+" = ? AND path > ?))", lastID, lastID, lastPath).
			Order(spec.idColumn + ", path").Limit(opts.BatchSize).Find(&rows).Error
		if err != nil {
			return report, fmt.Errorf("%s: 查询失败: %w", spec.table, err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastID, lastPath = row.ID, row.Path
			report.Scanned++
			label := spec.table + ":" + row.ID + "/" + row.Path
			switch {
			case opts.Verify:
				if row.StorageKey == "" {
					report.Unmigrated++
					continue
				}
				verifyStoredObject(ctx, objects, label, row.StorageKey, row.Size, row.SHA256, &report)
			case row.StorageKey != "":
				report.Skipped++
			case opts.DryRun:
				report.Planned++
			default:
				migrateOneFileRow(ctx, st, objects, spec, row, label, &report)
			}
		}
		if len(rows) < opts.BatchSize {
			break
		}
	}
	return report, nil
}

func migrateOneFileRow(ctx context.Context, st *repo.Store, objects objectstore.Store, spec fileTableSpec, row storageFileSource, label string, report *migrateReport) {
	if err := domain.ValidateRelativeFilePath(row.Path); err != nil {
		report.fail(label, fmt.Sprintf("路径非法: %v", err))
		return
	}
	key, err := objectstore.Key(spec.keyForm, row.ID, row.Path)
	if err != nil {
		report.fail(label, fmt.Sprintf("生成对象 key: %v", err))
		return
	}
	var payload struct {
		Content []byte `gorm:"column:content"`
	}
	if err := st.DB.Table(spec.table).Select("content").
		Where(spec.idColumn+" = ? AND path = ?", row.ID, row.Path).Take(&payload).Error; err != nil {
		report.fail(label, fmt.Sprintf("读取 content: %v", err))
		return
	}
	if int64(len(payload.Content)) != row.Size {
		report.fail(label, fmt.Sprintf("content 长度 %d 与 size %d 不一致", len(payload.Content), row.Size))
		return
	}
	if got := bodySHA256(payload.Content); !strings.EqualFold(got, row.SHA256) {
		report.fail(label, fmt.Sprintf("content sha256 %s 与元数据 %s 不一致", got, row.SHA256))
		return
	}
	if _, err := objects.Put(ctx, key, bytes.NewReader(payload.Content), int64(len(payload.Content)), "application/octet-stream"); err != nil {
		report.fail(label, fmt.Sprintf("上传 %s: %v", key, err))
		return
	}
	if err := st.DB.Table(spec.table).
		Where(spec.idColumn+" = ? AND path = ? AND storage_key = ''", row.ID, row.Path).
		Updates(map[string]any{"storage_key": key}).Error; err != nil {
		report.fail(label, fmt.Sprintf("回填 storage_key: %v", err))
		return
	}
	report.Migrated++
}

type artifactBlobSource struct {
	RunID      string `gorm:"column:run_id"`
	ID         string `gorm:"column:id"`
	Size       int64  `gorm:"column:size"`
	Digest     string `gorm:"column:digest"`
	StorageKey string `gorm:"column:storage_key"`
}

func migrateArtifacts(ctx context.Context, st *repo.Store, objects objectstore.Store, opts migrateOptions) (migrateReport, error) {
	var report migrateReport
	lastRun, lastID := "", ""
	for {
		var rows []artifactBlobSource
		err := st.DB.Table("run_artifact_blobs").
			Select("run_id, id, size, digest, storage_key").
			Where("(run_id > ? OR (run_id = ? AND id > ?))", lastRun, lastRun, lastID).
			Order("run_id, id").Limit(opts.BatchSize).Find(&rows).Error
		if err != nil {
			return report, fmt.Errorf("run_artifact_blobs: 查询失败: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastRun, lastID = row.RunID, row.ID
			report.Scanned++
			label := "run_artifact_blobs:" + row.RunID + "/" + row.ID
			switch {
			case opts.Verify:
				if row.StorageKey == "" {
					report.Unmigrated++
					continue
				}
				verifyStoredObject(ctx, objects, label, row.StorageKey, row.Size, row.Digest, &report)
			case row.StorageKey != "":
				report.Skipped++
			case opts.DryRun:
				report.Planned++
			default:
				migrateOneArtifact(ctx, st, objects, row, label, &report)
			}
		}
		if len(rows) < opts.BatchSize {
			break
		}
	}
	return report, nil
}

func migrateOneArtifact(ctx context.Context, st *repo.Store, objects objectstore.Store, row artifactBlobSource, label string, report *migrateReport) {
	key, err := objectstore.Key("artifacts", row.RunID, row.ID)
	if err != nil {
		report.fail(label, fmt.Sprintf("生成对象 key: %v", err))
		return
	}
	payload, err := loadArtifactPayload(st, row.RunID, row.ID)
	if err != nil {
		report.fail(label, fmt.Sprintf("读取 chunks: %v", err))
		return
	}
	if int64(len(payload)) != row.Size {
		report.fail(label, fmt.Sprintf("chunks 总长度 %d 与 size %d 不一致", len(payload), row.Size))
		return
	}
	if got := bodySHA256(payload); !strings.EqualFold(got, row.Digest) {
		report.fail(label, fmt.Sprintf("chunks sha256 %s 与 digest %s 不一致", got, row.Digest))
		return
	}
	if _, err := objects.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "application/octet-stream"); err != nil {
		report.fail(label, fmt.Sprintf("上传 %s: %v", key, err))
		return
	}
	if err := st.DB.Table("run_artifact_blobs").
		Where("run_id = ? AND id = ? AND storage_key = ''", row.RunID, row.ID).
		Updates(map[string]any{"storage_key": key}).Error; err != nil {
		report.fail(label, fmt.Sprintf("回填 storage_key: %v", err))
		return
	}
	report.Migrated++
}

func loadArtifactPayload(st *repo.Store, runID, blobID string) ([]byte, error) {
	rows, err := st.DB.Table("run_artifact_blob_chunks").Select("data").
		Where("run_id = ? AND blob_id = ?", runID, blobID).Order("sequence").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var buf bytes.Buffer
	for rows.Next() {
		var chunk []byte
		if err := rows.Scan(&chunk); err != nil {
			return nil, err
		}
		if int64(buf.Len())+int64(len(chunk)) > domain.MaxSOPArtifactBytes {
			return nil, fmt.Errorf("超过 %d 字节上限", int64(domain.MaxSOPArtifactBytes))
		}
		buf.Write(chunk)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type previewBlobSource struct {
	SHA256 string `gorm:"column:sha256"`
	Size   int64  `gorm:"column:size"`
}

func migratePreviews(ctx context.Context, st *repo.Store, objects objectstore.Store, opts migrateOptions) (migrateReport, error) {
	var report migrateReport
	lastSHA := ""
	for {
		var rows []previewBlobSource
		err := st.DB.Table("preview_blobs").Select("sha256, size").
			Where("sha256 > ?", lastSHA).Order("sha256").Limit(opts.BatchSize).Find(&rows).Error
		if err != nil {
			return report, fmt.Errorf("preview_blobs: 查询失败: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastSHA = row.SHA256
			report.Scanned++
			label := "preview_blobs:" + row.SHA256
			key, err := objectstore.Key("previews", row.SHA256)
			if err != nil {
				report.fail(label, fmt.Sprintf("生成对象 key: %v", err))
				continue
			}
			if opts.Verify {
				verifyStoredObject(ctx, objects, label, key, row.Size, row.SHA256, &report)
				continue
			}
			_, err = objects.Head(ctx, key)
			if err == nil {
				report.Skipped++
				continue
			}
			if !errors.Is(err, objectstore.ErrNotFound) {
				report.fail(label, fmt.Sprintf("Head %s: %v", key, err))
				continue
			}
			if opts.DryRun {
				report.Planned++
				continue
			}
			migrateOnePreview(ctx, st, objects, row, key, label, &report)
		}
		if len(rows) < opts.BatchSize {
			break
		}
	}
	return report, nil
}

func migrateOnePreview(ctx context.Context, st *repo.Store, objects objectstore.Store, row previewBlobSource, key, label string, report *migrateReport) {
	var payload struct {
		Content []byte `gorm:"column:content"`
	}
	if err := st.DB.Table("preview_blobs").Select("content").
		Where("sha256 = ?", row.SHA256).Take(&payload).Error; err != nil {
		report.fail(label, fmt.Sprintf("读取 content: %v", err))
		return
	}
	if int64(len(payload.Content)) != row.Size {
		report.fail(label, fmt.Sprintf("content 长度 %d 与 size %d 不一致", len(payload.Content), row.Size))
		return
	}
	if got := bodySHA256(payload.Content); !strings.EqualFold(got, row.SHA256) {
		report.fail(label, fmt.Sprintf("content sha256 %s 与记录 %s 不一致", got, row.SHA256))
		return
	}
	if _, err := objects.Put(ctx, key, bytes.NewReader(payload.Content), int64(len(payload.Content)), "application/octet-stream"); err != nil {
		report.fail(label, fmt.Sprintf("上传 %s: %v", key, err))
		return
	}
	report.Migrated++
}

type issueImageSource struct {
	IssueID    string `gorm:"column:issue_id"`
	ID         string `gorm:"column:id"`
	StorageKey string `gorm:"column:storage_key"`
	SizeBytes  int64  `gorm:"column:size_bytes"`
	SHA256     string `gorm:"column:sha256"`
	DataLen    int64  `gorm:"column:data_len"`
}

func migrateIssues(ctx context.Context, st *repo.Store, objects objectstore.Store, opts migrateOptions) (migrateReport, error) {
	var report migrateReport
	lastIssue, lastID := "", ""
	for {
		var rows []issueImageSource
		err := st.DB.Table("issue_images").
			Select("issue_id, id, storage_key, size_bytes, sha256, COALESCE(LENGTH(data), 0) AS data_len").
			Where("(issue_id > ? OR (issue_id = ? AND id > ?))", lastIssue, lastIssue, lastID).
			Order("issue_id, id").Limit(opts.BatchSize).Find(&rows).Error
		if err != nil {
			return report, fmt.Errorf("issue_images: 查询失败: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastIssue, lastID = row.IssueID, row.ID
			report.Scanned++
			label := "issue_images:" + row.IssueID + "/" + row.ID
			if row.StorageKey != "" {
				if opts.Verify {
					verifyStoredObject(ctx, objects, label, row.StorageKey, row.SizeBytes, row.SHA256, &report)
				} else {
					report.Skipped++
				}
				continue
			}
			if row.DataLen == 0 {
				report.skip(label, "data 为空")
				continue
			}
			switch {
			case opts.Verify:
				report.Unmigrated++
			case opts.DryRun:
				report.Planned++
			default:
				migrateOneIssueImage(ctx, st, objects, row, label, &report)
			}
		}
		if len(rows) < opts.BatchSize {
			break
		}
	}
	return report, nil
}

func migrateOneIssueImage(ctx context.Context, st *repo.Store, objects objectstore.Store, row issueImageSource, label string, report *migrateReport) {
	key, err := objectstore.Key("issues", row.IssueID, row.ID)
	if err != nil {
		report.fail(label, fmt.Sprintf("生成对象 key: %v", err))
		return
	}
	var payload struct {
		MediaType string `gorm:"column:media_type"`
		Data      []byte `gorm:"column:data"`
	}
	if err := st.DB.Table("issue_images").Select("media_type, data").
		Where("issue_id = ? AND id = ?", row.IssueID, row.ID).Take(&payload).Error; err != nil {
		report.fail(label, fmt.Sprintf("读取 data: %v", err))
		return
	}
	contentType := strings.TrimSpace(payload.MediaType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if _, err := objects.Put(ctx, key, bytes.NewReader(payload.Data), int64(len(payload.Data)), contentType); err != nil {
		report.fail(label, fmt.Sprintf("上传 %s: %v", key, err))
		return
	}
	sha := bodySHA256(payload.Data)
	if err := st.DB.Table("issue_images").
		Where("issue_id = ? AND id = ? AND storage_key = ''", row.IssueID, row.ID).
		Updates(map[string]any{
			"storage_key": key,
			"size_bytes":  int64(len(payload.Data)),
			"sha256":      sha,
		}).Error; err != nil {
		report.fail(label, fmt.Sprintf("回填 issue_images: %v", err))
		return
	}
	report.Migrated++
}

// verifyStoredObject 校验单个对象：缺失/不一致/失败分别计数，不中断后续条目。
func verifyStoredObject(ctx context.Context, objects objectstore.Store, label, key string, size int64, sha string, report *migrateReport) {
	object, err := objects.Head(ctx, key)
	if errors.Is(err, objectstore.ErrNotFound) {
		report.Missing++
		report.problem(fmt.Sprintf("missing %s: 对象 %s 不存在", label, key))
		return
	}
	if err != nil {
		report.fail(label, fmt.Sprintf("Head %s: %v", key, err))
		return
	}
	if object.Size != size {
		report.Inconsistent++
		report.problem(fmt.Sprintf("inconsistent %s: 对象 %s size=%d，期望 %d", label, key, object.Size, size))
		return
	}
	if sha == "" {
		report.Verified++
		return
	}
	actual := object.SHA256
	if actual == "" {
		actual, err = objectSHA256(ctx, objects, key)
		if err != nil {
			report.fail(label, fmt.Sprintf("下载校验 %s: %v", key, err))
			return
		}
	}
	if !strings.EqualFold(actual, sha) {
		report.Inconsistent++
		report.problem(fmt.Sprintf("inconsistent %s: 对象 %s sha256=%s，期望 %s", label, key, actual, sha))
		return
	}
	report.Verified++
}
