package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"agentflow/internal/domain"
)

const (
	gateResultArtifactName = "__agentflow_gate_result"
	gateMissingRetryMarker = "__agentflow_missing_gate_result__"
)

type verificationRun struct {
	gate      domain.VerificationGate
	onFailure string
	verifier  *domain.VerifierDefinition
}

func gateResultPath(nodeID string, attempt int) string {
	return filepath.ToSlash(filepath.Join(".agentflow", "gate-results", safeRunnerPath(nodeID), fmt.Sprintf("attempt-%d.json", attempt)))
}

func gateResultContract(path string) domain.ArtifactContract {
	return domain.ArtifactContract{Name: gateResultArtifactName, Path: path, MediaType: "application/json", Required: false}
}

func clearGateResult(workspace, path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	return os.RemoveAll(filepath.Join(workspace, filepath.FromSlash(path)))
}

func readGateResult(workspace, path string) (*domain.GateResult, error) {
	return readGateResultFrom(workspaceOutputs(workspace), path)
}

func readGateResultFrom(outputs nodeOutputs, path string) (*domain.GateResult, error) {
	raw, err := outputs.readFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return decodeGateResult(raw)
}

func decodeGateResult(raw []byte) (*domain.GateResult, error) {
	var result domain.GateResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("submit_gate_result payload is invalid: %w", err)
	}
	result.Decision = strings.ToLower(strings.TrimSpace(result.Decision))
	result.Reason = strings.TrimSpace(result.Reason)
	result.ActionRequired = strings.TrimSpace(result.ActionRequired)
	result.Summary = strings.TrimSpace(result.Summary)
	switch result.Decision {
	case "pass", "rework", "fail", "human":
	default:
		return nil, fmt.Errorf("submit_gate_result decision %q is invalid", result.Decision)
	}
	if result.Reason == "" {
		return nil, fmt.Errorf("submit_gate_result reason is required")
	}
	if result.Decision == "human" && result.ActionRequired == "" {
		return nil, fmt.Errorf("submit_gate_result actionRequired is required for human decisions")
	}
	if len(result.Reason) > 4000 || len(result.ActionRequired) > 4000 || len(result.Summary) > 4000 || len(result.Findings) > 50 {
		return nil, fmt.Errorf("submit_gate_result exceeds size limits")
	}
	for i := range result.Findings {
		finding := &result.Findings[i]
		finding.Title = strings.TrimSpace(finding.Title)
		finding.Repository = strings.TrimSpace(finding.Repository)
		finding.Path = strings.TrimSpace(finding.Path)
		finding.SuggestedFix = strings.TrimSpace(finding.SuggestedFix)
		if finding.Title == "" || len(finding.Title) > 500 || len(finding.Severity) > 64 || len(finding.Evidence) > 4000 ||
			len(finding.Repository) > 200 || len(finding.Path) > 1000 || len(finding.SuggestedFix) > 4000 ||
			finding.StartLine < 0 || finding.EndLine < 0 || (finding.EndLine > 0 && finding.StartLine > 0 && finding.EndLine < finding.StartLine) {
			return nil, fmt.Errorf("submit_gate_result contains an invalid finding")
		}
	}
	return &result, nil
}

// applyGateResult maps the Agent's terminal decision onto the failure pipeline.
func applyGateResult(result *domain.GateResult, node domain.WorkflowNode) (error, string, bool) {
	if result == nil {
		return nil, "", false
	}
	if node.IsCodeReview() && result.Decision != "fail" {
		// Interactive code_review nodes collect findings from pass/rework/human
		// and always park at waiting_approval for human+AI PR deliberation.
		return nil, "", false
	}
	switch result.Decision {
	case "pass":
		return nil, "", false
	case "rework":
		if len(node.ReworkTargets) > 0 {
			if len(result.ReworkTargets) == 0 {
				return fmt.Errorf("agent requested rework without choosing from %s: %s", strings.Join(node.ReworkTargets, ", "), result.Reason), "fail", false
			}
			seen := make(map[string]bool, len(result.ReworkTargets))
			for _, target := range result.ReworkTargets {
				if seen[target] || !slices.Contains(node.ReworkTargets, target) {
					return fmt.Errorf("agent requested an invalid rework target %q: %s", target, result.Reason), "fail", false
				}
				seen[target] = true
			}
		} else if strings.TrimSpace(node.RejectTo) == "" {
			return fmt.Errorf("agent requested rework but this node has no rework target (rejectTo); treated as fail: %s", result.Reason), "fail", false
		} else if len(result.ReworkTargets) > 0 && (len(result.ReworkTargets) != 1 || result.ReworkTargets[0] != node.RejectTo) {
			return fmt.Errorf("agent can only request rework of %s: %s", node.RejectTo, result.Reason), "fail", false
		}
		return fmt.Errorf("agent requested upstream rework: %s", result.Reason), "reject", true
	case "fail":
		return fmt.Errorf("agent submitted terminal failure: %s", result.Reason), "fail", false
	case "human":
		return fmt.Errorf("agent requested human confirmation: %s", result.Reason), "human", false
	default:
		return fmt.Errorf("unsupported agent terminal decision %q", result.Decision), "fail", false
	}
}

