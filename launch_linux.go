//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func launchHarness(args []string) error {
	filename := os.Getenv(projectFilePathEnv)
	if filename == "" {
		return fmt.Errorf("T3 provider must set %s to the project TOML file path; run prjenv sync --prj-file-path <path>", projectFilePathEnv)
	}
	projectID, harnessID := os.Getenv(projectVariable), os.Getenv(harnessVariable)
	cfg, err := launchConfig(filename)
	if err != nil {
		return err
	}
	p, ok := cfg.Projects[projectID]
	if !ok {
		return fmt.Errorf("unknown project %q", projectID)
	}
	for _, id := range p.Harnesses {
		if id == harnessID {
			h := cfg.Harnesses[id]
			if h.Binary == "" {
				return fmt.Errorf("harness %q requires setup; run prjenv check", id)
			}
			return execAs(projectID, h.Binary, append(h.Args, args...))
		}
	}
	return fmt.Errorf("harness %q is not registered for project %q", harnessID, projectID)
}

func launchCommand(filename, id, binary string, args []string) error {
	cfg, err := launchConfig(filename)
	if err != nil {
		return err
	}
	p, ok := cfg.Projects[id]
	if !ok {
		return fmt.Errorf("unknown project %q", id)
	}
	if err := os.Chdir(p.Workspace); err != nil {
		return err
	}
	return execAs(id, binary, args)
}

func launchConfig(filename string) (config, error) {
	if os.Geteuid() != 0 {
		return config{}, errors.New("run the launcher as root inside the T3 container")
	}
	return loadConfig(filename)
}

func execAs(id, binary string, arguments []string) error {
	if err := executable(binary); err != nil {
		return err
	}
	account, err := ensureAccount(id)
	if err != nil {
		return err
	}
	home := account.HomeDir
	env := map[string]string{}
	for _, value := range os.Environ() {
		name, value, _ := strings.Cut(value, "=")
		env[name] = value
	}
	for _, name := range []string{
		launchModeVariable, projectVariable, harnessVariable, projectFilePathEnv,
		"LD_PRELOAD", "LD_LIBRARY_PATH", "CLAUDE_CONFIG_DIR", "CODEX_HOME",
	} {
		delete(env, name)
	}
	env["HOME"], env["USER"], env["LOGNAME"] = home, account.Username, account.Username
	env["XDG_CONFIG_HOME"] = filepath.Join(home, ".config")
	env["XDG_DATA_HOME"] = filepath.Join(home, ".local/share")
	env["XDG_STATE_HOME"] = filepath.Join(home, ".local/state")
	env["XDG_CACHE_HOME"] = filepath.Join(home, ".cache")
	env["PATH"] = home + "/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	argv := []string{
		"setpriv", "--reuid", account.Uid, "--regid", account.Gid,
		"--init-groups", "--no-new-privs", "--",
	}
	if err := prepareCABundles(env, argv[1:]); err != nil {
		return err
	}
	environ := make([]string, 0, len(env))
	for _, key := range sortedKeys(env) {
		environ = append(environ, key+"="+env[key])
	}
	// Replace the process so signals, stdin, stdout, stderr, and exit status belong to the harness.
	return syscall.Exec("/usr/bin/setpriv", append(append(argv, binary), arguments...), environ)
}

func ensureAccount(id string) (*user.User, error) {
	homes := filepath.Join(stateDirectory, "homes")
	for _, directory := range []string{stateDirectory, homes} {
		if err := rootDirectory(directory); err != nil {
			return nil, err
		}
	}
	lock, err := lockDirectory(stateDirectory)
	if err != nil {
		return nil, err
	}
	defer lock.Close()

	filename := filepath.Join(stateDirectory, "accounts.json")
	data, err := readOptional(filename)
	if err != nil {
		return nil, err
	}
	accounts := map[string]int{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &accounts); err != nil || accounts == nil {
			return nil, fmt.Errorf("invalid project account registry: %s", filename)
		}
	}
	seen := map[int]bool{}
	for projectID, uid := range accounts {
		if !validID(projectID, 28) || uid < 20000 || uid >= 60000 || seen[uid] {
			return nil, fmt.Errorf("invalid project account allocation: %s", filename)
		}
		seen[uid] = true
	}

	name := projectUserPrefix + id
	home := filepath.Join(homes, id)
	account, lookupErr := user.Lookup(name)
	var missing user.UnknownUserError
	if lookupErr != nil && !errors.As(lookupErr, &missing) {
		return nil, lookupErr
	}
	uid, allocated := accounts[id]
	if !allocated {
		if account != nil {
			return nil, fmt.Errorf("Linux user %s already exists outside the registry", name)
		}
		uid, err = allocateUID(seen)
		if err != nil {
			return nil, err
		}
		accounts[id] = uid
		encoded, err := json.Marshal(accounts)
		if err != nil {
			return nil, err
		}
		// Reserve the UID before making the account, so retries use the same persistent identity.
		if err := writeAtomic(filename, encoded, 0600); err != nil {
			return nil, err
		}
	}

	number := strconv.Itoa(uid)
	group, groupErr := user.LookupGroup(name)
	var missingGroup user.UnknownGroupError
	switch {
	case errors.As(groupErr, &missingGroup):
		if err := accountCommand("/usr/sbin/groupadd", "--gid", number, "--", name); err != nil {
			return nil, err
		}
	case groupErr != nil:
		return nil, groupErr
	case group.Gid != number:
		return nil, fmt.Errorf("existing group %s does not match the project registry", name)
	}
	if account == nil {
		if err := accountCommand("/usr/sbin/useradd", "--no-create-home", "--no-log-init",
			"--uid", number, "--gid", number, "--home-dir", home, "--shell", "/bin/bash", "--", name); err != nil {
			return nil, err
		}
		account, err = user.Lookup(name)
		if err != nil {
			return nil, err
		}
	}
	if account.Uid != number || account.Gid != number || account.HomeDir != home {
		return nil, fmt.Errorf("existing account %s does not match the project registry", name)
	}

	if err := os.Mkdir(home, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(home)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("project home must be a directory: %s", home)
	}
	if err := os.Chown(home, uid, uid); err != nil {
		return nil, err
	}
	return account, os.Chmod(home, 0700)
}

func allocateUID(reserved map[int]bool) (int, error) {
	for uid := 20000; uid < 60000; uid++ {
		if reserved[uid] {
			continue
		}
		number := strconv.Itoa(uid)
		_, userErr := user.LookupId(number)
		_, groupErr := user.LookupGroupId(number)
		var noUser user.UnknownUserIdError
		var noGroup user.UnknownGroupIdError
		if userErr != nil && !errors.As(userErr, &noUser) {
			return 0, userErr
		}
		if groupErr != nil && !errors.As(groupErr, &noGroup) {
			return 0, groupErr
		}
		if userErr != nil && groupErr != nil {
			return uid, nil
		}
	}
	return 0, errors.New("no free project user IDs")
}

func accountCommand(binary string, args ...string) error {
	cmd := exec.Command(binary, args...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
	cmd.Stderr, cmd.Stdout = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(binary), err)
	}
	return nil
}

func rootDirectory(directory string) error {
	if err := os.Mkdir(directory, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || stat.Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("%s must be a root-owned directory writable only by root", directory)
	}
	return nil
}
