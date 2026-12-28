package httpapi

import (
	"context"
	"log"
	"time"

	"agentflow/internal/attachmentstore"
	"agentflow/internal/domain"
	"agentflow/internal/repo"
)

type attachmentGCKey struct {
	owner int64
	id    string
}

// queueConversationAttachmentObjects writes the deleted conversation's
// attachment ids to the database queue shared by every API instance. The
// composite primary key makes repeated enqueues idempotent.
func (h *assistantHandlers) queueConversationAttachmentObjects(conv domain.AssistantSession) {
	if h == nil || h.repo == nil {
		return
	}
	ctx := context.Background()
	queued := 0
	for _, m := range conv.Messages {
		owner := m.AuthorID
		if owner == 0 {
			owner = conv.UserID
		}
		for _, a := range m.Attachments {
			if owner <= 0 || !validWorkbenchAttachmentID(a.ID) {
				continue
			}
			if err := h.repo.EnqueueAssistantAttachmentGC(ctx, owner, a.ID); err != nil {
				log.Printf("queue attachment %s of conversation %s: %v", a.ID, conv.ID, err)
				continue
			}
			queued++
		}
	}
	if queued > 0 && h.attachmentSweepWake != nil {
		select {
		case h.attachmentSweepWake <- struct{}{}:
		default:
		}
	}
}

// sweepQueuedAttachmentObjects drains the database queue. Every batch re-checks
// conversations, pending turns and room messages: an entry still referenced is
// dropped from the queue and keeps its metadata, so the next deletion queues it
// again. A failed deletion stays queued with exponential backoff. Instances may
// process the same entries, because object, metadata and queue deletion are all
// idempotent.
func (h *assistantHandlers) sweepQueuedAttachmentObjects() int {
	if h == nil || h.repo == nil || !attachmentstore.Enabled() {
		return 0
	}
	ctx := context.Background()
	removed := 0
	// One sweep may span several batches. Entries go back to being due only
	// when writing their retry state failed, so remember them and leave those
	// for the next sweep instead of retrying them in a loop.
	seen := map[attachmentGCKey]bool{}
	for {
		now := time.Now().UTC()
		entries, err := h.repo.DueAssistantAttachmentGC(ctx, now, attachmentSweepBatch)
		if err != nil {
			log.Printf("attachment sweep: %v; DB queue stays", err)
			return removed
		}
		batch := make([]repo.AssistantAttachmentGC, 0, len(entries))
		for _, entry := range entries {
			key := attachmentGCKey{owner: entry.OwnerUserID, id: entry.AttachmentID}
			if seen[key] {
				continue
			}
			seen[key] = true
			batch = append(batch, entry)
		}
		if len(batch) == 0 {
			return removed
		}
		ids := make([]string, len(batch))
		for i, entry := range batch {
			ids[i] = entry.AttachmentID
		}
		inUse, err := h.repo.AssistantAttachmentsInUse(ids)
		if err == nil {
			var rooms map[string]bool
			if rooms, err = h.repo.RoomAttachmentsInUse(ids); err == nil {
				for id := range rooms {
					inUse[id] = true
				}
			}
		}
		if err != nil {
			log.Printf("attachment sweep: %v; %d DB queue entries stay", err, len(batch))
			return removed
		}
		for _, entry := range batch {
			if inUse[entry.AttachmentID] {
				if err := h.repo.DeleteAssistantAttachmentGC(ctx, entry.OwnerUserID, entry.AttachmentID); err != nil {
					log.Printf("attachment sweep: drop queued attachment %s of user %d: %v", entry.AttachmentID, entry.OwnerUserID, err)
				}
				continue
			}
			found, err := attachmentstore.Remove(ctx, entry.OwnerUserID, entry.AttachmentID)
			if err != nil {
				log.Printf("attachment sweep: remove attachment %s of user %d: %v", entry.AttachmentID, entry.OwnerUserID, err)
				if retryErr := h.repo.RetryAssistantAttachmentGC(ctx, entry.OwnerUserID, entry.AttachmentID, err, now); retryErr != nil {
					log.Printf("attachment sweep: retry attachment %s of user %d: %v", entry.AttachmentID, entry.OwnerUserID, retryErr)
				}
				continue
			}
			if found {
				removed++
			} else {
				// No metadata row: a local attachment from before the S3 switch.
				removeWorkbenchAttachment(entry.OwnerUserID, entry.AttachmentID)
			}
			if err := h.repo.DeleteAssistantAttachmentGC(ctx, entry.OwnerUserID, entry.AttachmentID); err != nil {
				log.Printf("attachment sweep: remove queued attachment %s of user %d: %v", entry.AttachmentID, entry.OwnerUserID, err)
			}
		}
	}
}
