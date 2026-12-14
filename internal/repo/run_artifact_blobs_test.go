package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"

	"gorm.io/gorm"
)

func TestArtifactBlobInterruptedUploadRestartsCleanly(t *testing.T) {
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	const runID = "upload-run"
	id := domain.RunnerOutputBlobID("task", "plan.md")
	content := strings.Repeat("a", artifactBlobChunkBytes) + "\x00\xff"
	interrupted := io.MultiReader(strings.NewReader(content), interruptedArtifactBody{})
	if _, err := store.SaveArtifactBlob(t.Context(), runID, id, interrupted); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("interrupted upload returned %v", err)
	}
	if _, err := store.ArtifactBlob(t.Context(), runID, id); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("incomplete upload left a committed reference: %v", err)
	}
	blob, err := store.SaveArtifactBlob(t.Context(), runID, id, strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := store.SaveArtifactBlob(t.Context(), runID, id, strings.NewReader("another body"))
	if err != nil || replayed != blob || blob.Size != int64(len(content)) {
		t.Fatalf("blob=%+v replayed=%+v err=%v", blob, replayed, err)
	}
	_, body, err := store.OpenArtifactBlob(t.Context(), runID, id)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || string(got) != content {
		t.Fatalf("read %d bytes, want %d: %v", len(got), len(content), err)
	}
}

type interruptedArtifactBody struct{}

func (interruptedArtifactBody) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func configureArtifactObjects(t *testing.T) *objectstore.MemoryStore {
	t.Helper()
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	return objects
}

func artifactObjectKey(t *testing.T, runID, blobID string) string {
	t.Helper()
	key, err := objectstore.Key("artifacts", runID, blobID)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestSmallUTF8ArtifactStaysInlineWithoutObject(t *testing.T) {
	objects := configureArtifactObjects(t)
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	content := strings.Repeat("a", domain.MaxInlineRunnerArtifactBytes)
	run := domain.Run{
		ID: "inline-run", Status: "succeeded", Nodes: map[string]*domain.NodeRun{},
		Artifacts: []domain.Artifact{{ID: "inline-art", Name: "plan.md", Content: content}},
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	var row runArtifactRow
	if err := store.DB.Where("run_id = ? AND id = ?", run.ID, "inline-art").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.BlobID != "" || row.Content != content {
		t.Fatalf("small artifact was not kept inline: blob=%q size=%d", row.BlobID, len(row.Content))
	}
	var blobs int64
	if err := store.DB.Model(&runArtifactBlobRow{}).Where("run_id = ?", run.ID).Count(&blobs).Error; err != nil {
		t.Fatal(err)
	}
	if blobs != 0 {
		t.Fatalf("small artifact created %d blob rows", blobs)
	}
	if _, err := objects.Head(t.Context(), artifactObjectKey(t, run.ID, "inline-art")); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("small artifact object lookup = %v, want not found", err)
	}
}

func TestLargeOrNonUTF8ArtifactUsesObjectStorage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "large", content: strings.Repeat("x", domain.MaxInlineRunnerArtifactBytes+1)},
		{name: "binary", content: "\x00\xffnot utf8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := configureArtifactObjects(t)
			store, err := OpenTest()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(store.Close)
			runID := "object-run-" + tc.name
			run := domain.Run{
				ID: runID, Status: "succeeded", Nodes: map[string]*domain.NodeRun{},
				Artifacts: []domain.Artifact{{ID: "object-art", Name: "model.bin", Content: tc.content}},
			}
			if err := store.PutRun(run); err != nil {
				t.Fatal(err)
			}
			var art runArtifactRow
			if err := store.DB.Where("run_id = ? AND id = ?", runID, "object-art").Take(&art).Error; err != nil {
				t.Fatal(err)
			}
			if art.BlobID == "" || art.Content != "" {
				t.Fatalf("artifact row blob=%q content=%q", art.BlobID, art.Content)
			}
			var blob runArtifactBlobRow
			if err := store.DB.Where("run_id = ? AND id = ?", runID, art.BlobID).Take(&blob).Error; err != nil {
				t.Fatal(err)
			}
			wantKey := artifactObjectKey(t, runID, art.BlobID)
			sum := sha256.Sum256([]byte(tc.content))
			if blob.StorageKey != wantKey || blob.Size != int64(len(tc.content)) || blob.Digest != hex.EncodeToString(sum[:]) {
				t.Fatalf("blob row = %+v, want key %q size %d", blob, wantKey, len(tc.content))
			}
			var chunks int64
			if err := store.DB.Model(&runArtifactBlobChunk{}).Where("run_id = ? AND blob_id = ?", runID, art.BlobID).Count(&chunks).Error; err != nil {
				t.Fatal(err)
			}
			if chunks != 0 {
				t.Fatalf("object-backed blob wrote %d chunks", chunks)
			}
			object, err := objects.Head(t.Context(), wantKey)
			if err != nil || object.Size != int64(len(tc.content)) {
				t.Fatalf("object = %+v err=%v", object, err)
			}
			got, body, err := store.OpenArtifactContent(t.Context(), runID, "object-art")
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			data, err := io.ReadAll(body)
			if err != nil || string(data) != tc.content || got.Size != int64(len(tc.content)) {
				t.Fatalf("read %d bytes (size %d) err=%v, want %d", len(data), got.Size, err, len(tc.content))
			}
		})
	}
}

