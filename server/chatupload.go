package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

const (
	// maxChatUpload caps the combined file data in one attachment upload.
	maxChatUpload = 512 << 20 // 512 MiB
	// Allow multipart headers and boundaries in addition to the file data.
	chatUploadMultipartOverhead = 1 << 20 // 1 MiB
	chatUploadLimitMessage      = "files exceed the 512 MiB upload limit"
	// maxUploadNameTries bounds the name-1, name-2, … search. A Stat error that
	// is not "not exist" (a component the filesystem rejects) must stop the
	// search instead of spinning.
	maxUploadNameTries = 10000
)

// safeChatID guards the {id} path segment against traversal — task ids are numeric,
// session ids are alnum/_/- ; anything with "/" or ".." is rejected.
var safeChatID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// chatAttachment is one uploaded file as the frontend + agent see it. Path is relative
// to the chat's working dir (e.g. "uploads/report.txt"), which is the agent's CWD, so
// it can Read/Bash the file directly; Name/Size drive the UI card.
type chatAttachment struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Abs is the absolute on-disk path (m.dir is already absolute). For pre-task staging
	// (scope=staging) the frontend uses it to write the prompt into the description; task/session use composeAgentMessage, which builds the path in the backend.
	Abs string `json:"abs,omitempty"`
}

// chatUpload implements method-1 file support: it saves one or more files into a chat's
// working dir under uploads/, so the agent opens them with its existing Read/Bash tools
// and the sent message carries their paths. No LLM-layer change, no multimodal.
//
// POST /api/chat/upload?scope=task|session|staging&id=<id>, multipart field "file"
// (repeatable). Returns {attachments:[{name,path,size,abs}]}. Target dir mirrors the
// agent CWD layout (the run directory is created like the agent creates it):
//
//	scope=task    → <workDir>/tasks/<id>/main/uploads/   (the main agent's run directory)
//	scope=session → <workDir>/sessions/<id>/uploads/
//	scope=staging → <workDir>/drafts/<id>/uploads/   (pre-task staging: the task has no ID yet;
//	                files land here first and the frontend writes their abs paths into the task description)
func (s *Server) chatUpload(w http.ResponseWriter, r *http.Request) {
	var sub string
	taskScoped := false
	switch r.URL.Query().Get("scope") {
	case "task":
		sub = "tasks"
		taskScoped = true
	case "session":
		sub = "sessions"
	case "staging":
		sub = "drafts"
	default:
		writeErr(w, 400, "scope must be task / session / staging")
		return
	}
	id := r.URL.Query().Get("id")
	if !safeChatID.MatchString(id) {
		writeErr(w, 400, "invalid id")
		return
	}
	base := filepath.Join(s.m.dir, sub, id) // the directory uploads/ goes in
	if taskScoped {
		t := s.m.ResolveTask(id)
		if t == nil {
			writeErr(w, 404, "task not found")
			return
		}
		if !s.engine.beginTaskOperation(id) {
			writeErr(w, http.StatusConflict, "Task is being deleted; cannot upload attachments")
			return
		}
		defer s.engine.decInflight(id)
		taskID, _ := strconv.ParseInt(t.ID, 10, 64)
		base = agent.EnsureRunDir(s.m.dir, taskID, 0)
	} else if sub == "sessions" {
		base = agent.EnsureSessionDir(s.m.dir, id)
	}
	root, err := os.OpenRoot(s.m.dir)
	if err != nil {
		writeErr(w, 500, "failed to open workspace root: "+err.Error())
		return
	}
	defer root.Close()
	relBase, err := filepath.Rel(s.m.dir, base)
	if err != nil || relBase == "." || relBase == ".." || strings.HasPrefix(relBase, ".."+string(filepath.Separator)) || filepath.IsAbs(relBase) {
		writeErr(w, 500, "invalid upload base directory")
		return
	}
	relDir := filepath.Join(relBase, "uploads")
	if err := ensureRootRealDir(root, relDir, 0o755); err != nil {
		writeErr(w, 500, "failed to create directory: "+err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatUpload+chatUploadMultipartOverhead)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var sizeErr *http.MaxBytesError
		if errors.As(err, &sizeErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, chatUploadLimitMessage)
			return
		}
		writeErr(w, 400, "failed to parse the upload: "+err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "missing upload file (form field file)")
		return
	}
	var totalSize int64
	for _, hdr := range files {
		totalSize += hdr.Size
	}
	if totalSize > maxChatUpload {
		writeErr(w, http.StatusRequestEntityTooLarge, chatUploadLimitMessage)
		return
	}
	out := make([]chatAttachment, 0, len(files))
	for _, hdr := range files {
		name := filepath.Base(hdr.Filename) // strip any path component
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}
		finalName, err := saveRootChatUpload(root, relDir, name, hdr)
		if err != nil {
			writeErr(w, 500, "Save failed: "+err.Error())
			return
		}
		abs := agent.TaskWorkspaceContainerPath(s.m.dir, filepath.Join(base, "uploads", finalName))
		out = append(out, chatAttachment{Name: finalName, Path: "uploads/" + finalName, Size: hdr.Size, Abs: abs})
	}
	writeJSON(w, 200, map[string]any{"attachments": out})
}

