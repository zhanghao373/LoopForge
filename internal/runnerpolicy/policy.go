// Package runnerpolicy defines optional instance-wide routing for personal SOPs.
package runnerpolicy

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

type Policy struct {
	Primary, Evaluation string
	Workflows           []string
}

// Load returns a disabled policy only if none of the settings is present.
func Load() (Policy, error) {
	a, hasA := os.LookupEnv("AGENTFLOW_PRIMARY_RUNNER")
	b, hasB := os.LookupEnv("AGENTFLOW_EVAL_RUNNER")
	ids, hasIDs := os.LookupEnv("AGENTFLOW_EVAL_WORKFLOWS")
	if !hasA && !hasB && !hasIDs {
		return Policy{}, nil
	}
	p := Policy{Primary: strings.TrimSpace(a), Evaluation: strings.TrimSpace(b)}
	if p.Primary == "" || p.Evaluation == "" || strings.EqualFold(p.Primary, p.Evaluation) {
		return Policy{}, fmt.Errorf("请先绑定两台不同的执行机器并配置主机和测评机 ID")
	}
	for _, id := range strings.Split(ids, ",") {
		id = strings.TrimSpace(id)
		if id == "" || strings.Contains(id, "*") {
			return Policy{}, fmt.Errorf("请使用完整的测评流程 ID 列表")
		}
		p.Workflows = append(p.Workflows, id)
	}
	return p, nil
}

func (p Policy) Target(workflowID string) string {
	if slices.Contains(p.Workflows, workflowID) {
		return p.Evaluation
	}
	return p.Primary
}
