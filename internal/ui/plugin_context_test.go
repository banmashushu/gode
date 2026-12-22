package ui

import (
	"errors"
	"testing"

	"gode/pkg/godeplugin"
)

func TestPluginDeferredWorkflowPreservesEdits(t *testing.T) {
	t.Parallel()
	a := new(App)
	loading := &pluginContextLoad{pluginID: "example"}
	m := &a.plugins.wfModal
	m.Open = true
	m.PluginID = "example"
	m.Spec = &godeplugin.WorkflowLaunchSpec{IssueKey: "EX-1", SuggestedBranch: "feat/ex-1"}
	m.BranchName = "custom"
	m.TestPackage = "./my-tests"
	m.contextLoad = loading
	full := &godeplugin.WorkflowLaunchSpec{IssueKey: "EX-1", SuggestedBranch: "feat/ex-1-example", Attachments: []godeplugin.WorkflowAttachmentSpec{{Selected: true}, {Selected: false}}}
	result := godeplugin.ActionExecuteResult{OpenWorkflowDialog: full}
	a.finishPluginContext(&pluginContextLoad{pluginID: "example"}, result, nil)
	if m.Spec == full {
		t.Fatal("older response replaced a newer dialog")
	}
	a.finishPluginContext(loading, result, nil)
	if m.Spec != full || m.contextLoad != nil || len(m.SelectedAtt) != 2 || !m.SelectedAtt[0] || m.SelectedAtt[1] || m.BranchName != "custom" || m.TestPackage != "./my-tests" {
		t.Fatalf("lost edits: %+v", m)
	}
}

func TestPluginDeferredAIRespectsSession(t *testing.T) {
	t.Parallel()
	a := new(App)
	load := &pluginContextLoad{session: "first", forAI: true}
	a.ai.contextLoad = load
	a.ai.activeID = "second"
	a.ai.input = "draft"
	a.ai.show = true
	res := godeplugin.ActionExecuteResult{InvokeAI: &godeplugin.InvokeAISpec{Prompt: "overwrite", Attachments: []godeplugin.WorkflowAttachmentSpec{{Kind: "jira_issue", Label: "EX-1", Content: "body"}}}}
	a.finishPluginContext(load, res, nil)
	if len(a.ai.attachments) != 0 || a.ai.contextLoad != nil {
		t.Fatal("cross-session result was retained")
	}
	load.session = "second"
	a.ai.contextLoad = load
	a.finishPluginContext(load, godeplugin.ActionExecuteResult{}, errors.New("offline"))
	if load.err == "" || a.ai.contextLoad != load {
		t.Fatal("missing failure state")
	}
	a.finishPluginContext(load, res, nil)
	if len(a.ai.attachments) != 1 || a.ai.input != "draft" || a.ai.contextLoad != nil {
		t.Fatal("attachments or draft lost")
	}
}

func TestPluginRefreshMarksOnlyRelatedDocuments(t *testing.T) {
	t.Parallel()
	a := new(App)
	for _, uri := range []string{"jira/EX-1", "jira/EX-10", "workload/week/2026-12-14", "time/EX-1"} {
		a.plugins.tabs = append(a.plugins.tabs, &pluginDocTab{PluginID: "example", URI: "gode-plugin://example/" + uri})
	}
	a.handlePluginActionResult("example", "", godeplugin.ActionExecuteResult{InvalidateDocumentPrefixes: []string{"gode-plugin://example/jira/EX-1", "gode-plugin://example/workload/"}})
	for i, pt := range a.plugins.tabs {
		if pt.stale != (i == 0 || i == 2) {
			t.Errorf("unexpected stale state %+v", pt)
		}
	}
}
