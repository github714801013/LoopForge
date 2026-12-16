package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAssistantAttachmentObjectMetadataLifecycle(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	ctx := context.Background()
	id := strings.Repeat("a", 32)
	object := AssistantAttachmentObject{
		OwnerUserID: 1,
		ID:          id,
		ProjectID:   "workbench",
		Name:        "note.txt",
		MimeType:    "text/plain",
		SizeBytes:   5,
		SHA256:      strings.Repeat("b", 64),
		StorageKey:  "assistant/1/" + id + "/content",
	}
	if err := st.PutAssistantAttachmentObject(ctx, object); err != nil {
		t.Fatal(err)
	}
	got, found, err := st.AssistantAttachmentObject(ctx, 1, id)
	if err != nil || !found {
		t.Fatalf("object found=%v err=%v", found, err)
	}
	if got.ProjectID != "workbench" || got.Name != "note.txt" || got.SizeBytes != 5 || got.StorageKey != object.StorageKey {
		t.Fatalf("object=%+v", got)
	}
	if got.CreateBy != "demo-owner" || got.IsDeleted || got.CreateTime.IsZero() {
		t.Fatalf("audit fields=%+v", got)
	}

	object.Name = "renamed.txt"
	object.SizeBytes = 7
	if err := st.PutAssistantAttachmentObject(ctx, object); err != nil {
		t.Fatal(err)
	}
	got, found, err = st.AssistantAttachmentObject(ctx, 1, id)
	if err != nil || !found || got.Name != "renamed.txt" || got.SizeBytes != 7 {
		t.Fatalf("upserted object=%+v found=%v err=%v", got, found, err)
	}

	if err := st.SoftDeleteAssistantAttachmentObject(ctx, 1, id); err != nil {
		t.Fatal(err)
	}
	if _, found, err := st.AssistantAttachmentObject(ctx, 1, id); err != nil || found {
		t.Fatalf("soft-deleted object found=%v err=%v", found, err)
	}
	if err := st.RestoreAssistantAttachmentObject(ctx, 1, id); err != nil {
		t.Fatal(err)
	}
	got, found, err = st.AssistantAttachmentObject(ctx, 1, id)
	if err != nil || !found || got.IsDeleted {
		t.Fatalf("restored object=%+v found=%v err=%v", got, found, err)
	}

	if err := st.DeleteAssistantAttachmentObject(ctx, 1, id); err != nil {
		t.Fatal(err)
	}
	if _, found, err := st.AssistantAttachmentObject(ctx, 1, id); err != nil || found {
		t.Fatalf("hard-deleted object found=%v err=%v", found, err)
	}
}

func TestAssistantAttachmentObjectIsOwnerScoped(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	ctx := context.Background()
	id := strings.Repeat("c", 32)
	object := AssistantAttachmentObject{OwnerUserID: 1, ID: id, Name: "note.txt", MimeType: "text/plain", SizeBytes: 1, SHA256: strings.Repeat("d", 64), StorageKey: "assistant/1/" + id + "/content"}
	if err := st.PutAssistantAttachmentObject(ctx, object); err != nil {
		t.Fatal(err)
	}
	if _, found, err := st.AssistantAttachmentObject(ctx, 2, id); err != nil || found {
		t.Fatalf("cross-owner lookup found=%v err=%v", found, err)
	}
	if _, found, err := st.AssistantAttachmentObject(ctx, 1, strings.Repeat("e", 32)); err != nil || found {
		t.Fatalf("unknown lookup found=%v err=%v", found, err)
	}
}

func TestAssistantAttachmentGCQueueBatchesAndRetries(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	ids := []string{strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32)}
	for _, id := range ids {
		if err := st.EnqueueAssistantAttachmentGC(ctx, 1, id); err != nil {
			t.Fatal(err)
		}
	}
	// Re-enqueueing resets the attempt budget instead of creating a second row.
	if err := st.EnqueueAssistantAttachmentGC(ctx, 1, ids[0]); err != nil {
		t.Fatal(err)
	}
	due, err := st.DueAssistantAttachmentGC(ctx, time.Now().UTC().Add(time.Minute), 2)
	if err != nil || len(due) != 2 {
		t.Fatalf("due batch=%+v err=%v", due, err)
	}
	if due[0].Attempts != 0 || due[0].CreateTime.IsZero() {
		t.Fatalf("queued item=%+v", due[0])
	}

	if err := st.RetryAssistantAttachmentGC(ctx, 1, ids[0], errors.New(strings.Repeat("失", 300)), now); err != nil {
		t.Fatal(err)
	}
	if due, err := st.DueAssistantAttachmentGC(ctx, time.Now().UTC(), 10); err != nil || len(due) != 2 {
		t.Fatalf("retried item stayed due: %+v err=%v", due, err)
	}
	due, err = st.DueAssistantAttachmentGC(ctx, now.Add(2*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	var retried AssistantAttachmentGC
	for _, item := range due {
		if item.AttachmentID == ids[0] {
			retried = item
		}
	}
	if retried.Attempts != 1 || len([]rune(retried.LastError)) != 255 || !retried.NextAttemptAt.After(now) {
		t.Fatalf("retried item=%+v", retried)
	}

	if err := st.DeleteAssistantAttachmentGC(ctx, 1, ids[1]); err != nil {
		t.Fatal(err)
	}
	due, err = st.DueAssistantAttachmentGC(ctx, now.Add(3*time.Minute), 10)
	if err != nil || len(due) != 2 {
		t.Fatalf("after delete due=%+v err=%v", due, err)
	}
	for _, item := range due {
		if item.AttachmentID == ids[1] {
			t.Fatal("deleted queue entry still due")
		}
	}
}

func TestAssistantAttachmentGCQueueOrdersByDueTime(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 2; i++ {
		if err := st.EnqueueAssistantAttachmentGC(ctx, 1, fmt.Sprintf("%032d", i)); err != nil {
			t.Fatal(err)
		}
	}
	due, err := st.DueAssistantAttachmentGC(ctx, now.Add(-time.Hour), 10)
	if err != nil || len(due) != 0 {
		t.Fatalf("future queue returned: %+v err=%v", due, err)
	}
}
