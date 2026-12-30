package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"
)

const (
	projectFilePathEnv = "PRJENV_PROJECT_FILE_PATH"
	projectUserPrefix  = "prj-"
	runtimeContext     = "PRJENV_CONTEXT"
)

var (
	stateDirectory = "/var/lib/project-launcher"
	launcherPath   = "/usr/local/bin/prjenv"
	slug           = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	errConfigPath  = errors.New("pass the path to the project TOML file with --prj-file-path <path> or " + projectFilePathEnv)
)

type project struct {
	Workspace      string   `toml:"project_folder" json:"workspace"`
	LegacyFolder   *string  `toml:"workspace,omitempty" json:"-"`
	HostFolder     string   `toml:"host_project_folder,omitempty" json:"host_project_folder,omitempty"`
	Harnesses      []string `toml:"harnesses" json:"harnesses"`
	DefaultHarness string   `toml:"default_harness,omitempty" json:"default_harness,omitempty"`
	DefaultModel   string   `toml:"default_model,omitempty" json:"default_model,omitempty"`
}

type harness struct {
	ID     string   `toml:"-" json:"id"`
	Name   string   `toml:"name" json:"name"`
	Driver string   `toml:"driver" json:"driver"`
	Binary string   `toml:"binary" json:"binary,omitempty"`
	Args   []string `toml:"args" json:"args,omitempty"`
	Status string   `toml:"-" json:"status"`
}

var builtInHarnesses = []harness{
	{ID: "codex", Name: "Codex", Driver: "codex", Binary: "/opt/agent-harnesses/codex/bin/codex"},
	{ID: "claude", Name: "Claude Code", Driver: "claudeAgent", Binary: "/opt/agent-harnesses/claude"},
	{ID: "opencode", Name: "OpenCode", Driver: "opencode", Binary: "/opt/agent-harnesses/opencode"},
	// T3's native Grok Build driver runs in-process. Use the local ACP command for UID switching.
	{ID: "grok", Name: "Grok Build", Driver: "acpRegistry", Args: []string{"agent", "stdio"}},
	{ID: "antigravity", Name: "Antigravity", Driver: "antigravity"},
	{ID: "kiro", Name: "Kiro", Driver: "kiro"},
	{ID: "pi", Name: "Pi", Driver: "pi"},
	{ID: "muse", Name: "Muse Code", Driver: "muse"},
	{ID: "fx", Name: "fx", Driver: "fx"},
}

type config struct {
	Projects  map[string]project `toml:"projects"`
	Harnesses map[string]harness `toml:"harnesses"`
	Compose   *composeConfig     `toml:"compose"`
	filename  string
}

type composeConfig struct {
	File    string `toml:"file"`
	Service string `toml:"service"`
}

func configPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return os.Getenv(projectFilePathEnv)
}

func t3BaseDir() (string, error) {
	if configured := os.Getenv("T3CODE_HOME"); configured != "" {
		return filepath.Abs(configured)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(home, ".t3"))
}

