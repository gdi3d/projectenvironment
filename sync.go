package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	projectVariable    = "PRJENV_PROJECT"
	harnessVariable    = "PRJENV_HARNESS"
	launchModeVariable = "PRJENV_MODE"
	launchModeHarness  = "harness"

	legacyProjectVariable = "PROJECT_LAUNCH_ID"
	legacyHarnessVariable = "PROJECT_LAUNCH_HARNESS"
)

type object = map[string]any

type t3Settings struct {
	Providers map[string]object `json:"providerInstances"`
	Overrides map[string]object `json:"projectSettingsOverrides"`
}

type t3Project struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	HasCustomTitle bool     `json:"hasCustomTitle"`
	WorkspaceRoot  string   `json:"workspaceRoot"`
	DeletedAt      *string  `json:"deletedAt"`
	Scripts        []object `json:"scripts"`
}

type change struct {
	Action    string `json:"action"`
	Project   string `json:"project,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Model     string `json:"model,omitempty"`
	Name      string `json:"name,omitempty"`
}

type provisionProject struct{ id, workspace string }

type projectActionUpdate struct {
	id      string
	scripts []object
}

type providerMutation struct {
	Operation string `json:"operation"`
	ID        string `json:"instanceId"`
	Instance  object `json:"instance"`
}

type syncPlan struct {
	projects  []provisionProject
	actions   []projectActionUpdate
	providers []providerMutation
	enable    []providerMutation
	overrides map[string]object
	changes   []change
}

func syncProjects(ctx context.Context, filename string, out, diagnostics io.Writer, dryRun, asJSON bool) error {
	filename, err := filepath.Abs(filename)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(filename)
	if err != nil {
		return err
	}
	if problems := cfg.validateContainer(); len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	if !dryRun {
		// Different lock from the account registry: T3 may probe a launcher as settings apply.
		directory := filepath.Join(stateDirectory, "sync")
		if err := os.MkdirAll(directory, 0755); err != nil {
			return err
		}
		lock, err := lockDirectory(directory)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	client, err := openT3(ctx, diagnostics)
	if err != nil {
		return err
	}
	defer client.close()

	projects, settings, err := client.snapshot(ctx)
	if err != nil {
		return err
	}
	plan, err := makePlan(cfg, projects, settings)
	if err != nil {
		return err
	}
	if !dryRun {
		if err := client.apply(ctx, cfg, plan); err != nil {
			return err
		}
	}
	if asJSON {
		if plan.changes == nil {
			plan.changes = []change{}
		}
		return writeJSON(out, map[string]any{"dry_run": dryRun, "changes": plan.changes})
	}
	if len(plan.changes) == 0 {
		_, err = fmt.Fprintln(out, "T3 projects, providers, and actions are already in sync")
		return err
	}
	prefix := ""
	if dryRun {
		prefix = "Would "
	}
	for _, change := range plan.changes {
		switch change.Action {
		case "register-project":
			fmt.Fprintf(out, "%sregister project %s at %s\n", prefix, change.Project, change.Workspace)
		case "set-project-action":
			fmt.Fprintf(out, "%sset project action %q for %s\n", prefix, change.Name, change.Project)
		case "create-provider", "update-provider":
			fmt.Fprintf(out, "%s%s provider %s\n", prefix, strings.TrimSuffix(change.Action, "-provider"), change.Provider)
		case "enable-provider", "disable-provider":
			fmt.Fprintf(out, "%s%s %s for %s\n", prefix, strings.TrimSuffix(change.Action, "-provider"), change.Provider, change.Project)
		case "set-default-model":
			fmt.Fprintf(out, "%sset the default model for %s to %s (%s)\n", prefix, change.Project, change.Model, change.Provider)
		}
	}
	return nil
}

func providerID(projectID, harnessID string) string {
	return "project-" + harnessID + "--" + projectID
}

func isManaged(id string, instance object) bool {
	if instance == nil {
		return false
	}
	settings, _ := instance["config"].(map[string]any)
	// Recognize both former entry points so sync upgrades existing providers in place.
	if !managedLauncherPath(settings["binaryPath"]) && !managedLauncherPath(settings["commandPath"]) {
		return false
	}
	var projectID, harnessID string
	environment, _ := instance["environment"].([]any)
	for _, entry := range environment {
		entry, _ := entry.(map[string]any)
		switch entry["name"] {
		case projectVariable, legacyProjectVariable:
			projectID, _ = entry["value"].(string)
		case harnessVariable, legacyHarnessVariable:
			harnessID, _ = entry["value"].(string)
		}
	}
	return projectID != "" && harnessID != "" && id == providerID(projectID, harnessID)
}

func managedLauncherPath(value any) bool {
	switch value {
	case launcherPath, "/usr/local/bin/project-launcher", "/usr/local/bin/run-as-project":
		return true
	default:
		return false
	}
}

func matchingProject(projects []t3Project, workspace string) (t3Project, error) {
	canonical := realPath(workspace)
	var matches []t3Project
	for _, p := range projects {
		if p.DeletedAt == nil && realPath(p.WorkspaceRoot) == canonical {
			matches = append(matches, p)
		}
	}
	switch len(matches) {
	case 0:
		return t3Project{}, nil
	case 1:
		return matches[0], nil
	default:
		return t3Project{}, fmt.Errorf("several T3 projects match %s; resolve the duplicate before syncing", workspace)
	}
}

func realPath(filename string) string {
	if resolved, err := filepath.EvalSymlinks(filename); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(filename)
}

func makePlan(cfg config, projects []t3Project, settings t3Settings) (syncPlan, error) {
	plan := syncPlan{overrides: map[string]object{}}
	owners := map[string]string{}
	labels := map[string]string{}
	active := map[string]bool{}
	registered := map[string]bool{}
	defaults := map[string]change{}
	for _, p := range projects {
		labels[p.ID] = p.Title
		active[p.ID] = p.DeletedAt == nil
	}
	for _, id := range sortedKeys(cfg.Projects) {
		definition := cfg.Projects[id]
		target, err := matchingProject(projects, definition.Workspace)
		if err != nil {
			return plan, err
		}
		if target.ID == "" {
			plan.projects = append(plan.projects, provisionProject{id, definition.Workspace})
			plan.changes = append(plan.changes, change{Action: "register-project", Project: id, Workspace: definition.Workspace})
			plan.changes = append(plan.changes, change{Action: "set-project-action", Project: id, Name: terminalActionName(id)})
		} else {
			labels[target.ID] = id
			registered[target.ID] = true
			if scripts := scopedTerminalScripts(target, id, cfg.filename); scripts != nil {
				plan.actions = append(plan.actions, projectActionUpdate{target.ID, scripts})
				plan.changes = append(plan.changes, change{Action: "set-project-action", Project: id, Name: terminalActionName(id)})
			}
		}
		title := id
		if target.HasCustomTitle && target.Title != "" {
			title = target.Title
		}
		for _, name := range definition.Harnesses {
			h := cfg.Harnesses[name]
			provider := providerID(id, name)
			owners[provider] = target.ID
			current := settings.Providers[provider]
			if current != nil && !isManaged(provider, current) {
				return plan, fmt.Errorf("T3 provider %s already exists and is not managed by the launcher", provider)
			}
			instance, err := makeInstance(current, id, title, filepath.Base(definition.Workspace), h, cfg.filename)
			if err != nil {
				return plan, err
			}
			changed := !reflect.DeepEqual(current, instance)
			enabled, _ := instance["enabled"].(bool)
			if changed || !enabled {
				action := "update-provider"
				if current == nil {
					action = "create-provider"
				}
				plan.changes = append(plan.changes, change{Action: action, Project: id, Provider: provider})
			}
			if changed {
				plan.providers = append(plan.providers, providerMutation{"upsert", provider, instance})
			}
			if !enabled {
				updated := copyObject(instance)
				updated["enabled"] = true
				plan.enable = append(plan.enable, providerMutation{"upsert", provider, updated})
			}
			if target.ID == "" {
				plan.changes = append(plan.changes, change{Action: "enable-provider", Project: id, Provider: provider})
			}
		}
		if definition.DefaultModel != "" {
			selection := change{
				Action:   "set-default-model",
				Project:  id,
				Provider: providerID(id, definition.DefaultHarness),
				Model:    definition.DefaultModel,
			}
			if target.ID == "" {
				plan.changes = append(plan.changes, selection)
			} else {
				defaults[target.ID] = selection
			}
		}
	}
	// T3 enables these built-ins even when they have no explicit settings entry.
	otherProviders := map[string]bool{"codex": true, "claudeAgent": true}
	for _, key := range sortedKeys(settings.Providers) {
		instance := settings.Providers[key]
		if !isManaged(key, instance) {
			otherProviders[key] = true
			continue
		}
		if _, wanted := owners[key]; !wanted && instance["enabled"] == true {
			disabled := copyObject(instance)
			disabled["enabled"] = false
			plan.providers = append(plan.providers, providerMutation{"upsert", key, disabled})
			plan.changes = append(plan.changes, change{Action: "update-provider", Provider: key})
		}
	}

	for id := range settings.Overrides {
		if _, found := active[id]; !found {
			active[id] = false
		}
	}
	providers := append(sortedKeys(owners), sortedKeys(otherProviders)...)
	for _, id := range sortedKeys(active) {
		label := labels[id]
		if label == "" {
			label = id
		}
		previous := settings.Overrides[id]
		old, _ := previous["providerInstances"].(map[string]any)
		next := copyObject(old)
		for _, key := range sortedKeys(old) {
			if isManaged(key, settings.Providers[key]) {
				delete(next, key)
			}
		}
		if active[id] {
			for _, key := range providers {
				owner, managed := owners[key]
				if !managed && !registered[id] {
					continue
				}
				enabled := owner == id
				providerOverride, _ := old[key].(map[string]any)
				override := copyObject(providerOverride)
				override["enabled"] = enabled
				next[key] = override
				if !reflect.DeepEqual(old[key], next[key]) {
					action := "disable-provider"
					if enabled {
						action = "enable-provider"
					}
					plan.changes = append(plan.changes, change{Action: action, Project: label, Provider: key})
				}
			}
		}
		for _, key := range sortedKeys(old) {
			if _, retained := next[key]; !retained {
				plan.changes = append(plan.changes, change{Action: "disable-provider", Project: label, Provider: key})
			}
		}
		override := copyObject(previous)
		if (len(next) > 0 || len(old) > 0) && !reflect.DeepEqual(old, next) {
			override["providerInstances"] = next
		}
		if desired, ok := defaults[id]; ok {
			current, _ := previous["defaultModelSelection"].(map[string]any)
			if current["instanceId"] != desired.Provider || current["model"] != desired.Model {
				override["defaultModelSelection"] = object{"instanceId": desired.Provider, "model": desired.Model}
				plan.changes = append(plan.changes, desired)
			}
		}
		if len(override) > 0 && !reflect.DeepEqual(previous, override) {
			plan.overrides[id] = override
		}
	}
	return plan, nil
}

func terminalActionName(projectID string) string {
	return "Shell for " + projectID
}

// Return the updated action list, or nil if no change is needed.
func scopedTerminalScripts(target t3Project, projectID, filename string) []object {
	// T3 action IDs are limited to 24 characters. Use a stable ID per T3 project.
	digest := sha256.Sum256([]byte(target.ID))
	actionID := fmt.Sprintf("prjenv-%x", digest[:8])
	action := object{
		"id":                  actionID,
		"name":                terminalActionName(projectID),
		"command":             "exec " + launcherPath + " activate " + projectID + " --prj-file-path '" + strings.ReplaceAll(filename, "'", "'\"'\"'") + "'",
		"icon":                "configure",
		"runOnWorktreeCreate": false,
	}
	for i, script := range target.Scripts {
		if script["id"] != actionID {
			continue
		}
		if reflect.DeepEqual(script, action) {
			return nil
		}
		scripts := slices.Clone(target.Scripts)
		scripts[i] = action
		return scripts
	}
	return append(slices.Clone(target.Scripts), action)
}

func makeInstance(current object, projectID, title, workspaceName string, h harness, filename string) (object, error) {
	instance := copyObject(current)
	enabled, _ := instance["enabled"].(bool)
	instance["driver"], instance["enabled"] = h.Driver, enabled
	if name, _ := instance["displayName"].(string); name == "" || name == h.Name+" – "+workspaceName {
		instance["displayName"] = h.Name + " – " + title
	}
	oldConfig, _ := instance["config"].(map[string]any)
	config := copyObject(oldConfig)
	if h.Driver == "acpRegistry" {
		delete(config, "binaryPath")
		config["source"], config["commandPath"], config["commandArgs"] = "local", launcherPath, []any{}
	} else {
		delete(config, "commandPath")
		delete(config, "commandArgs")
		delete(config, "source")
		config["binaryPath"] = launcherPath
	}
	if h.Driver == "codex" {
		config["setupMode"] = "existing"
	}
	if h.Driver == "opencode" {
		if server, _ := config["serverUrl"].(string); server != "" {
			return nil, fmt.Errorf("provider %s has an external server URL; clear it to use the project launcher", providerID(projectID, h.ID))
		}
	}
	instance["config"] = config
	existingEnv, _ := instance["environment"].([]any)
	environment := make([]any, 0, len(existingEnv)+4)
	for _, entry := range existingEnv {
		value, _ := entry.(map[string]any)
		switch value["name"] {
		case projectVariable, harnessVariable, projectFilePathEnv, launchModeVariable,
			legacyProjectVariable, legacyHarnessVariable, "PRJENV_CONFIG", "PROJECT_LAUNCHER_CONFIG", "PROJECT_LAUNCH_MODE":
		default:
			environment = append(environment, entry)
		}
	}
	instance["environment"] = append(environment,
		object{"name": projectVariable, "value": projectID, "sensitive": false},
		object{"name": harnessVariable, "value": h.ID, "sensitive": false},
		object{"name": projectFilePathEnv, "value": filename, "sensitive": false},
		object{"name": launchModeVariable, "value": launchModeHarness, "sensitive": false},
	)
	return instance, nil
}

func copyObject(value object) object {
	result := make(object, len(value))
	for key, field := range value {
		result[key] = field
	}
	return result
}

type t3Client struct {
	baseDir, token, sessionID string
	origin                    *url.URL
	http                      *http.Client
	socket                    *websocket.Conn
	nextID                    int
	diagnostics               io.Writer
}

func openT3(ctx context.Context, diagnostics io.Writer) (*t3Client, error) {
	baseDir, err := t3BaseDir()
	if err != nil {
		return nil, err
	}
	state := filepath.Join(baseDir, "userdata", "server-runtime.json")
	data, err := os.ReadFile(state)
	if err != nil {
		return nil, fmt.Errorf("start T3 before syncing: %w", err)
	}
	var record struct {
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("read T3 runtime record: %w", err)
	}
	origin, err := url.Parse(record.Origin)
	if err != nil || origin.Scheme != "http" || origin.User != nil ||
		(origin.Hostname() != "127.0.0.1" && origin.Hostname() != "::1" && origin.Hostname() != "localhost") {
		return nil, errors.New("T3 settings sync requires the local loopback origin")
	}
	client := &t3Client{
		baseDir: baseDir, origin: origin, diagnostics: diagnostics,
		http: &http.Client{
			Transport: &http.Transport{}, // The settings connection stays on loopback.
			Timeout:   10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	// T3 requires orchestration:operate to change project-level provider assignments.
	output, err := client.run(ctx, "auth", "session", "issue", "--scope", "orchestration:read",
		"--scope", "orchestration:operate", "--scope", "settings:write", "--scope", "providers:manage", "--ttl", "5m", "--json")
	if err != nil {
		return nil, fmt.Errorf("issue local T3 settings session: %w", err)
	}
	var credentials struct {
		Token     string `json:"token"`
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(output, &credentials); err != nil || credentials.Token == "" || credentials.SessionID == "" {
		return nil, errors.New("T3 did not return a local settings session")
	}
	client.token, client.sessionID = credentials.Token, credentials.SessionID
	var response struct {
		Ticket string `json:"ticket"`
	}
	if err := client.getJSON(ctx, http.MethodPost, "/api/auth/websocket-ticket/rpc", &response); err != nil {
		client.close()
		return nil, err
	}
	endpoint := origin.ResolveReference(&url.URL{Path: "/ws"})
	endpoint.Scheme = "ws"
	endpoint.RawQuery = url.Values{
		"orchestrationProtocol": {"2"},
		"clientCapabilities":    {"settingsSecretReferences,httpUsageLimitSources"},
		"wsTicket":              {response.Ticket},
	}.Encode()
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	client.socket, _, err = dialer.DialContext(ctx, endpoint.String(), nil)
	if err != nil {
		client.close()
		return nil, fmt.Errorf("connect to T3 settings WebSocket: %w", err)
	}
	client.socket.SetReadLimit(64 << 20)
	return client, nil
}

func (c *t3Client) close() {
	if c.socket != nil {
		c.socket.Close()
	}
	c.http.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.run(ctx, "auth", "session", "revoke", c.sessionID); err != nil {
		fmt.Fprintln(c.diagnostics, "Could not revoke the sync session; it expires in five minutes.")
	}
}

func (c *t3Client) run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "t3", append(args, "--base-dir", c.baseDir)...)
	return cmd.Output()
}

func (c *t3Client) getJSON(ctx context.Context, method, path string, response any) error {
	endpoint := c.origin.ResolveReference(&url.URL{Path: path})
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	result, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer result.Body.Close()
	if result.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: T3 returned HTTP %d", path, result.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(result.Body, 64<<20)).Decode(response)
}

func (c *t3Client) rpc(method string, payload, response any) error {
	c.nextID++
	id := strconv.Itoa(c.nextID)
	deadline := time.Now().Add(15 * time.Second)
	if err := c.socket.SetReadDeadline(deadline); err != nil {
		return err
	}
	if err := c.socket.SetWriteDeadline(deadline); err != nil {
		return err
	}
	if err := c.socket.WriteJSON(object{
		"_tag": "Request", "id": id, "tag": method, "payload": payload, "headers": []any{},
	}); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	for {
		var frame struct {
			Tag       string `json:"_tag"`
			RequestID string `json:"requestId"`
			Exit      struct {
				Tag   string          `json:"_tag"`
				Value json.RawMessage `json:"value"`
			} `json:"exit"`
		}
		if err := c.socket.ReadJSON(&frame); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		if frame.Tag == "Defect" {
			return fmt.Errorf("%s: T3 reported an RPC error; check the server log", method)
		}
		if frame.Tag != "Exit" || frame.RequestID != id {
			continue
		}
		if frame.Exit.Tag != "Success" {
			return fmt.Errorf("%s: T3 rejected the request; check the server log", method)
		}
		if response == nil {
			return nil
		}
		return json.Unmarshal(frame.Exit.Value, response)
	}
}

func (c *t3Client) snapshot(ctx context.Context) ([]t3Project, t3Settings, error) {
	var projects struct {
		Projects []t3Project `json:"projects"`
	}
	var settings t3Settings
	if err := c.getJSON(ctx, http.MethodGet, "/api/projects", &projects); err != nil {
		return nil, settings, err
	}
	err := c.rpc("server.getSettings", object{}, &settings)
	return projects.Projects, settings, err
}

func (c *t3Client) apply(ctx context.Context, cfg config, plan syncPlan) error {
	for _, p := range plan.projects {
		if _, err := c.run(ctx, "project", "add", "--title", p.id, p.workspace); err != nil {
			var snapshot struct {
				Projects []t3Project `json:"projects"`
			}
			// A user may have added the project in T3 since we built the plan.
			if snapshotErr := c.getJSON(ctx, http.MethodGet, "/api/projects", &snapshot); snapshotErr != nil {
				return fmt.Errorf("register %s: %w", p.id, err)
			}
			target, matchErr := matchingProject(snapshot.Projects, p.workspace)
			if matchErr != nil || target.ID == "" {
				return fmt.Errorf("register %s: %w", p.id, err)
			}
		}
	}
	for _, mutation := range plan.providers {
		if err := c.rpc("server.updateSettings", object{
			"patch": object{}, "providerInstanceMutation": mutation,
		}, nil); err != nil {
			return fmt.Errorf("provider %s: %w", mutation.ID, err)
		}
	}
	// Get real IDs for any new projects and retain the latest unrelated settings.
	if len(plan.projects) > 0 || len(plan.providers) > 0 || len(plan.overrides) > 0 || len(plan.enable) > 0 || len(plan.actions) > 0 {
		projects, settings, err := c.snapshot(ctx)
		if err != nil {
			return err
		}
		latest, err := makePlan(cfg, projects, settings)
		if err != nil {
			return err
		}
		if len(latest.projects) != 0 || len(latest.providers) != 0 {
			return errors.New("T3 projects or providers changed during sync; run sync again")
		}
		if len(latest.overrides) > 0 {
			if err := c.rpc("server.updateSettings", object{"patch": object{"projectSettingsOverrides": latest.overrides}}, nil); err != nil {
				return err
			}
		}
		// Apply the project overrides before making a provider enabled by default.
		for _, mutation := range latest.enable {
			if err := c.rpc("server.updateSettings", object{
				"patch": object{}, "providerInstanceMutation": mutation,
			}, nil); err != nil {
				return fmt.Errorf("enable provider %s: %w", mutation.ID, err)
			}
		}
		for _, action := range latest.actions {
			if err := c.rpc("projects.mutate", object{
				"type": "project.update", "commandId": rand.Text(), "projectId": action.id, "scripts": action.scripts,
			}, nil); err != nil {
				return fmt.Errorf("set project terminal action for %s: %w", action.id, err)
			}
		}
	}
	return nil
}
