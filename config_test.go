package main

import "testing"

func TestRemovedAuthSettingsAreIgnored(t *testing.T) {
	const registry = `
[projects.example]
project_folder = "/checkout"
harnesses = ["claude"]
auth = "shared"

[harnesses.claude]
auth_template = "/old/template.json"
`
	cfg, err := decodeConfig([]byte(registry))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Projects["example"].Workspace != "/checkout" || cfg.Harnesses["claude"].Binary == "" {
		t.Fatal("legacy auth settings prevented loading the project or harness")
	}
	if _, err := decodeConfig([]byte(registry + "typo = true\n")); err == nil {
		t.Fatal("unrelated unknown settings should still fail validation")
	}
}
