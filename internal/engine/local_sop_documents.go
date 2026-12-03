package engine

import (
	"agentflow/internal/domain"
	"fmt"
	"path"
	"slices"
)

func localSOPDocumentContracts(run domain.Run, node domain.WorkflowNode, contracts []domain.ArtifactContract, attempt int) []domain.ArtifactContract {
	if run.WorkflowID != domain.LocalSOPDocumentWorkflow || node.ID != "outline" && node.ID != "architecture" {
		return contracts
	}
	contracts = slices.Clone(contracts)
	for i := range contracts {
		a := &contracts[i]
		if node.ID == "outline" && (a.Name == "outline" || a.Name == "clarifications" || a.Name == "research" || a.Name == "current-state") ||
			node.ID == "architecture" && a.Name == "design" {
			// Each attempt produces a new set. An omitted optional artifact
			// must never be picked up from a draft rejected earlier.
			a.Path = path.Join("sop-documents", node.ID, fmt.Sprintf("attempt-%d", attempt), path.Base(a.Path))
		}
	}
	return contracts
}

func localSOPArtifactInputs(run domain.Run, artifacts []domain.Artifact) []domain.Artifact {
	if run.WorkflowID != domain.LocalSOPDocumentWorkflow {
		return artifacts
	}
	// Older approvals archived the operator's edited design on the gate.
	// Keep that already-approved version authoritative for historical runs.
	approval := run.Nodes["design-accept"]
	hasApprovedDesign := approval != nil && approval.Status == "succeeded" && slices.ContainsFunc(artifacts, func(a domain.Artifact) bool {
		return a.NodeID == "design-accept" && a.Name == "design" && a.Attempt == approval.Attempt
	})
	var result []domain.Artifact
	for _, artifact := range artifacts {
		current := run.Nodes[artifact.NodeID]
		if (artifact.NodeID == "outline" || artifact.NodeID == "scope" || artifact.NodeID == "architecture" || artifact.NodeID == "design-accept") &&
			(current == nil || current.Status != "succeeded" || artifact.Attempt != current.Attempt) {
			continue
		}
		if artifact.NodeID == "architecture" && artifact.Name == "design" && hasApprovedDesign {
			continue
		}
		result = append(result, artifact)
	}
	return result
}
