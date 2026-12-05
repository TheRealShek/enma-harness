package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/therealshek/enma-harness/config"
)

// runSandbox owns the timeout and the whole sandbox process group, including background children.
func runSandbox(ctx context.Context, root, dir, command string) commandResult {
	result := commandResult{ExitCode: -1}

	args, untrustedMasked, err := sandboxArgs(root, dir, command)
	if err != nil {
		result.Error = err.Error()

		return result
	}

	if untrustedMasked {
		result.SandboxNotice = config.RunUntrustedNotice
	}

	ctx, cancel := context.WithTimeout(ctx, config.RunTimeout)
	defer cancel()

	output := &commandOutput{}
	cmd := exec.CommandContext(ctx, config.RunSandboxBinary, args...)
	cmd.Env = []string{"PATH=" + config.RunSandboxPath, "LANG=C.UTF-8"}
	cmd.Stdin = nil
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}

		return err
	}
	cmd.WaitDelay = config.RunWaitDelay

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			result.Error = fmt.Sprintf("sandbox execution failed: %v", err)
		}
	}

	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}

	if ctx.Err() != nil {
		result.Error = ctx.Err().Error()
	}

	result.Output = string(output.data)
	result.Truncated = output.truncated

	return result
}

// sandboxArgs exposes only the runtime and project, then masks existing protected paths.
func sandboxArgs(root, dir, command string) ([]string, bool, error) {
	if isHarnessStatePath(root) {
		return nil, false, fmt.Errorf("harness state cannot be a command project root")
	}

	for _, path := range config.RunRuntimePaths {
		if !isOutsideProjectRoot(root, path) || !isOutsideProjectRoot(path, root) {
			return nil, false, fmt.Errorf("project root overlaps the system runtime")
		}
	}

	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, false, fmt.Errorf("working directory is not an accessible directory")
	}

	args := []string{"--unshare-all", "--unshare-user", "--die-with-parent", "--new-session", "--cap-drop", "ALL",
		"--disable-userns", "--clearenv", "--setenv", "PATH", config.RunSandboxPath,
		"--setenv", "HOME", config.RunSandboxHome, "--setenv", "LANG", "C.UTF-8",
		"--setenv", "GIT_CONFIG_NOSYSTEM", "1", "--setenv", "GIT_TERMINAL_PROMPT", "0",
		"--tmpfs", "/tmp", "--dir", config.RunSandboxHome, "--proc", "/proc", "--dev", "/dev"}

	for _, path := range config.RunRuntimePaths {
		if _, err := os.Stat(path); err != nil {
			return nil, false, fmt.Errorf("sandbox runtime path unavailable: %s", path)
		}

		args = append(args, "--ro-bind", path, path)
	}

	args = append(args, "--bind", root, config.RunSandboxRoot)

	args, untrustedMasked, err := protectSandboxPaths(args, root)
	if err != nil {
		return nil, false, err
	}

	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return nil, false, fmt.Errorf("resolve sandbox directory: %w", err)
	}

	args = append(args, "--chdir", filepath.Join(config.RunSandboxRoot, rel),
		"--", config.RunShellBinary, "--noprofile", "--norc", "-c", command)

	return args, untrustedMasked, nil
}

// protectSandboxPaths masks restricted content, freezes metadata, and rejects unsafe mounts.
func protectSandboxPaths(args []string, root string) ([]string, bool, error) {
	entries := 0
	untrustedMasked := false

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("inspect sandbox project: %w", walkErr)
		}

		entries++
		if entries > config.RunSandboxMaxEntries {
			return fmt.Errorf("project exceeds sandbox inspection limit")
		}

		if path == root {
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}

		dest := filepath.Join(config.RunSandboxRoot, rel)
		untrusted := isUntrustedPath(root, path)
		untrustedMasked = untrustedMasked || untrusted
		hidden := untrusted || matchesSensitivePath(root, path, config.SecretPaths) ||
			matchesNameOrEnv(entry.Name(), config.RunHiddenNames)

		readOnly := matchesSensitivePath(root, path, config.AlwaysSensitive) || matchesSensitivePath(root, path, config.TaintedSensitive)
		parentReadOnly := matchesSensitivePath(root, filepath.Dir(path), config.AlwaysSensitive) || matchesSensitivePath(root, filepath.Dir(path), config.TaintedSensitive)

		if entry.Type()&os.ModeSymlink != 0 {
			// Symlinks remain inside the mount namespace; never follow one while assembling mounts.
			if untrusted {
				return fmt.Errorf("protected sandbox path is a symlink: %s; %s", rel, config.RunUntrustedNotice)
			}

			if hidden || readOnly {
				return fmt.Errorf("protected sandbox path is a symlink: %s", rel)
			}

			return nil
		}

		if hidden || readOnly {
			if hidden && entry.IsDir() {
				args = append(args, "--tmpfs", dest, "--remount-ro", dest)
			} else if hidden {
				args = append(args, "--ro-bind", "/dev/null", dest)
			} else if !parentReadOnly {
				args = append(args, "--ro-bind", path, dest)
			}

			if hidden && entry.IsDir() {
				return fs.SkipDir
			}
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("special files cannot be exposed to commands: %s", rel)
		}

		if stat, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode().IsRegular() && stat.Nlink > 1 {
			return fmt.Errorf("hard-linked files cannot be exposed to commands: %s", rel)
		}

		return nil
	})
	if err != nil {
		return nil, false, err
	}

	// Prevent Go from consulting credentials or config from the host process environment.
	args = append(args, "--setenv", "GOCACHE", "/tmp/go-build", "--setenv", "GOPATH", "/tmp/go",
		"--setenv", "GOTOOLCHAIN", "local", "--setenv", "GOPROXY", "off")

	return args, untrustedMasked, nil
}
