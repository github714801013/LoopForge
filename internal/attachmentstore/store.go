// Package attachmentstore keeps assistant attachment payloads in the object
// store and their metadata in the database. Local sidecars stay the legacy
// fallback handled by the HTTP layer.
package attachmentstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"

	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

var (
	mu    sync.RWMutex
	store *repo.Store
)

// Configure sets the repository used for attachment metadata. Startup calls it
// once after repo.Open; Configure(nil) disables the store.
func Configure(s *repo.Store) {
	mu.Lock()
	store = s
	mu.Unlock()
}

// Enabled reports whether both metadata storage and the object store are
// configured. Without an object store the HTTP layer keeps the local sidecars.
func Enabled() bool {
	mu.RLock()
	configured := store != nil
	mu.RUnlock()
	return configured && objectstore.Enabled()
}

func currentStore() *repo.Store {
	mu.RLock()
	defer mu.RUnlock()
	return store
}

// Lookup returns live metadata for one attachment. found=false means the
// attachment predates the S3 metadata table and may be read from local sidecars.
func Lookup(ctx context.Context, ownerUserID int64, id string) (repo.AssistantAttachmentObject, bool, error) {
	st := currentStore()
	if st == nil {
		return repo.AssistantAttachmentObject{}, false, nil
	}
	return st.AssistantAttachmentObject(ctx, ownerUserID, id)
}

// Save uploads data and records its metadata. When the metadata write fails the
// freshly uploaded object is removed so a retry does not leave an orphan.
func Save(ctx context.Context, ownerUserID int64, id, name, mimeType, projectID string, data []byte) (repo.AssistantAttachmentObject, error) {
	objects := objectstore.Current()
	if objects == nil {
		return repo.AssistantAttachmentObject{}, errors.New("attachmentstore: object storage is not configured")
	}
	if ownerUserID <= 0 || id == "" {
		return repo.AssistantAttachmentObject{}, errors.New("attachmentstore: invalid attachment owner or id")
	}
	key, err := objectstore.Key("assistant", strconv.FormatInt(ownerUserID, 10), id, "content")
	if err != nil {
		return repo.AssistantAttachmentObject{}, err
	}
	sum := sha256.Sum256(data)
	object := repo.AssistantAttachmentObject{
		OwnerUserID: ownerUserID,
		ID:          id,
		ProjectID:   projectID,
		Name:        name,
		MimeType:    mimeType,
		SizeBytes:   int64(len(data)),
		SHA256:      hex.EncodeToString(sum[:]),
		StorageKey:  key,
	}
	if _, err := objects.Put(ctx, key, bytes.NewReader(data), int64(len(data)), mimeType); err != nil {
		return repo.AssistantAttachmentObject{}, fmt.Errorf("attachmentstore: put %s: %w", key, err)
	}
	st := currentStore()
	if st == nil {
		removeOrphanObject(ctx, objects, key)
		return repo.AssistantAttachmentObject{}, errors.New("attachmentstore: metadata store is not configured")
	}
	if err := st.PutAssistantAttachmentObject(ctx, object); err != nil {
		removeOrphanObject(ctx, objects, key)
		return repo.AssistantAttachmentObject{}, fmt.Errorf("attachmentstore: write metadata %s: %w", key, err)
	}
	return object, nil
}

// Open returns the stored payload. A metadata row whose object is missing is an
// error; callers must not silently fall back to a same-id local sidecar.
func Open(ctx context.Context, ownerUserID int64, id string) (repo.AssistantAttachmentObject, File, error) {
	object, found, err := Lookup(ctx, ownerUserID, id)
	if err != nil {
		return repo.AssistantAttachmentObject{}, nil, err
	}
	if !found {
		return repo.AssistantAttachmentObject{}, nil, fmt.Errorf("attachmentstore: attachment %d/%s not found", ownerUserID, id)
	}
	objects := objectstore.Current()
	if objects == nil {
		log.Printf("attachmentstore: open %s: object storage is not configured", object.StorageKey)
		return repo.AssistantAttachmentObject{}, nil, fmt.Errorf("attachmentstore: open %s: object storage is not configured", object.StorageKey)
	}
	reader, err := objects.Open(ctx, object.StorageKey)
	if err != nil {
		return repo.AssistantAttachmentObject{}, nil, err
	}
	stat, err := reader.Stat()
	if err != nil {
		_ = reader.Close()
		return repo.AssistantAttachmentObject{}, nil, err
	}
	return object, newFile(reader, object, stat), nil
}

// Remove deletes the object and then the metadata row. It reports false when no
// metadata row exists, which tells the HTTP layer to try its local sidecars.
func Remove(ctx context.Context, ownerUserID int64, id string) (bool, error) {
	st := currentStore()
	if st == nil {
		return false, nil
	}
	object, found, err := st.AssistantAttachmentObjectIncludingDeleted(ctx, ownerUserID, id)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	objects := objectstore.Current()
	if objects == nil {
		return false, fmt.Errorf("attachmentstore: remove %s: object storage is not configured", object.StorageKey)
	}
	if err := objects.Delete(ctx, object.StorageKey); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
		return false, fmt.Errorf("attachmentstore: delete %s: %w", object.StorageKey, err)
	}
	if err := st.DeleteAssistantAttachmentObject(ctx, ownerUserID, id); err != nil {
		return false, fmt.Errorf("attachmentstore: delete metadata %s: %w", object.StorageKey, err)
	}
	return true, nil
}

func removeOrphanObject(ctx context.Context, objects objectstore.Store, key string) {
	if err := objects.Delete(context.WithoutCancel(ctx), key); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
		log.Printf("attachmentstore: remove orphan object %s: %v", key, err)
	}
}
