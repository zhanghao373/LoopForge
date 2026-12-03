package runner

import (
	"agentflow/internal/domain"
	"crypto/rand"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

//go:embed templates/*.md
var localSOPTemplates embed.FS

var (
	requirementDirectoryName = regexp.MustCompile(`^[0-9]{8}.+`)
	documentRunID            = regexp.MustCompile(`^run-[0-9]+$`)
	errSOPDocumentExists     = errors.New("同名文档内容不同")
)

func (d *Daemon) localSOPDocuments(runID string, req *domain.LocalSOPDocumentRequest) domain.RunnerWorkspaceResponse {
	result, err := d.handleLocalSOPDocuments(runID, req)
	if err != nil {
		return runnerWorkspaceError(err)
	}
	return runnerWorkspacePayload(result)
}

func (d *Daemon) handleLocalSOPDocuments(runID string, req *domain.LocalSOPDocumentRequest) (domain.LocalSOPDocumentResponse, error) {
	result := domain.LocalSOPDocumentResponse{}
	if req == nil {
		return result, fmt.Errorf("缺少本地需求文档请求")
	}
	dir, err := d.localSourcePath(req.Directory, d.localSourceRoots())
	if err != nil {
		return result, err
	}
	parent := filepath.Dir(dir)
	if filepath.Base(parent) != "tabbit需求开发" || !requirementDirectoryName.MatchString(filepath.Base(dir)) {
		return result, fmt.Errorf("请选择 tabbit需求开发 下以日期开头的需求目录")
	}
	if req.Action == domain.LocalSOPDocumentTemplates {
		templatePath := filepath.Join(filepath.Dir(parent), "模板")
		resolved, err := d.localSourcePath(templatePath, d.localSourceRoots())
		if err != nil || resolved != templatePath {
			return result, fmt.Errorf("模板目录须在 Runner 已开放的目录内")
		}
		templates, err := readLocalSOPTemplates(resolved)
		return domain.LocalSOPDocumentResponse{Directory: dir, Files: templates}, err
	}
	if !documentRunID.MatchString(runID) || req.Attempt <= 0 || dir != req.Directory {
		return result, fmt.Errorf("本地需求目录或运行批次已变更")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return result, err
	}
	defer root.Close()
	batch := filepath.Join("helper", "SOP", runID, fmt.Sprintf("attempt-%d", req.Attempt))
	draft := filepath.Join(batch, "技术方案草稿.md")
	publish := func(preferred string, content string) error {
		err := writeLocalSOPDocument(root, preferred, content)
		if errors.Is(err, errSOPDocumentExists) && preferred != draft {
			preferred = filepath.Join(batch, filepath.Base(preferred))
			err = writeLocalSOPDocument(root, preferred, content)
		}
		if err != nil {
			return fmt.Errorf("%s：%w", preferred, err)
		}
		result.Locations = append(result.Locations, preferred)
		return nil
	}
	switch req.Action {
	case domain.LocalSOPDocumentOutline:
		if err := publish("helper/技术方案提纲.md", req.Files["outline"]); err != nil {
			return result, err
		}
		for _, file := range []struct{ key, name string }{
			{"clarifications", "待澄清项.md"}, {"research", "技术调研.md"}, {"current-state", "现状梳理.md"},
		} {
			if body := req.Files[file.key]; body != "" {
				if err := publish(filepath.Join("helper", file.name), body); err != nil {
					return result, err
				}
			}
		}
	case domain.LocalSOPDocumentDraft:
		// Once exported, the draft belongs to the operator. Runner retries
		// keep any edits already made at this exact attempt path.
		if _, err := readLocalSOPDocument(root, draft); err == nil {
			result.Locations = append(result.Locations, draft)
			return result, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return result, err
		}
		if err := publish(draft, req.Files["design"]); err != nil {
			return result, err
		}
	case domain.LocalSOPDocumentApprove:
		body, err := readLocalSOPDocument(root, draft)
		if err != nil {
			return result, fmt.Errorf("无法读取本地技术方案草稿 %s：%w", draft, err)
		}
		if err := publish("1.技术方案.md", body); err != nil {
			return result, err
		}
		result.Approved = body
	default:
		return result, fmt.Errorf("未知的本地文档操作")
	}
	return result, nil
}

func readLocalSOPTemplates(dir string) (map[string]string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("打不开需求文档仓库的模板目录：%w", err)
	}
	defer root.Close()
	files := make(map[string]string)
	for _, name := range []string{"技术方案提纲.md", "待澄清项.md", "技术调研.md", "现状梳理.md", "技术方案.md"} {
		body, err := readLocalSOPDocument(root, name)
		if errors.Is(err, fs.ErrNotExist) && (name == "技术方案提纲.md" || name == "待澄清项.md") {
			fallback, fallbackErr := localSOPTemplates.ReadFile("templates/" + name)
			body, err = string(fallback), fallbackErr
		}
		if err != nil {
			return nil, fmt.Errorf("读取模板 %s：%w", name, err)
		}
		files[name] = body
	}
	return files, nil
}

func readLocalSOPDocument(root *os.Root, path string) (string, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > domain.LocalSOPDocumentLimit {
		return "", fmt.Errorf("文档需为大小合规的普通 Markdown 文件")
	}
	file, err := root.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, domain.LocalSOPDocumentLimit+1))
	if err != nil {
		return "", err
	}
	content := string(body)
	return content, validateLocalSOPDocument(content)
}

func validateLocalSOPDocument(content string) error {
	if len(content) > domain.LocalSOPDocumentLimit || !utf8.ValidString(content) || strings.TrimSpace(content) == "" {
		return fmt.Errorf("文档须为非空 UTF-8 文本，且不超过 %d 字节", domain.LocalSOPDocumentLimit)
	}
	return nil
}

func writeLocalSOPDocument(root *os.Root, path, body string) error {
	if err := validateLocalSOPDocument(body); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	current := "."
	for _, component := range strings.Split(dir, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		if err := root.Mkdir(current, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("本地需求目录包含非目录路径 %s", current)
		}
	}
	// Publish by linking a complete file so readers never see a partial
	// draft and a concurrent editor's destination is never overwritten.
	staged := filepath.Join(dir, ".sop-"+rand.Text())
	file, err := root.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer root.Remove(staged)
	_, writeErr := file.WriteString(body)
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		return errors.Join(writeErr, closeErr)
	}
	if err := root.Link(staged, path); !errors.Is(err, fs.ErrExist) {
		return err
	}
	existing, err := readLocalSOPDocument(root, path)
	if err != nil {
		return err
	}
	if existing != body {
		return errSOPDocumentExists
	}
	return nil
}
