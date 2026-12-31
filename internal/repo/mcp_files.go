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

func (r *CatalogRepo) MCPFileRefs(mcpID string) []domain.MCPFileRef {
	var rows []mcpFileRow
	if err := r.DB.Where("mcp_id = ?", mcpID).Order("path").Find(&rows).Error; err != nil {
		return nil
	}
	out := make([]domain.MCPFileRef, 0, len(rows))
	for _, row := range rows {
		ref := domain.MCPFileRef{Path: row.Path, Size: row.Size, SHA256: row.SHA256, Mode: row.UnixMode}
		if row.Updated != nil {
			ref.UpdatedAt = *row.Updated
		}
		out = append(out, ref)
	}
	return out
}

func (r *CatalogRepo) MCPFileContent(mcpID, filePath string) ([]byte, bool) {
	var row mcpFileRow
	if err := r.DB.Where("mcp_id = ? AND path = ?", mcpID, filePath).Take(&row).Error; err != nil {
		return nil, false
	}
	content, err := loadMCPFileContent(row)
	if err != nil {
		log.Printf("MCP file %s/%s: %v", mcpID, filePath, err)
		return nil, false
	}
	return content, true
}

func (r *CatalogRepo) MCPFileContents(mcpID string) map[string][]byte {
	var rows []mcpFileRow
	if err := r.DB.Where("mcp_id = ?", mcpID).Find(&rows).Error; err != nil {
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
		log.Printf("MCP files %s: object storage is not configured", mcpID)
		return nil
	}
	loaded, err := readStorageObjects(store, refs)
	if err != nil {
		log.Printf("MCP files %s: %v", mcpID, err)
		return nil
	}
	for path, content := range loaded {
		out[path] = content
	}
	return out
}

// Copy only the files advertised by the authorized snapshot. A missing or
// changed source must roll back the definition and the rest of the batch.
func (r *CatalogRepo) copyMCPFiles(tx *gorm.DB, source, target domain.MCPServerDefinition) ([]string, error) {
	current, ok := payloadOne[domain.MCPServerDefinition](r.locking(tx), "mcp_servers", source.ID)
	if !ok || current.ProjectID != source.ProjectID || current.Scope != source.Scope || !current.UpdatedAt.Equal(source.UpdatedAt) {
		return nil, ErrMCPServerChanged
	}
	var rows []mcpFileRow
	if err := tx.Where("mcp_id = ?", source.ID).Find(&rows).Error; err != nil {
		return nil, err
	}
	byPath := make(map[string]mcpFileRow, len(rows))
	for _, row := range rows {
		byPath[row.Path] = row
	}
	store := objectstore.Current()
	var uploaded []string
	for _, ref := range target.FileRefs {
		row, ok := byPath[ref.Path]
		if !ok {
			return uploaded, fmt.Errorf("MCP %s 缺少上传文件 %s", source.ID, ref.Path)
		}
		content, err := loadMCPFileContent(row)
		if err != nil {
			return uploaded, fmt.Errorf("MCP %s 上传文件 %s: %w", source.ID, ref.Path, err)
		}
		sum := sha256.Sum256(content)
		if int64(len(content)) != ref.Size || ref.SHA256 != "" && ref.SHA256 != hex.EncodeToString(sum[:]) {
			return uploaded, fmt.Errorf("MCP %s 上传文件 %s 与清单不一致", source.ID, ref.Path)
		}
		row.MCPID = target.ID
		if store != nil {
			key, err := mcpFileStorageKey(target.ID, row.Path, content)
			if err != nil {
				return uploaded, err
			}
			if err := putStorageObject(store, key, content); err != nil {
				return uploaded, err
			}
			uploaded = append(uploaded, key)
			row.StorageKey = key
			row.Content = nil
		}
		if err := tx.Create(&row).Error; err != nil {
			return uploaded, err
		}
	}
	return uploaded, nil
}

func loadMCPFileContent(row mcpFileRow) ([]byte, error) {
	if row.StorageKey == "" {
		return row.Content, nil
	}
	store := objectstore.Current()
	if store == nil {
		return nil, errors.New("object storage is not configured")
	}
	return readStorageObject(store, row.StorageKey, row.Size, row.SHA256)
}

