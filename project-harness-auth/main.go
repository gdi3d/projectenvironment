package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

const projectFilePathEnv = "PRJENV_PROJECT_FILE_PATH"

var version = "0.1.0"

var supportedHarnesses = []string{"claude", "codex", "opencode"}

type selection []string

func (s *selection) String() string { return strings.Join(*s, ",") }

func (s *selection) Set(value string) error {
	if strings.TrimSpace(value) == "" || value == "*" {
		return errors.New("use a name or the corresponding --all flag")
	}
	if !slices.Contains(*s, value) {
		*s = append(*s, value)
	}
	return nil
}

type updateOptions struct {
	harnesses, projects                  selection
	all, allHarness, allProjects, dryRun bool
	projectFilePath, from, integration   string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code, err := run(ctx, os.Args[1:], os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "prjauth:", err)
	}
	os.Exit(code)
}

func usage(out io.Writer) {
	fmt.Fprintln(out, `Usage: prjauth <command> [options]

Update the native harness credentials of selected prjenv projects.

  update      Add or replace credentials for matching project and harness pairs.
  harnesses   Show the supported harnesses and how they store credentials.
  agent-help  Print the workflow for agents and scripts.
  version     Show the prjauth version and Go version (also --version).

Run "prjauth update --help", "prjauth harnesses --help", or "prjauth agent-help" for details.`)
}

func run(ctx context.Context, args []string, out io.Writer) (int, error) {
	if len(args) == 0 || slices.Contains([]string{"-h", "--help", "help"}, args[0]) {
		if len(args) == 2 && args[0] == "help" {
			return run(ctx, []string{args[1], "--help"}, out)
		}
		usage(out)
		return 0, nil
	}
	switch args[0] {
	case "version", "--version":
		if len(args) == 2 && slices.Contains([]string{"-h", "--help"}, args[1]) {
			_, err := fmt.Fprintln(out, "Usage: prjauth version")
			return 0, err
		}
		if len(args) != 1 {
			return 2, errors.New("version takes no arguments; run prjauth version --help")
		}
		if _, err := fmt.Fprintf(out, "prjauth %s (%s)\n", version, runtime.Version()); err != nil {
			return 1, err
		}
	case "agent-help":
		if len(args) == 2 && slices.Contains([]string{"-h", "--help"}, args[1]) {
			_, err := fmt.Fprintln(out, "Usage: prjauth agent-help")
			return 0, err
		}
		if len(args) != 1 {
			return 2, errors.New("agent-help takes no arguments; run prjauth agent-help --help")
		}
		if _, err := io.WriteString(out, agentGuide()); err != nil {
			return 1, err
		}
	case "harnesses":
		if err := harnessHelp(out, args[1:]); err != nil {
			return 2, err
		}
	case "update":
		options, err := parseUpdate(args[1:], out)
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		if err != nil {
			return 2, err
		}
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return 1, errors.New("run update as root on the Linux system that runs prjenv")
		}
		if err := update(ctx, options, out); err != nil {
			return 1, err
		}
	default:
		return 2, fmt.Errorf("unknown command %q; run prjauth --help", args[0])
	}
	return 0, nil
}

