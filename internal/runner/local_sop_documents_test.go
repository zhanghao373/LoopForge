package runner

import (
	"agentflow/internal/domain"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalSOPDocumentRoundTrip(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "tabbit需求开发", "20261127示例")
	templates := filepath.Join(root, "模板")
	for _, folder := range []string{filepath.Join(dir, "helper"), templates} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path, want string) {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil || string(body) != want {
			t.Fatalf("reading %s: %q, %v", path, body, err)
		}
	}
	for _, name := range []string{"技术方案.md", "技术调研.md", "现状梳理.md", "技术方案提纲.md"} {
		write(filepath.Join(templates, name), "# "+name)
	}
	d := &Daemon{cfg: Config{LocalSourceRoots: []string{root}}}
	call := func(action string, files map[string]string) domain.LocalSOPDocumentResponse {
		t.Helper()
		res, err := d.handleLocalSOPDocuments("run-123", &domain.LocalSOPDocumentRequest{
			Action: action, Directory: dir, Attempt: 1, Files: files,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	loaded := call(domain.LocalSOPDocumentTemplates, nil)
	if len(loaded.Files) != 5 || loaded.Files["技术方案提纲.md"] != "# 技术方案提纲.md" {
		t.Fatalf("loaded templates: %#v", loaded.Files)
	}
	write(filepath.Join(dir, "helper", "技术方案提纲.md"), "手写提纲")
	outline := call(domain.LocalSOPDocumentOutline, map[string]string{"outline": "获批提纲", "research": "研究结论"})
	if len(outline.Locations) != 2 || !strings.HasPrefix(outline.Locations[0], "helper/SOP/run-123/") {
		t.Fatalf("outline locations: %#v", outline.Locations)
	}
	read("helper/技术方案提纲.md", "手写提纲")
	read(outline.Locations[0], "获批提纲")
	read("helper/技术调研.md", "研究结论")
	if _, err := os.Stat(filepath.Join(dir, "helper", "待澄清项.md")); !os.IsNotExist(err) {
		t.Fatalf("unexpected optional output: %v", err)
	}
	call(domain.LocalSOPDocumentOutline, map[string]string{"outline": "获批提纲", "research": "研究结论"})
	draft := call(domain.LocalSOPDocumentDraft, map[string]string{"design": "初稿"})
	write(filepath.Join(dir, draft.Locations[0]), "人工校订稿")
	call(domain.LocalSOPDocumentDraft, map[string]string{"design": "初稿"})
	final := call(domain.LocalSOPDocumentApprove, nil)
	if final.Approved != "人工校订稿" {
		t.Fatalf("approved wrong version: %#v", final)
	}
	read("1.技术方案.md", "人工校订稿")
}

func TestLocalSOPDocumentsRejectSymlinkedHelper(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reqDir := filepath.Join(root, "tabbit需求开发", "20261127示例")
	if err := os.MkdirAll(reqDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(reqDir, "helper")); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{LocalSourceRoots: []string{root}}}
	_, err = d.handleLocalSOPDocuments("run-123", &domain.LocalSOPDocumentRequest{
		Action: domain.LocalSOPDocumentOutline, Directory: reqDir, Attempt: 1,
		Files: map[string]string{"outline": "获批提纲"},
	})
	if err == nil {
		t.Fatal("accepted a symlinked helper")
	}
}
