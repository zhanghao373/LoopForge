package repo

import (
	"agentflow/internal/domain"
	"agentflow/internal/runnerpolicy"
	"fmt"
	"gorm.io/gorm"
)

// Check server-side run metadata rather than trusting a label or a task prompt.
func (r *RunnersRepo) checkTaskRoute(task domain.RunnerTask) error {
	p, err := runnerpolicy.Load()
	if err != nil || p.Primary == "" {
		return err
	}
	if task.RunID == "" {
		if task.RunnerID != p.Primary {
			return fmt.Errorf("独立任务只能指定主执行机器")
		}
		return nil
	}
	var row runRow
	if err := r.DB.Select("workflow_id").Where("id = ?", task.RunID).Take(&row).Error; err != nil {
		return err
	}
	if task.RunnerID != p.Target(row.WorkflowID) {
		return fmt.Errorf("任务与流程指定的执行机器不一致")
	}
	return nil
}

// Recheck queued work after upgrades, retries and policy changes. Use the
// same predicate for long-poll notifications and atomic lease acquisition.
func eligibleTasks(db *gorm.DB, runnerID string, providers []string) *gorm.DB {
	q := db.Where("status = ? AND provider IN ?", domain.RunnerTaskQueued, providers)
	p, err := runnerpolicy.Load()
	if err != nil {
		return q.Where("1=0")
	}
	if p.Primary == "" {
		return q.Where("(runner_id = '' OR runner_id = ?)", runnerID)
	}
	if runnerID != p.Primary && runnerID != p.Evaluation {
		return q.Where("1=0")
	}
	q = q.Where("runner_id = ?", runnerID)
	key := "json_extract(runner_tasks.payload, '$.runId')"
	workflow := "runs.workflow_id"
	if db.Dialector.Name() == "mysql" {
		key = "JSON_UNQUOTE(" + key + ")"
		workflow = "BINARY runs.workflow_id"
	}
	if runnerID == p.Evaluation {
		return q.Where("EXISTS (SELECT 1 FROM runs WHERE runs.id = "+key+" AND "+workflow+" IN ?)", p.Workflows)
	}
	return q.Where("("+key+" IS NULL OR EXISTS (SELECT 1 FROM runs WHERE runs.id = "+key+" AND "+workflow+" NOT IN ?))", p.Workflows)
}