// composeAgentMessage appends an attachment manifest using the agent-visible
// workspace path: in ARTEX_SANDBOX=required mode, task uploads under
// <workDir>/tasks/<id>/main/uploads/... are mounted at /workspace/main/uploads/...
// inside worker containers.
func composeAgentMessage(msg string, atts []chatAttachment, workDir, baseDir string) string {
	if len(atts) == 0 {
		return msg
	}
	var b strings.Builder
	b.WriteString(msg)
	b.WriteString("\n\n[User-uploaded attachments] (absolute paths; use Read/Bash to view them):")
	for _, a := range atts {
		p := agent.TaskWorkspaceContainerPath(workDir, filepath.Join(baseDir, a.Path))
		fmt.Fprintf(&b, "\n- %s (%s)", p, humanBytes(a.Size))
	}
	return b.String()
}

// adoptStagedTaskUploads moves any pre-task staged uploads (<workDir>/drafts/<id>/uploads/<name>)
// referenced in description or goal into the newly created task's workspace
// (<workDir>/tasks/<taskID>/main/uploads/<name>), then rewrites those references
// to the agent-visible path (/workspace/main/uploads/<name> in sandbox mode, or
// <mainDir>/uploads/<name> locally) before launchTask seeds the origin fact.
func (s *Server) adoptStagedTaskUploads(t *Task, description, goal string) (string, string) {
	if t == nil || strings.TrimSpace(s.m.dir) == "" {
		return description, goal
	}
	taskNum, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || taskNum <= 0 {
		return description, goal
	}
	workDirs := []string{filepath.Clean(s.m.dir)}
	if realDir, err := filepath.EvalSymlinks(s.m.dir); err == nil {
		if cleanReal := filepath.Clean(realDir); cleanReal != workDirs[0] {
			workDirs = append(workDirs, cleanReal)
		}
	}
	root, err := os.OpenRoot(s.m.dir)
	if err != nil {
		return description, goal
	}
	defer root.Close()
	if !rootRealDir(root, "drafts") {
		return description, goal
	}

	combined := description + "\n" + goal
	type stagedRef struct {
		oldAbs   string
		draftID  string
		fileName string
	}
	var refs []stagedRef
	seenOld := map[string]bool{}
	seenDraftIDs := map[string]bool{}

	for _, wd := range workDirs {
		prefix := filepath.ToSlash(wd) + "/drafts/"
		rest := filepath.ToSlash(combined)
		for {
			idx := strings.Index(rest, prefix)
			if idx < 0 {
				break
			}
			after := rest[idx+len(prefix):]
			slash := strings.IndexByte(after, '/')
			if slash <= 0 {
				rest = after
				continue
			}
			draftID := after[:slash]
			afterDraft := after[slash+1:]
			rest = afterDraft
			if !safeChatID.MatchString(draftID) || !strings.HasPrefix(afterDraft, "uploads/") {
				continue
			}
			if seenDraftIDs[draftID] {
				continue
			}
			seenDraftIDs[draftID] = true
			if !rootRealDir(root, filepath.Join("drafts", draftID)) || !rootRealDir(root, filepath.Join("drafts", draftID, "uploads")) {
				continue
			}
			dir, err := root.Open(filepath.Join("drafts", draftID, "uploads"))
			if err != nil {
				continue
			}
			entries, err := dir.ReadDir(-1)
			_ = dir.Close()
			if err != nil {
				continue
			}
			sort.Slice(entries, func(i, j int) bool {
				return len(entries[i].Name()) > len(entries[j].Name())
			})
			for _, ent := range entries {
				name := ent.Name()
				if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
					continue
				}
				srcRel := filepath.Join("drafts", draftID, "uploads", name)
				fi, err := root.Lstat(srcRel)
				if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
					continue
				}
				for _, matchWd := range workDirs {
					oldAbs := filepath.Join(matchWd, "drafts", draftID, "uploads", name)
					if (strings.Contains(description, oldAbs) || strings.Contains(goal, oldAbs)) && !seenOld[oldAbs] {
						seenOld[oldAbs] = true
						refs = append(refs, stagedRef{oldAbs: oldAbs, draftID: draftID, fileName: name})
					}
				}
			}
		}
	}
	if len(refs) == 0 {
		return description, goal
	}

	mainDir := agent.EnsureRunDir(s.m.dir, taskNum, 0)
	relMainUploads := filepath.Join("tasks", t.ID, "main", "uploads")
	if err := ensureRootRealDir(root, relMainUploads, 0o775); err != nil {
		log.Printf("[upload] task %s ensure uploads dir: %v", t.ID, err)
		return description, goal
	}

	type movedKey struct{ draftID, fileName string }
	movedDest := map[movedKey]string{}
	cleanupDrafts := map[string]bool{}
	var replacePairs []string

	// Sort longest oldAbs first so Strings.NewReplacer never splits longer matches.
	sort.Slice(refs, func(i, j int) bool {
		return len(refs[i].oldAbs) > len(refs[j].oldAbs)
	})
	for _, ref := range refs {
		k := movedKey{draftID: ref.draftID, fileName: ref.fileName}
		newPath, ok := movedDest[k]
		if !ok {
			srcRel := filepath.Join("drafts", ref.draftID, "uploads", ref.fileName)
			dstRel, finalName, err := uniqueRootUploadPath(root, relMainUploads, ref.fileName)
			if err != nil {
				log.Printf("[upload] task %s allocate destination for %s: %v", t.ID, ref.fileName, err)
				continue
			}
			if err := moveRootUpload(root, srcRel, dstRel); err != nil {
				log.Printf("[upload] task %s move staged upload %s: %v", t.ID, ref.fileName, err)
				continue
			}
			_ = root.Chmod(dstRel, 0o644)
			newPath = agent.TaskWorkspaceContainerPath(s.m.dir, filepath.Join(mainDir, "uploads", finalName))
			movedDest[k] = newPath
			cleanupDrafts[ref.draftID] = true
		}
		replacePairs = append(replacePairs, ref.oldAbs, newPath)
	}
	for draftID := range cleanupDrafts {
		_ = root.Remove(filepath.Join("drafts", draftID, "uploads"))
		_ = root.Remove(filepath.Join("drafts", draftID))
	}
	if len(replacePairs) == 0 {
		return description, goal
	}
	replacer := strings.NewReplacer(replacePairs...)
	newDesc := replacer.Replace(description)
	newGoal := replacer.Replace(goal)
	if newDesc != description || newGoal != goal {
		if err := s.m.UpdateTaskOriginText(t.ID, newDesc, newGoal); err != nil {
			log.Printf("[upload] task %s update origin text: %v", t.ID, err)
		}
	}
	return newDesc, newGoal
}

