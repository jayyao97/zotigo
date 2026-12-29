package workerbase

import (
	"strings"
	"testing"
)

func TestMainDispatchReportContract(t *testing.T) {
	count := 0
	for _, spec := range MainSessionTools() {
		props := spec.Schema.(map[string]any)["properties"].(map[string]any)
		notify, ok := props["notify"].(map[string]any)
		if spec.Name != "send_session_message" && spec.Name != "create_session" {
			if ok && notify["default"] == true {
				t.Errorf("dispatch default leaked into %s", spec.Name)
			}
			continue
		}
		count++
		when := props["notify_when"].(map[string]any)
		if notify["default"] != true || !strings.Contains(notify["description"].(string), "false") || !strings.Contains(when["description"].(string), "Only report") {
			t.Fatalf("incomplete %s schema: %v", spec.Name, props)
		}
		for _, text := range []string{spec.Description, MainSystemPrompt, SessionGuidance(MainSessionID)} {
			for _, term := range []string{"by default", "notify=true", "acknowledged", "notify=false", "notify_when", "review", "only the board"} {
				if !strings.Contains(text, term) {
					t.Errorf("%s lacks %q in %s", spec.Name, term, text)
				}
			}
		}
	}
	if count != 2 {
		t.Fatal(count)
	}
}

func TestMainTaskFieldsAreScoped(t *testing.T) {
	if !strings.Contains(SessionGuidance(MainSessionID), TaskTitleGuidance) {
		t.Error("missing task title guidance for Main Agent")
	}
	for _, spec := range MainSessionTools() {
		switch spec.Name {
		case "send_session_message", "create_session", "watch_session", "create_callback", "update_task":
			props := spec.Schema.(map[string]any)["properties"].(map[string]any)
			title, _ := props["task_title"].(map[string]any)
			description, _ := title["description"].(string)
			if !strings.Contains(description, TaskTitleGuidance) || title["maxLength"] != nil {
				t.Errorf("%s should guide task titles through the shared prompt", spec.Name)
			}
			if spec.Name == "send_session_message" && props["title"] == nil {
				t.Error("Main dispatch lacks watch title")
			}
			if spec.Name == "send_session_message" || spec.Name == "watch_session" {
				sessionID := props["session_id"].(map[string]any)
				if _, guided := sessionID["description"]; guided != (spec.Name == "send_session_message") {
					t.Errorf("destination guidance incorrectly scoped for %s", spec.Name)
				}
			}
			for _, field := range []string{"task_id", "task_version", "task_goal", "acceptance", "notify", "notify_when"} {
				value, ok := props[field].(map[string]any)
				if !ok || value["description"] == nil {
					t.Errorf("%s lacks guidance for %s", spec.Name, field)
				}
			}
			if _, grouped := props["task_key"]; grouped == (spec.Name == "update_task") {
				t.Errorf("unexpected grouping support for %s", spec.Name)
			}
		}
	}
	for _, spec := range SessionToolSpecs() {
		if spec.Name == "send_session_message" {
			props := spec.Schema.(map[string]any)["properties"].(map[string]any)
			if props["title"] != nil {
				t.Error("watch title leaked into ordinary sends")
			}
			if _, guided := props["session_id"].(map[string]any)["description"]; guided {
				t.Fatal("Main Agent guidance leaked into ordinary worker")
			}
			if _, ok := spec.Schema.(map[string]any)["properties"].(map[string]any)["task_id"]; ok {
				t.Fatal("task fields leaked into ordinary worker")
			}
		}
	}
}
