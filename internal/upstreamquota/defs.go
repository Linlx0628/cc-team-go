package upstreamquota

import (
	"context"
	"sort"
	"time"

	"cc-team-go/internal/config"
)

const (
	groupPlan     = "套餐额度"
	groupBalance  = "官方余额"
	groupCloud    = "云平台账户"
	groupGateway  = "中转站"
	groupConsole  = "仅控制台"
	bucketPlan    = "plan"
	bucketBalance = "balance"
)

// groupOrder 与旧版 GROUP_ORDER 一致；目录与快照都按这个顺序输出。
var groupOrder = []string{groupPlan, groupBalance, groupCloud, groupGateway, groupConsole}

// def 是一个平台的静态定义（不含任何用户凭据）。
type def struct {
	ID               string
	Name             string
	Group            string
	Credential       string // apiKey | accessKey | none
	AKOptional       bool   // accessKey 型平台可以不填 AK/SK（百炼控制台令牌型）
	DefaultKeySource string
	MatchHosts       []string
	DefaultEnabled   bool
	ManualOnly       bool
	Experimental     bool
	Bucket           string
	ConsoleURL       string
	DocsURL          string
	Note             string
	Run              runFunc

	// 中转站（Sub2API / NewAPI）是「站点型」平台：配置不在 providers[id] 里，而在
	// config.sites[] 里，一个站点一张卡片（id = 类型:站点key）。下面几个标记描述这种形态。
	MultiInstance   bool         // 可以配置多个站点：快照按站点展开成多张卡片
	SiteFromProfile bool         // 站点地址可由所选方案的 upstream 推导
	ProfileOnly     bool         // 地址与 Key 都只能来自方案（Sub2API）
	TokenCredential bool         // 凭据是控制台系统访问令牌，Authorization 不带 Bearer（NewAPI）
	ExtraFields     []extraField // 设置页额外输入项（如 NewAPI 的 userId / quotaPerUnit）
}

// extraField 是站点型平台在设置页需要额外展示的输入项。
type extraField struct {
	Key         string
	Label       string
	Placeholder string
	Type        string // 空 = 文本；password = 密码框
}

type runFunc func(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error)

// credential 是解析后的凭据；Secret 只用于 accessKey，绝不进入 Status。
type credential struct {
	Kind    string // apiKey | accessKey | none
	Key     string
	Secret  string
	Source  string // 人类可读来源，例如「DeepSeek / 张三」
	BaseURL string
	Extra   map[string]string
}

// queryEnv 是一次查询的共享上下文。
type queryEnv struct {
	cfg       *config.Config
	uq        *config.UpstreamQuotaConfig
	timeoutMS int
	now       time.Time
}

// queryResult 是平台查询的原始结果，由 Service 折算成 Status。
type queryResult struct {
	Items    []Item
	Warnings []string
	// Plan 是套餐名称（可选）；为空时由第一条套餐窗口的 label 推断。
	Plan string
}

