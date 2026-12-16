package repo

import (
	"context"
	"errors"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
)

func TestMCPFilesRoundTripRefreshesManifestAndDelete(t *testing.T) {
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	server := domain.MCPServerDefinition{ID: "custom", Name: "Custom", Transport: "stdio", Command: "python3"}
	if err := store.PutMCPServer(server); err != nil {
		t.Fatal(err)
	}
	if err := store.PutMCPFiles(server.ID, []SkillFileInput{{Path: "server.py", Content: []byte("print('ok')\n"), Mode: 0o755}, {Path: "pkg/data.txt", Content: []byte("data")}}); err != nil {
		t.Fatal(err)
	}
	stored, _ := store.MCPServer(server.ID)
	if len(stored.FileRefs) != 2 {
		t.Fatalf("fileRefs=%#v", stored.FileRefs)
	}
	if got, ok := store.MCPFileContent(server.ID, "server.py"); !ok || string(got) != "print('ok')\n" {
		t.Fatalf("content=%q ok=%v", got, ok)
	}
	stored.Description = "definition update"
	stored.FileRefs = nil
	if err := store.PutMCPServer(stored); err != nil {
		t.Fatal(err)
	}
	stored, _ = store.MCPServer(server.ID)
	if len(stored.FileRefs) != 2 {
		t.Fatalf("definition update erased fileRefs: %#v", stored.FileRefs)
	}
	if err := store.DeleteMCPFile(server.ID, "pkg/data.txt"); err != nil {
		t.Fatal(err)
	}
	stored, _ = store.MCPServer(server.ID)
	if len(stored.FileRefs) != 1 || stored.FileRefs[0].Path != "server.py" {
		t.Fatalf("fileRefs after delete=%#v", stored.FileRefs)
	}
	if err := store.DeleteMCPServer(server.ID); err != nil {
		t.Fatal(err)
	}
	if refs := store.MCPFileRefs(server.ID); len(refs) != 0 {
		t.Fatalf("orphan refs=%#v", refs)
	}
}

func putTestMCPServer(t *testing.T, s *Store, id string) {
	t.Helper()
	if err := s.PutMCPServer(domain.MCPServerDefinition{ID: id, Name: "MCP " + id, Transport: "stdio", Command: "python3"}); err != nil {
		t.Fatal(err)
	}
}

