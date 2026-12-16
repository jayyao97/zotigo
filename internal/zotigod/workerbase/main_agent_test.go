package workerbase

import "testing"

func TestMainTaskFieldsAreScoped(t *testing.T) {
	for _, spec := range MainSessionTools() {
		switch spec.Name {
		case "send_session_message", "create_session", "watch_session", "create_callback", "update_task":
			props := spec.Schema.(map[string]any)["properties"].(map[string]any)
			for _, field := range []string{"task_id", "task_version", "task_goal", "acceptance", "notify"} {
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
			if _, ok := spec.Schema.(map[string]any)["properties"].(map[string]any)["task_id"]; ok {
				t.Fatal("task fields leaked into ordinary worker")
			}
		}
	}
}
