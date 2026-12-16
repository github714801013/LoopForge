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
	oldKeys := mcpFileStorageKeys(r.DB, mcpID)
	uploaded := make([]string, 0, len(files))
	if store != nil {
		for _, file := range files {
			key, err := mcpFileStorageKey(mcpID, file.Path, file.Content)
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
		if _, ok := payloadOne[domain.MCPServerDefinition](tx, "mcp_servers", mcpID); !ok {
			return fmt.Errorf("MCP %s not found", mcpID)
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
	var row mcpFileRow
	if objectstore.Enabled() {
		_ = r.DB.Select("storage_key").Where("mcp_id = ? AND path = ?", mcpID, filePath).Take(&row).Error
	}
	now := time.Now().UTC()
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("mcp_id = ? AND path = ?", mcpID, filePath).Delete(&mcpFileRow{}).Error; err != nil {
			return err
		}
		return refreshMCPFileRefs(tx, mcpID, now)
	})
	if err != nil {
		return err
	}
	deleteStorageKeys([]string{row.StorageKey})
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
