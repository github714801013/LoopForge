package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/objectstore"
)

func putTestSkill(t *testing.T, s *Store, id string) {
	t.Helper()
	if err := s.PutSkill(domain.SkillDefinition{ID: id, Name: "Skill " + id, ProjectID: "platform", Content: "# " + id}); err != nil {
		t.Fatal(err)
	}
}

func TestSkillSnapshotRejectsStaleUpdate(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	const id = "snapshot-skill"
	if err := s.CreateSkill(domain.SkillDefinition{ID: id, Name: "Notes", ProjectID: "one", Content: "original"}); err != nil {
		t.Fatal(err)
	}
	previous, ok := s.Skill(id)
	if !ok {
		t.Fatal("skill not stored")
	}
	current := previous
	current.ProjectID = "two"
	if err := s.PutSkill(current); err != nil {
		t.Fatal(err)
	}
	files := []SkillFileInput{{Path: "SKILL.md", Content: []byte("updated")}}
	if err := s.PutSkillSnapshot(previous, files, false); !errors.Is(err, ErrSkillChanged) {
		t.Fatalf("stale update = %v, want ErrSkillChanged", err)
	}
	saved, _ := s.Skill(id)
	content, _ := s.SkillFileContent(id, "SKILL.md")
	if saved.ProjectID != current.ProjectID || string(content) != "original" {
		t.Fatalf("stale update changed project or content: %q, %q", saved.ProjectID, content)
	}
}

func TestSkillFilesRoundTripAndManifest(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestSkill(t, s, "bin-skill")

	if err := s.PutSkillFiles("bin-skill", []SkillFileInput{
		{Path: "assets/logo.png", Content: []byte{0x89, 0x50, 0x4e, 0x47}, Mode: 0o644},
		{Path: "scripts/run.sh", Content: []byte("#!/bin/sh\n"), Mode: 0o755},
	}); err != nil {
		t.Fatal(err)
	}

	refs := s.SkillFileRefs("bin-skill")
	if len(refs) != 2 || refs[0].Path != "assets/logo.png" || refs[1].Path != "scripts/run.sh" {
		t.Fatalf("unexpected refs: %#v", refs)
	}
	if refs[1].Mode != 0o755 || refs[0].Size != 4 {
		t.Fatalf("unexpected ref metadata: %#v", refs)
	}

	// The payload manifest must mirror the table rows.
	skill, ok := s.Skill("bin-skill")
	if !ok || len(skill.FileRefs) != 2 {
		t.Fatalf("payload manifest not refreshed: %#v", skill)
	}

	contents := s.SkillFileContents("bin-skill")
	if len(contents) != 2 || string(contents["scripts/run.sh"]) != "#!/bin/sh\n" {
		t.Fatalf("unexpected contents: %#v", contents)
	}
	if content, ok := s.SkillFileContent("bin-skill", "assets/logo.png"); !ok || len(content) != 4 {
		t.Fatalf("unexpected single-file load: %d %v", len(content), ok)
	}
	if got := s.SkillFileTotalBytes("bin-skill"); got != int64(4+len("#!/bin/sh\n")) {
		t.Fatalf("unexpected total bytes: %d", got)
	}
}

