package repo

import (
	"context"
	"errors"
	"strconv"
	"time"

	"gorm.io/gorm"
)

// AssistantAttachmentObject is the metadata record of one assistant attachment.
// The payload lives in the object store at StorageKey.
type AssistantAttachmentObject struct {
	OwnerUserID int64
	ID          string
	ProjectID   string
	Name        string
	MimeType    string
	SizeBytes   int64
	SHA256      string
	StorageKey  string
	CreateTime  time.Time
	CreateBy    string
	UpdateTime  *time.Time
	UpdateBy    string
	IsDeleted   bool
}

// AssistantAttachmentGC is one due entry of the cross-instance attachment
// collection queue.
type AssistantAttachmentGC struct {
	OwnerUserID   int64
	AttachmentID  string
	Attempts      int
	NextAttemptAt time.Time
	LastError     string
	CreateTime    time.Time
}

const assistantAttachmentGCRetryBase = time.Minute

// PutAssistantAttachmentObject 写入或刷新附件元数据行。
func (r *AssistantRepo) PutAssistantAttachmentObject(ctx context.Context, object AssistantAttachmentObject) error {
	now := time.Now().UTC()
	createBy := strconv.FormatInt(object.OwnerUserID, 10)
	if r.users != nil {
		if user, ok := r.users.User(object.OwnerUserID); ok && user.LoginName != "" {
			createBy = user.LoginName
		}
	}
	values := map[string]any{
		"owner_user_id": object.OwnerUserID,
		"id":            object.ID,
		"project_id":    object.ProjectID,
		"name":          object.Name,
		"mime_type":     object.MimeType,
		"size_bytes":    object.SizeBytes,
		"sha256":        object.SHA256,
		"storage_key":   object.StorageKey,
		"create_time":   now,
		"create_by":     createBy,
		"update_time":   now,
		"update_by":     "system",
		"is_deleted":    0,
	}
	return upsertColumns(r.DB.WithContext(ctx), "assistant_attachment_objects", values, []string{
		"project_id", "name", "mime_type", "size_bytes", "sha256", "storage_key",
		"update_time", "update_by", "is_deleted",
	})
}

// ListAssistantAttachmentObjects 按 owner、id 升序返回全部附件元数据行（含软删除）。
func (r *AssistantRepo) ListAssistantAttachmentObjects(ctx context.Context) ([]AssistantAttachmentObject, error) {
	var rows []assistantAttachmentObjectRow
	if err := r.DB.WithContext(ctx).Order("owner_user_id, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	objects := make([]AssistantAttachmentObject, 0, len(rows))
	for _, row := range rows {
		objects = append(objects, row.object())
	}
	return objects, nil
}

// AssistantAttachmentObject returns the live metadata row. A missing row is
// reported as (zero, false, nil) so callers can fall back to legacy storage
// without mistaking a database error for an absent attachment.
func (r *AssistantRepo) AssistantAttachmentObject(ctx context.Context, ownerUserID int64, id string) (AssistantAttachmentObject, bool, error) {
	return r.assistantAttachmentObject(ctx, ownerUserID, id, true)
}

// AssistantAttachmentObjectIncludingDeleted is used by removal paths, which
// must clean up a row that was soft-deleted before its payload disappeared.
func (r *AssistantRepo) AssistantAttachmentObjectIncludingDeleted(ctx context.Context, ownerUserID int64, id string) (AssistantAttachmentObject, bool, error) {
	return r.assistantAttachmentObject(ctx, ownerUserID, id, false)
}

func (r *AssistantRepo) assistantAttachmentObject(ctx context.Context, ownerUserID int64, id string, liveOnly bool) (AssistantAttachmentObject, bool, error) {
	var row assistantAttachmentObjectRow
	query := r.DB.WithContext(ctx).Where("owner_user_id = ? AND id = ?", ownerUserID, id)
	if liveOnly {
		query = query.Where("is_deleted = 0")
	}
	err := query.Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return AssistantAttachmentObject{}, false, nil
	}
	if err != nil {
		return AssistantAttachmentObject{}, false, err
	}
	return row.object(), true, nil
}

// SoftDeleteAssistantAttachmentObject 将元数据行标记为软删除。
func (r *AssistantRepo) SoftDeleteAssistantAttachmentObject(ctx context.Context, ownerUserID int64, id string) error {
	return r.setAssistantAttachmentDeleted(ctx, ownerUserID, id, 1)
}

// RestoreAssistantAttachmentObject 取消元数据行的软删除标记。
func (r *AssistantRepo) RestoreAssistantAttachmentObject(ctx context.Context, ownerUserID int64, id string) error {
	return r.setAssistantAttachmentDeleted(ctx, ownerUserID, id, 0)
}