func decodeConfig(data []byte) (config, error) {
	cfg := config{Projects: map[string]project{}, Harnesses: map[string]harness{}}
	metadata, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return cfg, err
	}
	for _, key := range metadata.Undecoded() {
		// Old registries can keep the removed auth options until they are edited.
		if len(key) == 3 && ((key[0] == "projects" && key[2] == "auth") ||
			(key[0] == "harnesses" && key[2] == "auth_template")) {
			continue
		}
		return cfg, fmt.Errorf("unknown TOML key %s", key)
	}
	if cfg.Compose != nil && (strings.TrimSpace(cfg.Compose.File) == "" ||
		strings.ContainsAny(cfg.Compose.File, "\r\n\x00") || strings.TrimSpace(cfg.Compose.Service) == "") {
		return cfg, errors.New("[compose] requires both file and service")
	}

	overrides := cfg.Harnesses
	cfg.Harnesses = make(map[string]harness, len(builtInHarnesses)+len(overrides))
	for _, entry := range builtInHarnesses {
		entry.Status = "requires-setup"
		if entry.Binary != "" {
			entry.Status = "included-in-image"
		}
		cfg.Harnesses[entry.ID] = entry
	}
	for id, entry := range overrides {
		if !validID(id, 24) {
			return cfg, fmt.Errorf("invalid harness ID %q", id)
		}
		base := cfg.Harnesses[id]
		if entry.Name == "" {
			entry.Name = base.Name
		}
		if entry.Name == "" {
			entry.Name = id
		}
		if entry.Driver == "" {
			entry.Driver = base.Driver
		}
		if entry.Driver != "acpRegistry" && (base.Driver == "" || entry.Driver != base.Driver) {
			return cfg, fmt.Errorf("harness %q: use its catalog driver or acpRegistry for a custom command", id)
		}
		if entry.Driver == "" {
			return cfg, fmt.Errorf("custom harness %q requires driver = \"acpRegistry\"", id)
		}
		if entry.Binary == "" {
			entry.Binary = base.Binary
		}
		if entry.Binary == "" || !path.IsAbs(entry.Binary) {
			return cfg, fmt.Errorf("harness %q needs an absolute binary path inside the container", id)
		}
		if entry.Args == nil {
			entry.Args = base.Args
		}
		entry.ID, entry.Status = id, "configured"
		cfg.Harnesses[id] = entry
	}
	workspaces := map[string]string{}
	for _, id := range sortedKeys(cfg.Projects) {
		p := cfg.Projects[id]
		if !validID(id, 28) {
			return cfg, fmt.Errorf("invalid project ID %q: use a lowercase slug, at most 28 characters", id)
		}
		if p.LegacyFolder != nil {
			if metadata.IsDefined("projects", id, "project_folder") {
				return cfg, fmt.Errorf("project %q: use project_folder or workspace, not both", id)
			}
			p.Workspace, p.LegacyFolder = *p.LegacyFolder, nil
		}
		if !path.IsAbs(p.Workspace) || strings.ContainsAny(p.Workspace, "\r\n\x00") {
			return cfg, fmt.Errorf("project %q needs an absolute project_folder where T3 runs", id)
		}
		if metadata.IsDefined("projects", id, "host_project_folder") &&
			(cfg.Compose == nil || strings.TrimSpace(p.HostFolder) == "" || strings.ContainsAny(p.HostFolder, "\r\n\x00")) {
			return cfg, fmt.Errorf("project %q: host_project_folder needs a valid path and [compose] in the registry", id)
		}
		p.Workspace = path.Clean(p.Workspace)
		if other, ok := workspaces[p.Workspace]; ok {
			return cfg, fmt.Errorf("projects %q and %q use the same workspace %s", other, id, p.Workspace)
		}
		workspaces[p.Workspace] = id
		seen := map[string]bool{}
		for _, name := range p.Harnesses {
			if _, ok := cfg.Harnesses[name]; !ok {
				return cfg, fmt.Errorf("project %q: unknown harness %q; run prjenv harnesses", id, name)
			}
			if seen[name] {
				return cfg, fmt.Errorf("project %q lists harness %q more than once", id, name)
			}
			seen[name] = true
		}
		if p.DefaultHarness != "" && !seen[p.DefaultHarness] {
			return cfg, fmt.Errorf("project %q: default_harness %q must be listed in harnesses", id, p.DefaultHarness)
		}
		if strings.ContainsAny(p.DefaultModel, "\r\n\x00") {
			return cfg, fmt.Errorf("project %q: invalid default_model", id)
		}
		p.DefaultModel = strings.TrimSpace(p.DefaultModel)
		if p.DefaultModel != "" && p.DefaultHarness == "" {
			return cfg, fmt.Errorf("project %q: default_model requires default_harness", id)
		}
		cfg.Projects[id] = p
	}
	return cfg, nil
}

func validID(id string, max int) bool {
	return len(id) <= max && slug.MatchString(id)
}

func loadConfig(filename string) (config, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return config{}, err
	}
	cfg, err := decodeConfig(data)
	if err != nil {
		return config{}, fmt.Errorf("%s: %w", filename, err)
	}
	cfg.filename = filename
	return cfg, nil
}

func (cfg config) catalog() []harness {
	var entries []harness
	added := map[string]bool{}
	for _, entry := range builtInHarnesses {
		entries = append(entries, cfg.Harnesses[entry.ID])
		added[entry.ID] = true
	}
	for _, id := range sortedKeys(cfg.Harnesses) {
		if !added[id] {
			entries = append(entries, cfg.Harnesses[id])
		}
	}
	return entries
}

