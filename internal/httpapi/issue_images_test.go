package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

func TestIssueCommentUsesAuthenticatedAuthor(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	f := cvBNewHTTPFixture(t)
	if err := f.s.PutIssue(domain.Issue{ID: "discussion-issue", ProjectID: "platform", Title: "Discuss delivery"}); err != nil {
		t.Fatal(err)
	}
	path := "/api/issues/discussion-issue/comments"
	requestJSONAuthed[map[string]string](t, f.h, f.user, http.MethodPost, path, map[string]string{"body": "  "}, http.StatusBadRequest)
	result := requestJSONAuthed[struct {
		OK      bool                `json:"ok"`
		Comment domain.IssueComment `json:"comment"`
	}](t, f.h, f.user, http.MethodPost, path, domain.IssueComment{Body: "  Acceptance reviewed. ", AuthorID: "someone-else", AuthorType: "agent"}, http.StatusOK)
	comments := f.s.Comments("discussion-issue")
	if !result.OK || len(comments) != 1 || result.Comment != comments[0] || result.Comment.Body != "Acceptance reviewed." || result.Comment.AuthorType != "member" || result.Comment.AuthorID == "someone-else" || result.Comment.AuthorID == "" {
		t.Fatalf("unexpected comment response or persistence: %+v / %+v", result, comments)
	}
}

