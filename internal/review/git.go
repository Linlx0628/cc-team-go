package review

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Git plumbing (port of the git section of lib/code-review.mjs).
// Invariants: argv arrays only (never a shell), allowlisted env, HOME inside the
// workspace, credentials via askpass/ssh, hard timeouts per command.

const (
	gitTimeoutDefault    = 120 * time.Second
	gitTimeoutClone      = 300 * time.Second
	gitTimeoutFetch      = 180 * time.Second
	gitTimeoutReset      = 60 * time.Second
	gitTimeoutProbe      = 30 * time.Second
	gitTimeoutLog        = 60 * time.Second
	gitTimeoutRemote     = 30 * time.Second
	gitMaxListedBranches = 500
)

var commitFullRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// gitAuth is the credential set handed to one git invocation.
type gitAuth struct {
	token    string
	username string
	sshKey   string
}

func authForRepo(r Repo) gitAuth {
	switch r.AuthType {
	case "token":
		return gitAuth{token: r.Credential, username: r.Username}
	case "sshKey":
		return gitAuth{sshKey: r.Credential}
	}
	return gitAuth{}
}

// gitResult runs one git command with the isolated env.
func (s *Service) gitResult(ctx context.Context, dir string, auth gitAuth, timeout time.Duration, args ...string) CmdResult {
	env := buildEnv(ProcEnv{
		HomeDir:  s.workspace.OCRHomeDir(),
		TmpDir:   s.workspace.TmpDir(),
		GitToken: auth.token,
		GitUser:  auth.username,
		SSHKey:   auth.sshKey,
	})
	return RunCommand(ctx, CmdSpec{Name: "git", Args: args, Dir: dir, Env: env, Timeout: timeout})
}

func cmdErrText(res CmdResult) string {
	if res.TimedOut {
		return "超时"
	}
	if res.Err != nil {
		return trimMax(res.Err.Error(), 300)
	}
	if len(res.Stderr) > 0 {
		return trimMax(strings.TrimSpace(string(res.Stderr)), 300)
	}
	return fmt.Sprintf("退出码 %d", res.Code)
}

// EnsureRepo clones (first time) or fetches+resets the working copy to the
// target branch. Mirrors old ensureRepo; the caller guarantees dir is inside
// the workspace.
func (s *Service) EnsureRepo(ctx context.Context, repo Repo, dir, branch string) error {
	auth := authForRepo(repo)
	want := branch
	if !IsValidBranch(want) {
		want = repo.RepoEffectiveBranch()
	}
	if err := os.MkdirAll(s.workspace.TmpDir(), 0o700); err != nil {
		return fmt.Errorf("准备工作区失败: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return fmt.Errorf("创建工作区目录失败: %w", err)
		}
		var src string
		if repo.Source == "local" {
			src = repo.LocalPath
			if fi, err := os.Stat(src); err != nil || !fi.IsDir() {
				return fmt.Errorf("本地仓库路径不存在")
			}
		} else {
			src = repo.URL
		}
		if err := EnsureGitConfig(s.workspace.OCRHomeDir(), []string{dir}); err != nil {
			return err
		}
		res := s.gitResult(ctx, s.workspace.Root, auth, gitTimeoutClone,
			"clone", "--no-tags", "--single-branch", "--branch", want, "--", src, dir)
		if res.Code != 0 || res.Err != nil {
			return fmt.Errorf("clone 失败: %s", cmdErrText(res))
		}
	}
	if err := EnsureGitConfig(s.workspace.OCRHomeDir(), []string{dir}); err != nil {
		return err
	}
	res := s.gitResult(ctx, dir, auth, gitTimeoutFetch, "-C", dir, "fetch", "--no-tags", "--prune", "origin", want)
	if res.Code != 0 || res.Err != nil {
		return fmt.Errorf("fetch 失败: %s", cmdErrText(res))
	}
	res = s.gitResult(ctx, dir, auth, gitTimeoutReset, "-C", dir, "reset", "--hard", "FETCH_HEAD")
	if res.Code != 0 || res.Err != nil {
		return fmt.Errorf("reset 失败: %s", cmdErrText(res))
	}
	return nil
}

// RevParseHEAD resolves the checked-out commit.
func (s *Service) RevParseHEAD(ctx context.Context, dir string, auth gitAuth) (string, error) {
	res := s.gitResult(ctx, dir, auth, gitTimeoutProbe, "-C", dir, "rev-parse", "HEAD")
	sha := strings.TrimSpace(string(res.Stdout))
	if res.Code != 0 || res.Err != nil || !commitFullRe.MatchString(sha) {
		return "", fmt.Errorf("无法解析目标提交")
	}
	return sha, nil
}

