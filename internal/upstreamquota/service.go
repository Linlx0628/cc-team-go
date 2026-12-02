package upstreamquota

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/config"
)

// maxParallel 是一次快照最多同时请求的上游数量：平台多起来后一口气打十几个上游
// 容易被风控，也会拖慢首屏。
const maxParallel = 4

// New 创建一个上游额度查询服务。
func New(d Deps) *Service {
	s := &Service{
		client:  d.HTTPClient,
		cfgFn:   d.Config,
		log:     d.Logger,
		now:     time.Now,
		cache:   map[string]*cacheEntry{},
		flights: map[string]*flight{},
	}
	if s.client == nil {
		s.client = &http.Client{}
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	return s
}

// SetClock 注入时钟（测试用）。
func (s *Service) SetClock(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

func (s *Service) config() *config.Config {
	if s.cfgFn == nil {
		return config.Default()
	}
	if c := s.cfgFn(); c != nil {
		return c
	}
	return config.Default()
}

// quotaConfig 返回补齐默认值后的 upstreamQuota 配置（拷贝，避免调用方并发改动）。
func (s *Service) quotaConfig() config.UpstreamQuotaConfig {
	c := s.config()
	uq := c.UpstreamQuota
	if uq.AutoRefreshMinutes <= 0 {
		uq.AutoRefreshMinutes = 5
	}
	if uq.CacheSeconds <= 0 {
		uq.CacheSeconds = 60
	}
	if uq.TimeoutMS <= 0 {
		uq.TimeoutMS = 10000
	}
	if uq.AlertPercent <= 0 {
		uq.AlertPercent = 20
	}
	return uq
}

// instance 是一张卡片：普通平台是 def 自己；站点型平台（中转站）每个站点一个实例。
type instance struct {
	id      string
	def     *def
	pc      *config.UpstreamProvider
	site    *config.UpstreamSite // 站点型平台（中转站）时非空
	name    string
	enabled bool
}

func (s *Service) instances(uq *config.UpstreamQuotaConfig) []instance {
	out := make([]instance, 0, len(orderedDefs))
	for _, d := range orderedDefs {
		pc := uq.Providers[d.ID]
		en := d.DefaultEnabled
		if pc != nil {
			en = pc.Enabled
		}
		if d.ManualOnly {
			en = false
		}
		name := d.Name
		if pc != nil && strings.TrimSpace(pc.Label) != "" {
			name = strings.TrimSpace(pc.Label)
		}
		out = append(out, instance{id: d.ID, def: d, pc: pc, name: name, enabled: en})
	}
	return out
}

func (s *Service) instanceByID(uq *config.UpstreamQuotaConfig, id string) (instance, bool) {
	for _, inst := range s.instances(uq) {
		if inst.id == id {
			return inst, true
		}
	}
	for _, inst := range s.siteInstances(uq) {
		if inst.id == id {
			return inst, true
		}
	}
	return instance{}, false
}

// Catalog 返回静态目录（不联网、不读缓存）：21 个平台的定义与启用状态，
// 以及站点型平台（Sub2API / NewAPI）按站点展开的条目（kind=site）。
func (s *Service) Catalog() []Status {
	uq := s.quotaConfig()
	siteInsts := s.siteInstances(&uq)
	out := make([]Status, 0, len(orderedDefs)+len(siteInsts))
	for _, inst := range s.instances(&uq) {
		out = append(out, s.catalogStatus(inst, inst.enabled))
		if !inst.def.MultiInstance {
			continue
		}
		for _, si := range siteInsts {
			if si.def == inst.def {
				out = append(out, s.catalogStatus(si, si.enabled))
			}
		}
	}
	return out
}

// Snapshot 查询全部已启用平台；单个平台失败不影响其它平台。
func (s *Service) Snapshot(ctx context.Context) (*Snapshot, error) {
	uq := s.quotaConfig()
	snap := &Snapshot{
		Enabled:      uq.Enabled,
		AlertPercent: uq.AlertPercent,
		CacheSeconds: uq.CacheSeconds,
		FetchedAt:    s.now(),
	}
	insts := s.instances(&uq)
	results := make([]Status, len(insts))

	if uq.Enabled {
		sem := make(chan struct{}, maxParallel)
		var wg sync.WaitGroup
		for i := range insts {
			i := i
			inst := insts[i]
			switch {
			case inst.def.MultiInstance:
				// 站点型平台自身不查询：真实额度按站点在「中转站」分组单独成卡。
				results[i] = s.catalogStatus(inst, true)
				results[i].Configured = false
				results[i].Note = withNote(inst.def.Note, "站点型平台：每个站点单独一张卡片")
			case inst.def.ManualOnly:
				results[i] = s.catalogStatus(inst, true)
				results[i].Configured = false
				results[i].Note = withNote(inst.def.Note, "仅控制台可见，无 API")
			case !inst.enabled:
				results[i] = s.catalogStatus(inst, true)
			default:
				wg.Add(1)
				go func() {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					results[i] = s.refreshOrStale(ctx, inst, uq)
				}()
			}
		}
		wg.Wait()
	} else {
		for i := range insts {
			st := s.catalogStatus(insts[i], false)
			st.Configured = false
			st.Error = "上游额度查询未启用"
			results[i] = st
		}
	}

	snap.Providers = results
	snap.Sites = s.siteStatuses(ctx, &uq)
	snap.Summary = summarize(results, snap.Sites, uq.AlertPercent)
	return snap, nil
}

// Status 强制刷新一个平台（设置页展开、手动刷新按钮用）。
func (s *Service) Status(ctx context.Context, id string) (*Status, error) {
	uq := s.quotaConfig()
	inst, ok := s.instanceByID(&uq, id)
	if !ok {
		return nil, ErrNotFound
	}
	var st Status
	switch {
	case inst.def.MultiInstance && inst.site == nil:
		st = s.catalogStatus(inst, true)
		st.Configured = false
		st.Note = withNote(inst.def.Note, "站点型平台：请按站点查询")
	case inst.def.ManualOnly:
		st = s.catalogStatus(inst, true)
		st.Configured = false
	default:
		st = s.refresh(ctx, inst, uq, true)
	}
	return &st, nil
}

// ClearCache 清空缓存（id 为空时清空全部）。
func (s *Service) ClearCache(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		s.cache = map[string]*cacheEntry{}
		return
	}
	delete(s.cache, id)
}

func (s *Service) catalogStatus(inst instance, enabled bool) Status {
	kind := "provider"
	siteKey := ""
	if inst.site != nil {
		kind = "site"
		siteKey = strings.TrimSpace(inst.site.Key)
	}
	st := Status{
		Key:          inst.id,
		Label:        inst.name,
		Group:        inst.def.Group,
		Bucket:       inst.def.Bucket,
		Provider:     inst.def.ID,
		Credential:   inst.def.Credential,
		Kind:         kind,
		SiteKey:      siteKey,
		Enabled:      enabled && inst.enabled,
		ManualOnly:   inst.def.ManualOnly,
		Experimental: inst.def.Experimental,
		ConsoleURL:   inst.def.ConsoleURL,
		DocsURL:      inst.def.DocsURL,
		Note:         inst.def.Note,
	}
	if inst.pc != nil {
		st.Source = strings.TrimSpace(inst.pc.KeySource)
	}
	return st
}

func withNote(note, extra string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return extra
	}
	return note + "（" + extra + "）"
}