func TestIssueImagesCreateReadAndDelete(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	f := cvBNewHTTPFixture(t)
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	description := "# Checkout\n\n- Keep **existing** orders"
	create := func(files ...[]byte) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		payload, err := json.Marshal(domain.Issue{Title: "Checkout", ProjectID: "platform", Description: description})
		if err != nil {
			t.Fatal(err)
		}
		if err := form.WriteField("issue", string(payload)); err != nil {
			t.Fatal(err)
		}
		for _, data := range files {
			part, err := form.CreateFormFile("images", "checkout.png")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(data); err != nil {
				t.Fatal(err)
			}
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/issues", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, authedRequest(t, req, f.user))
		return rec
	}
	before := len(f.s.Issues())
	if rec := create(pngData.Bytes(), []byte("<svg></svg>")); rec.Code != http.StatusBadRequest || len(f.s.Issues()) != before {
		t.Fatalf("invalid images must reject the whole issue: %d %s", rec.Code, rec.Body.String())
	}
	rec := create(pngData.Bytes())
	var saved domain.Issue
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &saved) != nil || saved.ID == "" || saved.Description != description {
		t.Fatalf("create issue: %d %s", rec.Code, rec.Body.String())
	}
	path := "/api/issues/" + saved.ID
	rec = cvBRequest(t, f, http.MethodGet, path, nil, true)
	var detail struct {
		Images []repo.IssueImage `json:"images"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &detail) != nil || len(detail.Images) != 1 || detail.Images[0].Name != "checkout.png" {
		t.Fatalf("issue detail: %d %s", rec.Code, rec.Body.String())
	}
	imageID := detail.Images[0].ID
	imagePath := path + "/images/" + imageID
	if rec := cvBRequest(t, f, http.MethodGet, imagePath, nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated image: %d", rec.Code)
	}
	rec = cvBRequest(t, f, http.MethodGet, imagePath, nil, true)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), pngData.Bytes()) {
		t.Fatalf("image response: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	trackerIssue := saved
	trackerIssue.ID = "tapd-test-image"
	if err := f.s.PutIssueWithCopiedImages(trackerIssue, saved.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.s.DeleteIssue(saved.ID); err != nil {
		t.Fatal(err)
	}
	if images, err := f.s.IssueImages(saved.ID); err != nil || len(images) != 0 {
		t.Fatalf("deleted issue left images: %v %v", images, err)
	}
	trackerImagePath := "/api/issues/" + trackerIssue.ID + "/images/" + imageID
	if rec := cvBRequest(t, f, http.MethodGet, trackerImagePath, nil, true); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), pngData.Bytes()) {
		t.Fatalf("copied image: %d", rec.Code)
	}
}

func enableIssueImageS3(t *testing.T) *objectstore.MemoryStore {
	t.Helper()
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	return objects
}

type issueImageUpload struct {
	name string
	data []byte
}

func issueImagePNG(t *testing.T, shade uint8) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			img.Set(x, y, color.NRGBA{R: shade, G: 255 - shade, B: shade, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func createIssueWithImageUploads(t *testing.T, f cvBHTTPFixture, title string, uploads []issueImageUpload) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	payload, err := json.Marshal(domain.Issue{Title: title, ProjectID: "platform"})
	if err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("issue", string(payload)); err != nil {
		t.Fatal(err)
	}
	for _, upload := range uploads {
		part, err := form.CreateFormFile("images", upload.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(upload.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/issues", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, authedRequest(t, req, f.user))
	return rec
}

func TestIssueImagesS3RoundTripAndOrdering(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	f := cvBNewHTTPFixture(t)
	objects := enableIssueImageS3(t)
	uploads := make([]issueImageUpload, 8)
	for i := range uploads {
		uploads[i] = issueImageUpload{name: fmt.Sprintf("image-%d.png", i), data: issueImagePNG(t, uint8(i*20))}
	}
	rec := createIssueWithImageUploads(t, f, "S3 images", uploads)
	if rec.Code != http.StatusOK {
		t.Fatalf("create issue: %d %s", rec.Code, rec.Body.String())
	}
	var saved domain.Issue
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil || saved.ID == "" {
		t.Fatalf("created issue: %s", rec.Body.String())
	}
	detailPath := "/api/issues/" + saved.ID
	rec = cvBRequest(t, f, http.MethodGet, detailPath, nil, true)
	var detail struct {
		Images []repo.IssueImage `json:"images"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &detail) != nil || len(detail.Images) != len(uploads) {
		t.Fatalf("issue detail: %d %s", rec.Code, rec.Body.String())
	}
	for i, upload := range uploads {
		if detail.Images[i].Name != upload.name {
			t.Fatalf("image %d name = %q, want %q", i, detail.Images[i].Name, upload.name)
		}
		imageID := detail.Images[i].ID
		key := "issues/" + saved.ID + "/" + imageID
		object, err := objects.Head(context.Background(), key)
		if err != nil || object.Size != int64(len(upload.data)) {
			t.Fatalf("object %s = %+v err %v", key, object, err)
		}
		rec = cvBRequest(t, f, http.MethodGet, detailPath+"/images/"+imageID, nil, true)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), upload.data) {
			t.Fatalf("image %d response: %d %s", i, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	if rec := cvBRequest(t, f, http.MethodGet, detailPath+"/images/missing", nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("missing image status = %d", rec.Code)
	}
	var rows []struct {
		StorageKey string
		SizeBytes  int64
		SHA256     string
		Data       []byte
	}
	if err := f.s.DB.Table("issue_images").Select("storage_key, size_bytes, sha256, data").Where("issue_id = ?", saved.ID).Order("position").Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(uploads) {
		t.Fatalf("stored rows = %d, want %d", len(rows), len(uploads))
	}
	for i, row := range rows {
		sum := sha256.Sum256(uploads[i].data)
		if row.StorageKey == "" || row.SizeBytes != int64(len(uploads[i].data)) || row.SHA256 != hex.EncodeToString(sum[:]) || len(row.Data) != 0 {
			t.Fatalf("row %d = key %q size %d sha %q inline %d", i, row.StorageKey, row.SizeBytes, row.SHA256, len(row.Data))
		}
	}
}

func TestIssueImagesHTTPLimits(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	f := cvBNewHTTPFixture(t)
	base := issueImagePNG(t, 33)
	before := len(f.s.Issues())

	nine := make([]issueImageUpload, 9)
	for i := range nine {
		nine[i] = issueImageUpload{name: "tiny.png", data: base}
	}
	if rec := createIssueWithImageUploads(t, f, "Nine", nine); rec.Code != http.StatusBadRequest {
		t.Fatalf("nine images status = %d %s", rec.Code, rec.Body.String())
	}

	oversized := append(append([]byte{}, base...), make([]byte, (10<<20)+1-len(base))...)
	if rec := createIssueWithImageUploads(t, f, "Oversized", []issueImageUpload{{name: "big.png", data: oversized}}); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("10 MB + 1 status = %d %s", rec.Code, rec.Body.String())
	}

	sevenMB := append(append([]byte{}, base...), make([]byte, (7<<20)-len(base))...)
	overTotal := []issueImageUpload{{name: "a.png", data: sevenMB}, {name: "b.png", data: sevenMB}, {name: "c.png", data: sevenMB}}
	if rec := createIssueWithImageUploads(t, f, "Over total", overTotal); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("20 MB total status = %d %s", rec.Code, rec.Body.String())
	}
	if got := len(f.s.Issues()); got != before {
		t.Fatalf("rejected uploads created %d issues", got-before)
	}
}

func TestIssueImagesS3ReadsLegacyDataRows(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	f := cvBNewHTTPFixture(t)
	data := issueImagePNG(t, 77)
	issue := domain.Issue{ID: "issue-legacy-http", ProjectID: "platform", Title: "Legacy"}
	if err := f.s.CreateIssueWithImages(issue, []repo.IssueImage{{ID: "legacy-http-image", Name: "legacy.png", MediaType: "image/png", Data: data}}); err != nil {
		t.Fatal(err)
	}
	enableIssueImageS3(t)
	rec := cvBRequest(t, f, http.MethodGet, "/api/issues/"+issue.ID+"/images/legacy-http-image", nil, true)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), data) {
		t.Fatalf("legacy image response: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = cvBRequest(t, f, http.MethodGet, "/api/issues/"+issue.ID, nil, true)
	var detail struct {
		Images []repo.IssueImage `json:"images"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &detail) != nil || len(detail.Images) != 1 || detail.Images[0].Name != "legacy.png" {
		t.Fatalf("legacy issue detail: %d %s", rec.Code, rec.Body.String())
	}
}