// CommitExists checks that sha is a commit reachable in this clone (old
// `git cat-file -e <sha>^{commit}`).
func (s *Service) CommitExists(ctx context.Context, dir string, auth gitAuth, sha string) bool {
	if !IsValidCommit(sha) {
		return false
	}
	res := s.gitResult(ctx, dir, auth, gitTimeoutProbe, "-C", dir, "cat-file", "-e", sha+"^{commit}")
	return res.Code == 0 && res.Err == nil
}

// IsAncestor reports whether a is an ancestor of b in the clone.
func (s *Service) IsAncestor(ctx context.Context, dir string, auth gitAuth, a, b string) bool {
	if !IsValidCommit(a) || !IsValidCommit(b) {
		return false
	}
	res := s.gitResult(ctx, dir, auth, gitTimeoutProbe, "-C", dir, "merge-base", "--is-ancestor", a, b)
	return res.Code == 0 && res.Err == nil
}

// CommitAuthor resolves the author of sha (best effort; failure is not fatal).
func (s *Service) CommitAuthor(ctx context.Context, dir string, auth gitAuth, sha string) Author {
	if !IsValidCommit(sha) {
		return Author{}
	}
	res := s.gitResult(ctx, dir, auth, gitTimeoutProbe, "-C", dir, "log", "-1", "--format=%an%n%ae", sha)
	if res.Code != 0 || res.Err != nil {
		return Author{}
	}
	lines := strings.Split(strings.TrimSpace(string(res.Stdout)), "\n")
	a := Author{}
	if len(lines) > 0 {
		a.Name = trimMax(strings.TrimSpace(lines[0]), 200)
	}
	if len(lines) > 1 {
		a.Email = trimMax(strings.TrimSpace(lines[1]), 200)
	}
	return a
}

// ResolveRange implements the old cursor/cold/rewritten scope decision.
func (s *Service) ResolveRange(ctx context.Context, dir string, auth gitAuth, to, cursor string, coldStart int) Range {
	if IsValidCommit(cursor) {
		if cursor == to {
			return Range{Mode: "range", From: cursor, To: to}
		}
		if s.IsAncestor(ctx, dir, auth, cursor, to) {
			return Range{Mode: "range", From: cursor, To: to, Source: "cursor"}
		}
	}
	n := clampColdStart(coldStart)
	base := s.resolveBase(ctx, dir, auth, to, n)
	if base != "" {
		r := Range{Mode: "range", From: base, To: to, Source: "cold"}
		if IsValidCommit(cursor) {
			r.Source = "rewritten"
			r.Note = fmt.Sprintf("上次评到的提交(%s)已不在当前历史里（历史被改写）,回退为最近 %d 个提交", cursor[:8], n)
		} else {
			r.Note = fmt.Sprintf("这条分支首次评审:回溯最近 %d 个提交", n)
		}
		return r
	}
	return Range{Mode: "single", To: to, Source: "cold", Note: "首次评审:只评最新提交"}
}

// ManualRange resolves an admin-specified from→to range.
func (s *Service) ManualRange(ctx context.Context, dir string, auth gitAuth, from, to string) Range {
	if from == to {
		return Range{Mode: "single", To: to, Source: "manual",
			Note: fmt.Sprintf("手动补评指定提交 %s（不推进游标）", to[:8])}
	}
	r := Range{Mode: "range", From: from, To: to, Source: "manual",
		Note: fmt.Sprintf("手动按范围补评 %s→%s（不推进游标）", from[:8], to[:8])}
	if !s.IsAncestor(ctx, dir, auth, from, to) {
		if base, ok := s.mergeBase(ctx, dir, auth, from, to); ok {
			r.From = base
			r.Note += fmt.Sprintf("（给定的 from 不是 to 的祖先,实际按共同祖先 %s→%s 取净差异）", base[:8], to[:8])
		} else {
			r.Note += "（给定的 from 不是 to 的祖先,实际区间由引擎按共同祖先确定）"
		}
	}
	return r
}

func (s *Service) resolveBase(ctx context.Context, dir string, auth gitAuth, to string, steps int) string {
	if !IsValidCommit(to) {
		return ""
	}
	res := s.gitResult(ctx, dir, auth, gitTimeoutProbe,
		"-C", dir, "rev-parse", "--verify", "-q", fmt.Sprintf("%s~%d", to, steps))
	if sha := strings.TrimSpace(string(res.Stdout)); res.Code == 0 && commitFullRe.MatchString(sha) {
		return sha
	}
	res = s.gitResult(ctx, dir, auth, gitTimeoutProbe, "-C", dir, "rev-list", "--max-parents=0", to)
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		sha := strings.TrimSpace(line)
		if commitFullRe.MatchString(sha) && sha != to {
			return sha
		}
	}
	return ""
}

func (s *Service) mergeBase(ctx context.Context, dir string, auth gitAuth, a, b string) (string, bool) {
	res := s.gitResult(ctx, dir, auth, gitTimeoutProbe, "-C", dir, "merge-base", a, b)
	sha := strings.TrimSpace(string(res.Stdout))
	if res.Code == 0 && commitFullRe.MatchString(sha) {
		return sha, true
	}
	return "", false
}

