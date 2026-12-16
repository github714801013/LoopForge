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

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const issueImageMaxBytes = 10 << 20

type IssueImage struct {
	ID         string `gorm:"primaryKey;size:32" json:"id"`
	Name       string `gorm:"size:255" json:"name"`
	MediaType  string `gorm:"size:32" json:"-"`
	Data       []byte `gorm:"type:mediumblob" json:"-"`
	StorageKey string `gorm:"column:storage_key;size:512" json:"-"`
	SizeBytes  int64  `gorm:"column:size_bytes" json:"-"`
	SHA256     string `gorm:"column:sha256;size:64" json:"-"`
}

type issueImageRow struct {
	IssueID    string `gorm:"primaryKey;size:64"`
	IssueImage `gorm:"embedded"`
	Position   int
}

func (issueImageRow) TableName() string { return "issue_images" }

func (r *IssuesRepo) IssueImages(issueID string) ([]IssueImage, error) {
	var images []IssueImage
	err := r.DB.Model(&issueImageRow{}).Select("id", "name").Where("issue_id = ?", issueID).Order("position").Find(&images).Error
	return images, err
}

func (r *IssuesRepo) IssueImage(issueID, imageID string) (IssueImage, error) {
	var row issueImageRow
	if err := r.DB.Where("issue_id = ? AND id = ?", issueID, imageID).Take(&row).Error; err != nil {
		return IssueImage{}, err
	}
	image := row.IssueImage
	if image.StorageKey == "" {
		return image, nil
	}
	objects := objectstore.Current()
	if objects == nil {
		return IssueImage{}, fmt.Errorf("issue images: open %s: object storage is not configured", image.StorageKey)
	}
	data, err := readIssueImageData(objects, image)
	if err != nil {
		return IssueImage{}, err
	}
	image.Data = data
	return image, nil
}

// uploadIssueImages 把图片正文写入对象存储并清空内联 data。返回的 keys 是本次
// 上传的对象，后续数据库写入失败时必须删除。
func uploadIssueImages(objects objectstore.Store, issueID string, images []IssueImage) ([]IssueImage, []string, error) {
	if objects == nil {
		return images, nil, nil
	}
	stored := make([]IssueImage, 0, len(images))
	uploaded := make([]string, 0, len(images))
	for _, image := range images {
		key, err := issueImageObjectKey(issueID, image.ID)
		if err != nil {
			return stored, uploaded, err
		}
		uploaded = append(uploaded, key)
		sum := sha256.Sum256(image.Data)
		if _, err := objects.Put(context.Background(), key, bytes.NewReader(image.Data), int64(len(image.Data)), image.MediaType); err != nil {
			return stored, uploaded, fmt.Errorf("issue images: put %s: %w", key, err)
		}
		image.StorageKey = key
		image.SizeBytes = int64(len(image.Data))
		image.SHA256 = hex.EncodeToString(sum[:])
		image.Data = nil
		stored = append(stored, image)
	}
	return stored, uploaded, nil
}

// copyIssueImages 用新 issue 的 key 重新上传 S3 正文，避免删除旧 issue 时
// 误删复制后的图片对象。
func copyIssueImages(objects objectstore.Store, issueID string, images []issueImageRow) ([]issueImageRow, []string, error) {
	copied := make([]issueImageRow, 0, len(images))
	var uploaded []string
	for _, image := range images {
		image.IssueID = issueID
		if image.StorageKey == "" {
			copied = append(copied, image)
			continue
		}
		if objects == nil {
			return copied, uploaded, fmt.Errorf("issue images: copy %s: object storage is not configured", image.StorageKey)
		}
		data, err := readIssueImageData(objects, image.IssueImage)
		if err != nil {
			return copied, uploaded, err
		}
		key, err := issueImageObjectKey(issueID, image.ID)
		if err != nil {
			return copied, uploaded, err
		}
		_, headErr := objects.Head(context.Background(), key)
		created := errors.Is(headErr, objectstore.ErrNotFound)
		if headErr != nil && !created {
			return copied, uploaded, headErr
		}
		if created {
			uploaded = append(uploaded, key)
		}
		sum := sha256.Sum256(data)
		if _, err := objects.Put(context.Background(), key, bytes.NewReader(data), int64(len(data)), image.MediaType); err != nil {
			return copied, uploaded, fmt.Errorf("issue images: put %s: %w", key, err)
		}
		image.StorageKey = key
		image.SizeBytes = int64(len(data))
		image.SHA256 = hex.EncodeToString(sum[:])
		image.Data = nil
		copied = append(copied, image)
	}
	return copied, uploaded, nil
}

func issueImageObjectKey(issueID, imageID string) (string, error) {
	return objectstore.Key("issues", issueID, imageID)
}

func readIssueImageData(objects objectstore.Store, image IssueImage) ([]byte, error) {
	reader, err := objects.Open(context.Background(), image.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("issue images: open %s: %w", image.StorageKey, err)
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, issueImageMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("issue images: read %s: %w", image.StorageKey, err)
	}
	if len(data) > issueImageMaxBytes {
		return nil, fmt.Errorf("issue images: object %s exceeds %d bytes", image.StorageKey, issueImageMaxBytes)
	}
	if int64(len(data)) != image.SizeBytes {
		return nil, fmt.Errorf("issue images: object %s size %d does not match recorded %d", image.StorageKey, len(data), image.SizeBytes)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != image.SHA256 {
		return nil, fmt.Errorf("issue images: object %s sha256 mismatch", image.StorageKey)
	}
	return data, nil
}

func deleteIssueImageObjects(objects objectstore.Store, keys []string) {
	if objects == nil {
		return
	}
	for _, key := range keys {
		if err := objects.Delete(context.Background(), key); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			log.Printf("issue images: delete object %s: %v", key, err)
		}
	}
}

func (r *IssuesRepo) CreateIssueWithImages(issue domain.Issue, images []IssueImage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	issue, err := r.prepareIssueForSave(issue, false, false)
	if err != nil {
		return err
	}
	objects := objectstore.Current()
	stored, uploaded, err := uploadIssueImages(objects, issue.ID, images)
	if err != nil {
		deleteIssueImageObjects(objects, uploaded)
		return err
	}
	if err := r.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Table("issues").Create(issueValues(issue)).Error; err != nil {
			return err
		}
		for position, image := range stored {
			row := issueImageRow{IssueID: issue.ID, IssueImage: image, Position: position}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		deleteIssueImageObjects(objects, uploaded)
		return err
	}
	return nil
}

// PutIssueWithCopiedImages saves the tracker issue before its local predecessor
// is removed. If the predecessor has execution history, both issues keep their images.
func (r *IssuesRepo) PutIssueWithCopiedImages(issue domain.Issue, previousID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	issue, err := r.prepareIssueForSave(issue, false, false)
	if err != nil {
		return err
	}
	var images []issueImageRow
	if err := r.DB.Where("issue_id = ?", previousID).Find(&images).Error; err != nil {
		return err
	}
	objects := objectstore.Current()
	copied, uploaded, err := copyIssueImages(objects, issue.ID, images)
	if err != nil {
		deleteIssueImageObjects(objects, uploaded)
		return err
	}
	if err := r.DB.Transaction(func(tx *gorm.DB) error {
		if err := upsert(tx, "issues", issueValues(issue)); err != nil {
			return err
		}
		for _, image := range copied {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&image).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		deleteIssueImageObjects(objects, uploaded)
		return err
	}
	return nil
}
