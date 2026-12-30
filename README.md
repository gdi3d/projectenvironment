# Project Environment (`prjenv`)

**Project Environment lets several projects share one T3 server while keeping their coding tools' settings and local data separate.**

Say you have a web app that uses Claude Code and a service that uses Codex. You don't need a separate T3 server for each. The tools are installed once, and `prjenv` runs them as a different Linux user for each project. Each user has its own home, so CLI settings, login state, and local history stay with the project.

`prjenv` was designed for a Linux container running T3. You can also run it directly on Linux. Project user management and harness launches require root on the machine that runs T3; macOS can run host-side commands such as `prjenv add-project`, but can't run the Linux project users itself.

## Get started

Build the host CLI from the repository root with Go 1.24 or newer:

```sh
go build -o bin/prjenv .
export PATH="$PWD/bin:$PATH"
```

Run `prjenv --version` to check the installed version, or `prjenv agent-help` for the setup workflow and scriptable command examples.

Install the Linux build of `prjenv` at `/usr/local/bin/prjenv` in the T3 container alongside the coding tools. Mount each project checkout and a read-only `projects.toml` file. Set `PRJENV_PROJECT_FILE_PATH` to the file's full path inside the container (for example, `/etc/prjenv/projects.toml`), or pass `--prj-file-path <path>` when you run a command. There is no built-in default path.

Create a project entry from the host. The workspace path is what the checkout is called **inside** the container:

```sh
prjenv add-project storefront --prj-file-path ./projects.toml \
  --project-folder /workspaces/storefront --harness claude
```

In a terminal, `add-project` asks you to choose a default harness from the ones you enabled, then lets you type a model ID. Leave the model blank to choose it in T3 after opening the project. For scripts, use `--default-harness <id>` with an optional `--default-model <id>`.

You can edit the TOML directly instead. Set `project_folder` to the absolute checkout path where T3 runs. Run `prjenv harnesses` to see the available harness IDs.

Once T3 is running, run `sync` inside its container. For example, with Docker Compose:

```sh
T3_SERVICE=t3  # Replace with your Compose service name.
docker compose exec "$T3_SERVICE" prjenv sync
```

Add `--dry-run` to preview the changes. Inside the container, `prjenv check` verifies that the project folders and tools are available.

## Let prjenv manage Docker mounts

On the Docker host, interactive `prjenv add-project` asks whether to manage the checkout's mount. If you say yes, it asks for the host folder and a Compose YAML file, then lets you pick a service from that file. For a scripted setup:

```sh
prjenv add-project storefront --prj-file-path ./projects.toml \
  --source ./repos/storefront --project-folder /workspaces/storefront \
  --harness claude --compose ./compose.yaml --service t3
```

`add-project` saves the file and service in `[compose]` and the source path in `host_project_folder`. Relative paths in the TOML are resolved from the TOML file's directory. Later projects can reuse `[compose]`; projects without `host_project_folder` keep their manually managed checkout.

`prjenv` writes `compose.prjenv.yaml` beside the base Compose file. It leaves the base file alone and reports a conflict if that file already mounts a different source at the same target. Use `--dry-run` on `add-project` or `mounts` to preview without writing.

After changing a managed folder or removing a project, regenerate the override. Host-side `check` automatically validates the sources, service, and override when `[compose]` is set:

```sh
prjenv mounts --prj-file-path ./projects.toml
prjenv check --prj-file-path ./projects.toml
docker compose -f compose.yaml -f compose.prjenv.yaml up -d
docker compose -f compose.yaml -f compose.prjenv.yaml exec t3 prjenv sync
```

The override sets `PRJENV_CONTEXT=runtime` for the T3 service so `check` there verifies the mounted folders and tools instead of trying to read host paths. Set `PRJENV_PROJECT_FILE_PATH` to the mounted TOML file's path.

## Example: two projects with Docker Compose

Run this example from the repository root. Set `T3_IMAGE` to an existing Linux image with `t3` on `PATH`, Claude Code and Codex installed, and `bash`, `git`, `setpriv` (from `util-linux`), `useradd`, and `groupadd` available. Compose mounts the `prjenv` binary you build below. The example uses two empty checkouts and each coding tool's own login.

**1. Build the container binary, create the demo directories, and save the TOML below as `projects.example.toml`:**

```sh
CGO_ENABLED=0 GOOS=linux go build -o bin/prjenv-linux .
mkdir -p demo-repos/storefront demo-repos/backend
```

If the image's CPU architecture differs from your host's, set `GOARCH` to match it (for example, `amd64` or `arm64`) when building.

```toml
[projects.storefront]
project_folder = "/workspaces/storefront"
harnesses = ["claude"]

[projects.backend]
project_folder = "/workspaces/backend"
harnesses = ["codex"]

[harnesses.claude]
binary = "/usr/local/bin/claude"

[harnesses.codex]
binary = "/usr/local/bin/codex"
```

If your image installs the tools elsewhere, change these paths and use the same paths in the login commands below.

