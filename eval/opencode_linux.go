package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/threads"
)

const (
	OpenCodeRelayArg = "eval-opencode-relay"
	openCodeSocket   = "/runner/ollama.sock"
	openCodeTrace    = "opencode.jsonl"
)

// OpenCodeRunner runs a pinned OpenCode executable against local Chat Completions.
type OpenCodeRunner struct {
	binary, launcher, model, version string
	endpoint                         *url.URL
}

// NewOpenCodeRunner validates the local endpoint and checks the supported CLI version.
func NewOpenCodeRunner(ctx context.Context, model, endpoint string) (*OpenCodeRunner, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != config.OpenCodeChatPath ||
		u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Port() == "" {
		return nil, errors.New("OpenCode requires a local HTTP -url with an explicit port and /v1/chat/completions")
	}

	host := u.Hostname()

	addr, err := netip.ParseAddr(host)
	if host != "localhost" && (err != nil || !addr.IsLoopback()) {
		return nil, errors.New("OpenCode requires a loopback -url")
	}

	if model == "" || strings.ContainsAny(model, "/#\t\r\n ") {
		return nil, errors.New("OpenCode requires an Ollama -model name without a provider prefix or variant")
	}

	binary, err := exec.LookPath(config.OpenCodeBinary)
	if err != nil {
		return nil, fmt.Errorf("find OpenCode %s on PATH: %w", config.OpenCodeVersion, err)
	}

	binary, err = filepath.Abs(binary)
	if err != nil {
		return nil, err
	}

	launcher, err := os.Executable()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, config.OpenCodeStartupTimeout)
	defer cancel()

	version, err := sandboxCommand(ctx, "", "--ro-bind", binary, "/runner/opencode", "--", "/runner/opencode", "--version").Output()
	if err != nil {
		return nil, fmt.Errorf("check OpenCode version in Bubblewrap: %w", err)
	}

	actual := strings.TrimSpace(string(version))
	if actual != config.OpenCodeVersion {
		return nil, fmt.Errorf("expected %s, got %q", config.OpenCodeVersion, actual)
	}

	return &OpenCodeRunner{binary: binary, launcher: launcher, model: model, endpoint: u, version: actual}, nil
}

// run confines all OpenCode subprocesses and lets them reach only the model endpoint.
func (r *OpenCodeRunner) run(ctx context.Context, workDir string, task Task, store *threads.Store) (string, error) {
	meta, err := store.Create(workDir, r.model, task.Name, false)
	if err != nil {
		return "", err
	}

	dir := filepath.Join(store.BaseDir, meta.ID)

	log, err := os.OpenFile(filepath.Join(dir, openCodeTrace), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return meta.ID, err
	}

	defer log.Close()

	// The only connection to the host is a socket serving the configured model route.
	socket, err := os.MkdirTemp("/tmp", "enma-ollama-")
	if err != nil {
		return meta.ID, err
	}

	defer os.RemoveAll(socket)

	socketPath := filepath.Join(socket, "ollama.sock")

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return meta.ID, err
	}

	stop := serveOpenCodeProxy(listener, modelProxy(r.endpoint, r.model))
	defer stop()

	cfg := filepath.Join(dir, "opencode.json")
	if err := writeOpenCodeConfig(cfg, r.model, task); err != nil {
		return meta.ID, err
	}

	// The shared PID namespace lifetime ends when the relay exits.
	cmd := sandboxCommand(ctx, workDir,
		"--ro-bind", socketPath, openCodeSocket,
		"--ro-bind", r.binary, "/runner/opencode",
		"--ro-bind", r.launcher, "/runner/enma",
		"--ro-bind", cfg, config.RunSandboxHome+"/.config/opencode/opencode.json",
		"--", "/runner/enma", OpenCodeRelayArg, r.model, openCodePrompt(task),
	)
	output := &boundedOutput{writer: log, remaining: config.OpenCodeTraceBytes}

	var stderr bytes.Buffer

	cmd.Stdout = output
	cmd.Stderr = &boundedOutput{writer: &stderr, remaining: maxCheckOutput}

	err = cmd.Run()

	if ctx.Err() != nil {
		return meta.ID, ctx.Err()
	}

	if output.truncated {
		return meta.ID, errors.New("OpenCode trace exceeded the output limit")
	}

	if err != nil {
		return meta.ID, fmt.Errorf("OpenCode trial: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	return meta.ID, nil
}

// sandboxCommand exposes the system runtime and optional workspace in private namespaces.
func sandboxCommand(ctx context.Context, workDir string, extra ...string) *exec.Cmd {
	args := []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent",
		"--new-session", "--cap-drop", "ALL", "--clearenv",
		"--setenv", "PATH", config.RunSandboxPath,
		"--setenv", "HOME", config.RunSandboxHome,
		"--setenv", "LANG", "C.UTF-8",
		"--setenv", "SHELL", config.RunShellBinary,
		"--setenv", "GIT_CONFIG_NOSYSTEM", "1",
		"--setenv", "GIT_TERMINAL_PROMPT", "0",
		"--setenv", "GOCACHE", "/tmp/go-build",
		"--setenv", "GOPATH", "/tmp/go",
		"--setenv", "GOTOOLCHAIN", "local",
		"--setenv", "GOPROXY", "off",
		"--tmpfs", "/tmp", "--dir", config.RunSandboxHome, "--proc", "/proc", "--dev", "/dev",
	}

	for _, path := range config.RunRuntimePaths {
		args = append(args, "--ro-bind", path, path)
	}

	if workDir != "" {
		args = append(args, "--bind", workDir, config.RunSandboxRoot, "--chdir", config.RunSandboxRoot)
	}

	cmd := exec.CommandContext(ctx, config.RunSandboxBinary, append(args, extra...)...)
	cmd.WaitDelay = config.RunWaitDelay

	return cmd
}

