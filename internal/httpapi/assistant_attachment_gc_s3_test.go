package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

func attachmentGCDue(t *testing.T, h *assistantHandlers, now time.Time) []repo.AssistantAttachmentGC {
	t.Helper()
	due, err := h.repo.DueAssistantAttachmentGC(context.Background(), now, 100)
	if err != nil {
		t.Fatal(err)
	}
	return due
}

func attachmentGCByID(due []repo.AssistantAttachmentGC, id string) (repo.AssistantAttachmentGC, bool) {
	for _, item := range due {
		if item.AttachmentID == id {
			return item, true
		}
	}
	return repo.AssistantAttachmentGC{}, false
}

func localAttachmentMarkers(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(attachmentSweepQueueDir())
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func putSessionListing(t *testing.T, h *assistantHandlers, owner int64, sessionID string, attachments ...domain.AssistantAttachment) {
	t.Helper()
	session := domain.AssistantSession{ID: sessionID, ProjectID: "workbench", Messages: []domain.AssistantMessage{
		{Role: "user", Content: "附件", Attachments: attachments, CreatedAt: time.Now().UTC()},
	}}
	if err := h.repo.PutAssistantSession(owner, session); err != nil {
		t.Fatal(err)
	}
}

// Deleting a conversation in S3 mode writes the shared DB queue, not the local
// marker queue, and leaves metadata and objects for the sweep to verify.
func TestAttachmentGCS3DeleteQueuesInDatabase(t *testing.T) {
	h, owner := workbenchFixture(t)
	objects := enableS3WorkbenchAttachments(t, h.repo)
	ctx := context.Background()

	rec, saved := uploadWorkbenchFile(t, h, owner, "workbench", "queued.txt", []byte("queued"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload=%d %s", rec.Code, rec.Body.String())
	}
	putSessionListing(t, h, owner.ID, "chat-gc-delete", saved)
	if err := h.deleteConversation(owner.ID, "chat-gc-delete"); err != nil {
		t.Fatal(err)
	}

	row, found, err := h.repo.AssistantAttachmentObject(ctx, owner.ID, saved.ID)
	if err != nil || !found {
		t.Fatalf("delete removed metadata early: found=%v err=%v", found, err)
	}
	if _, err := objects.Head(ctx, row.StorageKey); err != nil {
		t.Fatalf("delete removed the object early: %v", err)
	}
	due := attachmentGCDue(t, h, time.Now().UTC().Add(time.Minute))
	queued, ok := attachmentGCByID(due, saved.ID)
	if !ok || queued.OwnerUserID != owner.ID {
		t.Fatalf("DB queue=%+v; want attachment %s of owner %d", due, saved.ID, owner.ID)
	}
	if markers := localAttachmentMarkers(t); markers != 0 {
		t.Errorf("S3 mode wrote %d local markers", markers)
	}
}

// An unreferenced attachment is removed from S3, the metadata table and the
// queue by one sweep.
func TestAttachmentGCS3SweepRemovesUnreferencedAttachment(t *testing.T) {
	h, owner := workbenchFixture(t)
	objects := enableS3WorkbenchAttachments(t, h.repo)
	ctx := context.Background()

	rec, saved := uploadWorkbenchFile(t, h, owner, "workbench", "gone.txt", []byte("gone"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload=%d %s", rec.Code, rec.Body.String())
	}
	row, found, err := h.repo.AssistantAttachmentObject(ctx, owner.ID, saved.ID)
	if err != nil || !found {
		t.Fatalf("metadata found=%v err=%v", found, err)
	}
	putSessionListing(t, h, owner.ID, "chat-gc-unreferenced", saved)
	if err := h.deleteConversation(owner.ID, "chat-gc-unreferenced"); err != nil {
		t.Fatal(err)
	}
	if due := attachmentGCDue(t, h, time.Now().UTC().Add(time.Minute)); len(due) != 1 {
		t.Fatalf("queued %d DB entries, want 1", len(due))
	}

	if removed := h.sweepQueuedAttachments(); removed != 1 {
		t.Fatalf("sweep removed %d attachments, want 1", removed)
	}
	if _, found, err := h.repo.AssistantAttachmentObjectIncludingDeleted(ctx, owner.ID, saved.ID); err != nil || found {
		t.Fatalf("metadata row survived: found=%v err=%v", found, err)
	}
	if _, err := objects.Head(ctx, row.StorageKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("object still stored: %v", err)
	}
	if due := attachmentGCDue(t, h, time.Now().UTC().Add(time.Minute)); len(due) != 0 {
		t.Fatalf("sweep left %d DB queue entries", len(due))
	}
}

// Attachments a fork, a room message or a pending turn still lists stay; their
// queue entries are dropped so the last deletion queues them again.
func TestAttachmentGCS3SweepKeepsReferencedAttachments(t *testing.T) {
	h, owner := workbenchFixture(t)
	objects := enableS3WorkbenchAttachments(t, h.repo)
	ctx := context.Background()
	upload := func(name string) domain.AssistantAttachment {
		t.Helper()
		rec, saved := uploadWorkbenchFile(t, h, owner, "workbench", name, []byte(name))
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload %s=%d %s", name, rec.Code, rec.Body.String())
		}
		return saved
	}
	own, forked, inRoom, pending := upload("own.txt"), upload("fork.txt"), upload("room.txt"), upload("pending.txt")

	putSessionListing(t, h, owner.ID, "chat-gc-keep", own, forked, inRoom, pending)
	putSessionListing(t, h, owner.ID, "chat-gc-fork", forked)
	if err := h.repo.PutMessage(domain.ChatMessage{ID: "gc-room-msg", RoomID: "gc-room", UserID: owner.ID, Kind: domain.ChatKindText, Body: "图", Attachments: []domain.AssistantAttachment{inRoom}}); err != nil {
		t.Fatal(err)
	}
	pendingTurn := domain.AssistantGeneration{
		ID:        "gc-pending-turn",
		SessionID: "chat-gc-pending-turn",
		UserID:    owner.ID,
		Status:    "running",
		StartedAt: time.Now().UTC(),
		Reply:     json.RawMessage(`{"attachments":[{"id":"` + pending.ID + `"}]}`),
	}
	if err := h.repo.BeginAssistantGeneration(pendingTurn); err != nil {
		t.Fatal(err)
	}

	if err := h.deleteConversation(owner.ID, "chat-gc-keep"); err != nil {
		t.Fatal(err)
	}
	if due := attachmentGCDue(t, h, time.Now().UTC().Add(time.Minute)); len(due) != 4 {
		t.Fatalf("queued %d DB entries, want 4", len(due))
	}
	if removed := h.sweepQueuedAttachments(); removed != 1 {
		t.Fatalf("sweep removed %d attachments, want 1 (the unreferenced one)", removed)
	}
	for _, tc := range []struct {
		name   string
		id     string
		reason string
	}{
		{"fork", forked.ID, "a fork still lists it"},
		{"room", inRoom.ID, "a room message still lists it"},
		{"pending", pending.ID, "a pending turn still lists it"},
	} {
		row, found, err := h.repo.AssistantAttachmentObject(ctx, owner.ID, tc.id)
		if err != nil || !found {
			t.Errorf("%s attachment metadata kept: found=%v err=%v (%s)", tc.name, found, err, tc.reason)
			continue
		}
		if _, err := objects.Head(ctx, row.StorageKey); err != nil {
			t.Errorf("%s attachment object kept: %v (%s)", tc.name, err, tc.reason)
		}
	}
	if _, found, err := h.repo.AssistantAttachmentObjectIncludingDeleted(ctx, owner.ID, own.ID); err != nil || found {
		t.Errorf("unreferenced attachment metadata survived: found=%v err=%v", found, err)
	}
	if due := attachmentGCDue(t, h, time.Now().UTC().Add(time.Minute)); len(due) != 0 {
		t.Fatalf("sweep left %d DB queue entries", len(due))
	}
}

// failingDeleteStore wraps a store and rejects deletes until fail is cleared.
type failingDeleteStore struct {
	objectstore.Store
	fail bool
}

func (s *failingDeleteStore) Delete(ctx context.Context, key string) error {
	if s.fail {
		return errors.New("injected S3 delete failure")
	}
	return s.Store.Delete(ctx, key)
}

// A failed S3 deletion keeps the queue entry with attempts, backoff and last
// error; after the store recovers the next sweep removes everything.
func TestAttachmentGCS3SweepRetriesFailedDeletion(t *testing.T) {
	h, owner := workbenchFixture(t)
	objects := enableS3WorkbenchAttachments(t, h.repo)
	ctx := context.Background()

	rec, saved := uploadWorkbenchFile(t, h, owner, "workbench", "retry.txt", []byte("retry"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload=%d %s", rec.Code, rec.Body.String())
	}
	putSessionListing(t, h, owner.ID, "chat-gc-retry", saved)
	if err := h.deleteConversation(owner.ID, "chat-gc-retry"); err != nil {
		t.Fatal(err)
	}

	failing := &failingDeleteStore{Store: objects, fail: true}
	objectstore.Configure(objectstore.Settings{Store: failing})
	if removed := h.sweepQueuedAttachments(); removed != 0 {
		t.Fatalf("sweep removed %d attachments while deletes fail", removed)
	}
	due := attachmentGCDue(t, h, time.Now().UTC().Add(2*time.Minute))
	queued, ok := attachmentGCByID(due, saved.ID)
	if !ok {
		t.Fatalf("failed deletion dropped the queue entry: %+v", due)
	}
	if queued.Attempts != 1 || !strings.Contains(queued.LastError, "injected S3 delete failure") || !queued.NextAttemptAt.After(time.Now()) {
		t.Fatalf("retried queue entry=%+v", queued)
	}
	if _, found, err := h.repo.AssistantAttachmentObject(ctx, owner.ID, saved.ID); err != nil || !found {
		t.Fatalf("failed deletion removed metadata: found=%v err=%v", found, err)
	}

	failing.fail = false
	if err := h.repo.DB.Exec("UPDATE assistant_attachment_gc SET next_attempt_at = ? WHERE owner_user_id = ? AND attachment_id = ?",
		time.Now().UTC().Add(-time.Minute), owner.ID, saved.ID).Error; err != nil {
		t.Fatal(err)
	}
	if removed := h.sweepQueuedAttachments(); removed != 1 {
		t.Fatalf("retried sweep removed %d attachments, want 1", removed)
	}
	if _, found, err := h.repo.AssistantAttachmentObjectIncludingDeleted(ctx, owner.ID, saved.ID); err != nil || found {
		t.Fatalf("retried sweep kept metadata: found=%v err=%v", found, err)
	}
	if due := attachmentGCDue(t, h, time.Now().UTC()); len(due) != 0 {
		t.Fatalf("retried sweep left %d DB queue entries", len(due))
	}
}

// Two instances sharing one repo and object store may sweep the same queue at
// once; deletion is idempotent and the final state is empty.
func TestAttachmentGCS3ConcurrentSweepsAreIdempotent(t *testing.T) {
	h, owner := workbenchFixture(t)
	objects := enableS3WorkbenchAttachments(t, h.repo)
	ctx := context.Background()
	other := &assistantHandlers{deps: &deps{repo: h.repo}}

	var listed []domain.AssistantAttachment
	keys := map[string]string{}
	for i, name := range []string{"one.txt", "two.txt", "three.txt"} {
		rec, saved := uploadWorkbenchFile(t, h, owner, "workbench", name, []byte(strings.Repeat(name, i+1)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload %s=%d %s", name, rec.Code, rec.Body.String())
		}
		listed = append(listed, saved)
		row, found, err := h.repo.AssistantAttachmentObject(ctx, owner.ID, saved.ID)
		if err != nil || !found {
			t.Fatalf("metadata %s found=%v err=%v", saved.ID, found, err)
		}
		keys[saved.ID] = row.StorageKey
	}
	putSessionListing(t, h, owner.ID, "chat-gc-concurrent", listed...)
	if err := h.deleteConversation(owner.ID, "chat-gc-concurrent"); err != nil {
		t.Fatal(err)
	}
	if due := attachmentGCDue(t, h, time.Now().UTC().Add(time.Minute)); len(due) != 3 {
		t.Fatalf("queued %d DB entries, want 3", len(due))
	}

	hands := []*assistantHandlers{h, other}
	counts := make([]int, len(hands))
	var wg sync.WaitGroup
	for i, hand := range hands {
		wg.Add(1)
		go func() {
			defer wg.Done()
			counts[i] = hand.sweepQueuedAttachments()
		}()
	}
	wg.Wait()
	for i, count := range counts {
		if count < 0 {
			t.Errorf("instance %d reported %d removals", i, count)
		}
	}

	for _, saved := range listed {
		if _, found, err := h.repo.AssistantAttachmentObjectIncludingDeleted(ctx, owner.ID, saved.ID); err != nil || found {
			t.Errorf("attachment %s metadata survived: found=%v err=%v", saved.ID, found, err)
		}
		if _, err := objects.Head(ctx, keys[saved.ID]); !errors.Is(err, objectstore.ErrNotFound) {
			t.Errorf("attachment %s object survived: %v", saved.ID, err)
		}
	}
	if due := attachmentGCDue(t, h, time.Now().UTC()); len(due) != 0 {
		t.Fatalf("concurrent sweeps left %d DB queue entries", len(due))
	}
}

// Without S3 configuration the local marker queue still queues and sweeps.
func TestAttachmentSweepWithoutS3UsesLocalMarkers(t *testing.T) {
	h, owner := workbenchFixture(t)
	id := strings.Repeat("7", 32)
	writeTestAttachment(t, owner.ID, id)
	putSessionListing(t, h, owner.ID, "chat-gc-local", domain.AssistantAttachment{ID: id, Name: "local.png", MimeType: "image/png"})
	if err := h.deleteConversation(owner.ID, "chat-gc-local"); err != nil {
		t.Fatal(err)
	}
	if due := attachmentGCDue(t, h, time.Now().UTC().Add(time.Minute)); len(due) != 0 {
		t.Fatalf("local mode wrote %d DB queue entries", len(due))
	}
	if markers := localAttachmentMarkers(t); markers != 1 {
		t.Fatalf("local mode wrote %d markers, want 1", markers)
	}
	if removed := h.sweepQueuedAttachments(); removed != 1 {
		t.Fatalf("local sweep removed %d attachments, want 1", removed)
	}
	if testAttachmentExists(owner.ID, id) {
		t.Error("local sweep kept the attachment files")
	}
	if markers := localAttachmentMarkers(t); markers != 0 {
		t.Errorf("local sweep left %d markers", markers)
	}
}