func TestSkillFileDeleteAndUpsert(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestSkill(t, s, "mut-skill")

	if err := s.PutSkillFiles("mut-skill", []SkillFileInput{{Path: "a.txt", Content: []byte("one"), Mode: 0o644}}); err != nil {
		t.Fatal(err)
	}
	// Upsert replaces content and refreshes the manifest.
	if err := s.PutSkillFiles("mut-skill", []SkillFileInput{{Path: "a.txt", Content: []byte("two"), Mode: 0o644}}); err != nil {
		t.Fatal(err)
	}
	if content, _ := s.SkillFileContent("mut-skill", "a.txt"); string(content) != "two" {
		t.Fatalf("upsert did not replace content: %q", content)
	}
	if refs := s.SkillFileRefs("mut-skill"); len(refs) != 1 {
		t.Fatalf("unexpected refs after upsert: %#v", refs)
	}

	if err := s.DeleteSkillFile("mut-skill", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if refs := s.SkillFileRefs("mut-skill"); len(refs) != 0 {
		t.Fatalf("unexpected refs after delete: %#v", refs)
	}
	if skill, _ := s.Skill("mut-skill"); len(skill.FileRefs) != 0 {
		t.Fatalf("manifest not refreshed after delete: %#v", skill.FileRefs)
	}
	if err := s.DeleteSkillFiles("mut-skill"); err != nil {
		t.Fatal(err)
	}
}

func TestSkillFilesRejectInvalidPathsAndOversize(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestSkill(t, s, "guard-skill")

	for _, input := range []SkillFileInput{
		{Path: "../escape", Content: []byte("x")},
		{Path: "/abs", Content: []byte("x")},
		{Path: "ok.txt", Content: make([]byte, domain.SkillFileMaxBytes+1)},
	} {
		if err := s.PutSkillFiles("guard-skill", []SkillFileInput{input}); err == nil {
			t.Fatalf("expected rejection for %s", input.Path)
		}
	}
	// Nothing may be written for a failed batch.
	if refs := s.SkillFileRefs("guard-skill"); len(refs) != 0 {
		t.Fatalf("partial write leaked: %#v", refs)
	}
	// Unknown skill is rejected.
	if err := s.PutSkillFiles("missing", []SkillFileInput{{Path: "a", Content: []byte("x")}}); err == nil {
		t.Fatal("expected missing skill rejection")
	}
}

func TestSkillFileModeNormalization(t *testing.T) {
	if got := domain.NormalizeSkillFileMode(0); got != 0o644 {
		t.Fatalf("zero mode should default to 0644, got %o", got)
	}
	if got := domain.NormalizeSkillFileMode(0o1777); got != 0o777 { // setuid bits outside 0777 are masked
		t.Fatalf("unexpected mask result: %o", got)
	}
	if got := domain.NormalizeSkillFileMode(0o755); got != 0o755 {
		t.Fatalf("unexpected mode: %o", got)
	}
}

// enableRepoObjectStorage 为 repo 测试配置内存对象存储，结束后恢复为未启用。
func enableRepoObjectStorage(t *testing.T) *objectstore.MemoryStore {
	t.Helper()
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects, Prefix: "loopforge/"})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	return objects
}