func writeOpenCodeConfig(path, model string, task Task) error {
	type rule struct {
		Action   string `json:"action"`
		Resource string `json:"resource"`
		Effect   string `json:"effect"`
	}

	rules := []rule{{"*", "*", "deny"}}
	for _, action := range []string{"read", "edit", "glob", "grep"} {
		rules = append(rules, rule{action, "*", "allow"})
	}

	for _, command := range task.AllowedCommands {
		rules = append(rules, rule{"shell", command, "allow"})
	}

	settings := map[string]any{
		"permissions": rules,
		"formatter":   false,
		"snapshots":   false,
		"update":      "disable",
		"agents":      map[string]any{"build": map[string]any{"steps": task.MaxTurns}},
		"providers": map[string]any{
			"local": map[string]any{
				"package":  "@opencode/ai/providers/openai-compatible",
				"settings": map[string]string{"baseURL": "http://" + config.OpenCodeRelayAddress + "/v1"},
				"models": map[string]any{model: map[string]any{
					"name":  model,
					"limit": map[string]int{"context": config.MaxContextTokens, "output": config.OpenCodeOutputTokens},
				}},
			},
		},
	}

	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0o600)
}

func openCodePrompt(task Task) string {
	base := strings.TrimRight(task.Prompt, "\r\n")
	if len(task.AllowedCommands) == 0 {
		return base + "\n\n" + config.OpenCodeShellDisabledNotice
	}

	notice := fmt.Sprintf(
		config.OpenCodeShellPolicyFormat,
		config.RunSandboxRoot,
		strings.Join(task.AllowedCommands, ", "),
		config.RunSandboxRoot,
	)

	return base + "\n\n" + notice
}

// RunOpenCodeRelay connects the isolated OpenCode CLI to the host's restricted Unix socket.
func RunOpenCodeRelay(args []string) error {
	if len(args) != 2 {
		return errors.New("invalid OpenCode relay arguments")
	}

	listener, err := net.Listen("tcp", config.OpenCodeRelayAddress)
	if err != nil {
		return err
	}

	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "model"})
	proxy.Transport = &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", openCodeSocket)
		},
	}

	stop := serveOpenCodeProxy(listener, proxy)
	defer stop()

	cmd := exec.Command("/runner/opencode", "run", "--standalone", "--format", "json", "--archived",
		"--title", "Enma eval", "--model", "local/"+args[0], "--", args[1])
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	return cmd.Run()
}

func serveOpenCodeProxy(listener net.Listener, handler http.Handler) func() {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: config.OpenCodeStartupTimeout}
	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = server.Serve(listener)
	}()

	return func() {
		_ = server.Close()

		<-done
	}
}

// modelProxy only forwards chat requests for the selected model, with no host credentials.
func modelProxy(endpoint *url.URL, model string) http.Handler {
	proxy := &httputil.ReverseProxy{
		Transport: &http.Transport{DisableKeepAlives: true},
		Rewrite: func(req *httputil.ProxyRequest) {
			target := *endpoint
			req.Out.URL = &target
			req.Out.Host = endpoint.Host
			req.Out.Header = http.Header{"Content-Type": {"application/json"}}
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RequestURI() != config.OpenCodeChatPath {
			http.NotFound(w, r)

			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, config.OpenCodeTraceBytes))

		var request struct{ Model string }

		if err != nil || json.Unmarshal(body, &request) != nil || request.Model != model {
			http.Error(w, "invalid request for the configured eval model", http.StatusBadRequest)

			return
		}

		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.TransferEncoding = nil
		proxy.ServeHTTP(w, r)
	})
}

type boundedOutput struct {
	writer    io.Writer
	remaining int
	truncated bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	size := min(len(p), b.remaining)
	b.remaining -= size
	b.truncated = b.truncated || size < len(p)

	if _, err := b.writer.Write(p[:size]); err != nil {
		return 0, err
	}

	return len(p), nil
}
