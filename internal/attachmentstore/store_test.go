package attachmentstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

func attachmentTestStore(t *testing.T) (*repo.Store, *objectstore.MemoryStore, domain.User) {
	t.Helper()
	st, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	if err = st.PutUser(domain.User{LoginName: "attachment-owner"}); err != nil {
		t.Fatal(err)
	}
	user, ok := st.UserByLoginName("attachment-owner")
	if !ok {
		t.Fatal("attachment owner missing")
	}
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	Configure(st)
	t.Cleanup(func() {
		Configure(nil)
		objectstore.Configure(objectstore.Settings{})
		st.Close()
	})
	return st, objects, user
}

func TestSaveOpenAndRemoveAssistantAttachment(t *testing.T) {
	st, objects, user := attachmentTestStore(t)
	ctx := context.Background()
	id := strings.Repeat("a", 32)
	data := []byte("attachment body")
	sum := sha256.Sum256(data)
	object, err := Save(ctx, user.ID, id, "note.txt", "text/plain", "workbench", data)
	if err != nil {
		t.Fatal(err)
	}
	if object.ID != id || object.Name != "note.txt" || object.MimeType != "text/plain" || object.SizeBytes != int64(len(data)) || object.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("saved object=%+v", object)
	}
	key := "assistant/" + strconv.FormatInt(user.ID, 10) + "/" + id + "/content"
	if object.StorageKey != key {
		t.Fatalf("storage key=%q; want %q", object.StorageKey, key)
	}
	stored, err := objects.Head(ctx, key)
	if err != nil || stored.Size != int64(len(data)) || stored.SHA256 != object.SHA256 {
		t.Fatalf("stored object=%+v err=%v", stored, err)
	}
	row, found, err := st.AssistantAttachmentObject(ctx, user.ID, id)
	if err != nil || !found {
		t.Fatalf("metadata found=%v err=%v", found, err)
	}
	if row.CreateBy != user.LoginName || row.IsDeleted || row.SHA256 != object.SHA256 || row.ProjectID != "workbench" {
		t.Fatalf("metadata row=%+v", row)
	}

	opened, file, err := Open(ctx, user.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	if opened.ID != id {
		t.Fatalf("opened object=%+v", opened)
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil || string(raw) != string(data) {
		t.Fatalf("read=%q err=%v", raw, err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(data)) || info.ModTime().IsZero() {
		t.Fatalf("stat=%+v err=%v", info, err)
	}

	if _, _, err := st.AssistantAttachmentObject(ctx, user.ID, id); err != nil {
		t.Fatal(err)
	}
	if err := st.SoftDeleteAssistantAttachmentObject(ctx, user.ID, id); err != nil {
		t.Fatal(err)
	}
	removed, err := Remove(ctx, user.ID, id)
	if err != nil || !removed {
		t.Fatalf("remove=%v err=%v", removed, err)
	}
	if _, err := objects.Head(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("object still present: %v", err)
	}
	if _, found, err := st.AssistantAttachmentObject(ctx, user.ID, id); err != nil || found {
		t.Fatalf("metadata still present: found=%v err=%v", found, err)
	}
	if removed, err := Remove(ctx, user.ID, id); err != nil || removed {
		t.Fatalf("repeated remove=%v err=%v", removed, err)
	}
}

func TestSaveRemovesOrphanObjectWhenMetadataStoreDisabled(t *testing.T) {
	_, objects, user := attachmentTestStore(t)
	ctx := context.Background()
	id := strings.Repeat("d", 32)
	Configure(nil)
	if _, err := Save(ctx, user.ID, id, "note.txt", "text/plain", "", []byte("body")); err == nil {
		t.Fatal("Save should fail without metadata store")
	}
	key := "assistant/" + strconv.FormatInt(user.ID, 10) + "/" + id + "/content"
	if _, err := objects.Head(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("orphan object still present: %v", err)
	}
}

func TestOpenAssistantAttachmentWithoutObjectFails(t *testing.T) {
	_, objects, user := attachmentTestStore(t)
	ctx := context.Background()
	id := strings.Repeat("b", 32)
	object, err := Save(ctx, user.ID, id, "note.txt", "text/plain", "", []byte("body"))
	if err != nil {
		t.Fatal(err)
	}
	if err := objects.Delete(ctx, object.StorageKey); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(ctx, user.ID, id); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("open missing object error=%v", err)
	}
}

func TestLookupReportsLegacyAttachments(t *testing.T) {
	st, _, user := attachmentTestStore(t)
	ctx := context.Background()
	if _, found, err := Lookup(ctx, user.ID, strings.Repeat("c", 32)); err != nil || found {
		t.Fatalf("legacy lookup found=%v err=%v", found, err)
	}
	if removed, err := Remove(ctx, user.ID, strings.Repeat("c", 32)); err != nil || removed {
		t.Fatalf("legacy remove=%v err=%v", removed, err)
	}
	if _, found, err := st.AssistantAttachmentObject(ctx, user.ID, strings.Repeat("c", 32)); err != nil || found {
		t.Fatalf("legacy row found=%v err=%v", found, err)
	}
}