func rootRealDir(root *os.Root, rel string) bool {
	fi, err := root.Lstat(rel)
	return err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0
}

func moveRootUpload(root *os.Root, srcRel, dstRel string) error {
	if err := root.Rename(srcRel, dstRel); err == nil {
		return nil
	}
	src, err := root.Open(srcRel)
	if err != nil {
		return err
	}
	dst, err := root.OpenFile(dstRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		_ = src.Close()
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = src.Close()
		_ = dst.Close()
		_ = root.Remove(dstRel)
		return err
	}
	_ = src.Close()
	if err := dst.Close(); err != nil {
		_ = root.Remove(dstRel)
		return err
	}
	return root.Remove(srcRel)
}

// userActivityWithAttachments builds the persisted 'user' activity. With attachments,
// Detail holds JSON {text, attachments} so the transcript renders text + attachment
// cards; Summary stays the plain text (the list payload omits Detail, lazy-loaded).
func userActivityWithAttachments(worker, text string, atts []chatAttachment) db.Activity {
	a := db.Activity{Worker: worker, Kind: "user", Summary: text}
	if len(atts) > 0 {
		blob, _ := json.Marshal(map[string]any{"text": text, "attachments": atts})
		a.Detail = string(blob)
	}
	return a
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// ensureRootRealDir creates each missing component of relDir inside root via
// root.Mkdir and verifies via root.Lstat that every component (including the
// final directory) is a real directory, never a symlink.
func ensureRootRealDir(root *os.Root, relDir string, perm os.FileMode) error {
	clean := filepath.Clean(relDir)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return fmt.Errorf("invalid relative directory %q", relDir)
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if err := root.Mkdir(cur, perm); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		fi, err := root.Lstat(cur)
		if err != nil {
			return err
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path %q is not a real directory", cur)
		}
	}
	fi, err := root.Lstat(clean)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("path %q is not a real directory", clean)
	}
	return nil
}