**2. Save this as `compose.example.yaml`:**

```yaml
name: prjenv-example
services:
  t3:
    image: "${T3_IMAGE:?Set T3_IMAGE to your T3 image}"
    init: true
    user: "0:0"
    entrypoint: ["t3"]
    command: ["serve", "--host", "0.0.0.0", "--port", "3773", "--no-browser"]
    environment:
      HOME: /root
      PRJENV_PROJECT_FILE_PATH: /etc/prjenv/projects.toml
      PRJENV_CONTEXT: runtime
    ports:
      - "127.0.0.1:3773:3773"
    volumes:
      - ./bin/prjenv-linux:/usr/local/bin/prjenv:ro,Z
      - ./projects.example.toml:/etc/prjenv/projects.toml:ro,Z
      - ./demo-repos:/workspaces:Z
      - project-state:/var/lib/project-launcher
      - t3-data:/root/.t3/userdata

volumes:
  project-state:
  t3-data:
```

**3. Start T3 and register the two projects:**

```sh
export T3_IMAGE=your-t3-image:tag
docker compose -f compose.example.yaml up -d
docker compose -f compose.example.yaml logs t3
# Once T3 is listening:
docker compose -f compose.example.yaml exec t3 prjenv check
docker compose -f compose.example.yaml exec t3 prjenv sync
```

**4. Make the empty demo checkouts writable and initialize them as their project users (only for demo purposes):**

```sh
docker compose -f compose.example.yaml exec t3 sh -ec '
  for project in storefront backend; do
    owner=$(prjenv activate "$project" -- /usr/bin/id -un)
    chown "$owner" "/workspaces/$project"
    prjenv activate "$project" -- /usr/bin/git init
  done
'
```

For an existing repository, use the mount and permissions appropriate for that checkout instead. `prjenv sync` doesn't change checkout ownership.

**5. Sign in and open a T3 thread:**

```sh
docker compose -f compose.example.yaml exec t3 \
  prjenv activate storefront -- /usr/local/bin/claude auth login
docker compose -f compose.example.yaml exec t3 \
  prjenv activate backend -- /usr/local/bin/codex login
```

If you already have a Codex access token in `CODEX_ACCESS_TOKEN`, you can pass it on stdin instead:

```sh
printenv CODEX_ACCESS_TOKEN | docker compose -f compose.example.yaml exec -T t3 \
  prjenv activate backend -- /usr/local/bin/codex login --with-access-token
```

Open T3 at `http://localhost:3773` and follow the pairing instructions from the server logs. Open a thread in **storefront** to use **Claude Code – storefront**, or in **backend** to use **Codex – backend**.

### Run directly on Linux instead

Install `prjenv` at `/usr/local/bin/prjenv` on the same machine as T3. Use absolute host paths for the checkouts in `projects.toml`, and set `[harnesses.<id>].binary` if a tool is installed outside the image's default paths. Make sure Bash, `setpriv` (from `util-linux`), `useradd`, and `groupadd` are available.

Start the local T3 server as root so it can launch processes as the project users. From another terminal, run `sudo prjenv sync --prj-file-path /absolute/path/to/projects.toml`. If T3 uses a custom data directory, set the same `T3CODE_HOME` for `sync`. No Compose mounts are needed; `/var/lib/project-launcher` holds the project homes on the host.

## What changes in T3?

T3 doesn't discover `prjenv` on its own. On a fresh stack, the first `sync` calls the T3 API directly to:

- Register missing projects with their checkout paths.
- Create or update one provider per project and enabled harness, such as **Claude Code – storefront**. T3 calls `prjenv` through that provider so the tool starts as the right Linux user.
- Limit the providers shown for each registered project to the ones listed in its TOML entry. If you also set `default_harness` and `default_model`, T3 preselects that model for new threads.
- Add **Shell for &lt;project-name&gt;** (for example, **Shell for storefront**) to each project's Actions menu. It opens a terminal in the project checkout as its Linux user. Type `exit` to close that terminal.

No model or agent is needed to run `sync`. T3 saves these settings, so there's no need to sync on every restart. Rerun it when you change the registry or start with fresh T3 data.

## Work in a project from the terminal

Inside the T3 container, open a shell as the project user:

```sh
prjenv activate storefront
```

This starts in the checkout with the project's home and CLI settings. Type `exit` to return to your original shell. To run just one command, pass its absolute path after `--`:

```sh
prjenv activate storefront -- /usr/local/bin/claude auth status
prjenv paths storefront
```

`paths` shows the checkout, home, harness paths, and whether the Linux user has been created. Use `--json` for scripts.

## Keep project data across rebuilds

Keep the volume mounted at `/var/lib/project-launcher`. It holds project homes and their saved Linux user IDs. T3 settings and thread history live in T3's own data volume; keep that volume too.

Sign in with each harness's native login as the project user. `prjenv` leaves credential files alone.

To explicitly distribute a login across selected projects, use the separate [Project Harness Auth tool](project-harness-auth/README.md).