// refreshOrStale 是快照读路径：TTL 内直接返回缓存；缓存已过期时立即返回旧值
// 并在后台刷新，避免页面每次打开都要等一轮平台巡检；只有完全无缓存（冷启动）
// 才同步等待查询（由调用方 ctx 限时）。
func (s *Service) refreshOrStale(ctx context.Context, inst instance, uq config.UpstreamQuotaConfig) Status {
	ttl := time.Duration(uq.CacheSeconds) * time.Second

	s.mu.Lock()
	hit := s.cache[inst.id]
	if hit != nil && ttl > 0 && s.now().Sub(hit.at) < ttl {
		st := hit.status
		st.FromCache = true
		s.mu.Unlock()
		return st
	}
	if hit != nil {
		st := hit.status
		st.FromCache = true
		st.Stale = true
		st.OK = false
		s.mu.Unlock()
		go func() {
			bg, cancel := context.WithTimeout(context.Background(), time.Duration(uq.TimeoutMS+5000)*time.Millisecond)
			defer cancel()
			s.refresh(bg, inst, uq, true)
		}()
		return st
	}
	if s.flights[inst.id] != nil {
		// 冷启动/预热正在查这个实例：立即返回占位，让页面先渲染，等下次快照取结果。
		st := s.catalogStatus(inst, true)
		st.Configured = false
		st.Error = "巡检进行中，请稍后刷新"
		s.mu.Unlock()
		return st
	}
	s.mu.Unlock()
	return s.refresh(ctx, inst, uq, false)
}

