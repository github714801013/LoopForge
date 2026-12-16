package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"

	"gorm.io/gorm"
)

// SkillFileInput is one binary file to persist for a skill.
type SkillFileInput struct {
	Path    string
	Content []byte
	Mode    uint32
}

// SkillFileRefs returns the binary manifest of a skill, sorted by path.
func (r *CatalogRepo) SkillFileRefs(skillID string) []domain.SkillFileRef {
	var rows []skillFileRow
	if err := r.DB.Where("skill_id = ?", skillID).Order("path").Find(&rows).Error; err != nil {
		return nil
	}
	out := make([]domain.SkillFileRef, 0, len(rows))
	for _, row := range rows {
		ref := domain.SkillFileRef{Path: row.Path, Size: row.Size, SHA256: row.SHA256, Mode: row.UnixMode}
		if row.Updated != nil {
			ref.UpdatedAt = *row.Updated
		}
		out = append(out, ref)
	}
	return out
}

// SkillFileContent loads one binary file of a skill.
func (r *CatalogRepo) SkillFileContent(skillID, path string) ([]byte, bool) {
	var row skillFileRow
	if err := r.DB.Where("skill_id = ? AND path = ?", skillID, path).Take(&row).Error; err != nil {
		return nil, false
	}
	content, err := loadSkillFileContent(row)
	if err != nil {
		log.Printf("skill file %s/%s: %v", skillID, path, err)
		return nil, false
	}
	return content, true
}

// SkillFileContents loads every binary file of a skill (path -> bytes).
func (r *CatalogRepo) SkillFileContents(skillID string) map[string][]byte {
	var rows []skillFileRow
	if err := r.DB.Where("skill_id = ?", skillID).Find(&rows).Error; err != nil {
		return nil
	}
	out := make(map[string][]byte, len(rows))
	var refs []storageFileRef
	for _, row := range rows {
		if row.StorageKey == "" {
			out[row.Path] = row.Content
			continue
		}
		refs = append(refs, storageFileRef{Path: row.Path, Key: row.StorageKey, Size: row.Size, SHA256: row.SHA256})
	}
	if len(refs) == 0 {
		return out
	}
	store := objectstore.Current()
	if store == nil {
		log.Printf("skill files %s: object storage is not configured", skillID)
		return nil
	}
	loaded, err := readStorageObjects(store, refs)
	if err != nil {
		log.Printf("skill files %s: %v", skillID, err)
		return nil
	}
	for path, content := range loaded {
		out[path] = content
	}
	return out
}

func loadSkillFileContent(row skillFileRow) ([]byte, error) {
	if row.StorageKey == "" {
		return row.Content, nil
	}
	store := objectstore.Current()
	if store == nil {
		return nil, errors.New("object storage is not configured")
	}
	return readStorageObject(store, row.StorageKey, row.Size, row.SHA256)
}

// SkillFileTotalBytes returns the combined size of the binary files.
func (r *CatalogRepo) SkillFileTotalBytes(skillID string) int64 {
	var total int64
	if err := r.DB.Table("skill_files").Where("skill_id = ?", skillID).
		Select("COALESCE(SUM(size),0)").Scan(&total).Error; err != nil {
		return 0
	}
	return total
}

// PutSkillFiles stores the given binary files as the complete file set of
// the skill (replace semantics): existing rows for the skill are removed
// before the new ones are inserted, all inside one transaction. The skill
// payload manifest is refreshed from the resulting rows.
func (r *CatalogRepo) PutSkillFiles(skillID string, files []SkillFileInput) error {
	if skillID == "" {
		return errors.New("skill id is required")
	}
	if len(files) == 0 {
		return errors.New("no skill files to store")
	}
	return r.putSkillFileSet(skillID, files, time.Now().UTC(), nil)
}

// putSkillFileSet 在对象存储启用时先上传正文，再在单个事务内替换行与 manifest。
// 事务失败删除本次新上传的对象，事务成功删除被替换的旧对象。
func (r *CatalogRepo) putSkillFileSet(skillID string, files []SkillFileInput, now time.Time, writeDefinition func(tx *gorm.DB) error) error {
	for _, file := range files {
		if err := validateSkillFileInput(file); err != nil {
			return err
		}
	}
	store := objectstore.Current()
	oldKeys := skillFileStorageKeys(r.DB, skillID)
	uploaded := make([]string, 0, len(files))
	if store != nil {
		for _, file := range files {
			key, err := skillFileStorageKey(skillID, file.Path, file.Content)
			if err != nil {
				cleanupUploadedObjects(store, uploaded, oldKeys)
				return err
			}
			if err := putStorageObject(store, key, file.Content); err != nil {
				cleanupUploadedObjects(store, uploaded, oldKeys)
				return err
			}
			uploaded = append(uploaded, key)
		}
	}
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		if writeDefinition != nil {
			if err := writeDefinition(tx); err != nil {
				return err
			}
		}
		if err := tx.Where("skill_id = ?", skillID).Delete(&skillFileRow{}).Error; err != nil {
			return err
		}
		for i, file := range files {
			storageKey := ""
			if store != nil {
				storageKey = uploaded[i]
			}
			if err := writeSkillFileRow(tx, skillID, file, now, storageKey); err != nil {
				return err
			}
		}
		return refreshSkillFileRefs(tx, skillID, now)
	})
	if err != nil {
		if store != nil {
			cleanupUploadedObjects(store, uploaded, oldKeys)
		}
		return err
	}
	if store != nil {
		deleteReplacedObjects(store, oldKeys, uploaded)
	}
	return nil
}

