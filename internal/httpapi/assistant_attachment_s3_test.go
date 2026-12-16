package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"agentflow/internal/attachmentstore"
	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"

	"github.com/gin-gonic/gin"
)

func enableS3WorkbenchAttachments(t *testing.T, st *repo.Store) *objectstore.MemoryStore {
	t.Helper()
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	attachmentstore.Configure(st)
	t.Cleanup(func() {
		attachmentstore.Configure(nil)
		objectstore.Configure(objectstore.Settings{})
	})
	return objects
}

func uploadWorkbenchFile(t *testing.T, h *assistantHandlers, user domain.User, project, name string, data []byte) (*httptest.ResponseRecorder, domain.AssistantAttachment) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if project != "" {
		if err := writer.WriteField("projectId", project); err != nil {
			t.Fatal(err)
		}
	}
	file, err := writer.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	c, rec := workbenchContext(user, http.MethodPost, "/api/assistant/attachments", &body)
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	h.uploadAttachment(c)
	var saved domain.AssistantAttachment
	_ = json.Unmarshal(rec.Body.Bytes(), &saved)
	return rec, saved
}

func downloadWorkbenchFile(t *testing.T, h *assistantHandlers, user domain.User, id, sessionID string) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/assistant/attachments/" + id
	if sessionID != "" {
		target += "?sessionId=" + sessionID
	}
	c, rec := workbenchContext(user, http.MethodGet, target, bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: id}}
	h.downloadAttachment(c)
	return rec
}

func downloadWorkbenchFileAnonymous(t *testing.T, h *assistantHandlers, id string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/assistant/attachments/"+id, nil)
	c.Params = gin.Params{{Key: "id", Value: id}}
	h.downloadAttachment(c)
	return rec
}

func TestAssistantAttachmentS3UploadDownloadRangeETag(t *testing.T) {
	h, owner := workbenchFixture(t)
	objects := enableS3WorkbenchAttachments(t, h.repo)
	ctx := context.Background()
	data := []byte("hello world")
	rec, saved := uploadWorkbenchFile(t, h, owner, "workbench", "note.txt", data)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload status=%d body=%q", rec.Code, rec.Body.String())
	}
	if saved.ID == "" || saved.Name != "note.txt" || saved.Size != int64(len(data)) {
		t.Fatalf("uploaded attachment=%+v", saved)
	}

	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	row, found, err := h.repo.AssistantAttachmentObject(ctx, owner.ID, saved.ID)
	if err != nil || !found {
		t.Fatalf("metadata found=%v err=%v", found, err)
	}
	if row.SHA256 != sha || row.SizeBytes != int64(len(data)) || row.ProjectID != "workbench" || row.StorageKey != "assistant/"+strconv.FormatInt(owner.ID, 10)+"/"+saved.ID+"/content" {
		t.Fatalf("metadata row=%+v", row)
	}
	if _, err := objects.Head(ctx, row.StorageKey); err != nil {
		t.Fatalf("object missing: %v", err)
	}

	rec = downloadWorkbenchFile(t, h, owner, saved.ID, "")
	if rec.Code != http.StatusOK || rec.Body.String() != string(data) {
		t.Fatalf("download status=%d body=%q", rec.Code, rec.Body.String())
	}
	for header, want := range map[string]string{
		"Content-Type":           "text/plain; charset=utf-8",
		"Cache-Control":          "private, no-store",
		"X-Content-Type-Options": "nosniff",
		"ETag":                   `"` + sha + `"`,
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s=%q; want %q", header, got, want)
		}
	}
	if disposition := rec.Header().Get("Content-Disposition"); !strings.Contains(disposition, "attachment") || !strings.Contains(disposition, "note.txt") {
		t.Errorf("Content-Disposition=%q", disposition)
	}

	c, ranged := workbenchContext(owner, http.MethodGet, "/api/assistant/attachments/"+saved.ID, bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: saved.ID}}
	c.Request.Header.Set("Range", "bytes=0-4")
	h.downloadAttachment(c)
	if ranged.Code != http.StatusPartialContent || ranged.Body.String() != "hello" || ranged.Header().Get("Content-Range") != "bytes 0-4/11" {
		t.Fatalf("range status=%d body=%q content-range=%q", ranged.Code, ranged.Body.String(), ranged.Header().Get("Content-Range"))
	}

	c, cached := workbenchContext(owner, http.MethodGet, "/api/assistant/attachments/"+saved.ID, bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: saved.ID}}
	c.Request.Header.Set("If-None-Match", `"`+sha+`"`)
	h.downloadAttachment(c)
	if c.Writer.Status() != http.StatusNotModified {
		t.Fatalf("conditional status=%d body=%q", c.Writer.Status(), cached.Body.String())
	}
}

