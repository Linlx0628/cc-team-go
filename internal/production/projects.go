package production

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// SourceDirs are path segments that identify the repository root when a path is
// labelled (legacy SOURCE_DIRS).
var SourceDirs = map[string]bool{
	"src": true, "source": true, "lib": true, "libs": true, "tests": true, "test": true,
	"spec": true, "e2e": true, "__tests__": true, "fixtures": true, "node_modules": true,
	"build": true, "dist": true, "out": true, "public": true, "bin": true, "target": true,
	"coverage": true, "vendor": true, ".git": true, ".github": true, ".vscode": true,
	".idea": true, ".claude": true, ".next": true, ".nuxt": true, ".venv": true,
}

// NoiseSegments mark paths that never belong to a project (legacy NOISE_SEGMENTS).
var NoiseSegments = map[string]bool{
	".claude": true, ".git": true, "node_modules": true, "appdata": true,
}

const localConfigLabel = "(本地配置)"

// ProjectRow is one attributed project in the range.
type ProjectRow struct {
	Project   string `json:"project"`
	Users     int64  `json:"users"`
	Sessions  int64  `json:"sessions"`
	Files     int64  `json:"files"`
	LinesAdd  int64  `json:"lines_add"`
	LinesDel  int64  `json:"lines_del"`
	NetLines  int64  `json:"net_lines"`
	EditCount int64  `json:"edit_count"`
}

type projectAccum struct {
	users    map[string]bool
	sessions map[string]bool
	files    map[string]bool
	linesAdd int64
	linesDel int64
	edits    int64
}

type projectFile struct {
	path     string
	add, del int64
}

type sessionKey struct{ user, session string }

// Projects attributes file edits to projects for the range.
func (s *Service) Projects(ctx context.Context, from, to string) ([]ProjectRow, error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}
	start, end, err := utcBounds(from, to)
	if err != nil {
		return nil, err
	}
	fileTools := fileToolSet(ExtractOptions{FileTools: settingsToolSet(settings)})

	q := `SELECT user_key, COALESCE(session, ''), tool, COALESCE(ext, ''), COALESCE(file_path, ''), lines_add, lines_del
		FROM tool_events WHERE time >= ? AND time < ? AND file_path IS NOT NULL AND file_path <> ''`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), start, end)
	if err != nil {
		return nil, fmt.Errorf("production: projects query: %w", err)
	}
	defer rs.Close()

	sessions := map[sessionKey]map[string]*projectFile{}
	for rs.Next() {
		var userKey, session, tool, ext, path string
		var add, del int64
		if err := rs.Scan(&userKey, &session, &tool, &ext, &path, &add, &del); err != nil {
			return nil, fmt.Errorf("production: projects scan: %w", err)
		}
		if !isCodeFile(tool, ext, fileTools) {
			continue
		}
		clean, ok := cleanFilePath(path)
		if !ok {
			continue
		}
		key := sessionKey{userKey, session}
		if sessions[key] == nil {
			sessions[key] = map[string]*projectFile{}
		}
		pf := sessions[key][clean]
		if pf == nil {
			pf = &projectFile{path: clean}
			sessions[key][clean] = pf
		}
		pf.add += add
		pf.del += del
	}

	accum := map[string]*projectAccum{}
	for key, files := range sessions {
		labels := clusterLabels(files)
		acc := accumFor(accum, labels)
		if acc == nil {
			continue
		}
		for _, a := range acc {
			a.users[key.user] = true
			a.sessions[key.user+"\x00"+key.session] = true
			for path, pf := range files {
				a.files[path] = true
				a.linesAdd += pf.add
				a.linesDel += pf.del
				a.edits++
			}
		}
	}

	rows := make([]ProjectRow, 0, len(accum))
	for label, acc := range accum {
		rows = append(rows, ProjectRow{
			Project:   label,
			Users:     int64(len(acc.users)),
			Sessions:  int64(len(acc.sessions)),
			Files:     int64(len(acc.files)),
			LinesAdd:  acc.linesAdd,
			LinesDel:  acc.linesDel,
			NetLines:  acc.linesAdd - acc.linesDel,
			EditCount: acc.edits,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].LinesAdd > rows[j].LinesAdd })
	if len(rows) > 50 {
		rows = rows[:50]
	}
	return rows, nil
}

// accumFor returns the accumulators for all labels, creating them on demand.
func accumFor(accum map[string]*projectAccum, labels []string) []*projectAccum {
	out := make([]*projectAccum, 0, len(labels))
	for _, label := range labels {
		acc := accum[label]
		if acc == nil {
			acc = &projectAccum{users: map[string]bool{}, sessions: map[string]bool{}, files: map[string]bool{}}
			accum[label] = acc
		}
		out = append(out, acc)
	}
	return out
}