func (cfg config) validateContainer() []string {
	var problems []string
	if err := executable(launcherPath); err != nil {
		problems = append(problems, fmt.Sprintf("launcher: %v", err))
	}
	service := "the service that runs T3"
	serviceName := strings.TrimSpace(os.Getenv("PRJENV_COMPOSE_SERVICE"))
	if serviceName != "" {
		service = fmt.Sprintf("service %q", serviceName)
	}
	inContainer := os.Getenv(runtimeContext) == "runtime" || serviceName != ""
	workspaces := map[string]string{}
	for _, id := range sortedKeys(cfg.Projects) {
		p := cfg.Projects[id]
		info, err := os.Stat(p.Workspace)
		if errors.Is(err, os.ErrNotExist) && inContainer && p.HostFolder != "" {
			problems = append(problems, fmt.Sprintf("ERROR: %s: no checkout found at %q inside this container.\n"+
				"  On the Docker host, run prjenv check and regenerate the override with prjenv mounts if needed.\n"+
				"  Recreate %s with both the base Compose file and %s.", id, p.Workspace, service, overrideFilename))
		} else if errors.Is(err, os.ErrNotExist) && inContainer {
			mount := "/absolute/host/path/to/" + id + ":" + p.Workspace
			problems = append(problems, fmt.Sprintf(
				"ERROR: %s: no checkout found at %q inside this container (the directory does not exist).\n"+
					"  In your Compose file, add this bind mount to the volumes for %s:\n"+
					"    - %q\n"+
					"  Replace the host path with your checkout's actual path. Relaunch the Compose stack or recreate %s, then rerun prjenv check.",
				id, p.Workspace, service, mount, service,
			))
		} else if err != nil {
			problems = append(problems, fmt.Sprintf("ERROR: %s: could not check the project folder: %v", id, err))
		} else if !info.IsDir() {
			problems = append(problems, fmt.Sprintf("ERROR: %s: project folder %q is not a directory", id, p.Workspace))
		} else if real, err := filepath.EvalSymlinks(p.Workspace); err == nil {
			if other, ok := workspaces[real]; ok {
				problems = append(problems, fmt.Sprintf("%s and %s resolve to the same checkout", other, id))
			}
			workspaces[real] = id
		}
		for _, name := range p.Harnesses {
			h := cfg.Harnesses[name]
			switch {
			case h.Binary == "":
				problems = append(problems, fmt.Sprintf("%s: install %s where T3 runs and set [harnesses.%s].binary", id, h.Name, name))
			default:
				if err := executable(h.Binary); err != nil {
					problems = append(problems, fmt.Sprintf("%s / %s: %v", id, name, err))
				}
			}
		}
	}
	return problems
}

func executable(filename string) error {
	info, err := os.Stat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("%s is not an executable file", filename)
	}
	return nil
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func configEntry(data []byte, id string, p project, compose *composeConfig) ([]byte, []byte, error) {
	if !validID(id, 28) {
		return nil, nil, fmt.Errorf("invalid project ID %q: use a lowercase slug, at most 28 characters", id)
	}
	cfg, err := decodeConfig(data)
	if err != nil {
		return nil, nil, err
	}
	if _, exists := cfg.Projects[id]; exists {
		return nil, nil, fmt.Errorf("project %q already exists; edit its TOML entry instead", id)
	}
	var entry bytes.Buffer
	if compose != nil {
		switch {
		case cfg.Compose == nil:
			fmt.Fprintln(&entry, "[compose]")
			if err := toml.NewEncoder(&entry).Encode(compose); err != nil {
				return nil, nil, err
			}
			fmt.Fprintln(&entry)
		case *cfg.Compose != *compose:
			return nil, nil, errors.New("Compose settings changed while adding the project; run add-project again")
		}
	}
	fmt.Fprintf(&entry, "[projects.%s]\n", id)
	if err := toml.NewEncoder(&entry).Encode(p); err != nil {
		return nil, nil, err
	}
	result := append([]byte{}, data...)
	if len(data) > 0 {
		if data[len(data)-1] != '\n' {
			result = append(result, '\n')
		}
		result = append(result, '\n')
	}
	result = append(result, entry.Bytes()...)
	_, err = decodeConfig(result)
	return result, entry.Bytes(), err
}

func readOptional(filename string) ([]byte, error) {
	data, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func lockDirectory(directory string) (*os.File, error) {
	d, err := os.Open(directory)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(d.Fd()), unix.LOCK_EX); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func writeAtomic(filename string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(filename), ".prjenv-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filename)
}

func configFileMode(filename string) (os.FileMode, error) {
	mode := os.FileMode(0644)
	if info, err := os.Lstat(filename); err == nil {
		if !info.Mode().IsRegular() {
			return 0, fmt.Errorf("%s is not a regular file", filename)
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	return mode, nil
}
