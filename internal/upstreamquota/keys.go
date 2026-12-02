package upstreamquota

import (
	"fmt"
	"net/url"
	"strings"

	"cc-team-go/internal/config"
)

// resolveCredential 按平台凭据类型解析出本次请求要用的密钥。
// 返回的 credential 只在包内使用；Status 只暴露 maskedKey 与来源描述。
func (s *Service) resolveCredential(d *def, pc *config.UpstreamProvider, env *queryEnv) (*credential, error) {
	extra := map[string]string{}
	baseURL := ""
	if pc != nil {
		for k, v := range pc.Extra {
			extra[k] = strings.TrimSpace(v)
		}
		baseURL = strings.TrimSpace(pc.BaseURL)
	}

	switch d.Credential {
	case "accessKey":
		ak, sk, source := resolveAccessKey(d, env.uq, pc)
		if ak == "" || sk == "" {
			if d.AKOptional {
				// 百炼控制台令牌型：可以只有 extra.consoleToken / 本机 bl 登录态，AK/SK 仅用于自动换取。
				return &credential{Kind: "accessKey", Source: "控制台令牌", BaseURL: baseURL, Extra: extra}, nil
			}
			return nil, fmt.Errorf("未配置 AccessKey ID / Secret")
		}
		return &credential{Kind: "accessKey", Key: ak, Secret: sk, Source: source, BaseURL: baseURL, Extra: extra}, nil
	case "none":
		key := ""
		source := "控制台凭据"
		switch d.ID {
		case "siliconflow":
			key = normalizeSiliconFlowToken(extra["sessionToken"])
			source = "控制台令牌"
		case "xiaomimimo":
			key = extra["consoleCookie"]
			source = "控制台 Cookie"
		default:
			key = extra["sessionToken"]
			if key == "" {
				key = extra["consoleCookie"]
			}
		}
		return &credential{Kind: "none", Key: key, Source: source, BaseURL: baseURL, Extra: extra}, nil
	default:
		ks := effectiveKeySource(d, pc)
		key, source, err := resolveAPIKey(d, pc, env.cfg, ks)
		if err != nil {
			// 阶跃星辰控制台令牌型：Node 版把 Oasis-Token 存在 extra.consoleToken，
			// 迁移过来的配置没有 APIKey，这里允许只带控制台令牌进入 Run。
			if d.ID == "stepfun-plan" && strings.TrimSpace(extra["consoleToken"]) != "" {
				return &credential{Kind: "apiKey", Source: "控制台令牌", BaseURL: baseURL, Extra: extra}, nil
			}
			return nil, err
		}
		return &credential{Kind: "apiKey", Key: key, Source: source, BaseURL: baseURL, Extra: extra}, nil
	}
}

func effectiveKeySource(d *def, pc *config.UpstreamProvider) string {
	if pc != nil {
		switch strings.TrimSpace(pc.KeySource) {
		case "auto", "profile", "member", "inline":
			return strings.TrimSpace(pc.KeySource)
		}
	}
	if d.DefaultKeySource != "" {
		return d.DefaultKeySource
	}
	return "auto"
}

// resolveAPIKey 复刻旧版 resolveApiKey 的语义（auto / profile / inline），
// 并补充 Go 侧配置里的 member（全局成员密钥）模式。
func resolveAPIKey(d *def, pc *config.UpstreamProvider, cfg *config.Config, keySource string) (key, source string, err error) {
	profileSuffix, memberKey, inlineKey := "", "", ""
	if pc != nil {
		profileSuffix = strings.TrimSpace(pc.ProfileSuffix)
		memberKey = strings.TrimSpace(pc.MemberKey)
		inlineKey = strings.TrimSpace(pc.APIKey)
	}

	switch keySource {
	case "inline":
		if inlineKey == "" {
			return "", "", fmt.Errorf("未配置凭据")
		}
		return inlineKey, "手动填写", nil

	case "profile":
		if cfg == nil {
			return "", "", fmt.Errorf("方案「%s」不存在", profileSuffix)
		}
		p, ok := cfg.ProfileBySuffix(profileSuffix)
		if !ok || p == nil {
			return "", "", fmt.Errorf("方案「%s」不存在", profileSuffix)
		}
		uname := memberKey
		var entry *config.ProfileUser
		if memberKey != "" {
			entry = p.Users[memberKey]
		} else if len(p.Users) == 1 {
			for k, u := range p.Users {
				memberKey, entry = k, u
			}
		}
		if entry == nil || strings.TrimSpace(entry.Key) == "" || entry.Disabled {
			display := memberKey
			if display == "" {
				display = "（未选）"
			}
			return "", "", fmt.Errorf("方案「%s」的成员 %s 没有配置 Key", profileName(p, profileSuffix), display)
		}
		return strings.TrimSpace(entry.Key), profileName(p, profileSuffix) + " / " + userLabel(cfg, uname), nil

	case "member":
		if memberKey == "" {
			return "", "", fmt.Errorf("成员「（未选）」没有配置 Key")
		}
		if cfg != nil {
			if u := cfg.Users[memberKey]; u != nil && u.Disabled {
				return "", "", fmt.Errorf("成员「%s」已停用", userLabel(cfg, memberKey))
			}
		}
		for _, np := range profilesInOrder(cfg) {
			if u := np.p.Users[memberKey]; u != nil && !u.Disabled && strings.TrimSpace(u.Key) != "" {
				return strings.TrimSpace(u.Key), profileName(np.p, np.name) + " / " + userLabel(cfg, memberKey), nil
			}
		}
		return "", "", fmt.Errorf("成员「%s」没有配置 Key", userLabel(cfg, memberKey))

	default: // auto
		hosts := d.MatchHosts
		for _, np := range profilesInOrder(cfg) {
			host := upstreamHost(np.p.Upstream)
			if host == "" || !hostMatches(host, hosts) {
				continue
			}
			for _, mk := range sortedKeys(np.p.Users) {
				u := np.p.Users[mk]
				if u == nil || u.Disabled || strings.TrimSpace(u.Key) == "" {
					continue
				}
				return strings.TrimSpace(u.Key), profileName(np.p, np.name) + " / " + userLabel(cfg, mk), nil
			}
		}
		return "", "", fmt.Errorf("没有找到可用的方案密钥（可在下方改为手动填写）")
	}
}

