package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"
)

var version = "0.1.0"

type commandHelp struct{ name, syntax, description string }

var helpSections = []struct {
	title    string
	commands []commandHelp
}{
	{"Host commands · project configuration", []commandHelp{
		{"add-project", "[<project>] [options]", "Add a project to the host TOML; prompt for missing values in a terminal."},
		{"mounts", "[--prj-file-path <path>] [--dry-run] [--json]", "Generate a Docker Compose override for managed project mounts."},
		{"harnesses", "[--prj-file-path <path>] [--json]", "List harness IDs and which ones need extra setup."},
	}},
	{"Project checks and T3 commands", []commandHelp{
		{"check", "[--prj-file-path <path>] [--json]", "Validate managed mounts on the Docker host, or check project folders and executables where T3 runs."},
		{"sync", "[--prj-file-path <path>] [--dry-run] [--json]", "Plan or apply project and provider settings on the running T3 server."},
		{"activate", "<project> [--prj-file-path <path>] [-- <absolute-command> [arguments...]]", "Open a shell or run a command in the project's checkout as its Linux user."},
	}},
	{"Help and version", []commandHelp{
		{"paths", "[<project>] [--prj-file-path <path>] [--json]", "Show registry and T3 paths, or inspect a project's Linux user and directories."},
		{"agent-help", "", "Print the full workflow, TOML examples, and machine-readable commands."},
		{"version", "", "Show the prjenv version and Go version (also --version)."},
	}},
}

func main() {
	code, err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "prjenv:", err)
	}
	os.Exit(code)
}

func usage(out io.Writer) {
	fmt.Fprintln(out, `Usage: prjenv <command> [arguments]

Configure project-specific harnesses on one T3 server.`)
	for _, section := range helpSections {
		fmt.Fprintln(out, "\n"+section.title+":")
		for _, command := range section.commands {
			fmt.Fprintf(out, "  %-12s  %s\n", command.name, command.description)
		}
	}
	fmt.Fprintln(out, `
Examples:
  Add a project interactively. In a terminal, pass just the path to the host
  TOML file and answer the prompts:
    prjenv add-project --prj-file-path ./project-config/projects.toml

  List available harness IDs as JSON:
    prjenv harnesses --json

  Add a project from a script. The project folder is the path where T3 runs:
    prjenv add-project --prj-file-path ./project-config/projects.toml storefront \
      --project-folder /workspaces/storefront --harness codex

  Preview T3 changes in your Compose service:
    T3_SERVICE=t3  # Set this to your service name.
    docker compose exec "$T3_SERVICE" prjenv sync --dry-run

  Show the setup workflow for agents and scripts:
    prjenv agent-help

Set the project TOML file path with --prj-file-path <path> or PRJENV_PROJECT_FILE_PATH.
Include the filename (for example, /etc/prjenv/projects.toml).

Use "prjenv <command> --help" for arguments and options.`)
}

func commandFlags(command commandHelp, out io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(command.name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		fmt.Fprintf(out, "Usage: %s\n\n%s\n",
			strings.TrimSpace("prjenv "+command.name+" "+command.syntax), command.description)
		first := true
		flags.VisitAll(func(option *flag.Flag) {
			if first {
				fmt.Fprintln(out, "\nOptions:")
				first = false
			}
			arg, description := flag.UnquoteUsage(option)
			syntax := "--" + option.Name
			if arg != "" {
				syntax += " <" + arg + ">"
			}
			fmt.Fprintf(out, "  %-23s %s\n", syntax, description)
		})
		switch command.name {
		case "add-project":
			fmt.Fprintln(out, `
In a terminal, start with just the host TOML path and answer the prompts:
  prjenv add-project --prj-file-path ./project-config/projects.toml
If PRJENV_PROJECT_FILE_PATH is set, you can run prjenv add-project with no options.

With no terminal, supply <project>, --project-folder, and at least one --harness.
Leave the default model blank to choose it in T3 later.
To manage a bind mount, add --source. The first mount also needs --compose and --service.
Run "prjenv harnesses --json" for valid IDs.`)
		case "check":
			fmt.Fprintln(out, "\nWith [compose], checks the generated override on the host. Set PRJENV_CONTEXT=runtime\nin the T3 service to check its mounted folders and executables instead.")
		case "harnesses":
			fmt.Fprintln(out, "\nWith no config selected, lists the built-in catalog only.")
		case "sync", "activate":
			fmt.Fprintln(out, "\nRun where T3 runs (inside its container, if applicable). Pass the project TOML\nfile path with --prj-file-path or PRJENV_PROJECT_FILE_PATH.")
		}
		switch command.name {
		case "sync":
			fmt.Fprintln(out, "The selected TOML is the full registry. T3 launches use its absolute path.")
			fmt.Fprintln(out, "Set default_harness and default_model in a project entry to choose the starting model for new threads.")
		case "activate":
			fmt.Fprintln(out, "Run as root. Without a command, opens Bash as the project user.\nType exit to return to your original shell. With a command, its arguments\nand exit status pass through unchanged.")
		case "paths":
			fmt.Fprintln(out, "\nWith a project ID, set --prj-file-path or PRJENV_PROJECT_FILE_PATH to also show\ncheckout and harness paths. Run inside the T3 container for live account status.\nThis command does not create accounts or directories.")
		}
	}
	return flags
}

