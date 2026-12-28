package repo

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
)

func TestFreezeRunIssueAssetsLoadsS3ImageData(t *testing.T) {
	store := openIssueImageTestStore(t)
	objects := objectstore.NewMemoryStore()
	enableIssueImageObjects(t, objects)
	issue := domain.Issue{ID: "issue-run-assets-s3", ProjectID: "platform", Title: "Frozen S3"}
	data := []byte("\x89PNG\r\n\x1a\nfrozen-image")
	image := IssueImage{ID: "image-run-assets", Name: "screen.png", MediaType: "image/png", Data: data}
	attachment := IssueAttachment{ID: "att-run-assets", Name: "notes.md", Kind: IssueAttachmentKindMarkdown, MediaType: "text/markdown; charset=utf-8", Data: []byte("# notes")}
	if err := store.CreateIssueWithAssets(issue, []IssueImage{image}, []IssueAttachment{attachment}); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: "run-s3-freeze", Status: "queued", ExecutionContext: domain.TelemetryContext{IssueID: issue.ID, ProjectID: issue.ProjectID}}
	if err := store.PutRun(run); err != nil {
		t.Fatalf("PutRun: %v", err)
	}
	assets, err := store.RunIssueAssets(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(assets) != 2 {
		t.Fatalf("assets = %+v", assets)
	}
	byID := make(map[string]RunIssueAsset, len(assets))
	for _, asset := range assets {
		byID[asset.ID] = asset
	}
	if frozen := byID[image.ID]; !frozen.LegacyImage || frozen.Kind != IssueAttachmentKindImage || frozen.Name != image.Name || frozen.MediaType != image.MediaType || !bytes.Equal(frozen.Data, data) {
		t.Fatalf("frozen image = %+v", frozen)
	}
	if frozen := byID[attachment.ID]; frozen.LegacyImage || frozen.Kind != attachment.Kind || !bytes.Equal(frozen.Data, attachment.Data) {
		t.Fatalf("frozen attachment = %+v", frozen)
	}
	child := domain.Run{ID: "run-s3-freeze-child", Status: "queued", ExecutionContext: domain.TelemetryContext{
		IssueID: issue.ID, ProjectID: issue.ProjectID, ParentRunID: run.ID,
	}}
	if err := store.PutRun(child); err != nil {
		t.Fatalf("PutRun child: %v", err)
	}
	if inherited, err := store.RunIssueAsset(child.ID, image.ID, true); err != nil || !bytes.Equal(inherited.Data, data) {
		t.Fatalf("child frozen image = %+v err %v", inherited, err)
	}

	missingIssue := domain.Issue{ID: "issue-run-assets-missing", ProjectID: "platform", Title: "Missing"}
	missingImage := IssueImage{ID: "image-run-assets-missing", Name: "gone.png", MediaType: "image/png", Data: data}
	if err := store.CreateIssueWithImages(missingIssue, []IssueImage{missingImage}); err != nil {
		t.Fatal(err)
	}
	if err := objects.Delete(context.Background(), "issues/"+missingIssue.ID+"/"+missingImage.ID); err != nil {
		t.Fatal(err)
	}
	missingRun := domain.Run{ID: "run-s3-missing-image", Status: "queued", ExecutionContext: domain.TelemetryContext{IssueID: missingIssue.ID, ProjectID: missingIssue.ProjectID}}
	if err := store.PutRun(missingRun); err == nil {
		t.Fatal("PutRun froze a missing object")
	}
	if assets, err := store.RunIssueAssets(missingRun.ID); err != nil || len(assets) != 0 {
		t.Fatalf("failed run froze assets: %+v err %v", assets, err)
	}
}

