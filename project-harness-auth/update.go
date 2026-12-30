package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type harnessPaths struct {
	Binary          string `json:"binary"`
	AuthFile        string `json:"auth_file"`
	CredentialStore string `json:"credential_store"`
}

type projectPaths struct {
	Home      string                  `json:"project_home"`
	User      string                  `json:"linux_user"`
	Harnesses map[string]harnessPaths `json:"harness_paths"`
}

type target struct {
	project, harness string
	paths            harnessPaths
	relative         string
	action           string
}

type source struct {
	file        []byte
	credentials []openCodeCredential
}

type prjenv struct {
	binary          string
	projectFilePath string
}

func runCommand(ctx context.Context, dir string, input []byte, binary string, arguments ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, arguments...)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(input)
	// Child errors may include credentials or provider responses. Report only
	// the exit status, never the child's stderr or stdout.
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return output, err
}

func (p prjenv) run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	return runCommand(ctx, "", input, p.binary, args...)
}

func (p prjenv) options(args ...string) []string {
	if p.projectFilePath != "" {
		return append(args, "--prj-file-path", p.projectFilePath)
	}
	return args
}

func (p prjenv) activate(ctx context.Context, project string, input []byte, command ...string) ([]byte, error) {
	args := append(p.options("activate", project), "--")
	return p.run(ctx, input, append(args, command...)...)
}

func (p prjenv) allProjects(ctx context.Context) ([]string, error) {
	output, err := p.run(ctx, nil, p.options("check", "--json")...)
	if err != nil {
		return nil, fmt.Errorf("prjenv check failed: %w; run prjenv check to see the registry or workspace error", err)
	}
	var result struct {
		Projects map[string]json.RawMessage `json:"projects"`
	}
	if json.Unmarshal(output, &result) != nil || result.Projects == nil {
		return nil, errors.New("prjenv check did not return a project inventory")
	}
	projects := make([]string, 0, len(result.Projects))
	for project := range result.Projects {
		projects = append(projects, project)
	}
	slices.Sort(projects)
	return projects, nil
}

func (p prjenv) targets(ctx context.Context, options updateOptions) ([]target, error) {
	projects := options.projects
	if options.allProjects {
		var err error
		projects, err = p.allProjects(ctx)
		if err != nil {
			return nil, err
		}
	}
	var targets []target
	for _, project := range projects {
		if !argumentID(project) {
			return nil, fmt.Errorf("invalid project name %q", project)
		}
		output, err := p.run(ctx, nil, p.options("paths", project, "--json")...)
		if err != nil {
			return nil, fmt.Errorf("look up project %q with prjenv paths: %w", project, err)
		}
		var paths projectPaths
		if json.Unmarshal(output, &paths) != nil || !filepath.IsAbs(paths.Home) || paths.User == "" || paths.Harnesses == nil {
			return nil, fmt.Errorf("prjenv paths did not return user and harness information for %q; set the project TOML file path with --prj-file-path or %s", project, projectFilePathEnv)
		}
		for _, harness := range options.harnesses {
			locations, enabled := paths.Harnesses[harness]
			if !enabled {
				continue
			}
			t := target{project: project, harness: harness, paths: locations, action: "add"}
			switch harness {
			case "opencode":
				if !filepath.IsAbs(locations.Binary) || !filepath.IsAbs(locations.CredentialStore) {
					return nil, fmt.Errorf("%s: prjenv did not return the OpenCode binary and store paths", project)
				}
				if _, err := os.Stat(locations.CredentialStore); err == nil {
					t.action = "import or replace active"
				} else if !errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf("%s: check OpenCode store: %w", project, err)
				}
			default:
				t.relative, err = filepath.Rel(paths.Home, locations.AuthFile)
				// prjenv reports a file inside a config folder directly under HOME.
				// Restrict the update to that layout before dropping privileges.
				dir := filepath.Dir(t.relative)
				if err != nil || dir == "." || dir == ".." || filepath.Dir(dir) != "." {
					return nil, fmt.Errorf("%s / %s: invalid auth file location returned by prjenv", project, harness)
				}
				if file, err := os.Lstat(locations.AuthFile); err == nil {
					if !file.Mode().IsRegular() {
						return nil, fmt.Errorf("%s / %s: existing destination is not a regular file", project, harness)
					}
					t.action = "replace"
				} else if !errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf("%s / %s: check auth file: %w", project, harness, err)
				}
			}
			targets = append(targets, t)
		}
	}
	return targets, nil
}

