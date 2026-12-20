package workerbase

import "testing"

func TestMainTaskFieldsAreScoped(t *testing.T) {
	for _, spec := range MainSessionTools() {
		switch spec.Name {
		case "send_session_message", "create_session", "watch_session", "create_callback", "update_task":
			props := spec.Schema.(map[string]any)["properties"].(map[string]any)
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
