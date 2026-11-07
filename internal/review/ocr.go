package review

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// OCR engine contract (port of lib/code-review-ocr.mjs). The engine is a CLI:
//
//	ocr review --repo <dir> (--commit <sha> | --from <sha> --to <sha>)
//	    --format json --output <file> --audience agent
//	    --provider <name> --model <model> --timeout <minutes>
//	    --concurrency <n> --rule <rule.json>
//	    [--effort ..] [--resume <session>] [--background-file <file>]
//	    [--exclude a,b] [--max-tokens-budget N]
//
// The exit code is NOT authoritative: the engine writes a full JSON report even
// on failure (exit 1). The only authoritative success literal is
// `"status": "complete"`.

var resumeSessionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{5,127}$`)

// BuildReviewArgs builds the engine argv for one round. resumeSessionID is set
// on auto-resume rounds and validated before use.
func BuildReviewArgs(cfg Config, repo Repo, rng Range, repoDir, outPath string, inputs ReviewInputs, resumeSessionID string) ([]string, error) {
	if strings.TrimSpace(inputs.RulePath) == "" {
		return nil, fmt.Errorf("统一评审标准未就绪(缺少规则文件路径),已拒绝在无标准的情况下评审")
	}
	args := []string{"review", "--repo", repoDir}
	if rng.Mode == "single" {
		args = append(args, "--commit", rng.To)
	} else {
		args = append(args, "--from", rng.From, "--to", rng.To)
	}
	timeoutMinutes := cfg.DefaultTimeoutMinutes
	if repo.Overrides.TimeoutMinutes > 0 {
		timeoutMinutes = repo.Overrides.TimeoutMinutes
	}
	args = append(args,
		"--format", "json",
		"--output", outPath,
		"--audience", "agent",
		"--provider", cfg.ProviderName,
		"--model", cfg.ProviderModel,
		"--timeout", strconv.Itoa(timeoutMinutes),
		"--concurrency", strconv.Itoa(cfg.DefaultConcurrency),
		"--rule", inputs.RulePath,
	)
	if cfg.DefaultEffort != "" {
		args = append(args, "--effort", cfg.DefaultEffort)
	}
	if resumeSessionID != "" && resumeSessionRe.MatchString(resumeSessionID) {
		args = append(args, "--resume", resumeSessionID)
	}
	if inputs.BackgroundPath != "" {
		args = append(args, "--background-file", inputs.BackgroundPath)
	}
	exclude := cfg.Exclude
	if repo.Overrides.Exclude != nil {
		exclude = repo.Overrides.Exclude
	}
	var parts []string
	for _, e := range exclude {
		if strings.TrimSpace(e) != "" {
			parts = append(parts, strings.TrimSpace(e))
		}
	}
	if len(parts) > 0 {
		args = append(args, "--exclude", strings.Join(parts, ","))
	}
	if cfg.DefaultMaxTokensBudget > 0 {
		args = append(args, "--max-tokens-budget", strconv.FormatInt(cfg.DefaultMaxTokensBudget, 10))
	}
	return args, nil
}

// OCREngine is the locatable engine binary.
func ocrBinPath(cfg Config) string {
	if strings.TrimSpace(cfg.OCRPath) != "" {
		return cfg.OCRPath
	}
	return "ocr"
}

// RunReview prepares the isolated ocr HOME/config and runs the engine.
// onStart lets the runner register the process for cancellation.
func (s *Service) RunReview(ctx context.Context, cfg Config, repo Repo, repoDir string, args []string, timeout time.Duration, onStart func(*os.Process)) CmdResult {
	if err := EnsureProviderConfig(s.workspace.OCRHomeDir(), cfg); err != nil {
		return CmdResult{Code: -1, Err: err}
	}
	if err := EnsureGitConfig(s.workspace.OCRHomeDir(), []string{repoDir}); err != nil {
		return CmdResult{Code: -1, Err: err}
	}
	tmp := s.workspace.TmpDir()
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return CmdResult{Code: -1, Err: fmt.Errorf("准备临时目录失败: %w", err)}
	}
	auth := authForRepo(repo)
	env := buildEnv(ProcEnv{
		HomeDir:           s.workspace.OCRHomeDir(),
		TmpDir:            tmp,
		GitToken:          auth.token,
		GitUser:           auth.username,
		SSHKey:            auth.sshKey,
		LLMTimeoutSeconds: cfg.LLMRequestTimeoutSeconds,
	})
	res := RunCommand(ctx, CmdSpec{
		Name: ocrBinPath(cfg), Args: args, Dir: repoDir, Env: env,
		Timeout: timeout, OnStart: onStart,
	})
	if res.TimedOut {
		s.logger.Warn("ocr 超时被终止", "repo", repo.Name, "timeout", timeout.String())
	}
	return res
}

// ProbeResult is the environment probe used by /health and self-check.
type ProbeResult struct {
	OCRInstalled bool   `json:"ocrInstalled"`
	OCRVersion   string `json:"ocrVersion"`
	GitInstalled bool   `json:"gitInstalled"`
	GitVersion   string `json:"gitVersion"`
	GitOK        bool   `json:"gitOk"`
}

var (
	ocrVersionRe = regexp.MustCompile(`(?i)(?:version|v)\s*([0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?)`)
	gitVersionRe = regexp.MustCompile(`(\d+)\.(\d+)(?:\.\d+)?`)
)

// Probe inspects the local ocr/git binaries. OCR probing must contain
// "open-code-review" to count as installed (old probe contract); git must be
// >= 2.41.
func (s *Service) Probe(ctx context.Context) ProbeResult {
	var pr ProbeResult
	cfg := s.Config()
	res := RunCommand(ctx, CmdSpec{
		Name: ocrBinPath(cfg), Args: []string{"version"}, Env: buildEnv(ProcEnv{
			HomeDir: s.workspace.OCRHomeDir(), TmpDir: s.workspace.TmpDir(),
		}), Timeout: 15 * time.Second,
	})
	out := string(res.Stdout) + string(res.Stderr)
	if res.Code == 0 && strings.Contains(strings.ToLower(out), "open-code-review") {
		pr.OCRInstalled = true
		if m := ocrVersionRe.FindStringSubmatch(out); len(m) == 2 {
			pr.OCRVersion = m[1]
		}
	}
	res = RunCommand(ctx, CmdSpec{Name: "git", Args: []string{"--version"}, Timeout: 10 * time.Second})
	if res.Code == 0 {
		out = string(res.Stdout)
		pr.GitVersion = strings.TrimSpace(out)
		if m := gitVersionRe.FindStringSubmatch(out); len(m) == 3 {
			major, _ := strconv.Atoi(m[1])
			minor, _ := strconv.Atoi(m[2])
			pr.GitInstalled = true
			pr.GitOK = major > 2 || (major == 2 && minor >= 41)
		}
	}
	return pr
}
