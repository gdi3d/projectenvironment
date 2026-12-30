package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectFolderKeys(t *testing.T) {
	const entry = "[projects.example]\nharnesses = [\"claude\"]\n"
	for _, field := range []string{"project_folder", "workspace"} {
		cfg, err := decodeConfig([]byte(entry + field + " = \"/checkout\""))
		if err != nil || cfg.Projects["example"].Workspace != "/checkout" {
			t.Fatalf("%s did not resolve: %v", field, err)
		}
	}
	if _, err := decodeConfig([]byte(entry + "workspace = \"/old\"\nproject_folder = \"/new\"")); err == nil {
		t.Fatal("expected conflicting folder keys to fail")
	}
	if _, err := decodeConfig([]byte(entry + "project_folder = \"/checkout\"\nhost_project_folder = \"repos/example\"")); err == nil {
		t.Fatal("expected a host path without [compose] to fail")
	}
}

func TestManagedMountDriftAndConflict(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"source", "different"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	docker := `#!/bin/sh
printf '{"services":{"t3":{"volumes":%s}}}' "$TEST_VOLUMES"
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(docker), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv(runtimeContext, "")
	t.Setenv("TEST_VOLUMES", "[]")
	cfg, err := decodeConfig([]byte(`
[compose]
file = "compose.yaml"
service = "t3"

[projects.example]
project_folder = "/checkout"
host_project_folder = "source"
harnesses = ["claude"]
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.filename = filepath.Join(dir, "projects.toml")
	plan, err := cfg.planMounts(context.Background())
	if err != nil || !plan.changed || !strings.Contains(string(plan.data), `target: "/checkout"`) {
		t.Fatalf("unexpected first override: %s (%v)", plan.data, err)
	}
	if err := os.WriteFile(plan.filename, plan.data, 0600); err != nil {
		t.Fatal(err)
	}
	next, err := cfg.planMounts(context.Background())
	if err != nil || next.changed {
		t.Fatalf("same override should be up to date: %+v (%v)", next, err)
	}
	t.Setenv("TEST_VOLUMES", `[{"type":"bind","source":"`+filepath.Join(dir, "different")+`","target":"/checkout"}]`)
	if _, err := cfg.planMounts(context.Background()); err == nil || !strings.Contains(err.Error(), "already mounts") {
		t.Fatalf("expected a conflicting base mount to fail, got %v", err)
	}
}
