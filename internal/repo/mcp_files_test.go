package repo

import (
	"context"
	"errors"
	"testing"
	"time"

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

func TestMCPFilesCloneCopiesSeparateObjects(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	objects := enableRepoObjectStorage(t)
	ctx := context.Background()
	if err := s.PutMCPServer(domain.MCPServerDefinition{
		ID: "clone-src", Name: "Clone source", Scope: "project", ProjectID: "source",
		Transport: "stdio", Command: "start",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMCPFiles("clone-src", []SkillFileInput{{Path: "bin/start", Content: []byte("start"), Mode: 0o755}}); err != nil {
		t.Fatal(err)
	}
	source, _ := s.MCPServer("clone-src")
	target := source
	target.ID, target.ProjectID, target.Name = "clone-dst", "target", "Clone target"
	if _, err := s.SaveMCPServers(MCPServerChange{Definition: target, CopyFilesFrom: &source}); err != nil {
		t.Fatal(err)
	}
	srcRows, dstRows := mcpFileRows(t, s, "clone-src"), mcpFileRows(t, s, "clone-dst")
	if len(srcRows) != 1 || len(dstRows) != 1 {
		t.Fatalf("src=%#v dst=%#v", srcRows, dstRows)
	}
	wantKey := "loopforge/mcp/clone-dst/" + dstRows[0].SHA256 + "/bin/start"
	if dstRows[0].StorageKey != wantKey || dstRows[0].StorageKey == srcRows[0].StorageKey || len(dstRows[0].Content) != 0 {
		t.Fatalf("cloned row=%#v source row=%#v", dstRows[0], srcRows[0])
	}
	if got, ok := s.MCPFileContent("clone-dst", "bin/start"); !ok || string(got) != "start" {
		t.Fatalf("cloned content=%q ok=%v", got, ok)
	}
	if err := s.DeleteMCPServer("clone-src"); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(ctx, dstRows[0].StorageKey); err != nil {
		t.Fatalf("deleting source removed cloned object: %v", err)
	}
}

func TestMCPFilesCloneFailureCleansUploadedObjects(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	objects := enableRepoObjectStorage(t)
	ctx := context.Background()
	if err := s.PutMCPServer(domain.MCPServerDefinition{
		ID: "fail-src", Name: "Fail source", Scope: "project", ProjectID: "source",
		Transport: "stdio", Command: "start",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMCPFiles("fail-src", []SkillFileInput{{Path: "a.py", Content: []byte("a")}}); err != nil {
		t.Fatal(err)
	}
	source, _ := s.MCPServer("fail-src")
	target := source
	target.ID, target.ProjectID, target.Name = "fail-dst", "target", "Fail target"
	target.FileRefs = append(append([]domain.MCPFileRef{}, source.FileRefs...), domain.MCPFileRef{Path: "missing.py"})
	if _, err := s.SaveMCPServers(MCPServerChange{Definition: target, CopyFilesFrom: &source}); err == nil {
		t.Fatal("expected missing file rejection")
	}
	if _, ok := s.MCPServer("fail-dst"); ok {
		t.Fatal("failed clone left the target MCP definition")
	}
	key := "loopforge/mcp/fail-dst/" + shaHex([]byte("a")) + "/a.py"
	if _, err := objects.Head(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("failed clone left uploaded object: %v", err)
	}
}

func TestConcurrentMCPFileFailureKeepsCommittedObject(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	putTestMCPServer(t, s, "race-mcp")
	objects := newBlockingFirstPutStore()
	objectstore.Configure(objectstore.Settings{Store: objects, Prefix: "loopforge/"})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	for _, statement := range []string{
		"CREATE TABLE mcp_save_guard (id INTEGER)",
		"CREATE TRIGGER mark_mcp_save AFTER INSERT ON mcp_files BEGIN INSERT INTO mcp_save_guard (id) VALUES (1); END",
		"CREATE TRIGGER fail_next_mcp_save BEFORE INSERT ON mcp_files WHEN (SELECT COUNT(*) FROM mcp_save_guard) > 0 BEGIN SELECT RAISE(ABORT, 'boom'); END",
	} {
		if err := s.DB.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	files := []SkillFileInput{{Path: "new.py", Content: []byte("same")}}

	loser := make(chan error, 1)
	go func() { loser <- s.PutMCPFiles("race-mcp", files) }()
	<-objects.entered
	winner := make(chan error, 1)
	go func() { winner <- s.PutMCPFiles("race-mcp", files) }()
	var winnerErr error
	winnerDone := false
	select {
	case winnerErr = <-winner:
		winnerDone = true
	case <-time.After(300 * time.Millisecond):
	}
	close(objects.release)
	loserErr := <-loser
	if !winnerDone {
		winnerErr = <-winner
	}
	if loserErr != nil && winnerErr != nil {
		t.Fatalf("both concurrent saves failed: loser=%v winner=%v", loserErr, winnerErr)
	}
	if content, ok := s.MCPFileContent("race-mcp", "new.py"); !ok || string(content) != "same" {
		t.Fatalf("committed MCP file unreadable: %q ok=%v (loser=%v winner=%v)", content, ok, loserErr, winnerErr)
	}
	key := "loopforge/mcp/race-mcp/" + shaHex([]byte("same")) + "/new.py"
	if _, err := objects.Head(context.Background(), key); err != nil {
		t.Fatalf("committed MCP object missing after failed save cleanup: %v", err)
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
