package main

import (
	"io"
	"slices"
	"testing"
)

func TestUpdateSelectors(t *testing.T) {
	options, err := parseUpdate([]string{"--all", "--dry-run"}, io.Discard)
	if err != nil || !options.allProjects || !options.dryRun || !slices.Equal(options.harnesses, supportedHarnesses) {
		t.Fatalf("all selectors did not resolve: %v", err)
	}
	options, err = parseUpdate([]string{"--harness", "claude", "--harness", "codex", "--project", "app"}, io.Discard)
	if err != nil || !slices.Equal(options.harnesses, []string{"claude", "codex"}) ||
		!slices.Equal(options.projects, []string{"app"}) {
		t.Fatalf("named selectors did not resolve: %v", err)
	}
	for _, args := range [][]string{
		{"--all", "--project", "app"},
		{"--all-projects"},
		{"--all-harness", "--harness", "claude", "--project", "app"},
		{"--all-projects", "--project", "app", "--harness", "claude"},
		{"--all", "--from", "/source.json"},
		{"--harness", "codex", "--integration", "openai", "--project", "app"},
		{"--harness", "*", "--project", "app"},
	} {
		if _, err := parseUpdate(args, io.Discard); err == nil {
			t.Errorf("expected invalid options to fail: %v", args)
		}
	}
}

func TestOpenCodeSourceSelectsActiveIntegration(t *testing.T) {
	data := []byte(`[
		{"id":"one","integrationID":"openai","label":"work","active":true,"value":{"type":"synthetic"}},
		{"id":"two","integrationID":"openai","label":"old","active":false,"value":{"type":"synthetic"}},
		{"id":"three","integrationID":"anthropic","label":"personal","active":true,"value":{"type":"synthetic"}}
	]`)
	credentials, err := activeOpenCodeCredentials(data, "openai")
	if err != nil || len(credentials) != 1 || credentials[0].ID != "one" {
		t.Fatalf("expected only the selected active login: %v", err)
	}
	if _, err := activeOpenCodeCredentials(data, "missing"); err == nil {
		t.Fatal("expected an error for an integration with no active login")
	}
	if _, err := decodeOpenCode([]byte(`{"openai":{"type":"oauth"}}`)); err == nil {
		t.Fatal("expected legacy auth.json to be rejected")
	}
}
