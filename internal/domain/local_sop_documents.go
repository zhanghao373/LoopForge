package domain

// The personal SOP uses the same workflow ID across template revisions.
const (
	LocalSOPDocumentWorkflow = "local-sop-development"
	LocalSOPDocumentLimit    = 256 << 10

	LocalSOPDocumentTemplates = "templates"
	LocalSOPDocumentOutline   = "outline"
	LocalSOPDocumentDraft     = "draft"
	LocalSOPDocumentApprove   = "approve"
)

type LocalSOPDocumentRequest struct {
	Action    string            `json:"action"`
	Directory string            `json:"directory"`
	Attempt   int               `json:"attempt,omitempty"`
	Files     map[string]string `json:"files,omitempty"`
}

type LocalSOPDocumentResponse struct {
	Directory string            `json:"directory,omitempty"`
	Files     map[string]string `json:"files,omitempty"`
	Locations []string          `json:"locations,omitempty"`
	Approved  string            `json:"approved,omitempty"`
}

const RunnerVersionLocalSOPDocuments = "0.10.6"
