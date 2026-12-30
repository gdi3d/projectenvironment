package main

import "testing"

func TestScopedTerminalPreservesOtherActions(t *testing.T) {
	target := t3Project{ID: "existing", Scripts: []object{
		{"id": "test", "name": "Run tests", "command": "go test ./..."},
	}}
	scripts := scopedTerminalScripts(target, "example", "/srv/it's here/projects.toml")
	if len(scripts) != 2 || scripts[0]["command"] != "go test ./..." || len(target.Scripts) != 1 {
		t.Fatalf("expected to add one action without changing existing actions: %v", scripts)
	}
	action := scripts[1]
	const command = `exec /usr/local/bin/prjenv activate example --prj-file-path '/srv/it'"'"'s here/projects.toml'`
	if action["name"] != "Shell for example" || action["command"] != command || action["runOnWorktreeCreate"] != false {
		t.Fatalf("unexpected terminal action: %v", action)
	}
	if id := action["id"].(string); len(id) > 24 {
		t.Fatalf("T3 action ID is too long: %q", id)
	}
	target.Scripts = scripts
	if scripts := scopedTerminalScripts(target, "example", "/srv/it's here/projects.toml"); scripts != nil {
		t.Fatalf("sync should not change an up-to-date action: %v", scripts)
	}
	action["name"] = "Scoped PrjEnv Terminal"
	updated := scopedTerminalScripts(target, "example", "/new/projects.toml")
	if len(updated) != 2 || updated[1]["id"] != action["id"] || updated[1]["name"] != "Shell for example" ||
		updated[1]["command"] == action["command"] {
		t.Fatalf("expected to update the existing action without adding a duplicate: %v", updated)
	}
}

func TestPlanRegistersOrUpgradesPrjenvProvider(t *testing.T) {
	cfg, err := decodeConfig([]byte(`
[projects.example]
workspace = "/workspace/example"
harnesses = ["claude"]
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.filename = "/etc/project-launcher/projects.toml"
	id := providerID("example", "claude")
	legacyEnvironment := []any{
		object{"name": legacyProjectVariable, "value": "example"},
		object{"name": legacyHarnessVariable, "value": "claude"},
		object{"name": "PROJECT_LAUNCHER_CONFIG", "value": cfg.filename},
		object{"name": "PROJECT_LAUNCH_MODE", "value": "harness"},
		object{"name": "PRJENV_CONFIG", "value": "/old/projects.toml"},
		object{"name": "CUSTOM_SETTING", "value": "keep"},
	}
	for _, path := range []string{"", "/usr/local/bin/run-as-project", "/usr/local/bin/project-launcher", launcherPath} {
		name := path
		if name == "" {
			name = "fresh"
		}
		t.Run(name, func(t *testing.T) {
			var projects []t3Project
			settings := t3Settings{Providers: map[string]object{}}
			if path != "" {
				projects = []t3Project{{ID: "existing", WorkspaceRoot: "/workspace/example"}}
				settings.Providers[id] = object{
					"driver":      "claudeAgent",
					"enabled":     true,
					"config":      object{"binaryPath": path},
					"environment": legacyEnvironment,
				}
			}
			plan, err := makePlan(cfg, projects, settings)
			if err != nil {
				t.Fatal(err)
			}
			if (len(plan.projects) == 1) != (path == "") {
				t.Fatalf("unexpected project provisioning: %v", plan.projects)
			}
			if (len(plan.actions) == 1) != (path != "") {
				t.Fatalf("expected a direct action update only for an existing project: %v", plan.actions)
			}
			if len(plan.providers) != 1 || plan.providers[0].ID != id {
				t.Fatalf("expected upsert of %q, got %v", id, plan.providers)
			}
			instance := plan.providers[0].Instance
			if got := instance["config"].(object)["binaryPath"]; got != "/usr/local/bin/prjenv" {
				t.Errorf("provider binary path = %q", got)
			}
			want := map[string]string{
				"PRJENV_PROJECT_FILE_PATH": cfg.filename,
				launchModeVariable:         launchModeHarness,
				projectVariable:            "example",
				harnessVariable:            "claude",
			}
			if path != "" {
				want["CUSTOM_SETTING"] = "keep"
			}
			for _, entry := range instance["environment"].([]any) {
				env := entry.(object)
				name := env["name"].(string)
				if value, ok := want[name]; !ok || value != env["value"] {
					t.Errorf("unexpected provider environment entry %v", env)
				}
				delete(want, name)
			}
			if len(want) != 0 {
				t.Errorf("missing provider environment entries: %v", want)
			}
		})
	}
}