func parseUpdate(args []string, out io.Writer) (updateOptions, error) {
	var options updateOptions
	flags := flag.NewFlagSet("update", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		fmt.Fprintln(out, `Usage: prjauth update [options]

Select both harnesses and projects, or use --all. Only harnesses enabled for
the selected projects are updated. Run "prjauth harnesses" for source details.

Options:`)
		flags.VisitAll(func(option *flag.Flag) {
			argument, description := flag.UnquoteUsage(option)
			name := "--" + option.Name
			if argument != "" {
				name += " <" + argument + ">"
			}
			fmt.Fprintf(out, "  %-22s %s\n", name, description)
		})
	}
	flags.Var(&options.harnesses, "harness", "harness `name`; repeat to select multiple")
	flags.Var(&options.projects, "project", "project `name`; repeat to select multiple")
	flags.BoolVar(&options.all, "all", false, "all supported harnesses in all registry projects")
	flags.BoolVar(&options.allHarness, "all-harness", false, "all supported harnesses")
	flags.BoolVar(&options.allProjects, "all-projects", false, "all projects in the prjenv registry")
	flags.BoolVar(&options.dryRun, "dry-run", false, "show what would be added or replaced without writing")
	flags.StringVar(&options.projectFilePath, "prj-file-path", "", "project TOML file `path`; overrides "+projectFilePathEnv)
	flags.StringVar(&options.from, "from", "", "load credentials from `file` for one explicitly selected harness")
	flags.StringVar(&options.integration, "integration", "", "limit an OpenCode-only update to one integration `id`")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 {
		return options, errors.New("update takes options only; run prjauth update --help")
	}
	if options.all {
		if options.allHarness || options.allProjects || len(options.harnesses) != 0 || len(options.projects) != 0 {
			return options, errors.New("--all cannot be combined with other selectors")
		}
		options.allHarness, options.allProjects = true, true
	}
	if options.allHarness == (len(options.harnesses) != 0) {
		return options, errors.New("use --harness or --all-harness")
	}
	if options.allProjects == (len(options.projects) != 0) {
		return options, errors.New("use --project or --all-projects")
	}
	for _, name := range options.harnesses {
		if !slices.Contains(supportedHarnesses, name) {
			return options, fmt.Errorf("unsupported harness %q; run prjauth harnesses", name)
		}
	}
	if options.from != "" && len(options.harnesses) != 1 {
		return options, errors.New("--from requires one explicitly selected --harness")
	}
	if options.integration != "" && (!slices.Equal(options.harnesses, []string{"opencode"}) || !argumentID(options.integration)) {
		return options, errors.New("--integration requires --harness opencode and a valid integration ID")
	}
	if options.allHarness {
		options.harnesses = supportedHarnesses
	}
	return options, nil
}

func harnessHelp(out io.Writer, args []string) error {
	if len(args) == 1 && slices.Contains([]string{"-h", "--help"}, args[0]) {
		fmt.Fprintln(out, "Usage: prjauth harnesses [claude|codex|opencode]")
		return nil
	}
	if len(args) > 1 || (len(args) == 1 && !slices.Contains(supportedHarnesses, args[0])) {
		return errors.New("expected prjauth harnesses [claude|codex|opencode]")
	}
	details := map[string]string{
		"claude":   "Copy the subscription login file from $CLAUDE_CONFIG_DIR/.credentials.json (default: $HOME/.claude/.credentials.json).",
		"codex":    "Copy file-based login from $CODEX_HOME/auth.json (default: $HOME/.codex/auth.json). Keychain logins are not supported.",
		"opencode": "Use OpenCode v2 auth export/import to replace active integration logins. Use --integration to narrow the update.",
	}
	for _, name := range supportedHarnesses {
		if len(args) == 0 || args[0] == name {
			if _, err := fmt.Fprintf(out, "%-9s %s\n", name, details[name]); err != nil {
				return err
			}
		}
	}
	return nil
}

func argumentID(value string) bool {
	return value != "" && !strings.HasPrefix(value, "-") && !strings.ContainsAny(value, "\x00\r\n")
}

func agentGuide() string {
	return `Agent guide: update harness logins for prjenv projects

Run updates as root on the Linux host or container where prjenv runs, with
prjenv on PATH. Pass the project TOML file path in that environment with
--prj-file-path or PRJENV_PROJECT_FILE_PATH. The flag takes precedence. The source
must already be signed in; prjauth does not sign in or refresh subscriptions.

1. List supported harnesses and confirm the registered project and its enabled
   harnesses (replace the example registry path and project ID):
     prjauth harnesses
     prjenv paths storefront --prj-file-path /etc/prjenv/projects.toml --json
2. Preview the intended update. This checks source availability without
   creating project users or writing to their auth stores:
     prjauth update --prj-file-path /etc/prjenv/projects.toml --project storefront --harness claude --dry-run
3. If the preview matches the intended targets, close active sessions for
   those targets and rerun the same command without --dry-run. An update can
   replace an existing login. Only update projects trusted with the source
   credentials. Do not print or paste credential contents.

Repeat --project or --harness for multiple values. Alternatively, use
--all-projects or --all-harness for the corresponding selector. Use --all
alone to select every project and supported harness. Only project–harness
pairs enabled in the registry are updated. A preview with no matching pairs
is a successful no-op.

Use --from <file> with exactly one explicit --harness to use a staged
credential file. Use --integration <id> with --harness opencode to restrict
the update to one integration. See prjauth update --help for the full options.

Updates and previews print status as text on stdout. Errors go to stderr.
Exit codes: 0 success, 1 operational error, 2 command usage error.
Source checks run before modifying targets. If an apply fails, check which
targets succeeded before retrying; successful updates are not rolled back.
`
}
