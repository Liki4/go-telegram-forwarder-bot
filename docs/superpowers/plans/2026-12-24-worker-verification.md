# Stateless Worker Verification Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** 让整个对外验证服务运行在 Cloudflare Workers，Bot 仅通过 Telegram 收取签名凭证。

**Architecture:** Go 在已有 SQL 会话上签发短期请求，Worker 以 Siteverify 结果签发短期凭证，Go 按实际 Bot 和访客条件消费。Worker 无状态，无 Bot Token；内置验证仍可单独启用。

**Tech Stack:** Go、gotgbot、Workers Static Assets、TypeScript、Web Crypto、Wrangler。

**Spec:** [Worker 部署与协议](../../../workers/verification/README.md)

## Global Constraints

- 不上线、不改 DNS、不申请凭证、不提交、不连接真实 Telegram 或 Cloudflare；全部测试使用合成数据。
- 保持 v0.1.0 既有内置模式；验证成功并非消息直接放行。

## Review Focus

- 两种模式同时配置必须拒绝，Worker 模式不监听 HTTP。
- Go 与 Worker 互认测试向量，拒绝混用、篡改和过期。
- Siteverify 未通过或会话不匹配不签发凭证。
- 错用户、跨 Bot、群、黑名单、重复验证不能解除准入。
- WebAppData 不进正文审核；保留首批消息及未验证状态的持久化恢复。

### Task 1: 共享协议和配置
- [x] 先写 `internal/config` 与 `internal/service/verification` 的互斥、凭证和签名向量测试，运行 `go test ./internal/config ./internal/service/verification` 确认失败。
- [x] 实现 `anti_spam.verification` 以及 `Request` / `VerifyReceipt`，重跑通过。

### Task 2: Worker 与页面
- [x] `workers/verification/tests` 对照共享向量、错误来源及远端拒绝，`npm test` 先失败。
- [x] 实现静态页面、验证请求、Siteverify 和回传，运行 `npm test`、类型检查、离线打包。

### Task 3: Bot 回传与验收
- [x] 在 `internal/service/moderation` 测试身份、过期、黑名单和重放，在 `cmd/bot` 测试无监听，确认新模式未接通。
- [x] 接通键盘、回传、原子消费、配置样例，执行全仓测试、竞态、vet、构建和本地模拟联调。部署另行确认。

## 验收记录

- 214 个 Go 顶层测试通过（全仓 `-race`），`go vet`、常规构建与 Linux amd64 无 CGO 构建通过。
- 6 个 Worker/页面测试、TypeScript 检查及 Wrangler dry-run 通过。workerd 回归覆盖真实 fetch 对重定向参数的限制。Chromium + 本地 workerd + 模拟的 Telegram 桥和 Siteverify 已完成中文页面回传验证。
- 未使用实际凭证、部署服务或操作集群，仍需验证真实 Telegram WebView、DNS、TLS 和 Turnstile。