func skillFileRows(t *testing.T, s *Store, skillID string) []skillFileRow {
	t.Helper()
	var rows []skillFileRow
	if err := s.DB.Where("skill_id = ?", skillID).Order("path").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func shaHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestSkillFilesUseObjectStorageAndFallback(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestSkill(t, s, "s3-skill")
	objects := enableRepoObjectStorage(t)
	ctx := context.Background()

	files := []SkillFileInput{
		{Path: "assets/logo.png", Content: []byte{0x89, 0x50, 0x4e, 0x47}, Mode: 0o644},
		{Path: "scripts/run.sh", Content: []byte("#!/bin/sh\n"), Mode: 0o755},
	}
	if err := s.PutSkillFiles("s3-skill", files); err != nil {
		t.Fatal(err)
	}

	rows := skillFileRows(t, s, "s3-skill")
	if len(rows) != 2 {
		t.Fatalf("rows=%#v", rows)
	}
	for _, row := range rows {
		wantKey := "loopforge/skills/s3-skill/" + row.SHA256 + "/" + row.Path
		if row.StorageKey != wantKey {
			t.Fatalf("storage key=%q want %q", row.StorageKey, wantKey)
		}
		if len(row.Content) != 0 {
			t.Fatalf("row %s still carries DB content: %d bytes", row.Path, len(row.Content))
		}
		head, err := objects.Head(ctx, row.StorageKey)
		if err != nil {
			t.Fatalf("object missing for %s: %v", row.Path, err)
		}
		if head.Size != row.Size || head.SHA256 != row.SHA256 {
			t.Fatalf("object metadata %#v != row %#v", head, row)
		}
	}

	contents := s.SkillFileContents("s3-skill")
	if len(contents) != 2 || string(contents["scripts/run.sh"]) != "#!/bin/sh\n" || len(contents["assets/logo.png"]) != 4 {
		t.Fatalf("contents=%#v", contents)
	}
	if content, ok := s.SkillFileContent("s3-skill", "assets/logo.png"); !ok || len(content) != 4 {
		t.Fatalf("single load=%d %v", len(content), ok)
	}
	refs := s.SkillFileRefs("s3-skill")
	if len(refs) != 2 || refs[0].Size != 4 || refs[1].Mode != 0o755 {
		t.Fatalf("refs=%#v", refs)
	}

	// 迁移前写入的行正文仍在 content 列。
	legacy := []byte("legacy body")
	if err := s.DB.Create(&skillFileRow{
		SkillID: "s3-skill", Path: "legacy.txt", Content: legacy,
		Size: int64(len(legacy)), SHA256: shaHex(legacy), UnixMode: 0o644,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if content, ok := s.SkillFileContent("s3-skill", "legacy.txt"); !ok || string(content) != "legacy body" {
		t.Fatalf("legacy content=%q ok=%v", content, ok)
	}
	if got := s.SkillFileContents("s3-skill")["legacy.txt"]; string(got) != "legacy body" {
		t.Fatalf("legacy batch content=%q", got)
	}
}

func TestSkillObjectsRemovedOnReplaceAndDelete(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestSkill(t, s, "s3-replace")
	objects := enableRepoObjectStorage(t)
	ctx := context.Background()

	if err := s.PutSkillFiles("s3-replace", []SkillFileInput{
		{Path: "a.txt", Content: []byte("a")},
		{Path: "b.txt", Content: []byte("b")},
	}); err != nil {
		t.Fatal(err)
	}
	keyA := "loopforge/skills/s3-replace/" + shaHex([]byte("a")) + "/a.txt"
	keyB := "loopforge/skills/s3-replace/" + shaHex([]byte("b")) + "/b.txt"
	for _, key := range []string{keyA, keyB} {
		if _, err := objects.Head(ctx, key); err != nil {
			t.Fatalf("object %s missing after upload: %v", key, err)
		}
	}

	if err := s.PutSkillFiles("s3-replace", []SkillFileInput{{Path: "c.txt", Content: []byte("c")}}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{keyA, keyB} {
		if _, err := objects.Head(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("replaced object %s still exists: %v", key, err)
		}
	}
	keyC := "loopforge/skills/s3-replace/" + shaHex([]byte("c")) + "/c.txt"
	if head, err := objects.Head(ctx, keyC); err != nil || head.Size != 1 {
		t.Fatalf("new object missing: %#v %v", head, err)
	}

	if err := s.DeleteSkillFile("s3-replace", "c.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(ctx, keyC); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("deleted file object still exists: %v", err)
	}

	if err := s.PutSkillFiles("s3-replace", []SkillFileInput{
		{Path: "x.txt", Content: []byte("x")},
		{Path: "y.txt", Content: []byte("y")},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSkillFiles("s3-replace"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"loopforge/skills/s3-replace/" + shaHex([]byte("x")) + "/x.txt",
		"loopforge/skills/s3-replace/" + shaHex([]byte("y")) + "/y.txt",
	} {
		if _, err := objects.Head(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("DeleteSkillFiles left object %s: %v", key, err)
		}
	}

	if err := s.PutSkillFiles("s3-replace", []SkillFileInput{{Path: "z.txt", Content: []byte("z")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSkill("s3-replace"); err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(ctx, "loopforge/skills/s3-replace/"+shaHex([]byte("z"))+"/z.txt"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("DeleteSkill left an object: %v", err)
	}
}

func TestSkillTransactionFailureLeavesNoNewObjects(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	objects := enableRepoObjectStorage(t)
	ctx := context.Background()

	// 技能不存在，manifest 刷新会回滚上传后的事务。
	err = s.PutSkillFiles("ghost", []SkillFileInput{{Path: "a.txt", Content: []byte("x")}})
	if err == nil {
		t.Fatal("expected missing skill rejection")
	}
	if _, err := objects.Head(ctx, "loopforge/skills/ghost/"+shaHex([]byte("x"))+"/a.txt"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("failed transaction left an object: %v", err)
	}

	// create 遇到已存在的 id 必须失败，且不能动它的旧对象。
	putTestSkill(t, s, "snap-skill")
	if err := s.PutSkillFiles("snap-skill", []SkillFileInput{{Path: "old.txt", Content: []byte("old")}}); err != nil {
		t.Fatal(err)
	}
	err = s.PutSkillSnapshot(domain.SkillDefinition{ID: "snap-skill", Name: "Duplicate"}, []SkillFileInput{{Path: "new.txt", Content: []byte("new")}}, true)
	if !errors.Is(err, ErrSkillExists) {
		t.Fatalf("expected ErrSkillExists, got %v", err)
	}
	if _, err := objects.Head(ctx, "loopforge/skills/snap-skill/"+shaHex([]byte("new"))+"/new.txt"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("failed snapshot left a new object: %v", err)
	}
	oldKey := "loopforge/skills/snap-skill/" + shaHex([]byte("old")) + "/old.txt"
	if _, err := objects.Head(ctx, oldKey); err != nil {
		t.Fatalf("failed snapshot removed the old object: %v", err)
	}

	// 同路径替换在事务失败时必须保留旧对象，不留下新上传对象。
	if err := s.DB.Exec("CREATE TRIGGER fail_skill_file_insert BEFORE INSERT ON skill_files BEGIN SELECT RAISE(ABORT, 'boom'); END").Error; err != nil {
		t.Fatal(err)
	}
	err = s.PutSkillFiles("snap-skill", []SkillFileInput{{Path: "old.txt", Content: []byte("replacement")}})
	if err == nil {
		t.Fatal("expected same-path transaction failure")
	}
	if _, err := objects.Head(ctx, oldKey); err != nil {
		t.Fatalf("same-path failure removed the old object: %v", err)
	}
	newKey := "loopforge/skills/snap-skill/" + shaHex([]byte("replacement")) + "/old.txt"
	if _, err := objects.Head(ctx, newKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("same-path failure left a new object: %v", err)
	}
	if content, ok := s.SkillFileContent("snap-skill", "old.txt"); !ok || string(content) != "old" {
		t.Fatalf("old content after failed replace=%q ok=%v", content, ok)
	}
}

func TestSkillObjectReadFailures(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestSkill(t, s, "read-skill")
	objects := enableRepoObjectStorage(t)
	ctx := context.Background()
	if err := s.PutSkillFiles("read-skill", []SkillFileInput{{Path: "a.txt", Content: []byte("good")}}); err != nil {
		t.Fatal(err)
	}
	key := "loopforge/skills/read-skill/" + shaHex([]byte("good")) + "/a.txt"

	if err := objects.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if content, ok := s.SkillFileContent("read-skill", "a.txt"); ok || content != nil {
		t.Fatalf("missing object must not read empty: %q %v", content, ok)
	}
	if got := s.SkillFileContents("read-skill"); got != nil {
		t.Fatalf("batch read must fail entirely: %#v", got)
	}

	// 被篡改的对象无法通过大小/SHA 校验。
	if _, err := objects.Put(ctx, key, strings.NewReader("evil"), int64(len("evil")), ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.SkillFileContent("read-skill", "a.txt"); ok {
		t.Fatal("tampered object must not be served")
	}

	// 有 key 但对象存储未配置时必须明确读取失败。
	objectstore.Configure(objectstore.Settings{})
	if _, ok := s.SkillFileContent("read-skill", "a.txt"); ok {
		t.Fatal("storage_key without object storage must fail")
	}
}

type deleteFailStore struct {
	*objectstore.MemoryStore
}

func (deleteFailStore) Delete(context.Context, string) error { return errors.New("delete boom") }

// blockingFirstPutStore 在第一次 Put 完成写入后暂停，用于构造并发保存交错。
type blockingFirstPutStore struct {
	*objectstore.MemoryStore
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func newBlockingFirstPutStore() *blockingFirstPutStore {
	return &blockingFirstPutStore{
		MemoryStore: objectstore.NewMemoryStore(),
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
}

func (s *blockingFirstPutStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (objectstore.Object, error) {
	object, err := s.MemoryStore.Put(ctx, key, r, size, contentType)
	if err != nil {
		return object, err
	}
	blocked := false
	s.once.Do(func() { blocked = true })
	if blocked {
		close(s.entered)
		<-s.release
	}
	return object, nil
}

func TestConcurrentSkillSnapshotKeepsCommittedObject(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	putTestSkill(t, s, "race-skill")
	snapshot, ok := s.Skill("race-skill")
	if !ok {
		t.Fatal("skill not stored")
	}
	objects := newBlockingFirstPutStore()
	objectstore.Configure(objectstore.Settings{Store: objects, Prefix: "loopforge/"})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })
	files := []SkillFileInput{{Path: "new.txt", Content: []byte("same")}}

	loser := make(chan error, 1)
	go func() { loser <- s.PutSkillSnapshot(snapshot, files, false) }()
	<-objects.entered
	winner := make(chan error, 1)
	go func() { winner <- s.PutSkillSnapshot(snapshot, files, false) }()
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
	if content, ok := s.SkillFileContent("race-skill", "new.txt"); !ok || string(content) != "same" {
		t.Fatalf("committed file unreadable: %q ok=%v (loser=%v winner=%v)", content, ok, loserErr, winnerErr)
	}
	key := "loopforge/skills/race-skill/" + shaHex([]byte("same")) + "/new.txt"
	if _, err := objects.Head(context.Background(), key); err != nil {
		t.Fatalf("committed object missing after failed save cleanup: %v", err)
	}
}

func TestSkillDeleteSurvivesObjectStoreFailure(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	putTestSkill(t, s, "fail-del-skill")
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: deleteFailStore{objects}, Prefix: "loopforge/"})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })

	if err := s.PutSkillFiles("fail-del-skill", []SkillFileInput{{Path: "a.txt", Content: []byte("a")}}); err != nil {
		t.Fatal(err)
	}
	key := "loopforge/skills/fail-del-skill/" + shaHex([]byte("a")) + "/a.txt"
	if err := s.DeleteSkillFile("fail-del-skill", "a.txt"); err != nil {
		t.Fatalf("object delete failure must not block the row delete: %v", err)
	}
	if refs := s.SkillFileRefs("fail-del-skill"); len(refs) != 0 {
		t.Fatalf("row still present: %#v", refs)
	}
	if _, err := objects.Head(context.Background(), key); err != nil {
		t.Fatalf("expected the failed delete to leave the object: %v", err)
	}
}