func appendSubmitGateInstruction(prompt string, node domain.WorkflowNode, retry bool) string {
	if node.IsCodeReview() {
		if retry {
			return "刚才没有收到有效的节点终态。请不要修改任何文件，立刻调用 submit_gate_result 提交初审结论（无阻断问题选 pass，有待讨论或待修改项选 human 并填写 actionRequired），将所有行级评审意见填入 findings（含 repository、path、startLine、endLine、severity、title、evidence、suggestedFix）。"
		}
		return strings.TrimRight(prompt, "\n") + `

# 必须提交交互式代码初审终态（禁止直接修改源码）

本节点是交互式 PR 代码评审节点，当前处于只读初审阶段，**严禁修改、新建或删除工作区内的业务文件**。
完成审查后必须调用 MCP 工具 submit_gate_result 提交初审结果：
- pass：未发现阻断问题（仍可在 findings 中附上 nit/question 建议，平台随后会展示在 PR 评审台供人工查阅）；
- human：发现需要讨论或修改的问题（actionRequired 填写需要审核人重点关注的问题摘要，平台随后会挂起在 PR 评审台进行行级讨论与多轮修订）；
- fail：缺少核心前置材料或出现不可恢复环境错误，无法开展审查。

每一条具体代码问题或建议请写入 findings 数组，并尽量精确锚定到变更文件与新文件行号：
- repository（多仓库或 sources/<目录> 时填写对应目录名，单仓库可留空）
- path（相对工作区或对应仓库的文件路径）
- startLine / endLine（新文件行号范围，文件级意见可填 0）
- severity（blocker / major / nit / question）
- title（简明问题标题）
- evidence（触发条件、代码依据与影响说明）
- suggestedFix（建议的修改方案，供审核人确认后交由 Coder 执行）
同时在 summary 中给出整体变更质量概述。只有调用 submit_gate_result 成功才算完成初审。`
	}
	reworkInstruction := "- rework：本节点没有配置返工目标，不可选择；需要直接终止时请选择 fail；"
	if len(node.ReworkTargets) > 0 {
		reworkInstruction = fmt.Sprintf("- rework：用 reworkTargets 数组从以下本轮启用的节点中选择一个或多个 ID：%s。平台会同时打回所选节点。", strings.Join(node.ReworkTargets, "、"))
	} else if strings.TrimSpace(node.RejectTo) != "" {
		reworkInstruction = fmt.Sprintf("- rework：存在应由上游节点「%s」返工的问题；平台会自动打回；", node.RejectTo)
	}
	if retry {
		return "刚才没有收到有效的节点终态。不要重复执行任务，也不要只输出文字；请立刻调用 submit_gate_result，提交 pass、rework、fail 或 human 之一以及具体 reason。选择 human 时还必须填写 actionRequired，明确需要人工确认什么。只有工具调用成功才算完成本节点。\n" + reworkInstruction
	}
	return strings.TrimRight(prompt, "\n") + fmt.Sprintf(`

# 必须提交节点终态

完成任务后必须调用 MCP 工具 submit_gate_result，提交唯一终态：
- pass：任务正常完成；平台会自动流转到下游节点；
%s
- fail：本节点无法完成或出现不可恢复错误；平台会直接标记失败，不打回上游；
- human：无法可靠自动判断，或必须由人决策；平台会暂停并等待人工确认，此时 actionRequired 必填，必须明确说明需要人确认或决定什么。

必须根据当前真实情况选择，不要把 fail 当成 rework，也不要用 human 掩盖明确失败。reason 必须解释作出该终态的事实依据；rework 可用 actionRequired 写清返工要求；可附带 findings 和 evidence。不要用报告文本或最终回复代替工具调用。只有该工具调用成功，本节点才算完成。`, reworkInstruction)
}