// refresh 带 TTL 缓存、并发 single-flight 与「失败保留上一次成功值」。
func (s *Service) refresh(ctx context.Context, inst instance, uq config.UpstreamQuotaConfig, force bool) Status {
	ttl := time.Duration(uq.CacheSeconds) * time.Second

	s.mu.Lock()
	hit := s.cache[inst.id]
	if !force && hit != nil && ttl > 0 && s.now().Sub(hit.at) < ttl {
		st := hit.status
		st.FromCache = true
		s.mu.Unlock()
		return st
	}
	if f := s.flights[inst.id]; f != nil {
		s.mu.Unlock()
		select {
		case <-f.done:
			s.mu.Lock()
			st := f.st
			s.mu.Unlock()
			st.FromCache = true
			return st
		case <-ctx.Done():
			// 已有巡检在跑：不阻塞调用方，直接给出占位，等下一次快照取结果。
			st := s.catalogStatus(inst, true)
			st.Configured = false
			st.Error = "巡检进行中，请稍后刷新"
			return st
		}
	}
	f := &flight{done: make(chan struct{})}
	s.flights[inst.id] = f
	s.mu.Unlock()

	st := s.queryOne(ctx, inst, uq)
	st.UpdatedAt = s.now()
	if st.LatencyMS == 0 {
		st.LatencyMS = 0
	}

	s.mu.Lock()
	if st.OK || hit == nil {
		// 失败/超时结果同样进缓存（同一 TTL）：否则每次快照都会重新等超时。
		s.cache[inst.id] = &cacheEntry{at: st.UpdatedAt, status: st}
	} else {
		// 失败不清空上一次的好数据：面板继续显示旧值并标注 stale。
		errMsg := st.Error
		st = hit.status
		st.OK = false
		st.Stale = true
		st.FromCache = true
		st.Error = errMsg
		st.UpdatedAt = hit.at
	}
	f.st = st
	delete(s.flights, inst.id)
	close(f.done)
	s.mu.Unlock()
	return st
}

// queryOne 是单个平台的完整链路：凭据解析 → 请求 → 解析；任何异常都收敛成 Status。
func (s *Service) queryOne(ctx context.Context, inst instance, uq config.UpstreamQuotaConfig) Status {
	d := inst.def
	kind := "provider"
	siteKey := ""
	if inst.site != nil {
		kind = "site"
		siteKey = strings.TrimSpace(inst.site.Key)
	}
	st := Status{
		Key:          inst.id,
		Label:        inst.name,
		Group:        d.Group,
		Bucket:       d.Bucket,
		Provider:     d.ID,
		Credential:   d.Credential,
		Kind:         kind,
		SiteKey:      siteKey,
		Enabled:      true,
		Experimental: d.Experimental,
		ManualOnly:   d.ManualOnly,
		ConsoleURL:   d.ConsoleURL,
		DocsURL:      d.DocsURL,
		Note:         d.Note,
	}
	if inst.pc != nil {
		st.Source = strings.TrimSpace(inst.pc.KeySource)
	}
	if d.ManualOnly {
		st.Configured = false
		return st
	}
	if d.ProfileOnly && inst.pc != nil &&
		strings.TrimSpace(inst.pc.ProfileSuffix) == "" && strings.TrimSpace(inst.pc.BaseURL) == "" {
		st.Configured = false
		st.Error = "先选一个中转站方案（地址与 Key 都从方案来）"
		return st
	}

	env := &queryEnv{cfg: s.config(), uq: &uq, timeoutMS: uq.TimeoutMS, now: s.now()}
	cred, err := s.resolveCredential(d, inst.pc, env)
	if err != nil {
		st.Configured = false
		st.Error = err.Error()
		return st
	}
	if cred.Key != "" {
		st.MaskedKey = maskKey(cred.Key)
	}
	st.CredLabel = cred.Source
	st.Source = creditSource(cred)
	if d.Run == nil {
		st.Configured = true
		st.Error = ErrNotImplemented.Error()
		return st
	}

	started := s.now()
	res, runErr := d.Run(ctx, s, d, inst.pc, cred, env)
	st.LatencyMS = s.now().Sub(started).Milliseconds()
	if runErr != nil {
		st.Configured = true
		st.Error = runErr.Error()
		return st
	}
	if len(res.Items) == 0 {
		st.Configured = true
		st.Error = "上游没有返回任何额度条目"
		return st
	}
	st.Configured = true
	st.OK = true
	st.Items = res.Items
	st.Warnings = res.Warnings
	st.Plan = res.Plan
	flatten(&st, uq.AlertPercent)
	return st
}

func creditSource(cred *credential) string {
	switch cred.Kind {
	case "accessKey":
		return "ak"
	case "none":
		return strings.TrimSpace(cred.Source)
	default:
		return strings.TrimSpace(cred.Source)
	}
}

