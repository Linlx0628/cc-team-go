package review

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

//go:embed standarddata
var standardFS embed.FS

// StandardSegment is one segment of the unified review standard.
type StandardSegment struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	File   string `json:"file"`
	Marker string `json:"marker"`
	Text   string `json:"text"`
	Bytes  int    `json:"bytes"`
}

// StandardRule maps a file glob to a segment (order = priority).
type StandardRule struct {
	Path    string `json:"path"`
	Segment string `json:"segment"`
}

// CompiledRule is one entry of the --rule JSON file handed to the OCR engine.
type CompiledRule struct {
	Path            string `json:"path"`
	Rule            string `json:"rule"`
	MergeSystemRule bool   `json:"merge_system_rule"`
}

// Standard is the compiled unified review standard. Ported from
// lib/code-review-standard.mjs; the version is the sha256 prefix of the
// compiled artifact so a character change moves the version (run attribution).
type Standard struct {
	Version      string
	VersionFull  string
	Segments     []StandardSegment
	Rules        []StandardRule
	Compiled     []CompiledRule
	Bytes        int
	ruleFileJSON string
}

type manifestFile struct {
	Version  int                        `json:"version"`
	Segments map[string]manifestSegment `json:"segments"`
	Rules    []StandardRule             `json:"rules"`
}

type manifestSegment struct {
	Title  string `json:"title"`
	File   string `json:"file"`
	Marker string `json:"marker"`
}

// LoadStandard loads and compiles the standard from dir. When dir is empty the
// embedded copy (internal/review/standarddata) is used, so the review worker
// has no runtime asset dependency; an explicit dir allows ops to roll the
// standard forward without rebuilding the binary.
func LoadStandard(dir string) (*Standard, error) {
	var fsys fs.FS
	if strings.TrimSpace(dir) == "" {
		sub, err := fs.Sub(standardFS, "standarddata")
		if err != nil {
			return nil, fmt.Errorf("评审标准不可用：%w", err)
		}
		fsys = sub
	} else {
		fsys = os.DirFS(dir)
	}
	st, err := compileStandard(fsys)
	if err != nil {
		return nil, fmt.Errorf("评审标准不可用：%w", err)
	}
	return st, nil
}

var segFileRe = regexp.MustCompile(`^[a-z0-9_-]+\.md$`)