// PutMCPFiles stores one complete uploaded stdio MCP source tree.
func (r *CatalogRepo) PutMCPFiles(mcpID string, files []SkillFileInput) error {
	if mcpID == "" {
		return errors.New("MCP id is required")
	}
	if len(files) == 0 {
		return errors.New("no MCP files to store")
	}
	if _, ok := payloadOne[domain.MCPServerDefinition](r.DB, "mcp_servers", mcpID); !ok {
		return fmt.Errorf("MCP %s not found", mcpID)
	}
	for _, file := range files {
		if err := validateMCPFileInput(file); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	store := objectstore.Current()
	var oldKeys, uploaded []string
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var server mcpServerRow
		if err := r.locking(tx).Select("id").Where("id = ?", mcpID).Take(&server).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("MCP %s not found", mcpID)
			}
			return err
		}
		if store != nil {
			keys, err := mcpFileStorageKeys(tx, mcpID)
			if err != nil {
				return err
			}
			oldKeys = keys
			for _, file := range files {
				key, err := mcpFileStorageKey(mcpID, file.Path, file.Content)
				if err != nil {
					return err
				}
				if err := putStorageObject(store, key, file.Content); err != nil {
					return err
				}
				uploaded = append(uploaded, key)
			}
		}
		if err := tx.Where("mcp_id = ?", mcpID).Delete(&mcpFileRow{}).Error; err != nil {
			return err
		}
		for i, file := range files {
			storageKey := ""
			if store != nil {
				storageKey = uploaded[i]
			}
			if err := writeMCPFileRow(tx, mcpID, file, now, storageKey); err != nil {
				return err
			}
		}
		return refreshMCPFileRefs(tx, mcpID, now)
	})
	if err != nil {
		r.deleteUnreferencedMCPObjects(store, mcpID, uploaded)
		return err
	}
	r.deleteUnreferencedMCPObjects(store, mcpID, oldKeys)
	return nil
}

// deleteUnreferencedMCPObjects 在 MCP 行锁内重新读取当前引用，只删除不再被
// 该 MCP 引用的内容寻址对象。
func (r *CatalogRepo) deleteUnreferencedMCPObjects(store objectstore.Store, mcpID string, keys []string) {
	if store == nil || len(keys) == 0 {
		return
	}
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var row mcpServerRow
		if err := r.locking(tx).Select("id").Where("id = ?", mcpID).Take(&row).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		current, err := mcpFileStorageKeys(tx, mcpID)
		if err != nil {
			return err
		}
		deleteReplacedObjects(store, keys, current)
		return nil
	})
	if err != nil {
		log.Printf("MCP files %s: delete unreferenced objects: %v", mcpID, err)
	}
}

func validateMCPFileInput(file SkillFileInput) error {
	if err := domain.ValidateRelativeFilePath(file.Path); err != nil {
		return err
	}
	if int64(len(file.Content)) > domain.MCPFileMaxBytes {
		return fmt.Errorf("MCP 文件 %s 超过 1MB 限制", file.Path)
	}
	return nil
}

func writeMCPFileRow(tx *gorm.DB, mcpID string, file SkillFileInput, now time.Time, storageKey string) error {
	if err := validateMCPFileInput(file); err != nil {
		return err
	}
	sum := sha256.Sum256(file.Content)
	var content any = file.Content
	if storageKey != "" {
		content = nil
	}
	return upsert(tx, "mcp_files", map[string]any{
		"mcp_id": mcpID, "path": file.Path, "content": content,
		"size": int64(len(file.Content)), "sha256": hex.EncodeToString(sum[:]),
		"unix_mode": domain.NormalizeSkillFileMode(file.Mode), "updated_at": &now,
		"storage_key": storageKey,
	})
}

func (r *CatalogRepo) DeleteMCPFile(mcpID, filePath string) error {
	if mcpID == "" || filePath == "" {
		return errors.New("MCP id and path are required")
	}
	now := time.Now().UTC()
	var oldKeys []string
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var server mcpServerRow
		if err := r.locking(tx).Select("id").Where("id = ?", mcpID).Take(&server).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("MCP %s not found", mcpID)
			}
			return err
		}
		if objectstore.Enabled() {
			var row mcpFileRow
			if err := tx.Select("storage_key").Where("mcp_id = ? AND path = ?", mcpID, filePath).Take(&row).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if row.StorageKey != "" {
				oldKeys = []string{row.StorageKey}
			}
		}
		if err := tx.Where("mcp_id = ? AND path = ?", mcpID, filePath).Delete(&mcpFileRow{}).Error; err != nil {
			return err
		}
		return refreshMCPFileRefs(tx, mcpID, now)
	})
	if err != nil {
		return err
	}
	r.deleteUnreferencedMCPObjects(objectstore.Current(), mcpID, oldKeys)
	return nil
}

func refreshMCPFileRefs(tx *gorm.DB, mcpID string, now time.Time) error {
	server, ok := payloadOne[domain.MCPServerDefinition](tx, "mcp_servers", mcpID)
	if !ok {
		return fmt.Errorf("MCP %s not found", mcpID)
	}
	var rows []mcpFileRow
	if err := tx.Where("mcp_id = ?", mcpID).Order("path").Find(&rows).Error; err != nil {
		return err
	}
	refs := make([]domain.MCPFileRef, 0, len(rows))
	for _, row := range rows {
		ref := domain.MCPFileRef{Path: row.Path, Size: row.Size, SHA256: row.SHA256, Mode: row.UnixMode}
		if row.Updated != nil {
			ref.UpdatedAt = *row.Updated
		}
		refs = append(refs, ref)
	}
	server.FileRefs, server.UpdatedAt = refs, now
	return upsert(tx, "mcp_servers", map[string]any{"id": server.ID, "name": server.Name, "payload": mustJSON(server), "updated_at": timePtr(now)})
}