func update(ctx context.Context, options updateOptions, out io.Writer) error {
	if options.projectFilePath == "" && os.Getenv(projectFilePathEnv) == "" {
		return errors.New("set the project TOML file path with --prj-file-path or " + projectFilePathEnv)
	}
	binary, err := exec.LookPath("prjenv")
	if err != nil {
		return errors.New("prjenv must be installed on PATH")
	}
	if !options.dryRun {
		lock, err := lockUpdates()
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	p := prjenv{binary: binary, projectFilePath: options.projectFilePath}
	targets, err := p.targets(ctx, options)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		_, err := fmt.Fprintln(out, "No selected projects use the selected harnesses.")
		return err
	}

	// Validate the selected sources before changing any project.
	sources := map[string]source{}
	for _, target := range targets {
		if _, loaded := sources[target.harness]; loaded {
			continue
		}
		var credentials source
		if target.harness == "opencode" {
			credentials.credentials, err = openCodeSource(ctx, options)
		} else {
			credentials.file, err = fileSource(target.harness, options.from)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", target.harness, err)
		}
		sources[target.harness] = credentials
	}
	var failures []error
	for _, target := range targets {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if options.dryRun {
			scope := target.harness
			if target.harness == "opencode" && options.integration != "" {
				scope += ":" + options.integration
			}
			if _, err := fmt.Fprintf(out, "Would %s credentials: %s / %s\n", target.action, target.project, scope); err != nil {
				return err
			}
			continue
		}
		s := sources[target.harness]
		if target.harness == "opencode" {
			err = updateOpenCode(ctx, p, target, s.credentials)
		} else {
			_, err = p.activate(ctx, target.project, s.file, "/bin/sh", "-ec", installFile, "prjauth", target.relative)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s / %s: %w", target.project, target.harness, err))
			continue
		}
		if _, err := fmt.Fprintf(out, "Updated credentials: %s / %s\n", target.project, target.harness); err != nil {
			return err
		}
	}
	return errors.Join(failures...)
}

func lockUpdates() (*os.File, error) {
	// Older releases use the same lock, so updates still serialize across versions.
	const filename = "/run/prj-auth.lock"
	fd, err := unix.Open(filename, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, fmt.Errorf("open update lock: %w", err)
	}
	file := os.NewFile(uintptr(fd), filename)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.New("another prjauth update is running")
		}
		return nil, fmt.Errorf("lock credential updates: %w", err)
	}
	return file, nil
}

const maxAuthBytes = 4 << 20

func readAuthFile(filename string) ([]byte, error) {
	fd, err := unix.Open(filename, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open credential file", Path: filename, Err: err}
	}
	file := os.NewFile(uintptr(fd), filename)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("credential source %q is not a regular file", filename)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxAuthBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAuthBytes {
		return nil, errors.New("credential file exceeds 4 MiB")
	}
	return data, nil
}

func homeDirectory(variable, fallback string) (string, error) {
	if directory := os.Getenv(variable); directory != "" {
		return filepath.Abs(directory)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(home, fallback))
}

func fileSource(harness, filename string) ([]byte, error) {
	if filename == "" {
		variable, dir, file := "CODEX_HOME", ".codex", "auth.json"
		if harness == "claude" {
			variable, dir, file = "CLAUDE_CONFIG_DIR", ".claude", ".credentials.json"
		}
		directory, err := homeDirectory(variable, dir)
		if err != nil {
			return nil, err
		}
		filename = filepath.Join(directory, file)
	}
	data, err := readAuthFile(filename)
	if err != nil {
		return nil, err
	}
	var saved struct {
		Claude *struct {
			Access string `json:"accessToken"`
		} `json:"claudeAiOauth"`
		Codex *struct {
			Access string `json:"access_token"`
		} `json:"tokens"`
		APIKey string `json:"OPENAI_API_KEY"`
	}
	if json.Unmarshal(data, &saved) != nil {
		return nil, errors.New("invalid credential JSON")
	}
	if harness == "claude" && (saved.Claude == nil || strings.TrimSpace(saved.Claude.Access) == "") {
		return nil, errors.New("source does not contain a Claude subscription login")
	}
	if harness == "codex" && strings.TrimSpace(saved.APIKey) == "" &&
		(saved.Codex == nil || strings.TrimSpace(saved.Codex.Access) == "") {
		return nil, errors.New("source does not contain a file-based Codex login")
	}
	return data, nil
}

const installFile = `
umask 077
target="$HOME/$1"
dir=${target%/*}
[ ! -L "$dir" ]
[ ! -L "$target" ]
if [ -e "$target" ]; then [ -f "$target" ]; fi
/usr/bin/mkdir -p -- "$dir"
temp=$(/usr/bin/mktemp -- "$dir/.prjauth.XXXXXX")
trap '/usr/bin/rm -f -- "$temp"' EXIT
/usr/bin/cat > "$temp"
/usr/bin/mv -fT -- "$temp" "$target"
`
