package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"agentflow/internal/domain"
)

func TestExportLocalArtifactUsesArchivedBytesAndSafeFilename(t *testing.T) {
	root := t.TempDir()
	content := []byte{0, 255, 10}
	file, err := exportLocalArtifact(root, &domain.RunnerLocalArtifact{Filename: "报告.png", Content: content})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(stored, content) || filepath.Base(file) != "报告.png" {
		t.Fatalf("export = %q, bytes %v, error %v", file, stored, err)
	}
	for _, unsafe := range []string{"../report.md", "run.command", "app.app", ".hidden.html", "link.webloc"} {
		if _, err := exportLocalArtifact(root, &domain.RunnerLocalArtifact{Filename: unsafe}); err == nil {
			t.Errorf("accepted unsafe name %q", unsafe)
		}
	}
}