func TestAssistantAttachmentS3PreservesUploadValidationAndPermissions(t *testing.T) {
	h, owner := workbenchFixture(t)
	enableS3WorkbenchAttachments(t, h.repo)
	if err := h.repo.PutProject(domain.Project{ID: "foreign-project", Name: "Foreign", OwnerID: 999}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		project string
		data    []byte
		status  int
	}{
		{"empty", "workbench", nil, http.StatusBadRequest},
		{"oversized", "workbench", make([]byte, workbenchAttachmentLimit+1), http.StatusRequestEntityTooLarge},
		{"forbidden-project", "foreign-project", []byte("body"), http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := uploadWorkbenchFile(t, h, owner, tc.project, "note.txt", tc.data)
			if rec.Code != tc.status {
				t.Fatalf("status=%d body=%q; want %d", rec.Code, rec.Body.String(), tc.status)
			}
		})
	}

	rec, saved := uploadWorkbenchFile(t, h, owner, "workbench", "note.txt", []byte("body"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload=%d %s", rec.Code, rec.Body.String())
	}
	if rec := downloadWorkbenchFileAnonymous(t, h, saved.ID); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated download=%d", rec.Code)
	}
	if err := h.repo.PutUser(domain.User{LoginName: "s3-outsider"}); err != nil {
		t.Fatal(err)
	}
	outsider, _ := h.repo.UserByLoginName("s3-outsider")
	if rec := downloadWorkbenchFile(t, h, outsider, saved.ID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("other user's attachment download=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestAssistantAttachmentS3SharedSessionAndProjectMismatch(t *testing.T) {
	h, owner, peer, outsider, session := sharedWorkbenchFixture(t)
	enableS3WorkbenchAttachments(t, h.repo)
	if err := h.repo.PutProject(domain.Project{ID: "mismatch-project", Name: "Mismatch", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	rec, listed := uploadWorkbenchFile(t, h, owner, "workbench", "shared.txt", []byte("shared"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload=%d %s", rec.Code, rec.Body.String())
	}
	rec, mismatched := uploadWorkbenchFile(t, h, owner, "mismatch-project", "foreign.txt", []byte("foreign"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("mismatch upload=%d %s", rec.Code, rec.Body.String())
	}
	stored, _ := h.repo.AssistantSession(owner.ID, session.ID)
	stored.Messages[0].Attachments = []domain.AssistantAttachment{listed, mismatched}
	if err := h.repo.PutAssistantSession(owner.ID, stored); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		user   domain.User
		id     string
		status int
	}{
		{"owner", owner, listed.ID, http.StatusOK},
		{"shared-member", peer, listed.ID, http.StatusOK},
		{"non-member", outsider, listed.ID, http.StatusForbidden},
		{"project-mismatch", peer, mismatched.ID, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rec := downloadWorkbenchFile(t, h, tc.user, tc.id, session.ID); rec.Code != tc.status {
				t.Fatalf("status=%d body=%q; want %d", rec.Code, rec.Body.String(), tc.status)
			}
		})
	}
}

func TestAssistantAttachmentS3DoesNotFallBackWhenObjectMissing(t *testing.T) {
	h, owner := workbenchFixture(t)
	objects := enableS3WorkbenchAttachments(t, h.repo)

	legacyID := strings.Repeat("9", 32)
	dir := workbenchAttachmentDir(owner.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	legacy := workbenchAttachmentRecord{ProjectID: "workbench", AssistantAttachment: domain.AssistantAttachment{ID: legacyID, Name: "legacy.txt", MimeType: "text/plain", Size: 7}}
	raw, _ := json.Marshal(legacy)
	if err := os.WriteFile(filepath.Join(dir, legacyID+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, legacyID+".bin"), []byte("legacy!"), 0600); err != nil {
		t.Fatal(err)
	}
	if rec := downloadWorkbenchFile(t, h, owner, legacyID, ""); rec.Code != http.StatusOK || rec.Body.String() != "legacy!" {
		t.Fatalf("legacy download=%d body=%q", rec.Code, rec.Body.String())
	}
	record, path, err := loadWorkbenchAttachment(owner.ID, legacyID)
	if err != nil || record.Name != "legacy.txt" || !strings.HasSuffix(path, legacyID+".bin") {
		t.Fatalf("legacy load record=%+v path=%q err=%v", record, path, err)
	}

	rec, saved := uploadWorkbenchFile(t, h, owner, "workbench", "stored.txt", []byte("stored"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload=%d %s", rec.Code, rec.Body.String())
	}
	row, found, err := h.repo.AssistantAttachmentObject(context.Background(), owner.ID, saved.ID)
	if err != nil || !found {
		t.Fatalf("metadata found=%v err=%v", found, err)
	}
	record, path, err = loadWorkbenchAttachment(owner.ID, saved.ID)
	if err != nil || path != "" || record.SHA256 != row.SHA256 {
		t.Fatalf("s3 load record=%+v path=%q err=%v", record, path, err)
	}
	if err := objects.Delete(context.Background(), row.StorageKey); err != nil {
		t.Fatal(err)
	}
	// A same-id local sidecar must not silently replace the missing S3 object.
	s3Record := workbenchAttachmentRecord{ProjectID: "workbench", AssistantAttachment: domain.AssistantAttachment{ID: saved.ID, Name: "fallback.txt", MimeType: "text/plain", Size: 8}}
	raw, _ = json.Marshal(s3Record)
	if err := os.WriteFile(filepath.Join(dir, saved.ID+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, saved.ID+".bin"), []byte("fallback"), 0600); err != nil {
		t.Fatal(err)
	}
	if rec := downloadWorkbenchFile(t, h, owner, saved.ID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing object download=%d body=%q; want 404", rec.Code, rec.Body.String())
	}
}
