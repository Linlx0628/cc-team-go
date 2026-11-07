// Package admin 提供控制面管理员 HTTP 接口：登录会话、设置读写、方案与全局用户管理、
// 审计日志以及 SPA 静态回退。
//
// 处理器按职责拆分在 admin.go（路由与通用辅助）、settings.go、profiles.go、
// users.go、audit.go 与 static.go 中；依赖通过 Options 显式注入，便于测试。
package admin
