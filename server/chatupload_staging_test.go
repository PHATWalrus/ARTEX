package server

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
)

func TestAdoptStagedTaskUploadsSandbox(t *testing.T) {
	g := newGateServer(t)
	agent.SetSandboxExecutor(&agent.SandboxExecutor{Mode: sandbox.ModeRequired})
	t.Cleanup(func() { agent.SetSandboxExecutor(nil) })

	draftID := "draft-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	stagedDir := filepath.Join(g.m.dir, "drafts", draftID, "uploads")
	if err := os.MkdirAll(stagedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	zipAbs := filepath.Join(stagedDir, "app (v2).zip")
	if err := os.WriteFile(zipAbs, []byte("PK-TEST-ZIP"), 0o644); err != nil {
		t.Fatal(err)
	}

	desc := "[Uploaded Files (Absolute Paths)] worker can open them by path with Read/Bash:\n- " + zipAbs + " (11 B)"
	goal := "Audit " + zipAbs
	task, err := g.m.CreateTaskWithOptions(desc, goal, db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("CreateTaskWithOptions: %v", err)
	}
	tid, _ := strconv.ParseInt(task.ID, 10, 64)
	t.Cleanup(func() { _ = g.m.pg.DeleteTask(tid) })

	s := &Server{m: g.m}
	newDesc, newGoal := s.adoptStagedTaskUploads(task, desc, goal)

	wantContainerPath := "/workspace/main/uploads/app (v2).zip"
	if !strings.Contains(newDesc, wantContainerPath) || strings.Contains(newDesc, "/drafts/") {
		t.Fatalf("unexpected rewritten description: %q", newDesc)
	}
	if newGoal != "Audit "+wantContainerPath {
		t.Fatalf("unexpected rewritten goal: %q", newGoal)
	}
	if _, err := os.Stat(zipAbs); !os.IsNotExist(err) {
		t.Fatalf("staged file still present after adoption: err=%v", err)
	}
	movedPath := filepath.Join(g.m.dir, "tasks", task.ID, "main", "uploads", "app (v2).zip")
	gotBytes, err := os.ReadFile(movedPath)
	if err != nil || string(gotBytes) != "PK-TEST-ZIP" {
		t.Fatalf("adopted upload content = %q err=%v", gotBytes, err)
	}
	pgTask, err := g.m.pg.GetTask(tid)
	if err != nil || pgTask == nil {
		t.Fatalf("GetTask: %v %v", pgTask, err)
	}
	if pgTask.Description != newDesc || pgTask.Goal != newGoal {
		t.Fatalf("PG task not updated: desc=%q goal=%q", pgTask.Description, pgTask.Goal)
	}
}

func TestAdoptStagedTaskUploadsIgnoresSymlink(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	secret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	draftDir := filepath.Join(workDir, "drafts", "symdraft")
	if err := os.MkdirAll(draftDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(draftDir, "uploads")); err != nil {
		t.Fatal(err)
	}

	s := &Server{m: &Manager{dir: workDir}}
	desc := "- " + filepath.Join(draftDir, "uploads", "secret.txt")
	newDesc, newGoal := s.adoptStagedTaskUploads(&Task{ID: "42"}, desc, "goal")
	if newDesc != desc || newGoal != "goal" {
		t.Fatalf("symlinked draft uploads altered description/goal: %q / %q", newDesc, newGoal)
	}
	if raw, err := os.ReadFile(secret); err != nil || string(raw) != "SECRET" {
		t.Fatalf("outside secret modified or missing: %q err=%v", raw, err)
	}
}

func TestComposeAgentMessageSandboxMapping(t *testing.T) {
	workDir := t.TempDir()
	agent.SetSandboxExecutor(&agent.SandboxExecutor{Mode: sandbox.ModeRequired})
	t.Cleanup(func() { agent.SetSandboxExecutor(nil) })

	taskMain := filepath.Join(workDir, "tasks", "7", "main")
	taskMsg := composeAgentMessage("inspect", []chatAttachment{{Name: "a.zip", Path: "uploads/a.zip", Size: 1024}}, workDir, taskMain)
	if !strings.Contains(taskMsg, "/workspace/main/uploads/a.zip") || strings.Contains(taskMsg, workDir) {
		t.Fatalf("task attachment path not mapped to /workspace/main: %q", taskMsg)
	}

	sessionDir := filepath.Join(workDir, "sessions", "conv-9")
	sessionMsg := composeAgentMessage("inspect", []chatAttachment{{Name: "b.txt", Path: "uploads/b.txt", Size: 512}}, workDir, sessionDir)
	wantSessionPath := filepath.Join(sessionDir, "uploads", "b.txt")
	if !strings.Contains(sessionMsg, wantSessionPath) {
		t.Fatalf("session attachment path mutated unexpectedly: %q (want %q)", sessionMsg, wantSessionPath)
	}
}