// saveRootChatUpload chooses a free filename inside root/relDir via root.Lstat
// and writes the uploaded stream via root.OpenFile(..., O_WRONLY|O_CREATE|O_EXCL, 0644),
// preventing symlink traversal or overwrites even if the worker owns the workspace.
func saveRootChatUpload(root *os.Root, relDir, name string, hdr *multipart.FileHeader) (string, error) {
	relPath, finalName, err := uniqueRootUploadPath(root, relDir, name)
	if err != nil {
		return "", err
	}
	src, err := hdr.Open()
	if err != nil {
		return "", err
	}
	defer src.Close()
	out, err := root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		_ = root.Remove(relPath)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = root.Remove(relPath)
		return "", err
	}
	return finalName, nil
}

func uniqueRootUploadPath(root *os.Root, relDir, name string) (relPath, finalName string, err error) {
	if ok, err := rootUploadPathFree(root, filepath.Join(relDir, name)); err != nil {
		return "", "", err
	} else if ok {
		return filepath.Join(relDir, name), name, nil
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i <= maxUploadNameTries; i++ {
		candName := fmt.Sprintf("%s-%d%s", stem, i, ext)
		candRel := filepath.Join(relDir, candName)
		ok, err := rootUploadPathFree(root, candRel)
		if err != nil {
			return "", "", err
		}
		if ok {
			return candRel, candName, nil
		}
	}
	return "", "", fmt.Errorf("no free name for upload %q", name)
}

func rootUploadPathFree(root *os.Root, relPath string) (bool, error) {
	_, err := root.Lstat(relPath)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}
