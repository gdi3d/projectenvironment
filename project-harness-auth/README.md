# Project Harness Auth (`prjauth`)

`prjauth` updates saved Claude Code, Codex, and OpenCode v2 logins in selected Project Environment users' homes. It's an optional companion to [`prjenv`](../README.md); `prjenv sync` registers projects and providers in T3.

## Install

Build from the repository root with Go 1.24 or newer:

```sh
go build -o project-harness-auth/bin/prjauth ./project-harness-auth
```

On the Linux host or container where `prjenv` runs, put both binaries on `PATH`. Run `prjauth --version` to check the installed version, or `prjauth agent-help` for the full workflow and selector examples.

## Update project logins

Run the following on that Linux host or container as root, even for the preview. First make sure the source Claude Code login is available to the root process and that `storefront` is registered with `claude` enabled. Pass the full path to the project TOML file in that environment, or set `PRJENV_PROJECT_FILE_PATH` and omit `--prj-file-path`.

```sh
# Preview an update for one project.
prjauth update --prj-file-path /etc/prjenv/projects.toml \
  --project storefront --harness claude --dry-run

# If the preview matches, close active Claude sessions for storefront and apply.
prjauth update --prj-file-path /etc/prjenv/projects.toml \
  --project storefront --harness claude
```

With `PRJENV_PROJECT_FILE_PATH` set, use these selectors to update other projects or harnesses:

```sh
# Update Claude Code and Codex for one project, where enabled.
prjauth update --harness claude --harness codex --project storefront

# Update every supported harness that one project uses.
prjauth update --all-harness --project storefront

# Update all matching projects and harnesses.
prjauth update --all
```

`--harness` and `--project` are repeatable. For each selector, use names or its `--all-*` flag. `--all` is shorthand for `--all-harness --all-projects`. Only project–harness pairs enabled in the registry are updated. An update **replaces** an existing login for a matching target; it does not wait for that login to expire.

`--dry-run` checks that the source logins are available. It doesn't create project users or write to their auth stores. For OpenCode it previews an import or replacement without opening the target stores, so it doesn't distinguish individual existing logins. Credential values are never printed. An update checks for the selected source logins before writing to any project.

## Harnesses

Run `prjauth harnesses` for the whole list, or `prjauth harnesses opencode` for one.

| Harness | Default admin source | What changes for the project |
|---|---|---|
| `claude` | `$CLAUDE_CONFIG_DIR/.credentials.json`, or `$HOME/.claude/.credentials.json` | Replaces the subscription login file as the project user. |
| `codex` | `$CODEX_HOME/auth.json`, or `$HOME/.codex/auth.json` | Replaces the file-based login as the project user. Keychain logins are not supported. |
| `opencode` | OpenCode v2's native `auth export`, using the admin's data directory | Imports each selected active integration login as the project user, then removes its previous active record. Leaves unrelated integrations and inactive accounts alone. |

Use `--from /path/to/credentials.json` with one `--harness` to use a staged auth file or an OpenCode export. Use `--integration openai` with `--harness opencode` to update only that integration.

```sh
prjauth update --harness opencode --integration openai \
  --from /private/opencode-export.json --project storefront
```

Only select projects you trust with the source login. Those users receive real credentials. `prjauth` doesn't sign in or refresh subscriptions; copies may stop working independently when a provider rotates a token. Close active harness sessions before replacing their logins, and rerun the update after rotating the source credential.