type namedProfile struct {
	name string
	p    *config.Profile
}

func profilesInOrder(cfg *config.Config) []namedProfile {
	if cfg == nil {
		return nil
	}
	names := cfg.ProfileNames()
	out := make([]namedProfile, 0, len(names))
	for _, name := range names {
		p := cfg.Profiles[name]
		if p == nil {
			continue
		}
		out = append(out, namedProfile{name: name, p: p})
	}
	return out
}

func profileName(p *config.Profile, fallback string) string {
	if p != nil && strings.TrimSpace(p.Name) != "" {
		return p.Name
	}
	return fallback
}

func userLabel(cfg *config.Config, memberKey string) string {
	if cfg != nil {
		if u := cfg.Users[memberKey]; u != nil && strings.TrimSpace(u.Username) != "" {
			return u.Username
		}
	}
	return memberKey
}

func upstreamHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func hostMatches(host string, hosts []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for _, m := range hosts {
		m = strings.ToLower(strings.TrimSpace(m))
		if m == "" {
			continue
		}
		if host == m || strings.HasSuffix(host, "."+m) {
			return true
		}
	}
	return false
}

// resolveAccessKey 取 AK/SK；缺失时复用同厂商（id 前缀）或任意一个已配好的云平台密钥，
// 与旧版 resolveAccessKeyCreds 一致（火山 / 阿里 / 腾讯各自一组）。
func resolveAccessKey(d *def, uq *config.UpstreamQuotaConfig, pc *config.UpstreamProvider) (ak, sk, source string) {
	if pc != nil {
		ak = strings.TrimSpace(pc.Extra["accessKeyId"])
		sk = strings.TrimSpace(pc.Extra["accessKeySecret"])
	}
	if ak != "" && sk != "" {
		return ak, sk, "AccessKey"
	}
	if uq == nil {
		return "", "", "AccessKey"
	}

	vendor := d.ID
	if i := strings.Index(d.ID, "-"); i >= 0 {
		vendor = d.ID[:i]
	}
	filled := func(cand *def) (*config.UpstreamProvider, bool) {
		cp := uq.Providers[cand.ID]
		if cp == nil {
			return nil, false
		}
		if strings.TrimSpace(cp.Extra["accessKeyId"]) == "" || strings.TrimSpace(cp.Extra["accessKeySecret"]) == "" {
			return nil, false
		}
		return cp, true
	}

	var donors []*def
	for _, cand := range defsSorted() {
		if cand.ID == d.ID || cand.Credential != "accessKey" {
			continue
		}
		if cp, ok := filled(cand); ok {
			_ = cp
			donors = append(donors, cand)
		}
	}
	// 同厂商优先，其次任意一个。
	chosen := donors[0]
	for _, cand := range donors {
		cv := cand.ID
		if i := strings.Index(cand.ID, "-"); i >= 0 {
			cv = cand.ID[:i]
		}
		if cv == vendor {
			chosen = cand
			break
		}
	}
	if chosen == nil {
		return "", "", "AccessKey"
	}
	cp := uq.Providers[chosen.ID]
	return strings.TrimSpace(cp.Extra["accessKeyId"]), strings.TrimSpace(cp.Extra["accessKeySecret"]), fmt.Sprintf("复用「%s」的 AccessKey", chosen.Name)
}
