package domain

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// LocalSourceSelection reads both the original single-directory field and
// its replacement. Older run snapshots retain their root checkout layout.
func LocalSourceSelection(single string, multiple []string) []string {
	if len(multiple) > 0 {
		return multiple
	}
	if single != "" {
		return []string{single}
	}
	return nil
}

// LocalSourceDirectories maps selected directories to the paths users and
// scripts see in the run.
func LocalSourceDirectories(sources []string) []string {
	return localSourceDirectories(sources, false)
}

func (inv RunnerInvocation) SourceDirectories() []string {
	return localSourceDirectories(LocalSourceSelection(inv.LocalSourcePath, inv.LocalSourcePaths), inv.LocalBranchDelivery)
}

const LocalBranchDeliveryNode = "local-branch-delivery"
const LocalBranchApprovalNode = "accept"

func (wf WorkflowDefinition) SupportsLocalBranchDelivery() bool {
	accepted, delivery := false, false
	for _, node := range wf.Nodes {
		accepted = accepted || node.ID == LocalBranchApprovalNode && node.Type == "approval"
		delivery = delivery || node.ID == "delivery"
	}
	return accepted && delivery
}

func localSourceDirectories(sources []string, separate bool) []string {
	switch len(sources) {
	case 0:
		return nil
	case 1:
		if !separate {
			return []string{"."}
		}
	}
	directories := make([]string, 0, len(sources))
	used := make(map[string]bool, len(sources))
	key := func(name string) string { return strings.ToLower(norm.NFC.String(name)) }
	for _, source := range sources {
		base := strings.Map(func(ch rune) rune {
			if unicode.IsControl(ch) || ch == '\\' {
				return '_'
			}
			return ch
		}, path.Base(source))
		name := base
		for suffix := 2; used[key(name)]; suffix++ {
			stem := base
			if len(stem) > 220 {
				stem = "directory"
			}
			name = fmt.Sprintf("%s-%d", stem, suffix)
		}
		used[key(name)] = true
		directories = append(directories, path.Join("sources", name))
	}
	return directories
}

// LocalSourceLaunchGroups returns the implementation and review sides selected
// for this launch after disabled nodes have been removed.
func (wf WorkflowDefinition) LocalSourceLaunchGroups() []string {
	var groups []string
	for _, group := range []string{"backend", "frontend"} {
		for _, node := range wf.Nodes {
			if node.LaunchGroup == group && (node.Type == "agent" || node.Type == "script") {
				groups = append(groups, group)
				break
			}
		}
	}
	return groups
}

func LocalSourceDeliveryDirectories(directories []string, bindings map[string]string) []string {
	if len(bindings) == 0 {
		return directories
	}
	bound := []string{bindings["backend"], bindings["frontend"]}
	var selected []string
	for _, directory := range directories {
		if slices.Contains(bound, directory) {
			selected = append(selected, directory)
		}
	}
	return selected
}