// maxCommitList mirrors old listCommits caps.
const maxCommitList = 200

// ListCommits returns up to 200 commits between from..to (or just to for a
// single-commit range). Failure to count is tolerated (total falls back).
func (s *Service) ListCommits(ctx context.Context, dir string, auth gitAuth, from, to string) CommitsList {
	out := CommitsList{Total: 1}
	if !IsValidCommit(to) {
		return out
	}
	rangeArg := ""
	if IsValidCommit(from) {
		rangeArg = from + ".." + to
		res := s.gitResult(ctx, dir, auth, gitTimeoutProbe, "-C", dir, "rev-list", "--count", rangeArg)
		if res.Code == 0 && res.Err == nil {
			if n, err := parseInt(strings.TrimSpace(string(res.Stdout))); err == nil && n > 0 {
				out.Total = n
			}
		}
	}
	args := []string{"-C", dir, "log", "--date-order", "--max-count=200",
		"--format=%H%x1f%an%x1f%aI%x1f%s%x1e"}
	if rangeArg != "" {
		args = append(args, rangeArg)
	} else {
		args = append(args, "-1", to)
	}
	res := s.gitResult(ctx, dir, auth, gitTimeoutLog, args...)
	if res.Code != 0 || res.Err != nil {
		return out
	}
	for _, chunk := range strings.Split(string(res.Stdout), "\x1e") {
		chunk = strings.TrimLeft(chunk, "\r\n")
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		fields := strings.SplitN(chunk, "\x1f", 4)
		if len(fields) < 4 {
			continue
		}
		sha := strings.TrimSpace(fields[0])
		if !commitFullRe.MatchString(sha) {
			continue
		}
		out.List = append(out.List, CommitBrief{
			SHA:     sha,
			Author:  trimMax(strings.TrimSpace(fields[1]), 120),
			At:      trimMax(strings.TrimSpace(fields[2]), 40),
			Subject: trimMax(strings.TrimSpace(fields[3]), 200),
		})
	}
	if len(out.List) > out.Total {
		out.Total = len(out.List)
	}
	return out
}

// TestRepo validates connectivity/permissions without cloning (old testRepo).
func (s *Service) TestRepo(ctx context.Context, repo Repo) error {
	if repo.Source == "local" {
		if fi, err := os.Stat(repo.LocalPath); err != nil || !fi.IsDir() {
			return fmt.Errorf("本地仓库路径不存在")
		}
		if _, err := os.Stat(filepath.Join(repo.LocalPath, ".git")); err != nil {
			return fmt.Errorf("本地路径不是 git 仓库")
		}
		return nil
	}
	auth := authForRepo(repo)
	if err := os.MkdirAll(s.workspace.Root, 0o700); err != nil {
		return fmt.Errorf("准备工作区失败: %w", err)
	}
	res := s.gitResult(ctx, s.workspace.Root, auth, 20*time.Second,
		"ls-remote", "--heads", "--", repo.URL, repo.RepoEffectiveBranch())
	if res.Code != 0 || res.Err != nil {
		return fmt.Errorf("连接仓库失败: %s", cmdErrText(res))
	}
	return nil
}

// ListBranches lists remote/local branches (old listBranches).
func (s *Service) ListBranches(ctx context.Context, repo Repo) ([]string, error) {
	auth := authForRepo(repo)
	var args []string
	dir := s.workspace.Root
	timeout := gitTimeoutRemote
	if repo.Source == "local" {
		dir = repo.LocalPath
		args = []string{"-C", repo.LocalPath, "for-each-ref", "--format=%(refname:short)", "refs/heads/"}
	} else {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("准备工作区失败: %w", err)
		}
		args = []string{"ls-remote", "--heads", "--", repo.URL}
	}
	res := s.gitResult(ctx, dir, auth, timeout, args...)
	if res.Code != 0 || res.Err != nil {
		return nil, fmt.Errorf("读取分支失败: %s", cmdErrText(res))
	}
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		name := strings.TrimSpace(line)
		if repo.Source != "local" {
			fields := strings.Fields(name)
			if len(fields) < 2 {
				continue
			}
			name = fields[1]
		}
		name = strings.TrimPrefix(name, "refs/heads/")
		if !IsValidBranch(name) || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
		if len(out) >= gitMaxListedBranches {
			break
		}
	}
	sort.Strings(out)
	def := repo.RepoEffectiveBranch()
	ordered := make([]string, 0, len(out)+1)
	if seen[def] {
		ordered = append(ordered, def)
	}
	for _, b := range out {
		if b != def {
			ordered = append(ordered, b)
		}
	}
	return ordered, nil
}

// dirSizeBytes walks dir summing regular file sizes; errors are ignored (old
// dirSizeBytes). Used for the per-repo disk quota.
func dirSizeBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func parseInt(s string) (int, error) {
	var n int
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not a number")
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}
