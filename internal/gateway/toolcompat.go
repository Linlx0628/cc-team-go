package gateway

import (
	"net/url"
	"strings"

	"cc-team-go/internal/config"
)

// toolPatternCompatActive 复刻旧版三态语义：
//   - "always"：总是剥离第三方上游不接受的 JSON-Schema 正则特性；
//   - "off"：从不主动剥离（仍保留 400 后的自愈链）；
//   - "auto"（或缺省）：仅 Anthropic 协议 + 非官方 anthropic.com 域名时剥离。
//
// 旧版会自动探测并在 6h 内学习，Go 版先实现确定性策略：主动剥离 + 400 自愈，
// 对官方 Anthropic 上游保持零改动。
func toolPatternCompatActive(p *config.Profile, protocol string) bool {
	if p == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(p.ToolPatternCompat)) {
	case "always":
		return true
	case "off":
		return false
	}
	if protocol != "anthropic" {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(p.Upstream))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	return host != "api.anthropic.com" && !strings.HasSuffix(host, ".anthropic.com")
}
