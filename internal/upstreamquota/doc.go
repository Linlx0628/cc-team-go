// Package upstreamquota 上游额度：多 provider 查询、签名、缓存与告警。
//
// 本包是旧 Node 版 lib/upstream-quota.mjs / lib/upstream-quota-cloud.mjs 的 Go 移植：
// 按平台查询余额或套餐窗口，统一折算成 Status（已用 / 总额 / 剩余 / 百分比 / 重置时间），
// 并带内存缓存、并发 single-flight、密钥脱敏与「失败保留上一次成功值并标 stale」的语义。
//
// 三类凭据：
//   - apiKey：Key 可由 keySource=auto|profile|member|inline 解析（profile 模式取
//     config.ProfileBySuffix + Profile.Users[memberKey].Key）；
//   - accessKey：云平台 AK/SK（extra.accessKeyId / accessKeySecret），同厂商平台可复用；
//   - none：控制台令牌 / Cookie（硅基流动、小米 MiMo）。
//
// 站点型平台（Sub2API / NewAPI）是「多实例」的：目录与快照按 config.sites[] 展开，
// 每个站点一张卡片（id = "类型:站点key"），地址缺省由站点所选方案的 upstream 推导，
// 凭据按站点的 keySource 解析。Catalog 不联网，Snapshot 才发请求。
package upstreamquota