// providerDefs 按旧版 ALL_PROVIDER_DEFS 的插入顺序（本地 15 个 + 云平台 6 个）。
// Catalog / Snapshot 输出前会按 groupOrder 稳定排序。
var providerDefs = []*def{
	// ── 本地侧：官方余额 ────────────────────────────────────────────────────
	{
		ID: "deepseek", Name: "DeepSeek", Group: groupBalance, Credential: "apiKey",
		MatchHosts: []string{"api.deepseek.com"}, DefaultEnabled: true, Bucket: bucketBalance,
		ConsoleURL: "https://platform.deepseek.com/usage",
		DocsURL:    "https://api-docs.deepseek.com/zh-cn/api/get-user-balance",
		Note:       "GET /user/balance（官方文档化接口）。余额含赠金。",
		Run:        runDeepSeek,
	},
	{
		ID: "stepfun", Name: "阶跃星辰 StepFun", Group: groupBalance, Credential: "apiKey",
		MatchHosts: []string{"api.stepfun.com"}, DefaultEnabled: true, Bucket: bucketBalance,
		ConsoleURL: "https://platform.stepfun.com/",
		Note:       "GET /v1/accounts（官方文档化接口）。",
		Run:        runStepFun,
	},
	{
		ID: "moonshot", Name: "月之暗面 Kimi", Group: groupBalance, Credential: "apiKey",
		MatchHosts: []string{"api.moonshot.cn", "api.moonshot.ai"}, DefaultEnabled: true, Bucket: bucketBalance,
		ConsoleURL: "https://platform.moonshot.cn/console/account",
		Note:       "GET /v1/users/me/balance（官方文档化接口）。",
		Run:        runMoonshot,
	},
	{
		ID: "openrouter", Name: "OpenRouter", Group: groupBalance, Credential: "apiKey",
		MatchHosts: []string{"openrouter.ai"}, DefaultEnabled: true, Bucket: bucketBalance,
		ConsoleURL: "https://openrouter.ai/settings/credits",
		Note:       "GET /api/v1/credits（官方文档化接口）。",
		Run:        runOpenRouter,
	},
	// ── 套餐额度 ────────────────────────────────────────────────────────────
	{
		ID: "glm", Name: "智谱 GLM / GLM Coding Plan", Group: groupPlan, Credential: "apiKey",
		MatchHosts: []string{"open.bigmodel.cn", "api.z.ai"}, DefaultEnabled: true,
		Experimental: true, Bucket: bucketPlan,
		ConsoleURL: "https://www.bigmodel.cn/coding-plan/personal/usage",
		DocsURL:    "https://github.com/focksor/pi-glm-quota",
		Note:       "套餐窗口(5 小时/周)与账户余额走控制台私有接口；国内站 Authorization 用裸 Key，国际站 api.z.ai 用 Bearer。",
		Run:        runGLM,
	},
	{
		ID: "minimax", Name: "MiniMax", Group: groupPlan, Credential: "apiKey",
		MatchHosts: []string{"api.minimaxi.com", "api.minimax.chat"}, DefaultEnabled: true,
		Experimental: true, Bucket: bucketPlan,
		ConsoleURL: "https://platform.minimaxi.com/user-center/basic-information",
		Note:       "Token Plan 用量走控制台私有接口（社区逆向），字段结构随版本变动。",
		Run:        runMiniMax,
	},
	{
		ID: "claude-sub", Name: "Claude 订阅窗口（Claude Code）", Group: groupPlan, Credential: "apiKey",
		MatchHosts: []string{"api.anthropic.com"}, DefaultEnabled: false, Experimental: true, Bucket: bucketPlan,
		ConsoleURL: "https://claude.ai/settings/usage",
		Note:       "GET /api/oauth/usage；需要 Claude Code 的 OAuth token（extra.oauth 或手填 Key）。",
		// TODO(upstreamquota): 移植 parseClaudeOauthUsage（递归找 utilization / resets_at）。
	},
	{
		ID: "opencode-go", Name: "OpenCode Go", Group: groupPlan, Credential: "apiKey",
		MatchHosts: []string{"opencode.ai"}, DefaultEnabled: true, Bucket: bucketPlan,
		ConsoleURL: "https://opencode.ai/",
		// TODO(upstreamquota): 移植 GET https://opencode.ai/zen/go/v1/usage（rolling/weekly/monthly）。
	},
	{
		ID: "aliyun-tokenplan", Name: "阿里云百炼 Token Plan", Group: groupPlan, Credential: "accessKey", AKOptional: true,
		DefaultEnabled: true, Experimental: true, Bucket: bucketPlan,
		ConsoleURL: "https://bailian.console.aliyun.com/",
		Note:       "个人版读控制台月额度；团队版席位 Credits 未迁移。凭据优先用「控制台令牌」，未填时用本机 bl 登录态或 AK/SK 自动换取。",
		Run:        runAliyunTokenPlan,
	},
	{
		ID: "stepfun-plan", Name: "阶跃星辰 Step Plan", Group: groupPlan, Credential: "apiKey",
		DefaultKeySource: "inline", DefaultEnabled: true, Experimental: true, Bucket: bucketPlan,
		ConsoleURL: "https://platform.stepfun.com/plan",
		Note:       "读控制台 5 小时 / 每周窗口或 Credit 池；API Key 栏要填浏览器 Cookie 里的 Oasis-Token（不是 sk- 接口 Key）。",
		Run:        runStepFunPlan,
	},
	{
		ID: "aliyun-bailian-plan", Name: "阿里云百炼 Coding Plan", Group: groupPlan, Credential: "accessKey", AKOptional: true,
		DefaultEnabled: true, Experimental: true, Bucket: bucketPlan,
		ConsoleURL: "https://bailian.console.aliyun.com/",
		Note:       "读 5 小时 / 每周 / 计费月三个窗口；5 小时窗口的接口重置时间无参考价值，不显示倒计时。",
		Run:        runAliyunBailianPlan,
	},
	// ── 官方余额（续） ──────────────────────────────────────────────────────
	{
		ID: "openai-admin", Name: "OpenAI（组织用量）", Group: groupBalance, Credential: "apiKey",
		MatchHosts: []string{"api.openai.com"}, DefaultEnabled: false, Bucket: bucketBalance,
		ConsoleURL: "https://platform.openai.com/usage",
		// TODO(upstreamquota): GET /v1/organizations/costs（近 30 天消耗）。
	},
	{
		ID: "sub2api", Name: "Sub2API 中转站", Group: groupGateway, Credential: "apiKey",
		DefaultKeySource: "profile", DefaultEnabled: true, Bucket: bucketBalance,
		MultiInstance: true, SiteFromProfile: true, ProfileOnly: true,
		ConsoleURL: "",
		DocsURL:    "https://github.com/zhuifengshaonian6/api-balance-checker-extension",
		Note: "开源中转网关 Sub2API，用站点发的 API Key（就是方案成员密钥），不需要面板登录态。" +
			"先试新版控制台接口 x-api-key GET {站点}/api/v1/user/profile（取账户余额）；" +
			"返回 401/404 再退到旧版 Bearer GET {站点}/v1/usage（unrestricted 给钱包/订阅余额，quota_limited 按 5 小时 / 1 天 / 7 天窗口给限额）。",
		Run: runSub2API,
	},
	{
		ID: "newapi", Name: "NewAPI 中转站", Group: groupGateway, Credential: "apiKey",
		DefaultKeySource: "inline", DefaultEnabled: true, Bucket: bucketBalance,
		MultiInstance: true, SiteFromProfile: true, TokenCredential: true,
		DocsURL: "https://apifox.newapi.ai/",
		Note: "开源中转网关 NewAPI：GET {站点}/api/user/self 读 quota / used_quota，单位由 /api/status 的" +
			"quota_per_unit 决定（默认 500000 = 1 美元）。凭据是控制台「个人设置 → 生成系统访问令牌」，" +
			"不是 sk- 中转 Key；请求还要带 New-Api-User 头（数字用户 ID）。",
		ExtraFields: []extraField{
			{Key: "userId", Label: "用户 ID（New-Api-User）", Placeholder: "控制台个人信息里的数字 ID"},
			{Key: "quotaPerUnit", Label: "每单位额度（可选）", Placeholder: "留空=读 /api/status，再退 500000"},
		},
		Run: runNewAPI,
	},
	{
		ID: "siliconflow", Name: "硅基流动 SiliconFlow", Group: groupBalance, Credential: "none",
		MatchHosts: []string{"api.siliconflow.cn", "api.siliconflow.com"}, DefaultEnabled: true,
		DefaultKeySource: "inline", Experimental: true, Bucket: bucketBalance,
		ConsoleURL: "https://cloud.siliconflow.cn/me/expensebill",
		DocsURL:    "https://docs.siliconflow.cn/cn/api-reference/userinfo/get-user-info",
		Note:       "读控制台同源反代 /walletd-server 的接口：/api/v1/subject/profile 取现金余额，/api/v1/subject/wallets 取代金券。需要会话令牌 + 账号 ID。旧域名 walletd.siliconflow.cn 已停用（无 DNS）。",
		Run:        runSiliconFlow,
	},
	{
		ID: "xiaomimimo", Name: "小米 MiMo 开放平台", Group: groupBalance, Credential: "apiKey",
		MatchHosts: []string{"api.xiaomimimo.com"}, DefaultEnabled: true,
		DefaultKeySource: "inline", Experimental: true, Bucket: bucketBalance,
		ConsoleURL: "https://platform.xiaomimimo.com/console/balance",
		Note:       "GET /v1/platform/balance，普通 API Key（sk-…）；tp- 是 Token Plan 专属 Key，查不了余额。",
		Run:        runXiaomiMiMoBalance,
	},
	{
		ID: "xiaomimimo-plan", Name: "小米 MiMo Token Plan", Group: groupPlan, Credential: "apiKey",
		MatchHosts: []string{"token-plan-cn.xiaomimimo.com"}, DefaultEnabled: false,
		DefaultKeySource: "inline", Experimental: true, Bucket: bucketPlan,
		ConsoleURL: "https://platform.xiaomimimo.com/#/console/plan-manage",
		DocsURL:    "https://mimo.mi.com/docs/zh-CN/api/asset/credits-get",
		Note: "GET /v1/platform/token_plan（官方文档化接口），查套餐积分余量与到期时间。" +
			"必须用 Token Plan 控制台发的专属 Key（tp-…）；sk- 是普通 API Key，查不了套餐。",
		Run: runXiaomiMiMoPlan,
	},
	// ── 云平台账户 ──────────────────────────────────────────────────────────
	{
		ID: "volcengine", Name: "火山引擎方舟", Group: groupCloud, Credential: "accessKey",
		DefaultEnabled: true, Bucket: bucketPlan,
		ConsoleURL: "https://console.volcengine.com/ark",
		DocsURL:    "https://www.volcengine.com/docs/6369/67269",
		Note:       "GetCodingPlanUsage / GetAgentPlanAFPUsage 取套餐窗口，QueryBalanceAcct 取账户余额（CNY）。",
		Run:        runVolcengine,
	},
	{
		ID: "aliyun", Name: "阿里云账户余额", Group: groupCloud, Credential: "accessKey",
		DefaultEnabled: true, Bucket: bucketBalance,
		ConsoleURL: "https://usercenter2.aliyun.com/finance/fund-management/account-balance",
		DocsURL:    "https://help.aliyun.com/zh/user-center/developer-reference/api-bssopenapi-2017-12-14-queryaccountbalance",
		Note:       "QueryAccountBalance（RPC 风格 HMAC-SHA1 签名）；AvailableAmount 含信控额度。",
		Run:        runAliyun,
	},
	{
		ID: "tencent", Name: "腾讯云账户余额", Group: groupCloud, Credential: "accessKey",
		DefaultEnabled: true, Bucket: bucketBalance,
		ConsoleURL: "https://console.cloud.tencent.com/expense/overview",
		DocsURL:    "https://cloud.tencent.com/document/api/555/20253",
		Note:       "DescribeAccountBalance（TC3-HMAC-SHA256 签名），金额单位是分，已换算成元。",
		Run:        runTencent,
	},
	// ── 中转站（续） ────────────────────────────────────────────────────────
	// ── 仅控制台 ────────────────────────────────────────────────────────────
	{
		ID: "tencent-codingplan", Name: "腾讯云 TokenHub Coding Plan", Group: groupConsole, Credential: "none",
		DefaultEnabled: true, ManualOnly: true,
		ConsoleURL: "https://console.cloud.tencent.com/tokenhub/codingplan",
		DocsURL:    "https://cloud.tencent.com/document/product/1823/130103",
		Note:       "官方只在控制台展示 5 小时 / 每周 / 每订阅月用量，无 API。",
	},
	{
		ID: "codebuddy", Name: "腾讯 CodeBuddy", Group: groupConsole, Credential: "none",
		DefaultEnabled: true, ManualOnly: true,
		ConsoleURL: "https://www.codebuddy.cn/home/",
		DocsURL:    "https://www.codebuddy.cn/docs/ide/Account/usage",
		Note:       "官方只在网页「个人主页 - 套餐与用量」展示，无 API。",
	},
}

// orderedDefs 是 providerDefs 按 GROUP_ORDER 稳定排序后的结果。
var orderedDefs = func() []*def {
	out := make([]*def, len(providerDefs))
	copy(out, providerDefs)
	rank := func(g string) int {
		for i, name := range groupOrder {
			if name == g {
				return i
			}
		}
		return 99
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i].Group) < rank(out[j].Group) })
	return out
}()

var defByID = func() map[string]*def {
	m := make(map[string]*def, len(providerDefs))
	for _, d := range providerDefs {
		m[d.ID] = d
	}
	return m
}()

func defsSorted() []*def { return orderedDefs }

func providerDef(id string) *def { return defByID[id] }

func bucketOf(id string) string {
	if d := providerDef(id); d != nil {
		return d.Bucket
	}
	return bucketBalance
}