func TestIssueAttachmentsLifecycleAndLimits(t *testing.T) {
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)

	// Atomic rollback on duplicate attachment ID.
	badIssue := domain.Issue{ID: "issue-att-rollback", ProjectID: "platform", Title: "Rollback"}
	dup := IssueAttachment{ID: "dup-id", Name: "proto.html", Kind: IssueAttachmentKindHTML, MediaType: "text/html; charset=utf-8", Size: 6, Data: []byte("<h1>Hi</h1>")}
	if err := store.CreateIssueWithAssets(badIssue, nil, []IssueAttachment{dup, dup}); err == nil {
		t.Fatal("expected duplicate attachment error")
	}
	if _, ok := store.Issue(badIssue.ID); ok {
		t.Fatal("issue row was not rolled back")
	}
	if items, err := store.IssueAttachments(badIssue.ID); err != nil || len(items) != 0 {
		t.Fatalf("attachments not rolled back: %v %v", items, err)
	}

	// Create issue with image + markdown + html + general file attachments.
	issue := domain.Issue{ID: "issue-att-1", ProjectID: "platform", Title: "Rich Requirement"}
	img := IssueImage{ID: "img-att-1", Name: "mock.png", MediaType: "image/png", Data: []byte("\x89PNG\r\n\x1a\n")}
	md := IssueAttachment{ID: "att-md", Name: "spec.md", Kind: IssueAttachmentKindMarkdown, MediaType: "text/markdown; charset=utf-8", Data: []byte("# Spec\n\nDetails")}
	html := IssueAttachment{ID: "att-html", Name: "proto.html", Kind: IssueAttachmentKindHTML, MediaType: "text/html; charset=utf-8", Data: []byte("<!doctype html><h1>Proto</h1>")}
	if err := store.CreateIssueWithAssets(issue, []IssueImage{img}, []IssueAttachment{md, html}); err != nil {
		t.Fatalf("CreateIssueWithAssets: %v", err)
	}
	imgsWithData, err := store.IssueImagesWithData(issue.ID)
	if err != nil || len(imgsWithData) != 1 || !bytes.Equal(imgsWithData[0].Data, img.Data) {
		t.Fatalf("IssueImagesWithData: %v %+v", err, imgsWithData)
	}
	if emptyAdd, err := store.AddIssueAttachments(issue.ID, nil, 10, 1024); err != nil || len(emptyAdd) != 0 {
		t.Fatalf("AddIssueAttachments(nil): %v %+v", err, emptyAdd)
	}

	meta, err := store.IssueAttachments(issue.ID)
	if err != nil || len(meta) != 2 {
		t.Fatalf("IssueAttachments: %v %v", meta, err)
	}
	if meta[0].ID != "att-md" || meta[0].Kind != IssueAttachmentKindMarkdown || meta[0].Size != int64(len(md.Data)) || len(meta[0].Data) != 0 {
		t.Fatalf("unexpected md metadata: %+v", meta[0])
	}
	if meta[1].ID != "att-html" || meta[1].Kind != IssueAttachmentKindHTML || len(meta[1].Data) != 0 {
		t.Fatalf("unexpected html metadata: %+v", meta[1])
	}

	full, err := store.IssueAttachment(issue.ID, "att-html")
	if err != nil || !bytes.Equal(full.Data, html.Data) {
		t.Fatalf("IssueAttachment: %v %q", err, full.Data)
	}

	// AddIssueAttachments enforces count and total byte limits.
	pdf := IssueAttachment{ID: "att-pdf", Name: "guide.pdf", Kind: IssueAttachmentKindFile, MediaType: "application/pdf", Data: []byte("%PDF-1.4")}
	if _, err := store.AddIssueAttachments(issue.ID, []IssueAttachment{pdf}, 2, 1024); !errors.Is(err, ErrIssueAttachmentCountLimit) {
		t.Fatalf("expected count limit error, got %v", err)
	}
	if _, err := store.AddIssueAttachments(issue.ID, []IssueAttachment{pdf}, 10, 10); !errors.Is(err, ErrIssueAttachmentTotalLimit) {
		t.Fatalf("expected total limit error, got %v", err)
	}
	added, err := store.AddIssueAttachments(issue.ID, []IssueAttachment{pdf}, 10, 1024)
	if err != nil || len(added) != 1 || added[0].ID != "att-pdf" {
		t.Fatalf("AddIssueAttachments: %v %+v", err, added)
	}

	// PutIssueWithCopiedImages also copies attachments to tracker issue.
	copied := issue
	copied.ID = "tapd-issue-att-1"
	if err := store.PutIssueWithCopiedImages(copied, issue.ID); err != nil {
		t.Fatalf("PutIssueWithCopiedImages: %v", err)
	}
	copiedAtts, err := store.IssueAttachments(copied.ID)
	if err != nil || len(copiedAtts) != 3 {
		t.Fatalf("expected 3 copied attachments, got %v %v", copiedAtts, err)
	}

	// Delete one attachment.
	deleted, err := store.DeleteIssueAttachment(issue.ID, "att-pdf")
	if err != nil || !deleted {
		t.Fatalf("DeleteIssueAttachment: %v %v", deleted, err)
	}
	deletedAgain, err := store.DeleteIssueAttachment(issue.ID, "att-pdf")
	if err != nil || deletedAgain {
		t.Fatalf("expected false on second delete, got %v %v", deletedAgain, err)
	}

	// DeleteIssue removes remaining attachments on original issue, while copied issue keeps its own.
	if err := store.DeleteIssue(issue.ID); err != nil {
		t.Fatalf("DeleteIssue: %v", err)
	}
	if left, err := store.IssueAttachments(issue.ID); err != nil || len(left) != 0 {
		t.Fatalf("expected 0 attachments after delete, got %v %v", left, err)
	}
	if still, err := store.IssueAttachmentsWithData(copied.ID); err != nil || len(still) != 3 {
		t.Fatalf("copied issue lost attachments: %v %v", still, err)
	}
}