// Keep Stackbridge's flag style: options can appear on either side of positionals.
func parseFlags(flags *flag.FlagSet, args []string) ([]string, error) {
	var positionals, options []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if arg == "--help" || arg == "-h" {
			flags.Usage()
			return nil, flag.ErrHelp
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		name, _, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		option := flags.Lookup(name)
		if option == nil {
			return nil, fmt.Errorf("unknown option %q", arg)
		}
		options = append(options, arg)
		boolean, ok := option.Value.(interface{ IsBoolFlag() bool })
		if !inline && !(ok && boolean.IsBoolFlag()) {
			i++
			if i == len(args) {
				return nil, fmt.Errorf("--%s requires a value", name)
			}
			options = append(options, args[i])
		}
	}
	return positionals, flags.Parse(options)
}

func run(ctx context.Context, args []string, input *os.File, out, diagnostics io.Writer) (int, error) {
	switch mode := os.Getenv(launchModeVariable); mode {
	case "":
	case launchModeHarness:
		return 1, launchHarness(args)
	default:
		return 2, fmt.Errorf("unknown %s %q", launchModeVariable, mode)
	}
	if len(args) == 2 && args[0] == "help" {
		args = []string{args[1], "--help"}
	}
	if len(args) == 0 || slices.Contains([]string{"help", "--help", "-h"}, args[0]) {
		usage(out)
		return 0, nil
	}
	if args[0] == "--version" {
		args = append([]string{"version"}, args[1:]...)
	}
	name, args := args[0], args[1:]
	var command commandHelp
	for _, section := range helpSections {
		for _, entry := range section.commands {
			if entry.name == name {
				command = entry
			}
		}
	}
	if command.name == "" {
		return 2, fmt.Errorf("unknown command %q; run prjenv --help", name)
	}
	flags := commandFlags(command, out)
	var filename string
	switch name {
	case "add-project", "harnesses", "check", "sync", "activate", "paths", "mounts":
		flags.StringVar(&filename, "prj-file-path", "", "project TOML file `path`; overrides "+projectFilePathEnv)
	}
	if name == "activate" {
		separator := slices.Index(args, "--")
		options := args
		if separator >= 0 {
			options = args[:separator]
		}
		pos, err := parseFlags(flags, options)
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		if err != nil {
			return 2, err
		}
		if len(pos) != 1 || (separator >= 0 &&
			(separator+1 == len(args) || !filepath.IsAbs(args[separator+1]))) {
			return 2, errors.New("expected activate <project> [--prj-file-path <path>] [-- <absolute-command> [arguments...]]")
		}
		filename = configPath(filename)
		if filename == "" {
			return 2, errConfigPath
		}
		if separator < 0 {
			return 1, launchCommand(filename, pos[0], "/bin/bash", []string{"-i"})
		}
		return 1, launchCommand(filename, pos[0], args[separator+1], args[separator+2:])
	}

	var asJSON, dryRun bool
	var workspace, hostFolder string
	var defaultHarness, defaultModel string
	var mountOptions createMountOptions
	var harnesses []string
	switch name {
	case "add-project", "harnesses":
		flags.BoolVar(&asJSON, "json", false, "write the result as JSON")
		if name == "add-project" {
			flags.StringVar(&workspace, "project-folder", "", "absolute `path` of the checkout where T3 runs")
			flags.StringVar(&hostFolder, "source", "", "host checkout `path`; opt in to a managed mount")
			flags.StringVar(&mountOptions.file, "compose", "", "Docker Compose `file` for managed mounts")
			flags.StringVar(&mountOptions.service, "service", "", "Compose service `name` for managed mounts")
			flags.Func("harness", "harness `id` to enable; repeat for more than one", func(id string) error {
				harnesses = append(harnesses, id)
				return nil
			})
			flags.StringVar(&defaultHarness, "default-harness", "", "enabled harness `id` to use for the default model")
			flags.StringVar(&defaultModel, "default-model", "", "default model `id` for --default-harness")
			flags.BoolVar(&dryRun, "dry-run", false, "show the TOML entry and optional Compose override without writing")
		}
	case "check", "sync", "paths", "mounts":
		flags.BoolVar(&asJSON, "json", false, "write the result as JSON")
		if name == "mounts" {
			flags.BoolVar(&dryRun, "dry-run", false, "print the generated Compose YAML without writing it")
		}
		if name == "sync" {
			flags.BoolVar(&dryRun, "dry-run", false, "show planned T3 changes without applying them")
		}
	}
	pos, err := parseFlags(flags, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	if err != nil {
		return 2, err
	}
	if (name != "add-project" && name != "paths" && len(pos) > 0) || len(pos) > 1 {
		return 2, fmt.Errorf("unexpected arguments; run prjenv %s --help", name)
	}
	filename = configPath(filename)
	if filename == "" && (name == "add-project" || name == "check" || name == "sync" || name == "mounts") {
		return 2, errConfigPath
	}

	switch name {
	case "agent-help":
		_, err = io.WriteString(out, agentGuide())
	case "version":
		_, err = fmt.Fprintf(out, "prjenv %s (%s)\n", version, runtime.Version())
	case "add-project":
		id := ""
		if len(pos) == 1 {
			id = pos[0]
		}
		p := project{
			Workspace:      workspace,
			HostFolder:     hostFolder,
			Harnesses:      harnesses,
			DefaultHarness: defaultHarness,
			DefaultModel:   defaultModel,
		}
		if (!terminal(input)) && (id == "" || workspace == "" || len(harnesses) == 0) {
			return 2, errors.New("without a terminal, add-project requires <project>, --project-folder, and --harness")
		}
		err = createProject(ctx, filename, id, p, mountOptions, dryRun, asJSON, input, out, diagnostics)
	case "mounts":
		err = updateMounts(ctx, filename, dryRun, asJSON, out)
	case "harnesses":
		var cfg config
		if filename == "" {
			cfg, err = decodeConfig(nil)
		} else {
			cfg, err = loadConfig(filename)
		}
		if err == nil {
			if asJSON {
				err = writeJSON(out, cfg.catalog())
			} else {
				printCatalog(out, cfg.catalog(), false)
			}
		}
	case "check":
		err = checkConfig(ctx, filename, out, asJSON)
	case "sync":
		// Sync needs time to close its T3 session. Interactive add-project keeps the
		// default interrupt behavior so Ctrl+C can stop a blocking terminal read.
		syncContext, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = syncProjects(syncContext, filename, out, diagnostics, dryRun, asJSON)
	case "paths":
		id := ""
		if len(pos) == 1 {
			id = pos[0]
			if !validID(id, 28) {
				return 2, fmt.Errorf("invalid project ID %q: use a lowercase slug, at most 28 characters", id)
			}
		}
		err = printPaths(out, filename, id, asJSON)
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func terminal(input *os.File) bool {
	return input != nil && term.IsTerminal(int(input.Fd()))
}

func createProject(ctx context.Context, filename, id string, p project, mounts createMountOptions, dryRun, asJSON bool,
	input *os.File, out, diagnostics io.Writer) error {
	data, err := readOptional(filename)
	if err != nil {
		return err
	}
	cfg, err := decodeConfig(data)
	if err != nil {
		return fmt.Errorf("%s: %w", filename, err)
	}
	cfg.filename = filename
	var ask func(string) (string, error)
	if terminal(input) {
		scanner := bufio.NewScanner(input)
		ask = func(prompt string) (string, error) {
			fmt.Fprint(diagnostics, prompt)
			if !scanner.Scan() {
				return "", errors.New("input closed; no changes written")
			}
			return strings.TrimSpace(scanner.Text()), nil
		}
		if id == "" {
			if id, err = ask("Project ID: "); err != nil {
				return err
			}
		}
		if p.Workspace == "" {
			if p.Workspace, err = ask("Project folder (absolute path where T3 runs): "); err != nil {
				return err
			}
		}
		if len(p.Harnesses) == 0 {
			catalog := cfg.catalog()
			printCatalog(diagnostics, catalog, true)
			selection, err := ask("Harnesses (numbers or IDs, comma-separated): ")
			if err != nil {
				return err
			}
			for _, value := range strings.Split(selection, ",") {
				value = strings.TrimSpace(value)
				if number, err := strconv.Atoi(value); err == nil {
					if number < 1 || number > len(catalog) {
						return fmt.Errorf("unknown harness number %d", number)
					}
					value = catalog[number-1].ID
				}
				p.Harnesses = append(p.Harnesses, value)
			}
		}
		if p.DefaultHarness == "" && p.DefaultModel == "" {
			prompt := fmt.Sprintf("Default harness (%s; Enter to skip): ", strings.Join(p.Harnesses, ", "))
			if p.DefaultHarness, err = ask(prompt); err != nil {
				return err
			}
			if p.DefaultHarness != "" {
				if !slices.Contains(p.Harnesses, p.DefaultHarness) {
					return fmt.Errorf("default harness %q must be one of the selected harnesses", p.DefaultHarness)
				}
				if p.DefaultModel, err = ask("Default model ID (type a model ID; Enter to choose later in T3): "); err != nil {
					return err
				}
			}
		}
	}
	compose, err := configureProjectMount(ctx, cfg, &p, mounts, ask, diagnostics)
	if err != nil {
		return err
	}
	var plan createPlan
	if dryRun || ask != nil {
		plan, err = planProjectCreate(ctx, filename, data, id, p, compose)
		if err != nil {
			return err
		}
	}
	if !dryRun && ask != nil {
		fmt.Fprintf(diagnostics, "\n%s\n", plan.entry)
		if plan.mount.filename != "" {
			fmt.Fprintf(diagnostics, "%s:\n%s\n", plan.mount.filename, plan.mount.data)
		}
		answer, err := ask("Write these changes? [y/N]: ")
		if err != nil {
			return err
		}
		if !yes(answer) {
			if asJSON {
				return writeJSON(out, map[string]any{"written": false, "cancelled": true})
			}
			_, err = fmt.Fprintln(out, "Cancelled; no changes written.")
			return err
		}
	}
	if !dryRun {
		plan, err = saveProject(ctx, filename, id, p, compose)
	}
	if err != nil {
		return err
	}
	if asJSON {
		result := map[string]any{"project": id, "config": filename, "written": !dryRun, "toml": string(plan.entry)}
		if plan.mount.filename != "" {
			result["override"], result["yaml"] = plan.mount.filename, string(plan.mount.data)
		}
		return writeJSON(out, result)
	}
	if dryRun {
		if plan.mount.filename != "" {
			_, err = fmt.Fprintf(out, "%s\n# %s\n%s", plan.entry, plan.mount.filename, plan.mount.data)
			return err
		}
		_, err = out.Write(plan.entry)
		return err
	}
	if plan.mount.filename != "" {
		_, err = fmt.Fprintf(out, "Added %s to %s. Apply the Compose override %s before running prjenv sync.\n",
			id, filename, plan.mount.filename)
		return err
	}
	_, err = fmt.Fprintf(out, "Added %s to %s.\nEnsure the checkout is available at %q where T3 runs, then run prjenv check and sync there.\n",
		id, filename, p.Workspace)
	return err
}

func yes(answer string) bool {
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

type createPlan struct {
	registry, entry []byte
	mount           mountOverride
}

func planProjectCreate(ctx context.Context, filename string, data []byte, id string, p project, compose *composeConfig) (createPlan, error) {
	result, entry, err := configEntry(data, id, p, compose)
	plan := createPlan{registry: result, entry: entry}
	if err != nil || compose == nil {
		return plan, err
	}
	cfg, err := decodeConfig(result)
	if err != nil {
		return plan, err
	}
	cfg.filename = filename
	plan.mount, err = cfg.planMounts(ctx)
	return plan, err
}

func saveProject(ctx context.Context, filename, id string, p project, compose *composeConfig) (createPlan, error) {
	dir := filepath.Dir(filename)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return createPlan{}, err
	}
	lock, err := lockDirectory(dir)
	if err != nil {
		return createPlan{}, err
	}
	defer lock.Close()
	mode, err := configFileMode(filename)
	if err != nil {
		return createPlan{}, err
	}
	data, err := readOptional(filename)
	if err != nil {
		return createPlan{}, err
	}
	plan, err := planProjectCreate(ctx, filename, data, id, p, compose)
	if err != nil {
		return plan, err
	}
	if err := writeAtomic(filename, plan.registry, mode); err != nil {
		return plan, err
	}
	if plan.mount.changed {
		if err := writeAtomic(plan.mount.filename, plan.mount.data, 0644); err != nil {
			return plan, fmt.Errorf("project saved to %s; could not write the Compose override, retry with prjenv mounts: %w", filename, err)
		}
	}
	return plan, nil
}

func printCatalog(out io.Writer, entries []harness, numbered bool) {
	labels := map[string]string{
		"included-in-image": "included in the container image",
		"requires-setup":    "requires setup",
		"configured":        "configured in TOML",
	}
	for i, entry := range entries {
		prefix := ""
		if numbered {
			prefix = fmt.Sprintf("%2d. ", i+1)
		}
		fmt.Fprintf(out, "%s%-14s %-14s %s\n", prefix, entry.ID, entry.Name, labels[entry.Status])
	}
}

func checkConfig(ctx context.Context, filename string, out io.Writer, asJSON bool) error {
	cfg, err := loadConfig(filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w; mount the registry or select an existing TOML with --prj-file-path or %s", err, projectFilePathEnv)
		}
		return err
	}
	var problems []string
	message := "project folders and executables are present"
	if cfg.Compose != nil && os.Getenv(runtimeContext) != "runtime" {
		message = "Compose service and managed mounts are up to date"
		plan, err := cfg.planMounts(ctx)
		if err != nil {
			problems = append(problems, err.Error())
		} else if plan.changed {
			problems = append(problems, fmt.Sprintf("Compose override %s is missing or out of date; run prjenv mounts", plan.filename))
		}
	} else {
		problems = cfg.validateContainer()
	}
	if asJSON {
		if problems == nil {
			problems = []string{}
		}
		err = writeJSON(out, map[string]any{"ok": len(problems) == 0, "config": filename, "projects": cfg.Projects, "problems": problems})
	} else if len(problems) == 0 {
		_, err = fmt.Fprintf(out, "Checked %d project(s) from %s: %s.\n", len(cfg.Projects), filename, message)
	}
	if err == nil && len(problems) > 0 {
		err = errors.New(strings.Join(problems, "\n"))
	}
	return err
}

func writeJSON(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func printPaths(out io.Writer, filename, projectID string, asJSON bool) error {
	if filename != "" {
		absolute, err := filepath.Abs(filename)
		if err != nil {
			return err
		}
		filename = absolute
	}
	baseDir, err := t3BaseDir()
	if err != nil {
		return err
	}
	t3Data := filepath.Join(baseDir, "userdata")
	homes := filepath.Join(stateDirectory, "homes")
	home := filepath.Join(homes, projectID)
	if projectID == "" {
		home = filepath.Join(homes, "<project>")
	}
	paths := map[string]any{
		"project_registry":          filename,
		"create_registry":           filename,
		"container_registry":        filename,
		"container_registry_status": registryStatus(filename),
		"account_registry":          filepath.Join(stateDirectory, "accounts.json"),
		"project_home":              home,
		"xdg_config_home":           filepath.Join(home, ".config"),
		"xdg_data_home":             filepath.Join(home, ".local", "share"),
		"xdg_state_home":            filepath.Join(home, ".local", "state"),
		"xdg_cache_home":            filepath.Join(home, ".cache"),
		"t3_settings":               filepath.Join(t3Data, "settings.json"),
		"t3_database":               filepath.Join(t3Data, "statev2.sqlite"),
		"t3_secrets":                filepath.Join(t3Data, "secrets"),
	}
	var projectDetails strings.Builder
	if projectID != "" {
		var cfg config
		var p project
		if filename != "" {
			cfg, err = loadConfig(filename)
			if err != nil {
				return err
			}
			var ok bool
			p, ok = cfg.Projects[projectID]
			if !ok {
				return fmt.Errorf("unknown project %q in %s", projectID, filename)
			}
		}
		name := projectUserPrefix + projectID
		account, status, err := projectUserStatus(name, home)
		if err != nil {
			return fmt.Errorf("look up Linux user %s: %w", name, err)
		}
		paths["project"], paths["workspace"] = projectID, p.Workspace
		paths["linux_user"], paths["linux_user_status"] = name, status
		fmt.Fprintf(&projectDetails, "\nProject %s:\n", projectID)
		if p.Workspace != "" {
			fmt.Fprintf(&projectDetails, "  Workspace:         %s\n", p.Workspace)
		} else {
			fmt.Fprintln(&projectDetails, "  Workspace:         select a project registry to resolve")
		}
		fmt.Fprintf(&projectDetails, "  Linux user:        %s (%s", name, status)
		if account != nil {
			paths["uid"], paths["gid"] = account.Uid, account.Gid
			fmt.Fprintf(&projectDetails, ", UID %s, GID %s", account.Uid, account.Gid)
		}
		fmt.Fprintln(&projectDetails, ")")
		harnessPaths := make(map[string]map[string]string, len(p.Harnesses))
		for _, id := range p.Harnesses {
			locations := harnessLocations(home, cfg.Harnesses[id])
			if len(locations) == 0 {
				continue
			}
			harnessPaths[id] = locations
			fmt.Fprintf(&projectDetails, "\n  %s paths:\n", cfg.Harnesses[id].Name)
			for _, key := range sortedKeys(locations) {
				fmt.Fprintf(&projectDetails, "    %-18s %s\n", strings.ReplaceAll(key, "_", " ")+":", locations[key])
			}
		}
		paths["harness_paths"] = harnessPaths
	}
	if asJSON {
		return writeJSON(out, paths)
	}
	registry := "not configured"
	if filename != "" {
		registry = fmt.Sprintf("%s (%s)", filename, paths["container_registry_status"])
	}
	_, err = fmt.Fprintf(out, `Project registry:
  Selected TOML:     %s
  Set the project TOML file path with --prj-file-path or PRJENV_PROJECT_FILE_PATH.
%s
Persistent Linux user data (inside the T3 container):
  UID registry:      %s
  Home:              %s
  XDG config:        %s
  XDG data:          %s
  XDG state:         %s
  XDG cache:         %s
  The launcher creates the account and home on first use. Edit CLI settings
  in the project's home; the UID registry is maintained by the launcher.

T3 paths (resolved on this machine; run inside the T3 container for its paths):
  Settings JSON:     %s
  SQLite database:   %s
  Secrets directory: %s
`, registry, projectDetails.String(),
		paths["account_registry"], home, paths["xdg_config_home"], paths["xdg_data_home"],
		paths["xdg_state_home"], paths["xdg_cache_home"], paths["t3_settings"], paths["t3_database"], paths["t3_secrets"])
	return err
}

func projectUserStatus(name, home string) (*user.User, string, error) {
	if runtime.GOOS != "linux" {
		return nil, "unavailable on this host", nil
	}
	account, err := user.Lookup(name)
	var missing user.UnknownUserError
	switch {
	case errors.As(err, &missing):
		return nil, "not created", nil
	case err != nil:
		return nil, "", err
	case account.HomeDir != home:
		return account, "conflict: account has a different home", nil
	default:
		return account, "created", nil
	}
}

func harnessLocations(home string, h harness) map[string]string {
	paths := map[string]string{}
	if h.Binary != "" {
		paths["binary"] = h.Binary
	}
	switch h.ID {
	case "claude":
		dir := filepath.Join(home, ".claude")
		paths["config_dir"] = dir
		paths["auth_file"] = filepath.Join(dir, ".credentials.json")
		paths["settings_file"] = filepath.Join(dir, "settings.json")
		paths["projects_dir"] = filepath.Join(dir, "projects") // Contains transcripts and auto-memory by checkout.
	case "codex":
		dir := filepath.Join(home, ".codex")
		paths["config_dir"] = dir
		paths["auth_file"] = filepath.Join(dir, "auth.json")
		paths["settings_file"] = filepath.Join(dir, "config.toml")
		paths["sessions_dir"] = filepath.Join(dir, "sessions")
		paths["archived_sessions"] = filepath.Join(dir, "archived_sessions")
		paths["prompt_history"] = filepath.Join(dir, "history.jsonl")
	case "opencode":
		dir := filepath.Join(home, ".local", "share", "opencode")
		paths["config_dir"] = filepath.Join(home, ".config", "opencode")
		paths["data_dir"] = dir
		paths["auth_file"] = filepath.Join(dir, "auth.json")
		paths["credential_store"] = filepath.Join(dir, "opencode.db")
	}
	return paths
}

func registryStatus(filename string) string {
	if filename == "" {
		return "not configured"
	}
	info, err := os.Stat(filename)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "missing"
	case err != nil:
		return "unavailable"
	case !info.Mode().IsRegular():
		return "not a regular file"
	default:
		return "present"
	}
}

func agentGuide() string {
	return `Agent guide: configure a project for T3

Set T3_SERVICE to your Compose service name before running the examples:
  T3_SERVICE=t3

1. On the host, ensure the checkout is mounted in the T3 container. Use its absolute
   path inside the container (for example /workspaces/storefront).
2. Read the harness IDs, then create the host TOML entry. Preview with --dry-run:
     prjenv harnesses --json
     prjenv add-project --prj-file-path ./project-config/projects.toml storefront --project-folder /workspaces/storefront --harness codex --dry-run
     prjenv add-project --prj-file-path ./project-config/projects.toml storefront --project-folder /workspaces/storefront --harness codex

   Repeat --harness to enable more than one. add-project never overwrites an entry.
   In a terminal, choose a default harness and optionally type a model ID.
   For scripts, use --default-harness and optionally --default-model.
   Without a model ID, choose the model in T3 after opening the project.
   To manage mounts on the Docker host, use --source. Supply --compose and
   --service for the first project, or choose them in interactive add-project.
   prjenv mounts regenerates the override after edits. Host check verifies it.
3. Check and preview inside the running container, then apply:
     docker compose exec "$T3_SERVICE" prjenv check --json
     docker compose exec "$T3_SERVICE" prjenv sync --dry-run --json
     docker compose exec "$T3_SERVICE" prjenv sync --json
    Sync is repeatable. It registers missing T3 projects, manages its own
    provider entries, and keeps only the listed harnesses in each registered
    project's thread picker. Other providers are disabled for that project
    without changing their global settings. Re-sync after adding providers in T3.

Pass the full project TOML file path with --prj-file-path or PRJENV_PROJECT_FILE_PATH.
The flag wins. Use a host path for add-project and a container path for check,
sync, and activate. Sync treats the file as the full registry and sets
PRJENV_PROJECT_FILE_PATH on T3 provider entries to the absolute container path.
T3 calls prjenv directly with PRJENV_MODE=harness.
Mount the file read-only. Run prjenv paths [<project>] to see the selected TOML,
T3 files, and project home directories. Add --json for machine-readable paths.

Example host file: project-config/projects.toml (read-only in the container)

  [projects.storefront]
  project_folder = "/workspaces/storefront"
  harnesses = ["codex", "claude"]
  # Optional: preselect a model on the project's Claude provider for new threads.
  default_harness = "claude"
  default_model = "sonnet"

  # For a harness marked "requires setup", install it inside the container and
  # set its absolute binary path, for example:
  [harnesses.pi]
  binary = "/usr/local/bin/pi"

  # A custom ACP command may declare its real binary and arguments:
  [harnesses.custom-acp]
  driver = "acpRegistry"
  binary = "/usr/local/bin/my-acp-agent"
  args = ["acp"]

The first launch creates the project's Linux user and persistent home.
accounts.json stores the numerical user ID so the account can be recreated
without changing file ownership. Each home has separate XDG config, data,
state, and cache paths for CLIs that use those conventions. To configure a
CLI as that user, from the host run:
  docker compose exec "$T3_SERVICE" prjenv activate storefront
Type exit to return to your original shell. To run just one command, append
-- <absolute-command> [arguments...].

Sign in using the harness's native login as the project user. prjenv does
not copy or update harness credentials.

If check reports a missing workspace, fix its Compose mount. If the harness
can't write to a checkout or T3 worktree, grant that project user access on
the Docker host. This CLI does not change checkout ownership.

Exit codes: 0 success, 1 operational or config error, 2 command usage error.
JSON results go to stdout; prompts and errors go to stderr. activate hands control
to the child command, so that command's output and exit status pass through.
`
}