func compileStandard(fsys fs.FS) (*Standard, error) {
	rawManifest, err := fs.ReadFile(fsys, "manifest.json")
	if err != nil {
		return nil, fmt.Errorf("缺少 manifest.json: %w", err)
	}
	var mf manifestFile
	if err := json.Unmarshal(rawManifest, &mf); err != nil {
		return nil, fmt.Errorf("manifest.json 解析失败: %w", err)
	}
	if len(mf.Segments) == 0 {
		return nil, fmt.Errorf("manifest.json 里必须定义 segments")
	}
	if len(mf.Rules) < 2 {
		return nil, fmt.Errorf("manifest.json 至少需要 2 条 rules")
	}
	last := mf.Rules[len(mf.Rules)-1]
	if last.Path != "**/*" {
		return nil, fmt.Errorf("最后一条 pattern 必须是 **/*（兜底），当前是「%s」", last.Path)
	}
	if mf.Rules[0].Segment == "" {
		mf.Rules[0].Segment = "default"
	}
	seenRules := map[string]bool{}
	for i := range mf.Rules {
		mf.Rules[i].Path = strings.TrimSpace(mf.Rules[i].Path)
		r := mf.Rules[i]
		if r.Path == "" {
			return nil, fmt.Errorf("rules[%d] 缺少 path", i)
		}
		if _, ok := mf.Segments[r.Segment]; !ok {
			return nil, fmt.Errorf("rules[%d]（%s）指向不存在的段「%s」", i, r.Path, r.Segment)
		}
		if seenRules[r.Path] {
			return nil, fmt.Errorf("rules 里 pattern 重复：%s", r.Path)
		}
		seenRules[r.Path] = true
	}

	ids := make([]string, 0, len(mf.Segments))
	for id := range mf.Segments {
		ids = append(ids, id)
	}
	sortStrings(ids)
	var segments []StandardSegment
	segText := map[string]string{}
	for _, id := range ids {
		def := mf.Segments[id]
		if !segFileRe.MatchString(def.File) {
			return nil, fmt.Errorf("段 %s 的 file 名不合法（应为小写字母数字的 .md）: %s", id, def.File)
		}
		raw, err := fs.ReadFile(fsys, def.File)
		if err != nil {
			return nil, fmt.Errorf("段 %s 的文件不存在：%s", id, def.File)
		}
		text := strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
		if text == "" {
			return nil, fmt.Errorf("段 %s 的文件是空的：%s（空规则会被引擎静默忽略，等于这段没生效）", id, def.File)
		}
		if len(text) > 64*1024 {
			return nil, fmt.Errorf("段 %s 超过 64KB（%d）：标准会进每次评审的 prompt，请精简", id, len(text))
		}
		if def.Marker == "" {
			return nil, fmt.Errorf("段 %s 缺少 marker", id)
		}
		if !strings.Contains(text, def.Marker) {
			return nil, fmt.Errorf("段 %s 的正文里找不到标识串「%s」", id, def.Marker)
		}
		segments = append(segments, StandardSegment{
			ID: id, Title: def.Title, File: def.File, Marker: def.Marker, Text: text, Bytes: len(text),
		})
		segText[id] = text
	}

	common, ok := mf.Segments["common"]
	if !ok || common.Marker == "" {
		return nil, fmt.Errorf("manifest.json 里必须定义 common 段（统一标准的落点）")
	}
	compiled := make([]CompiledRule, 0, len(mf.Rules))
	var total int
	for _, r := range mf.Rules {
		rule := segText["common"] + "\n\n" + segText[r.Segment] + "\n"
		if !strings.Contains(rule, common.Marker) {
			return nil, fmt.Errorf("编译出的 %s 缺少通用段（统一性校验失败）", r.Path)
		}
		compiled = append(compiled, CompiledRule{Path: r.Path, Rule: rule, MergeSystemRule: true})
		total += len(rule)
	}

	type canonical struct {
		V     int            `json:"v"`
		Rules []CompiledRule `json:"rules"`
	}
	version := mf.Version
	if version == 0 {
		version = 1
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(canonical{V: version, Rules: compiled}); err != nil {
		return nil, fmt.Errorf("标准版本计算失败: %w", err)
	}
	sum := sha256.Sum256(bytes.TrimRight(buf.Bytes(), "\n"))
	full := hex.EncodeToString(sum[:])

	// --rule 文件：与哈希同源的确定性序列化（键序固定、LF 结尾）。
	var ruleBuf bytes.Buffer
	renc := json.NewEncoder(&ruleBuf)
	renc.SetEscapeHTML(false)
	renc.SetIndent("", "  ")
	if err := renc.Encode(map[string]any{"rules": compiled}); err != nil {
		return nil, fmt.Errorf("标准序列化失败: %w", err)
	}

	return &Standard{
		Version:      full[:12],
		VersionFull:  full,
		Segments:     segments,
		Rules:        mf.Rules,
		Compiled:     compiled,
		Bytes:        total,
		ruleFileJSON: ruleBuf.String(),
	}, nil
}

// RuleFileJSON is the exact content written as --rule.
func (s *Standard) RuleFileJSON() string { return s.ruleFileJSON }

// StandardView is the read-only settings-page view of the standard.
type StandardView struct {
	Version     string            `json:"version"`
	VersionFull string            `json:"versionFull"`
	Bytes       int               `json:"bytes"`
	Segments    []StandardSegment `json:"segments"`
	Rules       []StandardRule    `json:"rules"`
}

// View returns the read-only standard view.
func (s *Standard) View() StandardView {
	return StandardView{Version: s.Version, VersionFull: s.VersionFull, Bytes: s.Bytes, Segments: s.Segments, Rules: s.Rules}
}

// ReviewInputs are the two files handed to the OCR engine.
type ReviewInputs struct {
	RulePath       string
	BackgroundPath string
	StandardVer    string
}

var (
	inputStandardRe   = regexp.MustCompile(`^standard-v[0-9a-f]{12}\.json$`)
	inputBackgroundRe = regexp.MustCompile(`^background-[0-9a-f]{12}\.md$`)
	inputTmpRe        = regexp.MustCompile(`\.\d+\.tmp$`)
)

const pruneInputMinAge = time.Hour

// WriteReviewInputs writes the --rule and --background-file artifacts into dir
// (content-addressed names, 0600, atomic rename) and prunes stale inputs.
func (s *Standard) WriteReviewInputs(dir, background string, now time.Time) (ReviewInputs, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ReviewInputs{}, fmt.Errorf("创建评审输入目录失败: %w", err)
	}
	ruleName := "standard-v" + s.Version + ".json"
	rulePath, err := atomicWriteFile(path.Join(dir, ruleName), s.ruleFileJSON)
	if err != nil {
		return ReviewInputs{}, err
	}
	out := ReviewInputs{RulePath: rulePath, StandardVer: s.Version}
	keep := map[string]bool{ruleName: true}
	if bg := strings.TrimSpace(background); bg != "" {
		text := bg
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		sum := sha256.Sum256([]byte(text))
		name := "background-" + hex.EncodeToString(sum[:])[:12] + ".md"
		p, err := atomicWriteFile(path.Join(dir, name), text)
		if err != nil {
			return ReviewInputs{}, err
		}
		out.BackgroundPath = p
		keep[name] = true
	}
	pruneInputs(dir, keep, now)
	return out, nil
}

func atomicWriteFile(file, text string) (string, error) {
	tmp, err := os.CreateTemp(path.Dir(file), path.Base(file)+".*.tmp")
	if err != nil {
		return "", fmt.Errorf("写评审输入失败: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return "", fmt.Errorf("写评审输入失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("写评审输入失败: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return "", fmt.Errorf("写评审输入失败: %w", err)
	}
	if err := os.Rename(tmpName, file); err != nil {
		return "", fmt.Errorf("写评审输入失败: %w", err)
	}
	tmpName = ""
	return file, nil
}

// pruneInputs removes stale inputs older than 1 hour that no running job holds
// (old pruneInputs); failures are ignored.
func pruneInputs(dir string, keep map[string]bool, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := now.Add(-pruneInputMinAge)
	for _, e := range entries {
		name := e.Name()
		if keep[name] {
			continue
		}
		base := inputTmpRe.ReplaceAllString(name, "")
		if !inputStandardRe.MatchString(base) && !inputBackgroundRe.MatchString(base) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.Remove(path.Join(dir, name))
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
