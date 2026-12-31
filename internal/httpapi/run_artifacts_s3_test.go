package httpapi

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
	"agentflow/internal/tracker"
)

func TestRunnerInputFileStreamsArtifactFromObjectStore(t *testing.T) {
	objects := objectstore.NewMemoryStore()
	objectstore.Configure(objectstore.Settings{Store: objects})
	t.Cleanup(func() { objectstore.Configure(objectstore.Settings{}) })

	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	eng := engine.New(store, runtime.NewManager(filepath.Join(t.TempDir(), "workspaces")))
	handler := New(store, eng, tracker.NewService(), "", "")
	runnerID, session := registerTestRunner(t, handler)

	content := strings.Repeat("x", domain.MaxInlineRunnerArtifactBytes+123)
	const runID = "runner-input-run"
	run := domain.Run{
		ID: runID, Status: "succeeded", Nodes: map[string]*domain.NodeRun{},
		Artifacts: []domain.Artifact{{ID: "big-art", Name: "big.md", Path: "big.md", Content: content}},
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	var blobID string
	if err := store.DB.Table("run_artifacts").Where("run_id = ? AND id = ?", runID, "big-art").Pluck("blob_id", &blobID).Error; err != nil {
		t.Fatal(err)
	}
	key, err := objectstore.Key("artifacts", runID, blobID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := objects.Head(t.Context(), key); err != nil {
		t.Fatalf("artifact was not stored in the object store: %v", err)
	}

	leaseUntil := time.Now().UTC().Add(time.Minute)
	task := domain.RunnerTask{
		ID: "input-file-task", RunID: runID, RunnerID: runnerID, Provider: "mock",
		Status: domain.RunnerTaskRunning, LeaseOwner: runnerID, LeaseUntil: &leaseUntil,
		Invocation: &domain.RunnerInvocation{
			ArtifactTransfer: true,
			Inputs:           []domain.RunnerInputFile{{Path: "big.md", ArtifactID: "big-art"}},
		},
	}
	if err := store.PutRunnerTask(task); err != nil {
		t.Fatal(err)
	}
	rec := requestWithHeaders(t, handler, http.MethodGet, "/api/runners/tasks/"+task.ID+"/input-file?path=big.md", nil,
		map[string]string{"Authorization": "Bearer " + session})
	if rec.Code != http.StatusOK {
		t.Fatalf("input file: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec.Body.String() != content {
		t.Fatalf("input file returned %d bytes, want %d", rec.Body.Len(), len(content))
	}
}