func (r *AssistantRepo) setAssistantAttachmentDeleted(ctx context.Context, ownerUserID int64, id string, deleted int) error {
	return r.DB.WithContext(ctx).Model(&assistantAttachmentObjectRow{}).
		Where("owner_user_id = ? AND id = ?", ownerUserID, id).
		Updates(map[string]any{"is_deleted": deleted, "update_time": time.Now().UTC(), "update_by": "system"}).Error
}

// DeleteAssistantAttachmentObject 物理删除附件元数据行。
func (r *AssistantRepo) DeleteAssistantAttachmentObject(ctx context.Context, ownerUserID int64, id string) error {
	return r.DB.WithContext(ctx).
		Where("owner_user_id = ? AND id = ?", ownerUserID, id).
		Delete(&assistantAttachmentObjectRow{}).Error
}

// EnqueueAssistantAttachmentGC writes (or refreshes) one queue entry. The
// composite primary key makes repeated enqueues idempotent.
func (r *AssistantRepo) EnqueueAssistantAttachmentGC(ctx context.Context, ownerUserID int64, attachmentID string) error {
	now := time.Now().UTC()
	values := map[string]any{
		"owner_user_id":   ownerUserID,
		"attachment_id":   attachmentID,
		"attempts":        0,
		"next_attempt_at": now,
		"last_error":      "",
		"create_time":     now,
	}
	return upsertColumns(r.DB.WithContext(ctx), "assistant_attachment_gc", values, []string{
		"attempts", "next_attempt_at", "last_error",
	})
}

// DueAssistantAttachmentGC 按到期时间升序返回待处理的回收队列项。
func (r *AssistantRepo) DueAssistantAttachmentGC(ctx context.Context, now time.Time, limit int) ([]AssistantAttachmentGC, error) {
	query := r.DB.WithContext(ctx).
		Where("next_attempt_at <= ?", now.UTC()).
		Order("next_attempt_at").
		Order("owner_user_id").
		Order("attachment_id")
	if limit > 0 {
		query = query.Limit(limit)
	}
	var rows []assistantAttachmentGCRow
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]AssistantAttachmentGC, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.item())
	}
	return items, nil
}

// DeleteAssistantAttachmentGC 删除已完成的回收队列项。
func (r *AssistantRepo) DeleteAssistantAttachmentGC(ctx context.Context, ownerUserID int64, attachmentID string) error {
	return r.DB.WithContext(ctx).
		Where("owner_user_id = ? AND attachment_id = ?", ownerUserID, attachmentID).
		Delete(&assistantAttachmentGCRow{}).Error
}

// RetryAssistantAttachmentGC records a failed sweep attempt and postpones the
// next one with exponential backoff. A row that was already removed is fine.
func (r *AssistantRepo) RetryAssistantAttachmentGC(ctx context.Context, ownerUserID int64, attachmentID string, failure error, now time.Time) error {
	var row assistantAttachmentGCRow
	err := r.DB.WithContext(ctx).
		Where("owner_user_id = ? AND attachment_id = ?", ownerUserID, attachmentID).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	message := ""
	if failure != nil {
		message = failure.Error()
	}
	if runes := []rune(message); len(runes) > 255 {
		message = string(runes[:255])
	}
	attempts := row.Attempts + 1
	return r.DB.WithContext(ctx).Model(&assistantAttachmentGCRow{}).
		Where("owner_user_id = ? AND attachment_id = ?", ownerUserID, attachmentID).
		Updates(map[string]any{
			"attempts":        attempts,
			"next_attempt_at": now.UTC().Add(assistantAttachmentGCRetryDelay(attempts)),
			"last_error":      message,
		}).Error
}

func assistantAttachmentGCRetryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 10 {
		attempts = 10
	}
	return assistantAttachmentGCRetryBase << (attempts - 1)
}

func (row assistantAttachmentObjectRow) object() AssistantAttachmentObject {
	return AssistantAttachmentObject{
		OwnerUserID: row.OwnerUserID,
		ID:          row.ID,
		ProjectID:   row.ProjectID,
		Name:        row.Name,
		MimeType:    row.MimeType,
		SizeBytes:   row.SizeBytes,
		SHA256:      row.SHA256,
		StorageKey:  row.StorageKey,
		CreateTime:  row.CreateTime,
		CreateBy:    row.CreateBy,
		UpdateTime:  row.UpdateTime,
		UpdateBy:    row.UpdateBy,
		IsDeleted:   row.IsDeleted != 0,
	}
}

func (row assistantAttachmentGCRow) item() AssistantAttachmentGC {
	return AssistantAttachmentGC{
		OwnerUserID:   row.OwnerUserID,
		AttachmentID:  row.AttachmentID,
		Attempts:      row.Attempts,
		NextAttemptAt: row.NextAttemptAt,
		LastError:     row.LastError,
		CreateTime:    row.CreateTime,
	}
}
