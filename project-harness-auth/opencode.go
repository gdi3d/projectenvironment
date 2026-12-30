package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
)

type openCodeCredential struct {
	ID          string         `json:"id"`
	Integration string         `json:"integrationID"`
	Label       string         `json:"label"`
	Active      bool           `json:"active"`
	Value       map[string]any `json:"value"`
}

func decodeOpenCode(data []byte) ([]openCodeCredential, error) {
	var records []openCodeCredential
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if len(data) > maxAuthBytes || !json.Valid(data) || decoder.Decode(&records) != nil || records == nil {
		return nil, errors.New("expected an OpenCode v2 credential export")
	}
	for _, record := range records {
		if !argumentID(record.ID) || !argumentID(record.Integration) || len(record.Value) == 0 {
			return nil, errors.New("OpenCode export contains an invalid credential")
		}
	}
	return records, nil
}

func openCodeSource(ctx context.Context, options updateOptions) ([]openCodeCredential, error) {
	var data []byte
	var err error
	if options.from != "" {
		data, err = readAuthFile(options.from)
	} else {
		directory, err := homeDirectory("XDG_DATA_HOME", ".local/share")
		if err != nil {
			return nil, err
		}
		db := filepath.Join(directory, "opencode", "opencode.db")
		if _, err := os.Stat(db); err != nil {
			return nil, fmt.Errorf("find the admin OpenCode store: %w", err)
		}
		binary, err := exec.LookPath("opencode")
		if err != nil {
			return nil, errors.New("install OpenCode v2 on PATH or supply an export with --from")
		}
		if options.dryRun {
			// A standalone OpenCode invocation can migrate its store or write logs.
			// Preview the import without starting either the admin or project CLI.
			return nil, nil
		}
		return exportActiveOpenCode(ctx, binary, options.integration)
	}
	if err != nil {
		return nil, err
	}
	return activeOpenCodeCredentials(data, options.integration)
}

func exportActiveOpenCode(ctx context.Context, binary, integration string) ([]openCodeCredential, error) {
	args := []string{"auth", "export", "--standalone"}
	if integration != "" {
		args = append(args, integration)
	}
	data, err := runCommand(ctx, "/", nil, binary, args...)
	if err != nil {
		return nil, fmt.Errorf("export the admin OpenCode login: %w", err)
	}
	return activeOpenCodeCredentials(data, integration)
}

func activeOpenCodeCredentials(data []byte, integration string) ([]openCodeCredential, error) {
	records, err := decodeOpenCode(data)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var active []openCodeCredential
	for _, record := range records {
		if !record.Active || (integration != "" && record.Integration != integration) {
			continue
		}
		if seen[record.Integration] {
			return nil, fmt.Errorf("OpenCode integration %q has more than one active login", record.Integration)
		}
		seen[record.Integration] = true
		active = append(active, record)
	}
	if len(active) == 0 {
		if integration != "" {
			return nil, fmt.Errorf("no active OpenCode login for %q", integration)
		}
		return nil, errors.New("no active OpenCode logins in the source")
	}
	return active, nil
}

func openCodeAsProject(ctx context.Context, p prjenv, t target, input []byte, args ...string) ([]byte, error) {
	// Use a neutral working directory rather than the checkout's OpenCode config.
	command := []string{"/bin/sh", "-ec", `cd /; exec "$@"`, "prjauth", t.paths.Binary, "auth"}
	return p.activate(ctx, t.project, input, append(command, args...)...)
}

func projectOpenCodeCredentials(ctx context.Context, p prjenv, t target, integration string) ([]openCodeCredential, error) {
	data, err := openCodeAsProject(ctx, p, t, nil, "export", "--standalone", integration)
	if err != nil {
		return nil, fmt.Errorf("read the project's OpenCode login: %w", err)
	}
	return decodeOpenCode(data)
}

func updateOpenCode(ctx context.Context, p prjenv, target target, incoming []openCodeCredential) error {
	var failures []error
	for _, credential := range incoming {
		if err := replaceOpenCodeLogin(ctx, p, target, credential); err != nil {
			failures = append(failures, fmt.Errorf("integration %s: %w", credential.Integration, err))
		}
	}
	return errors.Join(failures...)
}

func replaceOpenCodeLogin(ctx context.Context, p prjenv, target target, credential openCodeCredential) error {
	existing, err := projectOpenCodeCredentials(ctx, p, target, credential.Integration)
	if err != nil {
		return err
	}
	var oldID string
	for _, record := range existing {
		if record.Integration != credential.Integration || !record.Active {
			continue
		}
		if record.Label == credential.Label && reflect.DeepEqual(record.Value, credential.Value) {
			return nil
		}
		oldID = record.ID
		break
	}
	// OpenCode ignores imports whose IDs already exist. Import a fresh ID and
	// confirm it became active before removing the old active record.
	credential.ID = credentialID()
	data, err := json.Marshal([]openCodeCredential{credential})
	if err != nil {
		return errors.New("encode OpenCode credential")
	}
	if _, err := openCodeAsProject(ctx, p, target, data, "import", "--standalone"); err != nil {
		return fmt.Errorf("import OpenCode login: %w", err)
	}
	if _, err := openCodeAsProject(ctx, p, target, nil, "switch", "--standalone", credential.Integration, credential.ID); err != nil {
		return fmt.Errorf("activate the imported OpenCode login: %w", err)
	}
	imported, err := projectOpenCodeCredentials(ctx, p, target, credential.Integration)
	if err != nil {
		return err
	}
	for _, record := range imported {
		if record.ID == credential.ID && record.Active {
			if oldID != "" {
				if _, err := openCodeAsProject(ctx, p, target, nil, "logout", "--standalone", credential.Integration, oldID); err != nil {
					return fmt.Errorf("new login is active, but the prior record could not be removed: %w", err)
				}
			}
			return nil
		}
	}
	return errors.New("OpenCode did not activate the imported login")
}

func credentialID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
