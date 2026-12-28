package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
)

func TestCreateIssueWithImagesRollsBackOnImageWriteFailure(t *testing.T) {
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	issue := domain.Issue{ID: "issue-images-rollback", ProjectID: "platform", Title: "With images"}
	image := IssueImage{ID: "duplicate", Name: "image.png", MediaType: "image/png", Data: []byte{1}}
	if err := store.CreateIssueWithImages(issue, []IssueImage{image, image}); err == nil {
		t.Fatal("duplicate image ID should fail the transaction")
	}
	if _, ok := store.Issue(issue.ID); ok {
		t.Fatal("issue persisted after a failed image write")
	}
	if images, err := store.IssueImages(issue.ID); err != nil || len(images) != 0 {
		t.Fatalf("image persisted after rollback: %v %v", images, err)
	}
}

func openIssueImageTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func enableIssueImageObjects(t *testing.T, objects objectstore.Store) {
	t.Helper()
	objectstore.Configure(objectstore.Settings{Store: objects})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
}

// issueImageRecordingStore 记录 Put 调用，用于证明失败前确实执行过上传，
// 并且本次上传已被补偿清理。
type issueImageRecordingStore struct {
	*objectstore.MemoryStore
	puts   []string
	failOn int
}

func (s *issueImageRecordingStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (objectstore.Object, error) {
	s.puts = append(s.puts, key)
	if s.failOn > 0 && len(s.puts) == s.failOn {
		return objectstore.Object{}, errors.New("injected put failure")
	}
	return s.MemoryStore.Put(ctx, key, r, size, contentType)
}

func TestIssueImageCreateStoresS3Objects(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := objectstore.NewMemoryStore()
	enableIssueImageObjects(t, objects)
	data := []byte("\x89PNG\r\n\x1a\nissue-image-payload")
	issue := domain.Issue{ID: "issue-s3-create", ProjectID: "platform", Title: "S3 images"}
	image := IssueImage{ID: "image-s3-create", Name: "shot.png", MediaType: "image/png", Data: data}
	if err := store.CreateIssueWithImages(issue, []IssueImage{image}); err != nil {
		t.Fatal(err)
	}
	var row issueImageRow
	if err := store.DB.Where("issue_id = ? AND id = ?", issue.ID, image.ID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	wantKey := "issues/" + issue.ID + "/" + image.ID
	if row.StorageKey != wantKey || row.SizeBytes != int64(len(data)) || row.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("row metadata = key %q size %d sha %q", row.StorageKey, row.SizeBytes, row.SHA256)
	}
	if len(row.Data) != 0 {
		t.Fatalf("row kept %d inline bytes", len(row.Data))
	}
	if object, err := objects.Head(context.Background(), wantKey); err != nil || object.Size != int64(len(data)) {
		t.Fatalf("stored object = %+v err %v", object, err)
	}
	got, err := store.IssueImage(issue.ID, image.ID)
	if err != nil || !bytes.Equal(got.Data, data) {
		t.Fatalf("IssueImage = %d bytes err %v", len(got.Data), err)
	}
	listed, err := store.IssueImages(issue.ID)
	if err != nil || len(listed) != 1 || listed[0].Name != image.Name || len(listed[0].Data) != 0 {
		t.Fatalf("IssueImages = %+v err %v", listed, err)
	}
}

func TestIssueImageReadsLegacyDataRow(t *testing.T) {
	store := openIssueImageTestStore(t)
	objectstore.Configure(objectstore.Settings{})
	data := []byte("\x89PNG\r\n\x1a\nlegacy-image")
	issue := domain.Issue{ID: "issue-legacy-image", ProjectID: "platform", Title: "Legacy"}
	if err := store.CreateIssueWithImages(issue, []IssueImage{{ID: "image-legacy", Name: "legacy.png", MediaType: "image/png", Data: data}}); err != nil {
		t.Fatal(err)
	}
	got, err := store.IssueImage(issue.ID, "image-legacy")
	if err != nil || !bytes.Equal(got.Data, data) || got.StorageKey != "" {
		t.Fatalf("legacy row = %+v err %v", got, err)
	}
}

func TestIssueImageS3MissingOrTamperedObjectFails(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := objectstore.NewMemoryStore()
	enableIssueImageObjects(t, objects)
	data := []byte("\x89PNG\r\n\x1a\nverify-me")
	issue := domain.Issue{ID: "issue-s3-verify", ProjectID: "platform", Title: "Verify"}
	image := IssueImage{ID: "image-s3-verify", Name: "verify.png", MediaType: "image/png", Data: data}
	if err := store.CreateIssueWithImages(issue, []IssueImage{image}); err != nil {
		t.Fatal(err)
	}
	key := "issues/" + issue.ID + "/" + image.ID
	if err := objects.Delete(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IssueImage(issue.ID, image.ID); err == nil {
		t.Fatal("missing object was read without an error")
	}
	tampered := bytes.Repeat([]byte{0x42}, len(data))
	if _, err := objects.Put(context.Background(), key, bytes.NewReader(tampered), int64(len(tampered)), "image/png"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IssueImage(issue.ID, image.ID); err == nil {
		t.Fatal("sha256 mismatch was not rejected")
	}
	if _, err := objects.Put(context.Background(), key, bytes.NewReader([]byte{1}), 1, "image/png"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IssueImage(issue.ID, image.ID); err == nil {
		t.Fatal("size mismatch was not rejected")
	}
	objectstore.Configure(objectstore.Settings{})
	if _, err := store.IssueImage(issue.ID, image.ID); err == nil {
		t.Fatal("storage_key row was read without object storage configured")
	}
}

func TestIssueImagesWithDataLoadsS3Objects(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := objectstore.NewMemoryStore()
	enableIssueImageObjects(t, objects)
	data := []byte("\x89PNG\r\n\x1a\nwith-data")
	issue := domain.Issue{ID: "issue-s3-with-data", ProjectID: "platform", Title: "With data"}
	image := IssueImage{ID: "image-s3-with-data", Name: "shot.png", MediaType: "image/png", Data: data}
	if err := store.CreateIssueWithImages(issue, []IssueImage{image}); err != nil {
		t.Fatal(err)
	}
	images, err := store.IssueImagesWithData(issue.ID)
	if err != nil || len(images) != 1 || !bytes.Equal(images[0].Data, data) {
		t.Fatalf("IssueImagesWithData = %+v err %v", images, err)
	}
	key := "issues/" + issue.ID + "/" + image.ID
	if err := objects.Delete(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IssueImagesWithData(issue.ID); err == nil {
		t.Fatal("missing object was returned without an error")
	}
	tampered := bytes.Repeat([]byte{0x42}, len(data))
	if _, err := objects.Put(context.Background(), key, bytes.NewReader(tampered), int64(len(tampered)), "image/png"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IssueImagesWithData(issue.ID); err == nil {
		t.Fatal("sha256 mismatch was not rejected")
	}
	objectstore.Configure(objectstore.Settings{})
	if _, err := store.IssueImagesWithData(issue.ID); err == nil {
		t.Fatal("storage_key rows were read without object storage configured")
	}
}

func TestIssueImageCopyUsesNewIssueKey(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := objectstore.NewMemoryStore()
	enableIssueImageObjects(t, objects)
	data := []byte("\x89PNG\r\n\x1a\ncopied-image")
	issue := domain.Issue{ID: "issue-s3-old", ProjectID: "platform", Title: "Old"}
	image := IssueImage{ID: "image-s3-copied", Name: "copy.png", MediaType: "image/png", Data: data}
	if err := store.CreateIssueWithImages(issue, []IssueImage{image}); err != nil {
		t.Fatal(err)
	}
	copied := domain.Issue{ID: "issue-s3-new", ProjectID: "platform", Title: "New"}
	if err := store.PutIssueWithCopiedImages(copied, issue.ID); err != nil {
		t.Fatal(err)
	}
	newKey := "issues/" + copied.ID + "/" + image.ID
	var row issueImageRow
	if err := store.DB.Where("issue_id = ? AND id = ?", copied.ID, image.ID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.StorageKey != newKey || row.SizeBytes != int64(len(data)) || len(row.Data) != 0 {
		t.Fatalf("copied row = key %q size %d inline %d", row.StorageKey, row.SizeBytes, len(row.Data))
	}
	oldKey := "issues/" + issue.ID + "/" + image.ID
	if _, err := objects.Head(context.Background(), oldKey); err != nil {
		t.Fatalf("old object missing before delete: %v", err)
	}
	if err := store.DeleteIssue(issue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(context.Background(), oldKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("old object after delete: %v", err)
	}
	got, err := store.IssueImage(copied.ID, image.ID)
	if err != nil || !bytes.Equal(got.Data, data) {
		t.Fatalf("copied image after deleting old issue = %d bytes err %v", len(got.Data), err)
	}
}

func TestIssueImageCopyCopiesLegacyData(t *testing.T) {
	store := openIssueImageTestStore(t)
	objectstore.Configure(objectstore.Settings{})
	data := []byte("\x89PNG\r\n\x1a\nlegacy-copy")
	issue := domain.Issue{ID: "issue-legacy-old", ProjectID: "platform", Title: "Old legacy"}
	image := IssueImage{ID: "image-legacy-copied", Name: "legacy.png", MediaType: "image/png", Data: data}
	if err := store.CreateIssueWithImages(issue, []IssueImage{image}); err != nil {
		t.Fatal(err)
	}
	enableIssueImageObjects(t, objectstore.NewMemoryStore())
	copied := domain.Issue{ID: "issue-legacy-new", ProjectID: "platform", Title: "New legacy"}
	if err := store.PutIssueWithCopiedImages(copied, issue.ID); err != nil {
		t.Fatal(err)
	}
	var row issueImageRow
	if err := store.DB.Where("issue_id = ? AND id = ?", copied.ID, image.ID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.StorageKey != "" || !bytes.Equal(row.Data, data) {
		t.Fatalf("legacy copy = key %q inline %d bytes", row.StorageKey, len(row.Data))
	}
	got, err := store.IssueImage(copied.ID, image.ID)
	if err != nil || !bytes.Equal(got.Data, data) {
		t.Fatalf("legacy copied image = %d bytes err %v", len(got.Data), err)
	}
}

func TestIssueImageCreateRemovesUploadedObjectsOnTransactionFailure(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := &issueImageRecordingStore{MemoryStore: objectstore.NewMemoryStore()}
	enableIssueImageObjects(t, objects)
	issue := domain.Issue{ID: "issue-s3-conflict", ProjectID: "platform", Title: "Conflict"}
	images := []IssueImage{
		{ID: "image-conflict", Name: "one.png", MediaType: "image/png", Data: []byte("one")},
		{ID: "image-conflict", Name: "two.png", MediaType: "image/png", Data: []byte("two")},
	}
	if err := store.CreateIssueWithImages(issue, images); err == nil {
		t.Fatal("duplicate image ID should fail the transaction")
	}
	if len(objects.puts) != len(images) {
		t.Fatalf("put calls = %d, want %d", len(objects.puts), len(images))
	}
	for _, key := range objects.puts {
		if _, err := objects.Head(context.Background(), key); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("orphan object %s: %v", key, err)
		}
	}
	if rows, err := store.IssueImages(issue.ID); err != nil || len(rows) != 0 {
		t.Fatalf("image rows after failure: %v %v", rows, err)
	}
}

func TestIssueImageCreateConflictKeepsExistingObject(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := &issueImageRecordingStore{MemoryStore: objectstore.NewMemoryStore()}
	enableIssueImageObjects(t, objects)
	original := []byte("\x89PNG\r\n\x1a\noriginal-image")
	issue := domain.Issue{ID: "issue-s3-existing", ProjectID: "platform", Title: "Existing"}
	image := IssueImage{ID: "image-s3-existing", Name: "old.png", MediaType: "image/png", Data: original}
	if err := store.CreateIssueWithImages(issue, []IssueImage{image}); err != nil {
		t.Fatal(err)
	}
	replacement := []IssueImage{{ID: image.ID, Name: "new.png", MediaType: "image/png", Data: []byte("replacement")}}
	if err := store.CreateIssueWithImages(issue, replacement); err == nil {
		t.Fatal("existing issue ID should fail")
	}
	if err := store.PutIssueWithRelations(issue, replacement, nil, func(*domain.Issue, []domain.Issue) error { return nil }); err == nil {
		t.Fatal("existing issue ID with relations should fail")
	}
	if len(objects.puts) != 1 {
		t.Fatalf("conflicting creates uploaded %d times, want 1", len(objects.puts))
	}
	got, err := store.IssueImage(issue.ID, image.ID)
	if err != nil || !bytes.Equal(got.Data, original) {
		t.Fatalf("existing S3 image changed after conflicting create: %d bytes err %v", len(got.Data), err)
	}
}

func TestIssueImageCreateRemovesPartialUploadOnPutFailure(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := &issueImageRecordingStore{MemoryStore: objectstore.NewMemoryStore(), failOn: 2}
	enableIssueImageObjects(t, objects)
	images := []IssueImage{
		{ID: "image-partial-1", Name: "one.png", MediaType: "image/png", Data: []byte("one")},
		{ID: "image-partial-2", Name: "two.png", MediaType: "image/png", Data: []byte("two")},
	}
	issue := domain.Issue{ID: "issue-s3-partial", ProjectID: "platform", Title: "Partial"}
	if err := store.CreateIssueWithImages(issue, images); err == nil {
		t.Fatal("injected put failure was not returned")
	}
	if len(objects.puts) != 2 {
		t.Fatalf("put calls = %d, want 2", len(objects.puts))
	}
	if _, err := objects.Head(context.Background(), objects.puts[0]); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("partial upload %s survived cleanup: %v", objects.puts[0], err)
	}
	if rows, err := store.IssueImages(issue.ID); err != nil || len(rows) != 0 {
		t.Fatalf("image rows after failed upload: %v %v", rows, err)
	}
}

func TestDeleteIssueAfterRunCleanupRemovesIssueImages(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := objectstore.NewMemoryStore()
	enableIssueImageObjects(t, objects)
	issue := domain.Issue{ID: "issue-s3-delete", ProjectID: "platform", Title: "Delete"}
	image := IssueImage{ID: "image-s3-delete", Name: "delete.png", MediaType: "image/png", Data: []byte("delete me")}
	if err := store.CreateIssueWithImages(issue, []IssueImage{image}); err != nil {
		t.Fatal(err)
	}
	key := "issues/" + issue.ID + "/" + image.ID
	if err := store.DeleteIssue(issue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(context.Background(), key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("object survived issue deletion: %v", err)
	}
	if images, err := store.IssueImages(issue.ID); err != nil || len(images) != 0 {
		t.Fatalf("rows survived issue deletion: %v %v", images, err)
	}

	missing := domain.Issue{ID: "issue-s3-delete-missing", ProjectID: "platform", Title: "Missing"}
	if err := store.CreateIssueWithImages(missing, []IssueImage{{ID: "image-missing", Name: "missing.png", MediaType: "image/png", Data: []byte("missing")}}); err != nil {
		t.Fatal(err)
	}
	if err := objects.Delete(context.Background(), "issues/"+missing.ID+"/image-missing"); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteIssue(missing.ID); err != nil {
		t.Fatalf("missing object must not fail issue deletion: %v", err)
	}
}
