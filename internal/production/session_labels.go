package production

// session_labels.go —— 会话级项目归属。
//
// 与项目级聚合（projects.go 的 Projects）不同，这里需要「一个会话沾了哪些
// 项目」，用于会话流水里的 project / cross_projects 两列。口径照旧 Node 版
// production.mjs 的 clusterSessions / deriveClusters / singleFileLabel：
//
//   · 每个会话按文件聚 (lines_add + lines_del) 权重；
//   · 只碰了一个文件的会话直接用它所在仓库命名（相对路径取首段）；
//   · 多个文件时按目录树聚类：最重根级子目录 >=60% 则整个会话归它，
//     否则 >=20% 的子目录各自成簇，其余（含根级散文件）进「(本地配置)」桶。
//
// 这里刻意不复用 projects.go 的 deriveClusters：那份实现会按标签去重、
// 丢掉「(本地配置)」桶，是项目级汇总的取舍；会话级 cross_projects 需要
// 旧版的分簇个数，必须保留桶。

import (
	"context"
	"sort"
	"strings"
)

// SessionFileEdit is one (user, session, file) code-edit aggregate.
type SessionFileEdit struct {
	UserKey  string
	Session  string
	Path     string
	LinesAdd int64
	LinesDel int64
}

// SessionProject is the project attribution of one session.
type SessionProject struct {
	Label  string
	Weight int64
	Labels []string
	Cross  int64
}

// sessionFileGroup accumulates one session's per-file weights.
type sessionFileGroup struct {
	fileCount int
	singleRaw string
	weights   map[string]int64 // cleaned path -> lines
	total     int64
	clean     int64
}

func addSessionFile(group *sessionFileGroup, path string, weight int64) {
	group.fileCount++
	if group.fileCount == 1 {
		group.singleRaw = path
	}
	group.total += weight
	clean, ok := cleanFilePath(path)
	if !ok {
		return
	}
	group.weights[clean] += weight
	group.clean += weight
}

// SessionProjectKey is the map key used by SessionProjectLabels: the raw user
// key and session joined by NUL (the same separator the store folds on).
func SessionProjectKey(userKey, session string) string {
	return userKey + "\x00" + session
}

// SessionProjectLabels attributes every session in edits to one project label
// plus the full label list behind cross_projects.
func SessionProjectLabels(edits []SessionFileEdit) map[string]SessionProject {
	groups := make(map[string]*sessionFileGroup, len(edits))
	for _, e := range edits {
		key := SessionProjectKey(e.UserKey, e.Session)
		g := groups[key]
		if g == nil {
			g = &sessionFileGroup{weights: map[string]int64{}}
			groups[key] = g
		}
		addSessionFile(g, e.Path, e.LinesAdd+e.LinesDel)
	}

	out := make(map[string]SessionProject, len(groups))
	for key, g := range groups {
		out[key] = sessionProjectFor(g)
	}
	return out
}

func sessionProjectFor(g *sessionFileGroup) SessionProject {
	if g.fileCount == 1 {
		return SessionProject{
			Label:  sessionSingleFileLabel(g.singleRaw),
			Weight: g.total,
			Labels: []string{sessionSingleFileLabel(g.singleRaw)},
		}
	}
	files := make(map[string]*fileWeight, len(g.weights))
	for path, weight := range g.weights {
		files[path] = &fileWeight{path: path, lines: weight}
	}
	root := buildProjectTrie(files)
	clusters := sessionClusters(root, g.total)
	labels := make([]string, 0, len(clusters))
	for _, c := range clusters {
		labels = append(labels, c.label)
	}
	return SessionProject{
		Label:  labels[0],
		Weight: g.total,
		Labels: labels,
		Cross:  int64(len(labels) - 1),
	}
}

// sessionClusters is the legacy deriveClusters with the local bucket kept.
func sessionClusters(root *projectNode, total int64) []projectCluster {
	if root == nil || total <= 0 {
		return []projectCluster{{label: localConfigLabel, weight: total}}
	}
	children := make([]*projectNode, 0, len(root.children))
	for _, child := range root.children {
		children = append(children, child)
	}
	sort.Slice(children, func(i, j int) bool {
		if children[i].weight != children[j].weight {
			return children[i].weight > children[j].weight
		}
		return strings.Join(children[i].path, "/") < strings.Join(children[j].path, "/")
	})
	if len(children) == 0 {
		return []projectCluster{{label: repoNameLabel(nil), weight: total}}
	}
	if children[0].weight*10 >= total*6 {
		node := descendChain(children[0])
		return []projectCluster{{label: repoNameLabel(node.path), weight: total}}
	}
	out := make([]projectCluster, 0, len(children)+1)
	var clustered int64
	for _, child := range children {
		if child.weight*10 >= total*2 {
			node := descendChain(child)
			out = append(out, projectCluster{label: repoNameLabel(node.path), weight: child.weight})
			clustered += child.weight
		}
	}
	localWeight := total - clustered
	if localWeight > 0 || len(out) == 0 {
		out = append(out, projectCluster{label: localConfigLabel, weight: localWeight})
	}
	// 旧版最后按权重排序，本地桶也参与排序，主项目取最重的一簇。
	sort.Slice(out, func(i, j int) bool {
		if out[i].weight != out[j].weight {
			return out[i].weight > out[j].weight
		}
		return out[i].label < out[j].label
	})
	return out
}

// sessionSingleFileLabel mirrors the legacy singleFileLabel: a relative path is
// labelled by its first segment, an absolute path by its repository root.
func sessionSingleFileLabel(raw string) string {
	clean, ok := cleanFilePath(raw)
	if !ok || clean == "" {
		return localConfigLabel
	}
	parts := strings.Split(clean, "/")
	if !isAbsolutePath(raw) {
		return parts[0]
	}
	return repoNameLabel(parts[:len(parts)-1])
}

func isAbsolutePath(path string) bool {
	p := strings.TrimSpace(strings.ReplaceAll(path, "\\", "/"))
	if strings.HasPrefix(p, "/") {
		return true
	}
	return len(p) >= 2 && p[1] == ':'
}

// CodeFileTools returns the canonical lower-case file tool set (defaults plus
// any configured custom tools). Store queries use it to build the codeFile
// predicate without duplicating production's config handling.
func (s *Service) CodeFileTools(ctx context.Context) ([]string, error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}
	set := fileToolSet(ExtractOptions{FileTools: settingsToolSet(settings)})
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}