// clusterLabels returns the project labels for one session's files.
func clusterLabels(files map[string]*projectFile) []string {
	if len(files) == 0 {
		return nil
	}
	if len(files) == 1 {
		for _, pf := range files {
			return []string{singleFileLabel(pf.path)}
		}
	}
	weights := map[string]*fileWeight{}
	for path, pf := range files {
		weights[path] = &fileWeight{path: path, lines: pf.add + pf.del}
	}
	clusters := deriveClusters(buildProjectTrie(weights))
	labels := make([]string, 0, len(clusters))
	seen := map[string]bool{}
	for _, cluster := range clusters {
		if seen[cluster.label] {
			continue
		}
		seen[cluster.label] = true
		labels = append(labels, cluster.label)
	}
	return labels
}

// cleanFilePath normalises a tool file path into a comparable project path.
// It returns false for paths that must not be attributed (noise directories).
func cleanFilePath(path string) (string, bool) {
	path = strings.TrimSpace(strings.ReplaceAll(path, "\\", "/"))
	if path == "" {
		return "", false
	}
	parts := make([]string, 0, 8)
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." {
			continue
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "", false
	}
	// Strip a Windows drive prefix.
	if len(parts[0]) == 2 && parts[0][1] == ':' {
		parts = parts[1:]
	}
	// Strip the /Users/<name>, /home/<name> or /root prefix.
	if len(parts) >= 2 && (strings.EqualFold(parts[0], "users") || strings.EqualFold(parts[0], "home") || strings.EqualFold(parts[0], "root")) {
		if strings.EqualFold(parts[0], "root") {
			parts = parts[1:]
		} else if len(parts) >= 3 {
			parts = parts[2:]
		}
	}
	for _, part := range parts {
		if NoiseSegments[strings.ToLower(part)] {
			return "", false
		}
	}
	return strings.Join(parts, "/"), true
}

type fileWeight struct {
	path  string
	lines int64
}

type projectNode struct {
	path     []string
	weight   int64
	children map[string]*projectNode
}

// buildProjectTrie accumulates per-file weights up the directory tree.
func buildProjectTrie(files map[string]*fileWeight) *projectNode {
	root := &projectNode{children: map[string]*projectNode{}}
	for _, fw := range files {
		parts := strings.Split(fw.path, "/")
		root.weight += fw.lines
		if len(parts) <= 1 {
			continue
		}
		node := root
		path := make([]string, 0, len(parts))
		for _, part := range parts[:len(parts)-1] {
			path = append(path, part)
			child := node.children[part]
			if child == nil {
				child = &projectNode{path: append([]string{}, path...), children: map[string]*projectNode{}}
				node.children[part] = child
			}
			child.weight += fw.lines
			node = child
		}
	}
	return root
}

type projectCluster struct {
	label  string
	weight int64
}

// deriveClusters groups a session's files into projects (legacy deriveClusters):
// a dominant root child (>=60%) absorbs the whole session, otherwise children
// above 20% each become a cluster.
func deriveClusters(root *projectNode) []projectCluster {
	if root == nil || len(root.children) == 0 {
		return nil
	}
	total := root.weight
	if total <= 0 {
		return nil
	}
	children := make([]*projectNode, 0, len(root.children))
	for _, child := range root.children {
		children = append(children, child)
	}
	sort.Slice(children, func(i, j int) bool { return children[i].weight > children[j].weight })
	if children[0].weight*10 >= total*6 {
		node := descendChain(children[0])
		return []projectCluster{{label: repoNameLabel(node.path), weight: total}}
	}
	out := make([]projectCluster, 0, len(children))
	for _, child := range children {
		if child.weight*10 >= total*2 {
			node := descendChain(child)
			out = append(out, projectCluster{label: repoNameLabel(node.path), weight: child.weight})
		}
	}
	if len(out) == 0 {
		return []projectCluster{{label: localConfigLabel, weight: total}}
	}
	return out
}

// descendChain walks into a dominant child chain (>=60%, depth <= 8).
func descendChain(node *projectNode) *projectNode {
	depth := 0
	for len(node.children) > 0 && depth < 8 {
		var best *projectNode
		for _, child := range node.children {
			if best == nil || child.weight > best.weight {
				best = child
			}
		}
		if best == nil || best.weight*10 < node.weight*6 {
			break
		}
		node = best
		depth++
	}
	return node
}

// repoNameLabel picks the repository name from a directory path.
func repoNameLabel(path []string) string {
	if len(path) == 0 {
		return localConfigLabel
	}
	for i, part := range path {
		if !SourceDirs[strings.ToLower(part)] {
			continue
		}
		if i > 0 {
			return path[i-1]
		}
		return path[0]
	}
	return path[len(path)-1]
}

// singleFileLabel labels a session that touched exactly one file.
func singleFileLabel(path string) string {
	parts := strings.Split(path, "/")
	if len(parts) <= 1 {
		return parts[0]
	}
	dir := parts[:len(parts)-1]
	return repoNameLabel(dir)
}
