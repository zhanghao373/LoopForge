package engine

import (
	"agentflow/internal/domain"
	"agentflow/internal/runnerpolicy"
	"fmt"
)

// Never reinterpret a path, workspace, or explicit selection on another machine.
func (e *Engine) routeSOP(id string, ec *domain.TelemetryContext) error {
	p, err := runnerpolicy.Load()
	if err != nil {
		return err
	}
	target := p.Target(id)
	if target == "" {
		return nil
	}
	if ec.ExecutionPool != "" || ec.ExecutionMode == domain.ExecutionModeCloud ||
		(ec.ExecutionRunnerID != "" && ec.ExecutionRunnerID != target) ||
		((ec.ExecutionPinned || ec.ParentRunID != "" || ec.LocalSourcePath != "" || len(ec.LocalSourcePaths) > 0) && ec.ExecutionRunnerID == "") {
		return fmt.Errorf("流程 %s 必须使用指定执行机器 %s，不能跨机复用工作区", id, target)
	}
	r, ok := e.repo.Runner(target)
	if !ok || r.ID != target || ec.ResponsibleUserID <= 0 || r.OwnerUserID != ec.ResponsibleUserID {
		return fmt.Errorf("流程 %s 的执行机器未绑定到负责人", id)
	}
	if r.Status != domain.RunnerStatusOnline {
		return fmt.Errorf("%s 离线，请等待该机器恢复后重试", r.Name)
	}

	ec.ExecutionMode = domain.ExecutionModeRunner
	ec.ExecutionRunnerID = target
	ec.ExecutionPinned = true
	return nil
}
