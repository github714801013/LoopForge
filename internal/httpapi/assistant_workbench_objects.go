package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"agentflow/internal/attachmentstore"
	"agentflow/internal/domain"
	"agentflow/internal/repo"
)

// saveWorkbenchAttachment stores one attachment through the object store when
// it is enabled, and keeps the legacy local sidecars otherwise. Size and
// permission checks stay in the callers.
func saveWorkbenchAttachment(userID int64, name, mimeType string, data []byte, projectIDs ...string) (domain.AssistantAttachment, error) {
	if !attachmentstore.Enabled() {
		return saveWorkbenchImage(userID, name, mimeType, data, projectIDs...)
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return domain.AssistantAttachment{}, err
	}
	id := hex.EncodeToString(token)
	if len(name) > 240 {
		name = name[:240]
	}
	projectID := ""
	if len(projectIDs) > 0 {
		projectID = projectIDs[0]
	}
	object, err := attachmentstore.Save(context.Background(), userID, id, name, mimeType, projectID, data)
	if err != nil {
		return domain.AssistantAttachment{}, err
	}
	return domain.AssistantAttachment{ID: object.ID, Name: object.Name, MimeType: object.MimeType, Size: object.SizeBytes}, nil
}

func workbenchRecordFromObject(object repo.AssistantAttachmentObject) workbenchAttachmentRecord {
	return workbenchAttachmentRecord{
		AssistantAttachment: domain.AssistantAttachment{
			ID:       object.ID,
			Name:     object.Name,
			MimeType: object.MimeType,
			Size:     object.SizeBytes,
		},
		ProjectID: object.ProjectID,
		SHA256:    object.SHA256,
	}
}
