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
// 目录（Catalog）不联网，只描述 21 个平台；Snapshot 才发请求。sites（中转站站点级抓取）
// 仍为 TODO：目前会列出站点并返回未实现错误。
package upstreamquota