// ErrSkillExists is returned when creating a skill with an existing ID.
var ErrSkillExists = errors.New("skill id already exists")

// CreateSkill stores an optional initial body as SKILL.md in the file table.
func (r *CatalogRepo) CreateSkill(v domain.SkillDefinition) error {
	v.FileRefs = nil
	if v.Content == "" {
		v.UpdatedAt = time.Now().UTC()
		return insertSkill(r.DB, v)
	}
	body := []byte(v.Content)
	v.Content = ""
	return r.PutSkillSnapshot(v, []SkillFileInput{{Path: "SKILL.md", Content: body}}, true)
}

func insertSkill(tx *gorm.DB, v domain.SkillDefinition) error {
	row := skillRow{ID: v.ID, Name: v.Name, Payload: mustJSON(v), Updated: timePtr(v.UpdatedAt)}
	err := tx.Create(&row).Error
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return ErrSkillExists
	}
	return err
}

// PutSkillSnapshot writes the skill row and its complete file set in one
// transaction, so a failed install or update leaves no partial skill and no
// half-replaced files. With create=true the id must not exist yet.
func (r *CatalogRepo) PutSkillSnapshot(v domain.SkillDefinition, files []SkillFileInput, create bool) error {
	if v.ID == "" || v.Name == "" {
		return errors.New("skill id and name are required")
	}
	if len(files) == 0 {
		return errors.New("no skill files to store")
	}
	now := time.Now().UTC()
	v.UpdatedAt = now
	return r.putSkillFileSet(v.ID, files, now, func(tx *gorm.DB) error {
		if create {
			return insertSkill(tx, v)
		}
		return upsert(tx, "skills", map[string]any{
			"id": v.ID, "name": v.Name, "payload": mustJSON(v), "updated_at": timePtr(now),
		})
	})
}

func validateSkillFileInput(file SkillFileInput) error {
	if err := domain.ValidateRelativeFilePath(file.Path); err != nil {
		return err
	}
	if int64(len(file.Content)) > domain.SkillFileMaxBytes {
		return fmt.Errorf("skill 文件 %s 超过 %dMB 限制", file.Path, domain.SkillFileMaxBytes>>20)
	}
	return nil
}

func writeSkillFileRow(tx *gorm.DB, skillID string, file SkillFileInput, now time.Time, storageKey string) error {
	if err := validateSkillFileInput(file); err != nil {
		return err
	}
	sum := sha256.Sum256(file.Content)
	var content any = file.Content
	if storageKey != "" {
		content = nil
	}
	return upsert(tx, "skill_files", map[string]any{
		"skill_id":    skillID,
		"path":        file.Path,
		"content":     content,
		"size":        int64(len(file.Content)),
		"sha256":      hex.EncodeToString(sum[:]),
		"unix_mode":   domain.NormalizeSkillFileMode(file.Mode),
		"storage_key": storageKey,
		"updated_at":  &now,
	})
}

// DeleteSkillFile removes one binary file and refreshes the manifest.
func (r *CatalogRepo) DeleteSkillFile(skillID, path string) error {
	if skillID == "" || path == "" {
		return errors.New("skill id and path are required")
	}
	var row skillFileRow
	if objectstore.Enabled() {
		_ = r.DB.Select("storage_key").Where("skill_id = ? AND path = ?", skillID, path).Take(&row).Error
	}
	now := time.Now().UTC()
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("skill_id = ? AND path = ?", skillID, path).Delete(&skillFileRow{}).Error; err != nil {
			return err
		}
		return refreshSkillFileRefs(tx, skillID, now)
	})
	if err != nil {
		return err
	}
	deleteStorageKeys([]string{row.StorageKey})
	return nil
}

// DeleteSkillFiles removes every binary file of a skill without touching the
// payload manifest (used when the whole skill row goes away).
func (r *CatalogRepo) DeleteSkillFiles(skillID string) error {
	keys := skillFileStorageKeys(r.DB, skillID)
	if err := r.DB.Where("skill_id = ?", skillID).Delete(&skillFileRow{}).Error; err != nil {
		return err
	}
	deleteStorageKeys(keys)
	return nil
}

// refreshSkillFileRefs rewrites the fileRefs manifest on the skill payload
// from the skill_files table, which is the source of truth.
func refreshSkillFileRefs(tx *gorm.DB, skillID string, now time.Time) error {
	skill, ok := payloadOne[domain.SkillDefinition](tx, "skills", skillID)
	if !ok {
		return fmt.Errorf("skill %s not found", skillID)
	}
	var rows []skillFileRow
	if err := tx.Where("skill_id = ?", skillID).Order("path").Find(&rows).Error; err != nil {
		return err
	}
	refs := make([]domain.SkillFileRef, 0, len(rows))
	for _, row := range rows {
		ref := domain.SkillFileRef{Path: row.Path, Size: row.Size, SHA256: row.SHA256, Mode: row.UnixMode}
		if row.Updated != nil {
			ref.UpdatedAt = *row.Updated
		}
		refs = append(refs, ref)
	}
	skill.FileRefs = refs
	skill.UpdatedAt = now
	return upsert(tx, "skills", map[string]any{
		"id": skill.ID, "name": skill.Name, "payload": mustJSON(skill), "updated_at": timePtr(now),
	})
}
