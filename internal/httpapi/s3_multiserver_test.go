package httpapi

import (
	"fmt"
	"net/http"
	"sync"
	"testing"

	"agentflow/internal/domain"
)

// s3MultiServerFixture 在同一 repo 与对象存储上模拟两个 API 实例。
func s3MultiServerFixture(t *testing.T) (first, second *assistantHandlers, owner domain.User) {
	t.Helper()
	first, owner = workbenchFixture(t)
	second = &assistantHandlers{deps: first.deps, titleSummary: first.titleSummary}
	return first, second, owner
}

func TestS3MultiServerAttachmentSharedAcrossInstances(t *testing.T) {
	first, second, owner := s3MultiServerFixture(t)
	enableS3WorkbenchAttachments(t, first.repo)

	data := []byte("uploaded through the first instance")
	rec, saved := uploadWorkbenchFile(t, first, owner, "workbench", "shared.txt", data)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first instance upload status=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = downloadWorkbenchFile(t, second, owner, saved.ID, "")
	if rec.Code != http.StatusOK || rec.Body.String() != string(data) {
		t.Fatalf("second instance download status=%d body=%q", rec.Code, rec.Body.String())
	}

	// 附件删除走应用自身的删除路径，随后两个实例都必须立即看不到对象。
	if !removeWorkbenchAttachment(owner.ID, saved.ID) {
		t.Fatal("remove attachment reported no change")
	}
	for name, h := range map[string]*assistantHandlers{"first": first, "second": second} {
		if rec := downloadWorkbenchFile(t, h, owner, saved.ID, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("%s instance download after delete status=%d body=%q", name, rec.Code, rec.Body.String())
		}
	}
}

func TestS3MultiServerConcurrentUploadsHaveUniqueIDs(t *testing.T) {
	first, second, owner := s3MultiServerFixture(t)
	enableS3WorkbenchAttachments(t, first.repo)

	const uploads = 12
	instances := []*assistantHandlers{first, second}
	ids := make([]string, uploads)
	codes := make([]int, uploads)

	var wg sync.WaitGroup
	for i := 0; i < uploads; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec, saved := uploadWorkbenchFile(t, instances[i%2], owner, "workbench", fmt.Sprintf("file-%d.txt", i), []byte(fmt.Sprintf("payload-%d", i)))
			codes[i], ids[i] = rec.Code, saved.ID
		}(i)
	}
	wg.Wait()

	seen := make(map[string]bool, uploads)
	for i, id := range ids {
		if codes[i] != http.StatusCreated || id == "" {
			t.Fatalf("upload %d status=%d id=%q", i, codes[i], id)
		}
		if seen[id] {
			t.Fatalf("duplicate attachment id %q", id)
		}
		seen[id] = true
	}
	for i, id := range ids {
		rec := downloadWorkbenchFile(t, instances[(i+1)%2], owner, id, "")
		if want := fmt.Sprintf("payload-%d", i); rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Fatalf("peer download of upload %d status=%d body=%q", i, rec.Code, rec.Body.String())
		}
	}
}
