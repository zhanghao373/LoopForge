package runtime

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const LegacyApprovalDrafts = "review-artifacts"

func IsLegacyApprovalDraftDirectory(rel string) bool {
	return rel == LegacyApprovalDrafts || SafeApprovalArtifactPath(rel) && strings.HasPrefix(rel, LegacyApprovalDrafts+"/") && strings.Count(rel, "/") == 1
}

// Move the old tree atomically to private storage on the same volume. Keep
// successive copies if an older checkpoint later reintroduces the tree.
func ArchiveApprovalDrafts(storageRoot, workspace, directory string) error {
	if !IsLegacyApprovalDraftDirectory(directory) {
		return fmt.Errorf("invalid legacy review directory")
	}
	base, workspaceRel, history, err := openApprovalHistory(storageRoot, workspace)
	if err != nil {
		return err
	}
	defer base.Close()

	source := filepath.Join(workspaceRel, filepath.FromSlash(directory))
	for _, dir := range []string{workspaceRel, filepath.Join(workspaceRel, LegacyApprovalDrafts), source} {
		info, err := base.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("invalid legacy review directory: %s", directory)
		}
	}
	if err := base.MkdirAll(history, 0700); err != nil {
		return err
	}
	snapshot := filepath.Join(history, fmt.Sprintf("%019d-%s", time.Now().UnixNano(), rand.Text()))
	if err := base.Mkdir(snapshot, 0700); err != nil {
		return err
	}
	target := filepath.Join(snapshot, filepath.FromSlash(directory))
	if err := base.MkdirAll(filepath.Dir(target), 0700); err != nil {
		_ = base.RemoveAll(snapshot)
		return err
	}
	if err := base.Rename(source, target); err != nil {
		_ = base.RemoveAll(snapshot)
		return err
	}
	if directory != LegacyApprovalDrafts {
		// Remove an empty parent only. Other gates may still hold live drafts.
		_ = base.Remove(filepath.Join(workspaceRel, LegacyApprovalDrafts))
	}
	return nil
}

// The approval controller can recover a draft if the move completed before
// the run revision was committed. Normal workspace file reads stay scoped
// to the workspace and have no access to this history.
func ReadLegacyApprovalDraft(storageRoot, workspace, rel string) (string, error) {
	if !SafeApprovalArtifactPath(rel) || !strings.HasPrefix(rel, LegacyApprovalDrafts+"/") {
		return "", fmt.Errorf("invalid legacy review path")
	}
	content, err := ReadApprovalReviewFile(workspace, rel)
	if !errors.Is(err, fs.ErrNotExist) {
		return content, err
	}
	base, _, history, openErr := openApprovalHistory(storageRoot, workspace)
	if openErr != nil {
		return "", openErr
	}
	defer base.Close()
	dir, openErr := base.Open(history)
	if errors.Is(openErr, fs.ErrNotExist) {
		return "", err
	}
	if openErr != nil {
		return "", openErr
	}
	entries, readErr := dir.ReadDir(-1)
	_ = dir.Close()
	if readErr != nil {
		return "", readErr
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(b.Name(), a.Name()) })
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		content, readErr := readApprovalReviewFile(base, filepath.Join(history, entry.Name(), filepath.FromSlash(rel)))
		if !errors.Is(readErr, fs.ErrNotExist) {
			return content, readErr
		}
	}
	return "", err
}

func openApprovalHistory(storageRoot, workspace string) (*os.Root, string, string, error) {
	storageRoot, err := filepath.Abs(storageRoot)
	if err != nil {
		return nil, "", "", err
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return nil, "", "", err
	}
	rel, err := filepath.Rel(storageRoot, workspace)
	if err != nil || !SafeApprovalArtifactPath(filepath.ToSlash(rel)) {
		return nil, "", "", fmt.Errorf("workspace is outside review history storage")
	}
	historyParent := ".approval-review-history"
	history := filepath.Join(historyParent, fmt.Sprintf("%x", sha256.Sum256([]byte(filepath.ToSlash(rel)))))
	base, err := os.OpenRoot(storageRoot)
	if err != nil {
		return nil, "", "", err
	}
	for _, p := range []string{historyParent, history} {
		info, err := base.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil || !info.IsDir() {
			_ = base.Close()
			return nil, "", "", fmt.Errorf("review history path is not a directory")
		}
	}
	for p := rel; p != "."; p = filepath.Dir(p) {
		info, err := base.Lstat(p)
		if !errors.Is(err, fs.ErrNotExist) && (err != nil || !info.IsDir()) {
			_ = base.Close()
			return nil, "", "", fmt.Errorf("workspace path is not a directory")
		}
	}
	return base, rel, history, nil
}