func TestArtifactBlobRejectsOversizedObject(t *testing.T) {
	objects := configureArtifactObjects(t)
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	const runID = "oversized-run"
	id := "oversized-blob"
	_, err = store.SaveArtifactBlob(t.Context(), runID, id, bytes.NewReader(make([]byte, domain.MaxSOPArtifactBytes+1)))
	if !errors.Is(err, domain.ErrArtifactTooLarge) {
		t.Fatalf("oversized upload returned %v", err)
	}
	if _, err := store.ArtifactBlob(t.Context(), runID, id); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("oversized upload left a reference: %v", err)
	}
	if _, err := objects.Head(t.Context(), artifactObjectKey(t, runID, id)); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("oversized upload left an object: %v", err)
	}
}

func TestArtifactBlobRepeatUploadKeepsStoredObject(t *testing.T) {
	objects := configureArtifactObjects(t)
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	const runID = "repeat-run"
	id := "repeat-blob"
	content := strings.Repeat("x", domain.MaxInlineRunnerArtifactBytes+1)
	blob, err := store.SaveArtifactBlob(t.Context(), runID, id, strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	if blob.Size != int64(len(content)) || blob.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("blob metadata = %+v, want size %d", blob, len(content))
	}
	replayed, err := store.SaveArtifactBlob(t.Context(), runID, id, strings.NewReader("another body"))
	if err != nil || replayed != blob {
		t.Fatalf("blob=%+v replayed=%+v err=%v", blob, replayed, err)
	}
	var row runArtifactBlobRow
	if err := store.DB.Where("run_id = ? AND id = ?", runID, id).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.StorageKey == "" {
		t.Fatal("repeated upload did not keep the object storage key")
	}
	reader, err := objects.Open(t.Context(), row.StorageKey)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	got, err := io.ReadAll(reader)
	if err != nil || string(got) != content {
		t.Fatalf("stored object read %d bytes err=%v, want original body", len(got), err)
	}
}

func TestDeleteRunRemovesArtifactObjects(t *testing.T) {
	objects := configureArtifactObjects(t)
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	const runID = "delete-run-object"
	content := strings.Repeat("x", domain.MaxInlineRunnerArtifactBytes+1)
	run := domain.Run{
		ID: runID, Status: "succeeded", Nodes: map[string]*domain.NodeRun{},
		Artifacts: []domain.Artifact{{ID: "delete-art", Name: "big.bin", Content: content}},
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	var blob runArtifactBlobRow
	if err := store.DB.Where("run_id = ?", runID).Take(&blob).Error; err != nil {
		t.Fatal(err)
	}
	if blob.StorageKey == "" {
		t.Fatal("artifact was not stored in the object store")
	}
	if _, err := objects.Head(t.Context(), blob.StorageKey); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRun(runID); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(t.Context(), blob.StorageKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("artifact object lookup after delete = %v, want not found", err)
	}
	for _, table := range []any{&runArtifactRow{}, &runArtifactBlobRow{}, &runArtifactBlobChunk{}} {
		var count int64
		if err := store.DB.Model(table).Where("run_id = ?", runID).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%T rows after delete = %d", table, count)
		}
	}
}

type artifactDeleteFailureStore struct{ *objectstore.MemoryStore }

func (artifactDeleteFailureStore) Delete(context.Context, string) error {
	return errors.New("delete failed")
}

func TestDeleteRunKeepsDatabaseWhenObjectDeleteFails(t *testing.T) {
	objectstore.Configure(objectstore.Settings{Store: artifactDeleteFailureStore{objectstore.NewMemoryStore()}})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	const runID = "delete-failure-run"
	run := domain.Run{
		ID: runID, Status: "succeeded", Nodes: map[string]*domain.NodeRun{},
		Artifacts: []domain.Artifact{{ID: "failure-art", Name: "big.bin", Content: strings.Repeat("x", domain.MaxInlineRunnerArtifactBytes+1)}},
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRun(runID); err != nil {
		t.Fatalf("object delete failure blocked the database delete: %v", err)
	}
	var count int64
	if err := store.DB.Model(&runArtifactBlobRow{}).Where("run_id = ?", runID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("blob rows after delete = %d", count)
	}
}

func TestArtifactBlobReadsLegacyChunksWhenStorageKeyEmpty(t *testing.T) {
	objectstore.Configure(objectstore.Settings{})
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	const runID = "legacy-chunks-run"
	id := "legacy-chunks-blob"
	content := strings.Repeat("y", domain.MaxInlineRunnerArtifactBytes+1)
	blob, err := store.SaveArtifactBlob(t.Context(), runID, id, strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	var row runArtifactBlobRow
	if err := store.DB.Where("run_id = ? AND id = ?", runID, id).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.StorageKey != "" {
		t.Fatalf("legacy blob has storage key %q", row.StorageKey)
	}
	stored, body, err := store.OpenArtifactBlob(t.Context(), runID, id)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || stored != blob || string(got) != content {
		t.Fatalf("legacy read %d bytes blob=%+v err=%v", len(got), stored, err)
	}
}
