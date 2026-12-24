# Telegram 验证 Worker

这是独立于 Go 镜像发布的无状态验证服务。一个 Worker 可服务同一部署中的多个 ForwarderBot。验证页面、资源和 `/api/*` 由 Cloudflare 托管，Bot 只使用原有 Telegram 长轮询，不需要公网端口、Tunnel、D1、KV 或 Queues。**需要 v0.1.1 或更新的 Bot**。v0.1.0 不支持 `anti_spam.verification`。

## 本地检查

从本目录执行（Node.js 22.18+，npm）：

```sh
npm ci
npm run check
npm test
```

测试先使用 `wrangler deploy --dry-run` 在 `dist/` 生成本地 bundle，不上传。共享向量位于 `../../internal/service/verification/testdata/worker.json`，须保留仓库相对路径。`workerd` 的出站调用由测试替身接管，测试不需要任何实际凭证。`npm run dev` 仅用于本地调试；不要用生产密钥进行调试。

## 部署顺序

1. 为验证专用域名创建 Turnstile Managed 组件，允许该 hostname。此实现使用 `challenges.cloudflare.com`，不是中国大陆专用域名。无需开启预放行。确认目标域名没有需要保留的 DNS 记录、旧服务或 Cloudflare Access 登录页。
2. 在受信任的密钥管理环境中生成一次独立的 **32 个随机字节，编码为 64 位十六进制字符串**（例如 `openssl rand -hex 32`，输出只保存在安全位置）。不要使用示例向量、Bot Token、数据库密钥或 Turnstile Secret 代替。每个独立部署使用不同的值。
3. 使用具备目标账号与域名权限的 Wrangler 登录。将 `wrangler.jsonc` 复制为本地忽略的 `wrangler.local.jsonc`，将 `routes` 示例取消注释，换成实际 hostname；存在同名 Worker 时先确认归属和使用范围。可用 `npm run deploy -- --dry-run` 检查打包。**下述发布操作会修改云端和自定义域名的 DNS，须先获得授权。**
4. 用 `npm run deploy` 发布 Worker 与静态资源。通过 Cloudflare Workers 的 Settings → Variables and Secrets 配置下表三项，保存并发布。首次部署缺少凭证时 API 返回 503，不可将生产 Bot 指向未就绪的 Worker。不要在命令行参数、`wrangler.jsonc`、Git、日志或聊天中放置密钥。Worker 的 `workers.dev` 和预览 URL 默认关闭；使用 Custom Domain 的 HTTPS 证书，不需要指向 Bot 的 DNS 记录。不要在 `/api/*` 前再加交互挑战或缓存，禁用请求/响应正文记录。
5. 核对域名和 HTTPS 后，先对独立测试 Bot 启用下方配置。确认键盘、验证、自动返回、Bot 确认消息及审核交付，再将生产 Bot 切换到新镜像和配置。不要把 `v0.1.0` 镜像与 Worker 配置混用。

| 变量 | Worker | Go Bot |
|---|---|---|
| `TURNSTILE_SITE_KEY` | Variable，公开站点标识 | 不需要 |
| `TURNSTILE_SECRET_KEY` | Secret，仅由后端调用 Siteverify | 不需要 |
| `VERIFICATION_SECRET` | Secret | 同一个值，使用环境变量注入 |

```yaml
anti_spam:
  mode: strict
  verification:
    url: https://verify.example.com
    secret: ${VERIFICATION_SECRET}
```

URL 只写 HTTPS origin。删除原 `anti_spam.turnstile` 块，其他功能（例如 `llm_ad_filter`）无需迁移。Kubernetes 示例中的注释给出 `secretKeyRef`。**不需要**应用 `k8s/verification.yaml.example`。密钥轮换或切回内置服务需协调两端更新；签名更换后旧按钮失效，使用 `/start` 获取新按钮，原有 60 秒提示间隔仍有效。到期未验证的暂存内容会被清理，必要时请用户重发。

## 交互和信任边界

- 使用 Telegram 私聊 `KeyboardButton.web_app`，不是消息下方的 Inline Keyboard。`/#request=…` 中的请求是 URL fragment，不在初次 HTTP 请求里。不要添加重定向去改写 fragment。普通浏览器直接访问根路径不会出现可用挑战。
- `POST /api/challenge` 接收 `{request}`，检查签名和时效，返回公开 Site Key、`action` 和 `cdata`。`POST /api/verify` 接收 `{request,token}`，重复验证请求，向固定的 Siteverify 地址验证 `success`、域名、`guest_verify` 和会话 UUID。错误、重定向、超时均不签发。403/410 需从 Bot 重开；422 可重新挑战；503 检查绑定和上游可用性。
- 页面通过 `Telegram.WebApp.sendData` 回传签名凭证。回复键盘启动的 Mini App 不依赖 `initData`。客户端可能伪造数据，Bot 必须检查凭证并用收到服务消息的 Bot、私聊发送者、有效会话及黑名单做最终判定。SQL 版本条件更新负责一次性消费；Worker 自身不保存兑换记录。验证只恢复正常审核，不自动信任访客。凭证和链接不应外传；不能排除他人代做挑战。
- 验证通过后，Bot 发送确认并撤销键盘。若回传丢失或超时，发送 `/start`；以 Bot 确认为准，无效回执不会进入消息转发管道。Worker 不需要 Bot Token、用户资料、聊天记录或数据库权限。

## 协议 v1

`q1.<uuid>.<exp>.<mac>` 为请求；`r1.<uuid>.<iat>.<exp>.<mac>` 为成功回执。时间为 Unix 秒；请求沿用现有会话截止时间（最多 10 分钟），回执最长 120 秒，且不能超过签发请求的截止时间。容许签发端时钟最多领先 30 秒。`mac` 是对最后一个点号之前的 ASCII 字段做 HMAC-SHA256 后的无填充 Base64URL。请求与回执子密钥分别为对 `tg-verify/v1/request` 和 `tg-verify/v1/receipt` 使用二进制共享密钥执行 HMAC-SHA256 的原始输出。
