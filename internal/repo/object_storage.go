package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"

	"agentflow/internal/objectstore"

	"gorm.io/gorm"
)

// storageReadConcurrency 限制批量读取对象时的并发数。
const storageReadConcurrency = 4

// storageFileRef 是批量读取时一行的对象元数据。
type storageFileRef struct {
	Path   string
	Key    string
	Size   int64
	SHA256 string
}

// skillFileStorageKey 按内容摘要区分新旧对象，避免同路径替换失败时覆盖旧对象。
func skillFileStorageKey(skillID, filePath string, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	return objectstore.Key("skills", skillID, hex.EncodeToString(sum[:]), filePath)
}

// mcpFileStorageKey 按内容摘要区分新旧对象，避免同路径替换失败时覆盖旧对象。
func mcpFileStorageKey(mcpID, filePath string, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	return objectstore.Key("mcp", mcpID, hex.EncodeToString(sum[:]), filePath)
}

// putStorageObject 上传单个文件正文；对象存储会再次校验大小与哈希。
func putStorageObject(store objectstore.Store, key string, data []byte) error {
	_, err := store.Put(context.Background(), key, bytes.NewReader(data), int64(len(data)), "application/octet-stream")
	return err
}

// readStorageObject 读取单个对象并按 DB 记录校验大小与 SHA-256。
func readStorageObject(store objectstore.Store, key string, size int64, sha string) ([]byte, error) {
	reader, err := store.Open(context.Background(), key)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != size {
		return nil, fmt.Errorf("object %s size %d does not match manifest size %d", key, len(data), size)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != sha {
		return nil, fmt.Errorf("object %s sha256 does not match manifest", key)
	}
	return data, nil
}

// readStorageObjects 最多 4 并发读取；任一失败则整批返回错误。
func readStorageObjects(store objectstore.Store, refs []storageFileRef) (map[string][]byte, error) {
	out := make(map[string][]byte, len(refs))
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, storageReadConcurrency)
	)
	for _, ref := range refs {
		ref := ref
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			data, err := readStorageObject(store, ref.Key, ref.Size, ref.SHA256)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("read %s: %w", ref.Key, err)
				}
				return
			}
			out[ref.Path] = data
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// deleteStorageKeys 在 DB 删除成功后删除对象；失败只记日志，不阻塞调用方。
func deleteStorageKeys(keys []string) {
	store := objectstore.Current()
	if store == nil {
		return
	}
	ctx := context.Background()
	for _, key := range keys {
		if key == "" {
			continue
		}
		if err := store.Delete(ctx, key); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			log.Printf("object store delete failed key=%s: %v", key, err)
		}
	}
}

// cleanupUploadedObjects 删除事务失败时本次新上传的对象，保留旧 key 集合中的对象。
func cleanupUploadedObjects(store objectstore.Store, uploaded, oldKeys []string) {
	old := make(map[string]bool, len(oldKeys))
	for _, key := range oldKeys {
		old[key] = true
	}
	ctx := context.Background()
	for _, key := range uploaded {
		if old[key] {
			continue
		}
		if err := store.Delete(ctx, key); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			log.Printf("object store rollback delete failed key=%s: %v", key, err)
		}
	}
}

// deleteReplacedObjects 删除新文件集合不再引用的旧对象。
func deleteReplacedObjects(store objectstore.Store, oldKeys, newKeys []string) {
	current := make(map[string]bool, len(newKeys))
	for _, key := range newKeys {
		current[key] = true
	}
	ctx := context.Background()
	for _, key := range oldKeys {
		if key == "" || current[key] {
			continue
		}
		if err := store.Delete(ctx, key); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			log.Printf("object store replace delete failed key=%s: %v", key, err)
		}
	}
}

func skillFileStorageKeys(db *gorm.DB, skillID string) []string {
	if !objectstore.Enabled() {
		return nil
	}
	var keys []string
	if err := db.Model(&skillFileRow{}).Where("skill_id = ?", skillID).Pluck("storage_key", &keys).Error; err != nil {
		return nil
	}
	return keys
}

func mcpFileStorageKeys(db *gorm.DB, mcpID string) []string {
	if !objectstore.Enabled() {
		return nil
	}
	var keys []string
	if err := db.Model(&mcpFileRow{}).Where("mcp_id = ?", mcpID).Pluck("storage_key", &keys).Error; err != nil {
		return nil
	}
	return keys
}