func mcpFileRows(t *testing.T, s *Store, mcpID string) []mcpFileRow {
	t.Helper()
	var rows []mcpFileRow
	if err := s.DB.Where("mcp_id = ?", mcpID).Order("path").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestMCPFilesUseObjectStorageAndFallback(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestMCPServer(t, s, "s3-mcp")
	objects := enableRepoObjectStorage(t)
	ctx := context.Background()

	if err := s.PutMCPFiles("s3-mcp", []SkillFileInput{
		{Path: "src/server.py", Content: []byte("print('ok')\n"), Mode: 0o755},
		{Path: "pkg/data.txt", Content: []byte("data")},
	}); err != nil {
		t.Fatal(err)
	}
	rows := mcpFileRows(t, s, "s3-mcp")
	if len(rows) != 2 {
		t.Fatalf("rows=%#v", rows)
	}
	for _, row := range rows {
		wantKey := "loopforge/mcp/s3-mcp/" + row.SHA256 + "/" + row.Path
		if row.StorageKey != wantKey {
			t.Fatalf("storage key=%q want %q", row.StorageKey, wantKey)
		}
		if len(row.Content) != 0 {
			t.Fatalf("row %s still carries DB content", row.Path)
		}
		head, err := objects.Head(ctx, row.StorageKey)
		if err != nil || head.Size != row.Size || head.SHA256 != row.SHA256 {
			t.Fatalf("object metadata %#v err=%v row=%#v", head, err, row)
		}
	}
	if content, ok := s.MCPFileContent("s3-mcp", "src/server.py"); !ok || string(content) != "print('ok')\n" {
		t.Fatalf("single load=%q %v", content, ok)
	}
	if got := s.MCPFileContents("s3-mcp"); len(got) != 2 || string(got["pkg/data.txt"]) != "data" {
		t.Fatalf("batch load=%#v", got)
	}

	legacy := []byte("legacy")
	if err := s.DB.Create(&mcpFileRow{
		MCPID: "s3-mcp", Path: "legacy.txt", Content: legacy,
		Size: int64(len(legacy)), SHA256: shaHex(legacy), UnixMode: 0o644,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if content, ok := s.MCPFileContent("s3-mcp", "legacy.txt"); !ok || string(content) != "legacy" {
		t.Fatalf("legacy content=%q ok=%v", content, ok)
	}
}

func TestMCPObjectsRemovedOnReplaceAndDelete(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestMCPServer(t, s, "s3-mcp-mut")
	objects := enableRepoObjectStorage(t)
	ctx := context.Background()

	if err := s.PutMCPFiles("s3-mcp-mut", []SkillFileInput{
		{Path: "a.py", Content: []byte("a")},
		{Path: "b.py", Content: []byte("b")},
	}); err != nil {
		t.Fatal(err)
	}
	keyA := "loopforge/mcp/s3-mcp-mut/" + shaHex([]byte("a")) + "/a.py"
	keyB := "loopforge/mcp/s3-mcp-mut/" + shaHex([]byte("b")) + "/b.py"
	for _, key := range []string{keyA, keyB} {
		if _, err := objects.Head(ctx, key); err != nil {
			t.Fatalf("object %s missing: %v", key, err)
		}
	}

	if err := s.PutMCPFiles("s3-mcp-mut", []SkillFileInput{{Path: "c.py", Content: []byte("c")}}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{keyA, keyB} {
		if _, err := objects.Head(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("replaced object %s still exists: %v", key, err)
		}
	}
	keyC := "loopforge/mcp/s3-mcp-mut/" + shaHex([]byte("c")) + "/c.py"
	if _, err := objects.Head(ctx, keyC); err != nil {
		t.Fatalf("new object missing: %v", err)
	}

	if err := s.DeleteMCPFile("s3-mcp-mut", "c.py"); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(ctx, keyC); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("deleted file object still exists: %v", err)
	}

	if err := s.PutMCPFiles("s3-mcp-mut", []SkillFileInput{{Path: "left.py", Content: []byte("l")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMCPServer("s3-mcp-mut"); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(ctx, "loopforge/mcp/s3-mcp-mut/"+shaHex([]byte("l"))+"/left.py"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("DeleteMCPServer left an object: %v", err)
	}
}

func TestMCPTransactionFailureLeavesNoNewObjects(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	objects := enableRepoObjectStorage(t)

	err = s.PutMCPFiles("ghost", []SkillFileInput{{Path: "a.py", Content: []byte("x")}})
	if err == nil {
		t.Fatal("expected missing MCP rejection")
	}
	if _, err := objects.Head(context.Background(), "loopforge/mcp/ghost/"+shaHex([]byte("x"))+"/a.py"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("failed transaction left an object: %v", err)
	}

	putTestMCPServer(t, s, "mcp-tx")
	if err := s.PutMCPFiles("mcp-tx", []SkillFileInput{{Path: "old.py", Content: []byte("old")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.Exec("CREATE TRIGGER fail_mcp_file_insert BEFORE INSERT ON mcp_files BEGIN SELECT RAISE(ABORT, 'boom'); END").Error; err != nil {
		t.Fatal(err)
	}
	oldKey := "loopforge/mcp/mcp-tx/" + shaHex([]byte("old")) + "/old.py"
	err = s.PutMCPFiles("mcp-tx", []SkillFileInput{{Path: "old.py", Content: []byte("replacement")}})
	if err == nil {
		t.Fatal("expected same-path transaction failure")
	}
	if _, err := objects.Head(context.Background(), oldKey); err != nil {
		t.Fatalf("same-path failure removed the old object: %v", err)
	}
	newKey := "loopforge/mcp/mcp-tx/" + shaHex([]byte("replacement")) + "/old.py"
	if _, err := objects.Head(context.Background(), newKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("same-path failure left a new object: %v", err)
	}
	if content, ok := s.MCPFileContent("mcp-tx", "old.py"); !ok || string(content) != "old" {
		t.Fatalf("old content after failed replace=%q ok=%v", content, ok)
	}
}
