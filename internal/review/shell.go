package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"encoding/json"
	"time"
)

// Child process environment discipline (port of lib/code-review-ocr.mjs
// buildEnv): the old code NEVER spread process.env. Only the variables below
// are visible to git/ocr; credentials travel via CR_GIT_* / GIT_SSH_COMMAND,
// and HOME points inside the workspace so the host's real ~/.gitconfig and
// ~/.opencodereview are untouched.

// execMaxBuffer mirrors the old execFile maxBuffer (8 MiB).
const execMaxBuffer = 8 * 1024 * 1024

// envPassthrough are the only inherited variables the old code forwarded.
var envPassthrough = []string{"LD_LIBRARY_PATH", "GIT_EXEC_PATH", "GIT_TEMPLATE_DIR"}

// ProcEnv describes one isolated child-process environment.
type ProcEnv struct {
	HomeDir           string
	TmpDir            string
	GitToken          string
	GitUser           string
	SSHKey            string
	LLMTimeoutSeconds int
}

// buildEnv returns the exact allowlisted environment for a child process.
// Callers must have created HomeDir/TmpDir beforehand.
func buildEnv(e ProcEnv) []string {
	env := []string{
		"PATH=" + inheritedPath(),
		"HOME=" + e.HomeDir,
		"TMPDIR=" + e.TmpDir,
		"LANG=" + inheritedOr("LANG", "en_US.UTF-8"),
		"NODE_ENV=production",
		"NO_COLOR=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=" + filepath.Join(e.HomeDir, "git-askpass.sh"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + filepath.Join(e.HomeDir, ".gitconfig"),
	}
	for _, k := range envPassthrough {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	if e.GitToken != "" {
		user := e.GitUser
		if user == "" {
			user = "oauth2"
		}
		env = append(env, "CR_GIT_TOKEN="+e.GitToken, "CR_GIT_USER="+user)
	}
	if e.SSHKey != "" {
		env = append(env, "GIT_SSH_COMMAND=ssh -i "+e.SSHKey+
			" -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=accept-new")
	}
	if e.LLMTimeoutSeconds > 0 {
		env = append(env, fmt.Sprintf("OCR_LLM_TIMEOUT=%d", e.LLMTimeoutSeconds))
	}
	return env
}

// askpassScript mirrors the old writeAskpass: username prompt → CR_GIT_USER,
// password prompt → CR_GIT_TOKEN. Credentials never reach argv or logs.
const askpassScript = `#!/bin/sh
case "$1" in
  Username*) printf '%s' "$CR_GIT_USER" ;;
  *) printf '%s' "$CR_GIT_TOKEN" ;;
esac
`

// WriteAskpass creates <home>/git-askpass.sh (0700).
func WriteAskpass(homeDir string) error {
	path := filepath.Join(homeDir, "git-askpass.sh")
	if err := os.WriteFile(path, []byte(askpassScript), 0o700); err != nil {
		return fmt.Errorf("写 git askpass 失败: %w", err)
	}
	return os.Chmod(path, 0o700)
}

// EnsureGitConfig writes <home>/.gitconfig with safe.directory entries for the
// given clone paths (old ensureGitConfig). Never reads the host config.
func EnsureGitConfig(homeDir string, repoPaths []string) error {
	var b strings.Builder
	b.WriteString("[safe]\n")
	for _, p := range repoPaths {
		fmt.Fprintf(&b, "\tdirectory = %s\n", p)
	}
	path := filepath.Join(homeDir, ".gitconfig")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("写 git 配置失败: %w", err)
	}
	return nil
}

// EnsureProviderConfig writes <home>/.opencodereview/config.json, preserving
// any pre-existing custom_providers entries (old ensureProviderConfig).
func EnsureProviderConfig(homeDir string, cfg Config) error {
	dir := filepath.Join(homeDir, ".opencodereview")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建 ocr 配置目录失败: %w", err)
	}
	path := filepath.Join(dir, "config.json")
	providers := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil {
		var existing map[string]any
		if err := json.Unmarshal(raw, &existing); err == nil {
			if cp, ok := existing["custom_providers"].(map[string]any); ok {
				providers = cp
			}
		}
	}
	providers[cfg.ProviderName] = map[string]any{
		"url":      cfg.ProviderURL,
		"protocol": cfg.ProviderProtocol,
		"model":    cfg.ProviderModel,
		"api_key":  cfg.ProviderKey,
	}
	doc := map[string]any{
		"provider":         cfg.ProviderName,
		"language":         cfg.Language,
		"custom_providers": providers,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fmt.Errorf("写 ocr 配置失败: %w", err)
	}
	return os.Chmod(path, 0o600)
}

// CmdSpec describes one child process invocation.
type CmdSpec struct {
	Name      string
	Args      []string
	Dir       string
	Env       []string
	Timeout   time.Duration
	MaxBuffer int
	// OnStart receives the started process (used to register the pgid for
	// cancellation). It must not block.
	OnStart func(p *os.Process)
}

// CmdResult is the outcome of CmdSpec. Exit code is advisory only: the OCR
// contract is the JSON file, and failures still write a full report with code 1.
type CmdResult struct {
	Code     int
	Stdout   []byte
	Stderr   []byte
	TimedOut bool
	Err      error
}

// cappedBuffer keeps at most n bytes and remembers overflow.
type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		c.limit = execMaxBuffer
	}
	room := c.limit - c.buf.Len()
	if room <= 0 {
		c.overflow = true
		return len(p), nil
	}
	if len(p) > room {
		c.buf.Write(p[:room])
		c.overflow = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *cappedBuffer) Bytes() []byte { return c.buf.Bytes() }

// RunCommand executes spec with a hard timeout. On timeout the whole process
// group receives SIGTERM, then SIGKILL after a short grace period (D-05: an
// orphaned `ocr` grandchild must not survive the run).
func RunCommand(ctx context.Context, spec CmdSpec) CmdResult {
	res := CmdResult{Code: -1}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command(spec.Name, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	stdout := &cappedBuffer{limit: spec.MaxBuffer}
	stderr := &cappedBuffer{limit: spec.MaxBuffer}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	setSysProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		res.Err = fmt.Errorf("启动 %s 失败: %w", spec.Name, err)
		res.Stdout, res.Stderr = stdout.Bytes(), stderr.Bytes()
		return res
	}
	if spec.OnStart != nil && cmd.Process != nil {
		spec.OnStart(cmd.Process)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var err error
	select {
	case <-runCtx.Done():
		res.TimedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		killProcessGroup(cmd.Process, syscall.SIGTERM)
		select {
		case err = <-waitCh:
		case <-time.After(5 * time.Second):
			killProcessGroup(cmd.Process, syscall.SIGKILL)
			err = <-waitCh
		}
	case err = <-waitCh:
	}
	res.Stdout, res.Stderr = stdout.Bytes(), stderr.Bytes()
	if stdout.overflow || stderr.overflow {
		res.Err = fmt.Errorf("%s 输出超过 %d 字节上限", spec.Name, execMaxBuffer)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.Code = exitErr.ExitCode()
		} else if !res.TimedOut {
			res.Err = fmt.Errorf("%s 执行失败: %w", spec.Name, err)
		}
	} else {
		res.Code = 0
	}
	return res
}

func inheritedPath() string {
	if v, ok := os.LookupEnv("PATH"); ok && v != "" {
		return v
	}
	return "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
}

func inheritedOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// limitedWriter adapts an io.Writer with a cap.
var _ io.Writer = (*cappedBuffer)(nil)