// flatten 把明细折算成卡片主数字：余额条目优先，其次第一条套餐窗口。
func flatten(st *Status, alertPercent int) {
	items := st.Items
	threshold := float64(alertPercent)
	if threshold <= 0 {
		threshold = 20
	}

	var primary *Item
	for i := range items {
		if items[i].Voucher {
			continue
		}
		if items[i].Kind == "balance" {
			primary = &items[i]
			break
		}
	}
	if primary == nil {
		for i := range items {
			if !items[i].Voucher {
				primary = &items[i]
				break
			}
		}
	}
	if primary != nil {
		if primary.Total != nil {
			st.Total = *primary.Total
		}
		if primary.Used != nil {
			st.Used = *primary.Used
		} else if primary.Total != nil && primary.Remaining != nil {
			st.Used = math.Max(0, *primary.Total-*primary.Remaining)
		}
		if primary.Remaining != nil {
			st.Remaining = *primary.Remaining
		}
		if primary.Percent != nil {
			st.Percent = *primary.Percent
		}
		st.Unit = primary.Unit
		if primary.Unit == "CNY" || primary.Unit == "USD" {
			st.Currency = primary.Unit
		}
		if primary.ResetsAt != nil {
			st.ResetsAt = *primary.ResetsAt
		}
		if primary.Kind != "balance" {
			st.Plan = primary.Label
		}
	}

	alert := false
	for i := range items {
		it := &items[i]
		if it.Voucher {
			continue
		}
		if it.Kind == "balance" {
			if it.Remaining != nil && *it.Remaining <= 0 && st.Bucket == bucketBalance {
				alert = true
			}
			continue
		}
		if it.Percent != nil && *it.Percent >= threshold {
			alert = true
		}
	}
	st.Alert = alert
}

// siteStatuses 查询全部站点；未启用的站点只出静态卡片，不发请求。
func (s *Service) siteStatuses(ctx context.Context, uq *config.UpstreamQuotaConfig) []Status {
	sites := s.siteInstances(uq)
	out := make([]Status, len(sites))
	if !uq.Enabled {
		for i, inst := range sites {
			st := s.catalogStatus(inst, false)
			st.Configured = false
			st.Error = "上游额度查询未启用"
			out[i] = st
		}
		return out
	}

	sem := make(chan struct{}, maxParallel)
	var wg sync.WaitGroup
	for i := range sites {
		i := i
		inst := sites[i]
		if !inst.enabled {
			out[i] = s.catalogStatus(inst, true)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = s.refreshOrStale(ctx, inst, *uq)
		}()
	}
	wg.Wait()
	return out
}

func summarize(providers, sites []Status, alertPercent int) Summary {
	sum := Summary{AlertPercent: alertPercent}
	for _, st := range providers {
		sum.Total++
		if st.ManualOnly {
			continue
		}
		if st.Configured {
			sum.Configured++
		} else {
			sum.Unconfigured++
			continue
		}
		if st.OK {
			sum.OK++
		} else {
			sum.Failed++
		}
		if st.Alert {
			sum.Alerts++
		}
	}
	for _, st := range sites {
		sum.Total++
		if !st.Enabled {
			sum.Unconfigured++
			continue
		}
		if st.Configured {
			sum.Configured++
		} else {
			sum.Unconfigured++
			continue
		}
		if st.OK {
			sum.OK++
		} else {
			sum.Failed++
		}
		if st.Alert {
			sum.Alerts++
		}
	}
	return sum
}

// Tick 是后台自动刷新入口：按 AutoRefreshMinutes 节流，未启用时返回 nil。
func (s *Service) Tick(ctx context.Context) (*Snapshot, error) {
	uq := s.quotaConfig()
	if !uq.Enabled || uq.AutoRefreshMinutes <= 0 {
		return nil, nil
	}
	s.mu.Lock()
	last := s.lastAutoAt
	s.mu.Unlock()
	interval := time.Duration(uq.AutoRefreshMinutes) * time.Minute
	if !last.IsZero() && s.now().Sub(last) < interval {
		return nil, nil
	}
	s.mu.Lock()
	s.lastAutoAt = s.now()
	s.mu.Unlock()
	snap, err := s.Snapshot(ctx)
	if err != nil {
		s.log.Warn("上游额度自动刷新失败", "err", err)
		return nil, err
	}
	return snap, nil
}

// Validate 做一次配置自检（保存设置前调用）：未知 provider / 未知凭据类型直接报错。
func Validate(uq config.UpstreamQuotaConfig) error {
	for id := range uq.Providers {
		if providerDef(id) == nil {
			// 兼容旧 Node 配置中已下线/尚未移植的平台 id：保留配置、快照跳过即可，
			// 不能因为一个未知平台阻断整个上游设置保存。
			continue
		}
	}
	for _, site := range uq.Sites {
		if site == nil {
			continue
		}
		if strings.TrimSpace(site.Key) == "" {
			return errors.New("站点缺少 key")
		}
		if strings.TrimSpace(site.Type) == "" {
			return fmt.Errorf("站点 %s 缺少 type", site.Key)
		}
		d := providerDef(strings.TrimSpace(site.Type))
		if d == nil || !d.MultiInstance {
			return fmt.Errorf("站点 %s 的 type 不支持：%s（只支持 sub2api / newapi）", site.Key, site.Type)
		}
	}
	return nil
}
