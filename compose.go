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
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const overrideFilename = "compose.prjenv.yaml"

type composeMount struct {
	Type   string `json:"type"`
	Source string `json:"source"`
	Target string `json:"target"`
}

type composeService struct {
	Volumes []composeMount `json:"volumes"`
}

// Use Compose itself to resolve includes, inherited services, variable interpolation
// and both forms of volume syntax. The config command needs no running Docker daemon.
func composeServices(ctx context.Context, filename string) (map[string]composeService, error) {
	info, err := os.Stat(filename)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Compose file %s is not a regular file", filename)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "compose", "--profile", "*", "-f", filename, "config", "--format", "json")
	cmd.Dir = filepath.Dir(filename)
	data, err := cmd.Output()
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return nil, errors.New("Docker Compose is required to manage mounts; install docker with the Compose plugin")
	case ctx.Err() != nil:
		return nil, fmt.Errorf("read Compose services in %s: %w", filename, ctx.Err())
	case err != nil:
		return nil, fmt.Errorf("could not read Compose services in %s; run docker compose -f %q config to diagnose", filename, filename)
	}
	var result struct {
		Services map[string]composeService `json:"services"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decode Docker Compose config: %w", err)
	}
	if len(result.Services) == 0 {
		return nil, fmt.Errorf("no services in %s", filename)
	}
	return result.Services, nil
}

func registryPath(filename, value string) (string, error) {
	if filepath.IsAbs(value) {
		return filepath.Clean(value), nil
	}
	return filepath.Abs(filepath.Join(filepath.Dir(filename), value))
}

func relativeToRegistry(filename, value string) (string, error) {
	dir, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return "", err
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	return filepath.Rel(dir, absolute)
}

type mountOverride struct {
	filename string
	data     []byte
	changed  bool
}

type createMountOptions struct{ file, service string }

func configureProjectMount(ctx context.Context, cfg config, p *project, options createMountOptions,
	ask func(string) (string, error), diagnostics io.Writer) (*composeConfig, error) {
	requested := p.HostFolder != "" || options.file != "" || options.service != ""
	if os.Getenv(runtimeContext) == "runtime" {
		if requested {
			return nil, errors.New("configure Compose mounts on the Docker host")
		}
		return nil, nil
	}
	if !requested {
		if ask == nil {
			return nil, nil
		}
		answer, err := ask("Manage this checkout's Docker Compose mount? [y/N]: ")
		if err != nil || !yes(answer) {
			return nil, err
		}
	}
	var err error
	if p.HostFolder == "" && ask != nil {
		if p.HostFolder, err = ask("Project folder on the Docker host: "); err != nil {
			return nil, err
		}
	}
	if p.HostFolder == "" {
		return nil, errors.New("managed mounts require --source <host-project-folder>")
	}
	p.HostFolder, err = relativeToRegistry(cfg.filename, p.HostFolder)
	if err != nil {
		return nil, err
	}
	if cfg.Compose != nil {
		if options.file != "" {
			supplied, err := filepath.Abs(options.file)
			if err != nil {
				return nil, err
			}
			saved, err := registryPath(cfg.filename, cfg.Compose.File)
			if err != nil {
				return nil, err
			}
			if supplied != saved {
				return nil, errors.New("a different Compose file is already configured; edit [compose] to change it")
			}
		}
		if options.service != "" && options.service != cfg.Compose.Service {
			return nil, errors.New("a different Compose service is already configured; edit [compose] to change it")
		}
		return cfg.Compose, nil
	}

	if options.file == "" && ask != nil {
		if options.file, err = ask("Docker Compose YAML file: "); err != nil {
			return nil, err
		}
	}
	if options.file == "" {
		return nil, errors.New("the first managed mount requires --compose <file>")
	}
	if options.service == "" && ask != nil {
		base, err := filepath.Abs(options.file)
		if err != nil {
			return nil, err
		}
		services, err := composeServices(ctx, base)
		if err != nil {
			return nil, err
		}
		names := sortedKeys(services)
		for i, name := range names {
			fmt.Fprintf(diagnostics, "  %d. %s\n", i+1, name)
		}
		options.service, err = ask("T3 service (number or name): ")
		if err != nil {
			return nil, err
		}
		if _, exists := services[options.service]; !exists {
			index, err := strconv.Atoi(options.service)
			if err != nil || index < 1 || index > len(names) {
				return nil, fmt.Errorf("unknown Compose service %q", options.service)
			}
			options.service = names[index-1]
		}
	}
	if options.service == "" {
		return nil, errors.New("the first managed mount requires --service <name>")
	}
	file, err := relativeToRegistry(cfg.filename, options.file)
	if err != nil {
		return nil, err
	}
	return &composeConfig{File: file, Service: options.service}, nil
}

func (cfg config) planMounts(ctx context.Context) (mountOverride, error) {
	if cfg.Compose == nil {
		return mountOverride{}, errors.New("no [compose] configured; choose managed mounts in prjenv add-project or set file and service in the registry")
	}
	base, err := registryPath(cfg.filename, cfg.Compose.File)
	if err != nil {
		return mountOverride{}, err
	}
	output := filepath.Join(filepath.Dir(base), overrideFilename)
	if realPath(base) == realPath(output) {
		return mountOverride{}, fmt.Errorf("the base Compose file cannot be the generated override %s", output)
	}
	services, err := composeServices(ctx, base)
	if err != nil {
		return mountOverride{}, err
	}
	service, ok := services[cfg.Compose.Service]
	if !ok {
		return mountOverride{}, fmt.Errorf("Compose service %q not found in %s (available: %s)", cfg.Compose.Service, base, strings.Join(sortedKeys(services), ", "))
	}
	mounts := make([]composeMount, 0)
	for _, id := range sortedKeys(cfg.Projects) {
		project := cfg.Projects[id]
		if project.HostFolder == "" {
			continue
		}
		if project.Workspace == "/" {
			return mountOverride{}, fmt.Errorf("project %q cannot mount a checkout at /", id)
		}
		source, err := registryPath(cfg.filename, project.HostFolder)
		if err != nil {
			return mountOverride{}, err
		}
		info, err := os.Stat(source)
		if err != nil {
			return mountOverride{}, fmt.Errorf("project %q host project folder: %w", id, err)
		}
		if !info.IsDir() {
			return mountOverride{}, fmt.Errorf("project %q host project folder %s is not a directory", id, source)
		}
		mounted := false
		for _, volume := range service.Volumes {
			if path.Clean(volume.Target) != project.Workspace {
				continue
			}
			if volume.Type != "bind" || realPath(volume.Source) != realPath(source) {
				return mountOverride{}, fmt.Errorf("project %q: service %q in %s already mounts %q at %s; expected %q",
					id, cfg.Compose.Service, base, volume.Source, project.Workspace, source)
			}
			mounted = true
		}
		if !mounted {
			mounts = append(mounts, composeMount{Source: source, Target: project.Workspace})
		}
	}

	header := "# Generated by prjenv for " + strconv.Quote(filepath.Base(base)) + ". Do not edit.\n"
	var data bytes.Buffer
	data.WriteString(header)
	fmt.Fprintf(&data, "services:\n  %s:\n    environment:\n      %s: runtime\n", composeQuote(cfg.Compose.Service), runtimeContext)
	if len(mounts) > 0 {
		data.WriteString("    volumes:\n")
		for _, mount := range mounts {
			fmt.Fprintf(&data, "      - type: bind\n        source: %s\n        target: %s\n        bind:\n          create_host_path: false\n",
				composeQuote(mount.Source), composeQuote(mount.Target))
		}
	}
	var current []byte
	if info, err := os.Lstat(output); err == nil {
		if !info.Mode().IsRegular() {
			return mountOverride{}, fmt.Errorf("refusing to overwrite %s: not a regular file", output)
		}
		if current, err = os.ReadFile(output); err != nil {
			return mountOverride{}, err
		}
		if !bytes.HasPrefix(current, []byte(header)) {
			return mountOverride{}, fmt.Errorf("refusing to overwrite %s: not generated by prjenv for this Compose file", output)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return mountOverride{}, err
	}
	return mountOverride{filename: output, data: data.Bytes(), changed: !bytes.Equal(current, data.Bytes())}, nil
}

func composeQuote(value string) string {
	// Compose interpolates dollars in YAML values, even in quotes.
	return strconv.Quote(strings.ReplaceAll(value, "$", "$$"))
}

func updateMounts(ctx context.Context, filename string, dryRun, asJSON bool, out io.Writer) error {
	if os.Getenv(runtimeContext) == "runtime" {
		return errors.New("run prjenv mounts on the Docker host")
	}
	if !dryRun {
		lock, err := lockDirectory(filepath.Dir(filename))
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	cfg, err := loadConfig(filename)
	if err != nil {
		return err
	}
	plan, err := cfg.planMounts(ctx)
	if err != nil {
		return err
	}
	if !dryRun && plan.changed {
		if err := writeAtomic(plan.filename, plan.data, 0644); err != nil {
			return err
		}
	}
	if asJSON {
		return writeJSON(out, map[string]any{
			"override": plan.filename, "yaml": string(plan.data), "changed": plan.changed, "written": plan.changed && !dryRun,
		})
	}
	if dryRun {
		_, err = out.Write(plan.data)
	} else if plan.changed {
		_, err = fmt.Fprintf(out, "Wrote %s. Apply it with Docker Compose before running prjenv sync.\n", plan.filename)
	} else {
		_, err = fmt.Fprintf(out, "Compose mounts are already up to date in %s.\n", plan.filename)
	}
	return err
}
