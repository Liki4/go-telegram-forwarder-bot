# Go Telegram Forwarder Bot

一个功能完整的 Telegram Bot 系统，用于在不同用户和群组之间转发消息，支持管理多个转发 Bot 并提供详细的数据统计功能。

## ✨ 功能特性

### 核心功能
- **双层架构**：ManagerBot 管理多个 ForwarderBot，ForwarderBot 执行实际的消息转发
- **双向转发**：Guest → Recipients（入向），Recipients → Guest（出向）
- **双向回复**：支持 Guest 和 Recipient 互相回复消息，实现完整的对话流程
- **多级权限**：Superuser、Manager、Admin、Guest 四级权限体系
- **黑名单管理**：支持审批流程，多 Manager/Admin 协同审批，自动过期处理
- **实时统计**：消息转发量、用户数等实时统计
- **错误处理**：自动重试、失败通知、关键错误告警

### 高级特性
- **动态 Bot 管理**：支持运行时动态启动/停止 ForwarderBot，无需重启应用
- **限流保护**：Telegram API 限流（25条/秒）和 Guest 消息限流（1条/秒）
- **重试机制**：网络错误、429、5xx 自动重试（最多10次，间隔30秒）
- **群组监控**：自动检测无效群组并清理
- **Token 加密**：Bot Token 使用 AES-256 加密存储
- **审计日志**：关键操作永久记录
- **Redis 支持**：可选 Redis 用于限流和缓存
- **Proxy 支持**：支持 HTTP/HTTPS/SOCKS5 代理，适用于无法直接访问 Telegram API 的网络环境
- **Markdown 安全**：自动转义用户输入中的 Markdown 特殊字符，防止格式错误
- **详细日志**：完整的 debug 级别日志，记录所有操作和状态变化
- **消息映射**：完整记录所有消息的映射关系，支持复杂的双向对话场景
- **智能黑名单**：正确处理 ban/unban 组合，确保黑名单状态准确
- **[Anti-Spam v2](#anti-spam-v2)**（显式启用）：陌生访客 Turnstile 验证、会话联合审核、资料和多媒体特征、可选 Decision / LLM、隔离复核和来源保护。未设置 `anti_spam` 时仍使用下面两项旧机制。
- **广告拦截**：可配置的广告拦截功能，自动拦截包含 @用户名、链接、按钮或通过其他 Bot 发送的消息，以及外部回复消息引用内容中的广告，防止广告骚扰
- **LLM 广告拦截**（可选二级）：在规则拦截之后接入 LLM（Claude / OpenAI 兼容），识别绕过规则的纯文本广告（VPN、频道买卖、虚拟货币推广等）。按 Guest 时间窗合并多条消息一并判断，捕捉拆分发送的广告。**仅 Superuser 可针对单个 ForwarderBot 开启**，由 Superuser 在 `/manage` 菜单中手动控制；失败时 fail-open（按正常消息转发）。可选 profile-bait 资料检查针对纯问候 Guest 批次（默认 off）。Guest 普通消息与回复均经此审查，Recipient 回复不受影响。

## 🏗️ 系统架构

### 架构图

```
┌─────────────────────────────────────────┐
│         ManagerBot (管理 Bot)           │
│  - 管理多个 ForwarderBot                │
│  - 用户权限管理                          │
│  - 全局统计                              │
└─────────────────────────────────────────┘
              │
              │ 管理
              ▼
┌─────────────────────────────────────────┐
│      ForwarderBot 1, 2, 3... (转发 Bot) │
│  - 执行实际的消息转发                    │
│  - 管理 Recipients                      │
│  - 黑名单管理                            │
│  - Bot 级别统计                          │
└─────────────────────────────────────────┘
```

### 角色体系

**ManagerBot 层：**
- **Superuser**：系统超级管理员（配置文件指定）
- **Manager**：ForwarderBot 的拥有者

**ForwarderBot 层：**
- **Manager**：Bot 拥有者
- **Admin**：管理员（由 Manager 添加）
- **Guest**：发送消息的普通用户
- **Recipient**：接收消息的目标（用户或群组）

## 📦 技术栈

- **Go 1.23+**
- **gotgbot/v2**：Telegram Bot API 客户端
- **GORM**：数据库 ORM（支持 SQLite、MySQL、PostgreSQL）
- **Viper**：配置管理
- **Zap**：结构化日志
- **go-redis**：Redis 客户端（可选）
- **UUID**：唯一标识符

## 🚀 快速开始

### 前置要求

- Go 1.23 或更高版本
- Telegram Bot Token（从 [@BotFather](https://t.me/BotFather) 获取）
- （可选）Redis 服务器

### 安装步骤

1. **克隆项目**
```bash
git clone https://github.com/Liki4/go-telegram-forwarder-bot
cd go-telegram-forwarder-bot
```

2. **安装依赖**
```bash
go mod tidy
```

3. **配置项目**
```bash
cp configs/config.yaml.example configs/config.yaml
```

4. **编辑配置文件**
编辑 `configs/config.yaml`，至少需要配置：
- `manager_bot.token`：ManagerBot 的 Token
- `manager_bot.superusers`：Superuser 的 Telegram User ID 列表
- `encryption_key`：加密密钥（见下方说明）

5. **生成加密密钥**（重要！）
```bash
openssl rand -base64 32
```
将生成的密钥填入配置文件的 `encryption_key` 字段。

**⚠️ 注意**：生产环境必须配置加密密钥，否则无法解密已存储的 Bot Token。

6. **构建项目**
```bash
go build ./cmd/bot
```

7. **运行**
```bash
./bot
```

## ⚙️ 配置说明

完整的配置示例请参考 `configs/config.yaml.example`。

### Proxy 配置

当网络无法直接访问 Telegram API 时，可以配置代理：

```yaml
proxy:
  enabled: true
  url: "http://127.0.0.1:7890"  # 代理地址
  username: ""                  # 可选：代理认证用户名
  password: ""                   # 可选：代理认证密码
```

**支持的代理类型：**
- HTTP/HTTPS 代理：`http://127.0.0.1:7890`
- SOCKS5 代理：`socks5://127.0.0.1:1080`
- 带认证的代理：`http://user:pass@proxy.example.com:8080`

**说明：**
- 启用代理后，所有 Telegram API 请求（包括 ManagerBot 和所有 ForwarderBot）都会通过代理
- 代理配置会在启动时验证，如果配置错误会立即报错
- 建议在生产环境使用稳定的代理服务

### 必需配置

```yaml
manager_bot:
  token: "YOUR_MANAGER_BOT_TOKEN"      # ManagerBot Token
  superusers: [123456789, 987654321]   # Superuser User ID 列表

encryption_key: "base64_encoded_32_byte_key"  # 加密密钥（必需）
```

### 可选配置

```yaml
database:
  type: "sqlite"          # sqlite, mysql, postgres
  dsn: "bot.db"           # 数据库连接字符串

redis:
  enabled: false          # 是否启用 Redis
  address: "localhost:6379"
  password: ""
  db: 0

rate_limit:
  telegram_api: 25        # Telegram API 限流（条/秒）
  guest_message: 1        # Guest 消息限流（条/秒）

retry:
  max_attempts: 10        # 最大重试次数
  interval_seconds: 30    # 重试间隔（秒）

log:
  level: "debug"          # debug, info, warn, error
  output: "stdout"        # stdout, file, both (both = 同时输出到控制台和文件)
  file_path: "bot.log"    # 日志文件路径（当 output 为 file 或 both 时必需）

environment: "development"  # development, production

proxy:
  enabled: false          # 是否启用代理
  url: ""                # 代理地址，如 "http://127.0.0.1:7890" 或 "socks5://127.0.0.1:1080"
  username: ""           # 代理认证用户名（可选）
  password: ""            # 代理认证密码（可选）

ad_filter:
  enabled: false          # 是否启用广告拦截（拦截包含 @用户名、链接、按钮或通过其他 Bot 发送的消息）

# 可选：LLM 二级广告拦截。规则拦截通过后接入 LLM 判定纯文本广告。
# 全局配置 provider/api_key/model；具体哪些 ForwarderBot 启用由 Superuser
# 在 /manage 菜单里逐个开关（默认全部关闭）。失败 fail-open。
# llm_ad_filter:
#   provider: "anthropic"          # "anthropic" 或 "openai"（兼容 gpt-*、vLLM、ollama、OpenRouter 等）
#   api_key: "sk-ant-..."
#   model: "claude-opus-4-8"       # 成本敏感场景可用 "claude-haiku-4-5-20251001"
#   base_url: ""                   # 可选；用于 OpenAI 兼容端点
#   timeout_seconds: 10            # 每次请求超时；默认 10
#   max_text_chars: 500            # 送 LLM 之前截断长度；默认 500
#   batch_window_seconds: 5        # 同一 Guest 消息合并窗口；默认 5 秒
#   profile_bait:                  # 可选：针对纯问候 Guest 批次的资料广告检查
#     mode: "off"                  # off / observe / block；默认 off
#     cache_ttl_seconds: 300       # 资料 Bio 查询缓存 TTL；默认 300 秒
#     lookup_timeout_seconds: 3    # 单次查询超时；默认 3 秒
```

## Anti-Spam v2

不写 `anti_spam` 保留旧版规则、LLM 开关、资料检查和失败放行行为。**显式添加** `anti_spam.mode` 才会切换到 v2 的私聊 Guest 管道。只用本地检测时写 `anti_spam: {mode: basic}` 即可。`strict` 和 `verify_only` 支持以下两种验证方式，**二选一**，原有 `llm_ad_filter` 可以保留。

**推荐：无状态 Cloudflare Worker，Bot 只出站。** 需要 `v0.1.1` 或更新的 Bot；`v0.1.0` 只支持下方内置模式。先按 [Worker 说明](workers/verification/README.md) 配好域名、Turnstile 和独立共享密钥，再切换 Bot 配置：

```yaml
anti_spam:
  mode: strict
  verification:
    url: https://verify.example.com
    secret: ${VERIFICATION_SECRET}
```

除 `verify_only` 外，从旧配置升级时，`ad_filter.enabled: true` 仍会禁止交付含链接、提及、按钮或 ViaBot 的消息。原有 `llm_ad_filter` 可以原样保留；如需启用 v2 资料检查，将原块中的 `profile_bait.mode` 设为 `block`（不要再添加 `anti_spam.llm`）。确认允许资料参与审核后再开启。模型调用仍受每个 Bot 的 AI 授权控制。

验证按钮在私聊回复键盘中。页面和 Siteverify 都运行于 Cloudflare；Go 端既不启动验证 HTTP 监听，也无需 Ingress、Tunnel 或 Cloudflare API Token。仅在收到合法的 Telegram 服务消息、核对 Bot 和访客并消费会话后才恢复处理，以 Bot 私聊确认消息为准。该模式不依赖 `initData`，不能证明实际点击者一定是账号本人。不要将验证链接转发给他人。

**备选：内置 HTTP 服务（兼容 v0.1.0）。** 使用消息下方的 Inline Keyboard，需将 HTTPS 入口反代到应用：

```yaml
anti_spam:
  mode: strict
  turnstile:
    public_url: https://verify.example.com
    site_key: ${TURNSTILE_SITE_KEY}
    secret_key: ${TURNSTILE_SECRET_KEY}
```

1. 使用 `v0.1.0` 或更新版本的程序或镜像（`v0.0.8` 不包含 v2）。先备份数据库，保留原有固定 `encryption_key`。程序启动时迁移表。单实例运行，Kubernetes 更新建议 `Recreate`，不要同时运行两个长轮询进程。
2. 创建 Cloudflare Turnstile **Managed** 组件，允许验证域名。设置上面两个环境变量。将该域名的 HTTPS `/verify` 和 `/verify/app.js` 反代到 Bot 的 `:8080`（`turnstile.listen_addr` 可覆盖）；保留查询串，不记录请求体和查询串，不缓存验证页面。`public_url` 只写 HTTPS origin。未配置组件时不启动 Web 服务。参考 [部署清单](k8s/deployment.yaml) 和 [可选 Service / Ingress](k8s/verification.yaml.example)。
3. 重启后检查启动日志 `Anti-Spam v2 enabled`。在 ManagerBot `/manage` 或 `/mybots` 选 Bot → Anti-Spam；Manager 可切换预设和高级覆盖，只有 Superuser 能授权 AI。已有授权沿用 `LLMAdFilterEnabled`；配置模型不等于已授权。统计展示过去 24 小时的实际结果，不代表端点预检或广告准确率。
4. 先用测试 Bot 验证：新账号 `/start` 或直接发消息 → 点 **Verify** → Telegram 内打开页面。未通过时接收者应收不到任何消息，成功后 `strict` 仍审核原消息，`verify_only` 则直接安排转发。再分别测试正常提问、回复待交付的消息、链接+名片+贴纸、模型故障和重启。检查 `/review` 及接收者实际收件，不要只看返回码。上线前需实测目标客户端和网络能访问 Cloudflare。

| 预设 | 行为 |
|---|---|
| `off` | 关闭 v2 自动判断；黑名单与运维设置的全局 `ad_filter.enabled` 限制仍有效 |
| `basic` | 本地会话、归一化文本、媒体和人工确认的广告指纹，无外部审核 |
| `balanced` | 增加资料和已授权 AI；配置 Turnstile 后按风险触发验证 |
| `strict` | 必须配置 Turnstile；陌生访客强制验证、加强组合识别，审核通过后默认原始转发 |
| `verify_only` | 只做 Turnstile 准入，跳过所有广告过滤并原始转发 |

**只测试 Turnstile**：保留验证配置，将 `anti_spam.mode` 改成 `verify_only` 并重启。单个 Bot 的已选预设优先于全局默认；Superuser 可通过 ManagerBot `/manage` → 选择 Bot → Anti-Spam → **Verify Only** 即时切换，也可选择 **Use deployment default** 恢复继承。需要 `v0.1.4` 或更新版本的 Bot，无需更换 Worker 或密钥。

- 即使已启用 `ad_filter`、`llm_ad_filter`、Decision（包括影子模式）或高级内容限制，此模式也不检查内容、资料、历史特征或指纹，不记录新的内容特征，不因广告隔离消息。**通过验证的广告也会原始转发**，包括链接和名片。不会套用已保存的 `protected` 或 `anonymous` 偏好；切回原模式后恢复原有设置和授权。
- 保留已有验证、老访客豁免、人工黑名单、入口和 Telegram API 限流、验证前暂存、回复映射和投递重试。取消 2～6 秒聚合等待，仍经持久化队列调度；已隔离的会话不会自动释放，切换前可用 `/review` 处理。`/review` 的 24 小时统计是每个 Bot 的挑战数和验证成功数，跨模式累计，未完成不代表广告。

**准入与路由**：验证按 Bot 和 Telegram 用户隔离，验证有效 90 天。近三个月有入向映射且至少两条不同出向回复，或被手动信任的访客，可免首次验证。验证不授予信任。验证前最多暂存 10 条、合计 64 KiB 序列化消息，10 分钟过期；不会提前请求 Bio、下载文件或调用模型。`/start` 本身不转发。v2 的自动审核限私聊 Guest；群组仍可作为 Recipient 回复，不把群内普通消息当作已验证访客私信。

**内容审核模式**：默认等 2 秒静默、最多聚合 6 秒（不含排队和模型耗时），结合最近 10 分钟、最多 32 条历史特征。已有正常交流的低风险消息可走快速通道。硬限制消息不交付，但仍参与组合判断。能识别频道来源、自定义 Emoji、贴纸、名片、投票、清单等结构；文件指纹只识别相同文件，**没有 OCR、二维码解码或图片语义识别**。可疑批次、模型不确定或重试耗尽进入临时隔离，期间不再接收该访客的新消息。不会由模型自动永久封禁。服务关停不会把 v2 待审消息直接放行。

**模型**：见 [完整可选配置](configs/config.yaml.example)。`anti_spam.llm` 与旧 `llm_ad_filter` 二选一。v2 使用严格 JSON 判定，不使用旧的正文截断和问候语白名单。复用旧 LLM 配置时，只有旧 `profile_bait.mode: block` 允许 v2 资料检查；`observe` 不会升级为实际拦截。选择新 `anti_spam.llm` 时，启用资料检查和 AI 可能向该模型发送有界的昵称、用户名、Bio、个人频道元数据及近期消息特征。消息联系人号码不作为模型字段，常见联系方式尽力脱敏，不能保证完全匿名。可在 Advanced settings 关闭资料或 AI。Turnstile 在浏览器执行挑战，后端向 Cloudflare 提交验证令牌，不提交消息或 Telegram 身份数据。

`anti_spam.decision` 使用 System One `/v1/systemone` 的 `noul`。首次配置默认 `shadow: true`，会发送审核输入并计费（如适用），仅记录结果，不据此拦截。独立启用前用脱敏样本对照误杀、漏拦及延迟；显式 `shadow: false` 后 ≤0.05 判正常、≥0.95 判广告，中间区间交给 LLM，未配置复审时隔离。阈值不是实测准确率。仅配置 LLM 也可正常工作。

**转发来源**：所有预设默认使用 `original`，保留 Telegram 原始转发头，实际可见信息受发送者的隐私设置限制。此前使用 Strict 且 `privacy: auto` 的 Bot 升级后也会采用此默认值。若要继续隐藏新访客的转发头，选择 Anti-Spam → Advanced settings → `privacy: protected`；`anonymous` 对所有访客隐藏转发头。手动选择的模式不会因升级改变。保护模式对文字使用审核快照，对照片、视频、文档、音频、动画使用已审核文件 ID，其他支持类型用 `copyMessage`；失败不退回原始转发。保护转发头并不隐藏消息内容中的身份信息。收到待审编辑后旧判定失效，但原生按 ID 转发/复制与 Telegram 并发编辑无法保证原子性。使用持久化映射按目标去重；若发送成功但写映射失败，需人工核对，不保证跨系统恰好一次。

**隔离复核**：Manager 或 Superuser 在对应 ForwarderBot **私聊**使用 `/review` 查看队列和统计，`/review <访客ID>` 查看摘要和带版本的 `/allow` 指令，`/discard <访客ID>` 丢弃。编辑后须重新查看。`/trust`、`/untrust`、`/reverify` 后跟访客 ID。回复最近交付的访客消息发送 `/spam` 或 `/unspam`，可确认或撤销该 Bot 内的长文本/文件指纹（需有最近 10 分钟历史，指纹 30 天过期）。普通黑名单仍走 `/ban` 机制。

**存储**：待审消息快照使用项目密钥加密保存在 SQL，正常交付后只保留短期特征；隔离或待重试的内容最长约 24 小时。`moderation_events` 记录操作、判定、数量、Bot 和用户 ID，不含原始正文，保留 30 天。到期清理由运行中的 v2 定期执行，停用前先处理待审和隔离记录。以下旧版 LLM 流程及参数说明仅适用于未启用 v2 的部署。

## 📖 使用指南

### ManagerBot 命令

#### `/addbot <token>`
添加新的 ForwarderBot。

**示例：**
```
/addbot 123456789:ABCdefGHIjklMNOpqrsTUVwxyz
```

**说明：**
- 执行命令的用户将成为该 Bot 的 Manager
- Token 会通过 Telegram API 验证
- Token 会加密存储
- Bot 添加成功后会自动启动，无需重启应用
- Manager 会自动添加为该 Bot 的第一个 Recipient

#### `/mybots`
列出当前 Manager 管理的所有 ForwarderBot。

**功能：**
- 显示 Bot 列表
- 点击 Bot 可查看详细信息
- 支持删除 Bot（需确认）

#### `/manage`（Superuser 专用）
打开管理界面。

**功能：**
- 查看所有 Manager（点击可查看 Manager 详情及其管理的所有 Bots）
- 查看所有 ForwarderBot（点击可查看 Bot 详细信息）
- 查看 Manager 详情（包括统计信息和 Bot 列表）
- 查看 Bot 详细信息（包括统计信息）
- 删除 Bot（需确认，删除后立即停止）
- 所有页面都有 Back 按钮，支持完整导航

#### `/stats`（Superuser 专用）
查看全局统计信息。

**统计内容：**
- Manager 数量
- ForwarderBot 数量
- 总转发消息量（入向/出向）
- 总 Guest 数量

#### `/help`
显示帮助信息，列出所有可用命令。

**说明：**
- 根据用户角色（Superuser/Manager/Guest）显示相应的命令列表
- ManagerBot 和 ForwarderBot 都有独立的帮助信息

### ForwarderBot 命令

#### `/addrecipient <chat_id>`
添加 Recipient（接收者）。

**示例：**
```
/addrecipient -1001234567890
```

**说明：**
- `chat_id` 可以是用户 ID 或群组 ID
- 群组 ID 通常为负数
- 不需要验证，直接添加

#### `/delrecipient <chat_id>`
删除 Recipient。

#### `/listrecipient`
列出所有 Recipient。

#### `/addadmin <user_id>`
添加 Admin。

**示例：**
```
/addadmin 123456789
```

**说明：**
- Admin 拥有除添加/删除 Admin 外的所有 Manager 权限

#### `/deladmin <user_id>`
删除 Admin。

#### `/listadmins`
列出所有 Admin。

#### `/stats`
查看该 Bot 的统计信息。

**统计内容：**
- 入向消息量（Guest → Recipients）
- 出向消息量（Recipients → Guest）
- Guest 数量

#### `/help`
显示帮助信息，列出所有可用命令。

**说明：**
- 根据用户角色（Manager/Admin/Recipient/Guest）显示相应的命令列表
- 纯 Guest（既不是 Manager/Admin，也不是 Recipient）只显示 `/help` 和 `/unban` 命令，不显示 `/ban` 命令

#### `/ban`（需 Reply）
将 Guest 加入黑名单。

**使用方式：**
1. Reply 一条 Guest 发送的消息（在 Recipient 端）
2. 发送 `/ban` 命令
3. Manager 和所有 Admin 会收到审批请求
4. 任意 Manager 或 Admin 点击 Approve/Reject 按钮
5. 所有收到审批请求的用户都会看到审批结果

**说明：**
- 如果 Recipient 是用户，该用户可以使用 `/ban`
- 如果 Recipient 是群组，群组中所有用户都可以使用 `/ban`
- 审批请求会发送给 Manager 和所有 Admin
- 点击 Approve/Reject 后，执行操作的人会看到 "Approved"/"Rejected" 按钮，其他人会看到 "Approved by {执行者}"/"Rejected by {执行者}" 按钮
- 审批超时 1 天后自动通过
- Ban 请求在 Pending 状态即生效，无需等待审批

#### `/unban`
将 Guest 移出黑名单。

**使用方式（两种）：**

**方式 1：管理员/Recipient 操作（需 Reply）**
1. Reply 一条被 ban 的 Guest 的消息（在 Recipient 端）
2. 发送 `/unban` 命令
3. Manager 和所有 Admin 会收到审批请求
4. 任意 Manager 或 Admin 点击 Approve/Reject 按钮

**方式 2：Guest 自请求（无需 Reply）**
1. 被 ban 的 Guest 直接发送 `/unban` 命令（无需 reply）
2. Manager 和所有 Admin 会收到自请求审批通知
3. 审批超时 1 天后自动通过

**说明：**
- 审批请求会发送给 Manager 和所有 Admin
- 点击 Approve/Reject 后，所有收到审批请求的用户都会看到审批结果
- 审批超时 1 天后自动通过

### 审批流程说明

**审批请求发送：**
- Ban/Unban 请求会同时发送给 Manager 和所有 Admin
- 每个用户都会收到独立的审批消息，包含 Approve 和 Reject 按钮

**审批结果展示：**
- 执行操作的用户：消息会更新为只显示 "Approved" 或 "Rejected" 按钮
- 其他收到审批请求的用户：消息会更新为显示 "Approved by {执行者用户名}" 或 "Rejected by {执行者用户名}" 按钮
- 执行者信息优先显示用户名（如果有），否则显示用户 ID

**审批状态：**
- Ban 请求在 Pending 状态即生效，无需等待审批
- Unban 请求需要 Approved 状态才生效
- 系统会正确处理 ban/unban 组合，确保状态准确

## 🔄 消息转发流程

### Guest 发送消息

```
Guest 发送消息
    ↓
ForwarderBot 接收
    ↓
检查黑名单 → 如果在黑名单，丢弃
    ↓
检查广告内容（如果启用） → 如果包含 @用户名、链接、按钮或通过其他 Bot 发送，或外部回复的引用内容包含广告，拦截并通知用户
    ↓
LLM 广告拦截（如果该 Bot 由 Superuser 开启） → 加入时间窗 buffer，窗口到期后合并判断（含可选的 profile-bait 资料检查）；判为广告则丢弃整批并通知，否则在 batcher goroutine 中转发
    ↓
检查限流 → 如果超限，延迟发送
    ↓
并发转发给所有 Recipients
    ├─→ Recipient 1 (goroutine)
    ├─→ Recipient 2 (goroutine)
    └─→ Recipient 3 (goroutine)
    ↓
每个转发：
    ├─→ 检查 Telegram API 限流
    ├─→ 执行转发（带重试）
    ├─→ 存储消息映射
    └─→ 记录错误（如失败）
```

### Recipient 回复消息

```
Recipient 回复消息
    ↓
ForwarderBot 接收
    ↓
查找消息映射（通过 recipient_message_id）
    ↓
找到对应的 guest_chat_id 和 guest_message_id
    ↓
转发回复给 Guest
    ↓
存储回复映射（记录 bot 发送给 guest 的消息 ID）
```

### Guest 回复消息

```
Guest 回复消息
    ↓
ForwarderBot 接收
    ↓
检查黑名单 → 如果在黑名单，丢弃
    ↓
与普通消息走同一套广告审查：规则拦截（如启用）→ LLM 拦截（如该 Bot 由 Superuser 开启，含可选 profile-bait 资料检查）
    ↓
查找消息映射（通过 guest_message_id）
    ↓
找到所有对应的 recipient_chat_id
    ↓
并发转发给所有对应的 Recipients
    ├─→ Recipient 1 (goroutine)
    ├─→ Recipient 2 (goroutine)
    └─→ Recipient 3 (goroutine)
    ↓
存储回复映射
```

**说明：**
- Guest 可以回复任何收到的消息
- 系统会找到该消息对应的所有 Recipients
- 如果消息被转发给多个 Recipients，Guest 的回复会发送给所有这些 Recipients
- Guest 回复不再绕过广告审查（包括 `profile_bait.mode: off` 时）；Recipient 的回复不经过广告审查

### 广告拦截

系统支持可配置的广告拦截功能，用于防止广告骚扰。

**拦截规则：**
- 检测消息中的 `@用户名`（mention 或 text_mention 类型的 Entity）
  - 支持纯文字消息（检查 `Entities`）
  - 支持媒体消息的说明文字（检查 `CaptionEntities`）
- 检测消息中的链接（url 或 text_link 类型的 Entity）
  - 支持纯文字消息（检查 `Entities`）
  - 支持媒体消息的说明文字（检查 `CaptionEntities`）
- 检测消息中的按钮（ReplyMarkup，包括内联键盘按钮和回复键盘）
- 检测通过其他 Bot 发送的消息（ViaBot）
- 检测外部回复消息的引用内容（ExternalReply + Quote）
  - 当消息回复来自其他聊天或论坛主题的消息时（ExternalReply 存在）
  - 检查引用文本（Quote.Text）中是否包含 `@用户名` 或链接
  - 优先检查 `Quote.Entities`（如果包含 mention/url 实体）
  - 如果 Entities 中没有，使用正则表达式精确匹配 `@username` 格式和 URL 格式
  - 避免误判（如邮箱地址中的 `@` 不会被识别为用户名）

**工作流程：**
```
Guest 发送消息
    ↓
检查广告拦截是否启用
    ↓
如果启用，检查消息是否包含：
  - @用户名（在文字或说明中，通过 Entities/CaptionEntities 检测）
  - 链接（在文字或说明中，通过 Entities/CaptionEntities 检测）
  - 按钮（ReplyMarkup）
  - 通过其他 Bot 发送（ViaBot）
    ↓
如果消息是外部回复（ExternalReply 存在），检查引用内容（Quote）
  - 优先检查 Quote.Entities 中是否有 mention/url 实体
  - 如果 Entities 中没有，使用正则表达式检查 Quote.Text
    - 匹配 @username 格式（避免误判邮箱地址）
    - 匹配 http:// 或 https:// 开头的完整 URL
    ↓
如果包含任何一项，拦截消息并通知用户
    ↓
不转发消息
```

**配置方式：**
在配置文件中设置 `ad_filter.enabled: true` 即可启用。

**用户通知：**
当消息被拦截时，系统会向发送者发送通知，说明拦截原因：
- 包含 @用户名：`"Your message was not forwarded because it contains a mention (@username)."`
- 包含链接：`"Your message was not forwarded because it contains a link (http/https)."`
- 包含按钮：`"Your message was not forwarded because it contains buttons."`
- 通过其他 Bot 发送：`"Your message was not forwarded because it was sent via another bot."`
- 包含多项：`"Your message was not forwarded because it contains mention, link, button, via bot."`（根据实际情况组合）

**注意事项：**
- 广告拦截对 Guest 发送的普通消息和 Guest 回复消息都生效；Recipient 的回复不受影响
- 命令和系统消息不受广告拦截影响
- 系统消息（如进群/离群）会被系统消息过滤器处理，不会触发广告拦截
- 支持检测纯文字消息和带说明的媒体消息（图片、视频等）
- 对于外部回复消息（ExternalReply），会检查引用文本（Quote.Text）中的广告内容
- 广告检测优先使用 Telegram 的 Entity 系统（更准确），如果没有 Entity 则使用正则表达式精确匹配
- 正则表达式匹配避免误判（如邮箱地址中的 `@` 不会被识别为用户名）

### LLM 广告拦截（可选二级过滤）

规则拦截只能识别带 `@用户名`、链接、按钮、ViaBot 这类显式特征的广告。对于纯文本广告（VPN、机场代理、频道买卖、虚拟货币推广、博彩、跑分、贷款、刷单兼职等），需要语义理解。系统支持接入 LLM 作为二级过滤层。

**支持的 Provider：**
- **Anthropic Claude**：通过官方 Go SDK，推荐 `claude-opus-4-8`（最准）或 `claude-haiku-4-5-20251001`（更便宜，约 1/5 价格，对短文本分类完全够用）
- **OpenAI 兼容**：通过 HTTP 调用 `/v1/chat/completions`，**自动兼容** vLLM、ollama、OpenRouter、LM Studio、自建 OpenAI 兼容端点等任何标准 OpenAI 协议服务

**访问控制：**
- 全局配置（API key、provider、model）放在 `config.yaml` 的 `llm_ad_filter` 块中
- **针对单个 ForwarderBot 的启用/禁用仅 Superuser 可控**，Manager 和 Admin 无权操作
- 在 ManagerBot 的 `/manage → 选择 Bot` 菜单里会显示当前状态以及切换按钮
- 默认所有 ForwarderBot 都关闭

**多消息时间窗合并：**

广告主常常会把广告拆成多条无害消息发出来，比如：
```
第 1 条：朋友们有个好东西分享
第 2 条：内容很丰富，便宜量大
第 3 条：详情看签名 / 私聊
```
每条单看都不像广告，只有合起来才能判定。系统按 `(bot_id, guest_user_id)` 维护一个时间窗 buffer（默认 5 秒），同一 Guest 在窗口内发出的所有消息会被合并、拼接、一次性送 LLM 判断。

**代价：** 批次内的消息要等待**固定的** `batch_window_seconds` 窗口（由批内第一条消息启动，后续消息不再重置窗口），窗口到期后再加上正文 LLM 判定耗时；若该批次是纯问候批次且 `profile_bait` 生效，还会加上可选的资料检查耗时。**不是每条消息各自等满整个窗口**，也不承诺固定的端到端时延。窗口越长抓得越准（捕捉更多拆分广告），延迟越大。可以在配置里调整这个值（默认 5 秒）。

**工作流程：**
```
Guest 发送消息
    ↓
（黑名单 / 规则广告 / 命令等检查通过）
    ↓
ForwarderBot 是否启用 LLM 广告拦截？(Superuser 控制)
    ↓ 是
按 (bot_id, guest_user_id) 加入 batch buffer
启动/复用 batch_window_seconds 定时器
    ↓
立即返回，HandleMessage 不阻塞
    ↓ 定时器到期（正文层）
拼接 batch 内所有消息文本（用 ---  分隔）
    ↓
送 LLM 判断（带提示词：识别 VPN/虚拟货币/博彩等推广）
    ↓
NORMAL → （可选 profile_bait 阶段：纯问候批次才做资料检查）→ 按顺序转发 batch 内所有消息
AD     → 丢弃 batch 内所有消息 + 给 Guest 发一条聚合通知
错误   → fail-open，按 NORMAL 处理（避免误伤）
```
（图为正文层流程；正文判为 NORMAL 且批次为纯问候、`profile_bait.mode` 为 observe/block 时，才附加资料检查阶段。）

**LLM 拦截记录会写入 audit log：** 正文层判为 AD 时逐消息写 `audit_logs` 表的 `llm_ad_blocked` 动作，包含截断后的文本、模型给出的原因、Bot ID、Guest user ID 等；profile-bait 命中时按批次写 `profile_bait_observed` / `profile_bait_blocked`。正文判为 NORMAL 时不会写 `llm_ad_blocked`，但后续资料检查命中 AD 时仍会写对应的资料审计；只有正文和资料检查均未命中 AD，才没有这类拦截/命中审计记录——评估漏判需要在观察期人工抽样已转发的问候消息，不能把审计日志当作全量判定记录。`/manage` 中切换开关本身也会写 `llm_ad_filter_toggle` audit log。

**Proxy 支持：** 两种 provider 都走项目现有的 `proxy` 配置，所以受限网络环境下也能用。

**关机优雅退出：** 收到 SIGTERM/SIGINT 时，系统会先把所有 pending 的 batch 走 fail-open 路径直接转发（不送 LLM），避免 buffer 里的消息丢失。

**配置方式：**
```yaml
llm_ad_filter:
  provider: "anthropic"
  api_key: "sk-ant-..."
  model: "claude-opus-4-8"
  timeout_seconds: 10
  max_text_chars: 500
  batch_window_seconds: 5
  profile_bait:
    mode: "off" # off / observe / block
    cache_ttl_seconds: 300
    lookup_timeout_seconds: 3
```
配置之后还需要由 Superuser 在 ManagerBot 中针对具体的 ForwarderBot 手动启用（`/manage → 选 Bot → Enable LLM Ad Filter`）。

**禁用方式：** 把 `llm_ad_filter` 块整个删掉或留空（特征性的 `provider`/`api_key`/`model` 三个字段都为空），则全局禁用，所有 ForwarderBot 的开关都成为 no-op。`profile_bait.mode: "off"`（默认）只关掉资料检查这一附加阶段，正文 LLM 拦截不受影响（包括 Guest 回复的正文审计）。

### Profile-bait 资料广告检查（可选，默认 off）

一类常见的骚扰模式：账号把推广内容写在**资料**（昵称 / 用户名 / Bio）里，但从不发广告正文，只发"你好""在吗"这类纯问候钓人回复。正文 LLM 拦截对这种消息无能为力——问候语本身不是广告。

**触发条件（全部满足才会进入资料检查）：**
- 全局 `llm_ad_filter` 已配置有效凭证（provider/api_key/model），且 `profile_bait.mode` 为 `observe` 或 `block`（`off` 时不构造、不查询资料）
- 该 Bot 已由 Superuser 开启 LLM 拦截（沿用现有开关）
- 消息来自**私聊**的真实 Guest 账号（非群、非匿名频道身份、非代表群发送）
- 批次内**所有**消息都是纯问候：仅匹配封闭白名单（你好 / 您好 / 在吗 / 有人吗 / 有人在吗 / 你好在吗 / 你好有人吗 / 哥 / 哥在吗），归一化仅移除有限的问候标点（`?` `!` `,` `.` `。` `、`）、Unicode 空白、全角 ASCII（U+FF01..U+FF5E 先映射回半角）与零宽字符（U+200B/U+200C/U+200D/U+2060/U+FEFF），之后与白名单**精确匹配**；emoji 与其他字符一律保留，例如"你好…"不是候选。消息带媒体（图片/贴纸/文件等）一律不算

**判定标准：** 判为资料广告需要**同时**满足纯问候批次**和**资料中有显式推广证据（属于上文正文拦截同类的推广类别）；仅链接、仅 @用户名、职业/公司/开发者描述**不足以**判定。判定为 NORMAL 或不确定时不会被资料检查拦截。昵称、用户名来自消息本身（无额外请求），Bio 通过 Bot API `getChat` 按需获取（无 MTProto、无头像 OCR、无关联频道爬取）。有实质内容的正常讨论（提问、观点）**不会**仅因资料推广被拦截——仍走原有正文规则。

**模式：**
- `off`（默认）：不构造、不查询资料；只关闭资料检查这一附加阶段。Guest 回复仍会进入既有的规则 / 正文 LLM 审计（`off` **不会**恢复旧的回复绕过行为）
- `observe`：资料判为 AD 时记录 `profile_bait_observed` 审计日志但照常转发；普通问候批次（资料未判 AD）不产生日志
- `block`：资料判为 AD 时不转发整批问候 + 发一条既有的拦截通知；不自动 ban、不删消息

**判定顺序与失败语义：** 先做正文判定，正文判为 AD 直接拦截（不查资料，不回滚正文判定）；正文判为 NORMAL 且是问候批次才查资料。Bio 查询失败 / 限流 / 配额耗尽会**清除 Bio 证据**，但有效的昵称 / 用户名仍可单独提供显式推广证据完成判定；整个资料检查不可用（模型调用失败、超时、上下文取消、并发预算满）时 fail-open 照常转发并保留正文判定结果。Bio 查询配额（每 Bot 1 次/秒等）与资料检查的并发预算（全局 4 个）是两回事。审计动作 `profile_bait_observed` / `profile_bait_blocked` 按批次记录（区别于正文 `llm_ad_blocked` 按消息记录）。

**频率与配额：** Bio 查询缓存 300 秒（失败缓存 30 秒），单次查询超时 3 秒，每个 Bot 新查询限 1 次/秒并遵守 429 `retry_after` 冷却，全局最多 4 个并发资料检查，缓存上限 4096 条。缓存 TTL 内继续使用旧的 Bio（公开资料随时会改，缓存值可能过期），TTL 过期后重新查询。候选批次最多增加 1 次 LLM 请求、缓存未命中且配额允许时最多 1 次 `getChat`，带来额外时延与成本。消息转发延迟 = 固定的 `batch_window_seconds` 窗口 + 正文判定耗时 +（如触发）资料检查耗时；不是每条消息各自等满整个窗口，也不承诺固定端到端时延。

**隐私：** 判断时需要把必要的昵称 / 用户名 / Bio 发给所配置的外部 LLM（与正文拦截共用同一 provider/model/key）。落库不保存完整 Bio——审计日志只存有界的、脱敏的证据摘录（常见联系方式格式会被遮蔽，但不承诺完美匿名化）、资料哈希、状态、时间与 ID。审计记录 `UserID` 字段存的是系统内部用户 UUID，未注册 Guest 可为空；Guest 的真实 Telegram user ID 始终记录在 Details 的 `guest_user_id`。消息 ID 上限 50 条并带总数截断标记。

**全局生效范围：** `profile_bait.mode` 是进程级全局配置，作用于**所有**开启了 LLM 拦截的 ForwarderBot（沿用现有 per-bot Superuser 开关——开关同时也控制正文 LLM 拦截，没有单独的 per-bot 资料模式或 UI）。`ad_filter.enabled` 规则开关与本文互不影响、相互独立。

**兼容性注意（重要）：** Guest 的**回复**消息现在与普通消息一样进入既有的规则 / 正文 LLM 审计流程（即使 `profile_bait.mode: off` 或 `observe`）；Recipient 的回复不受影响；旧的映射转发目标保留。`profile_bait.mode: off` **不会**恢复旧的"回复绕过审计"行为。编辑后的消息重新判定仍不支持。per-bot 开关在消息进入时检查，不保证取消已排队的工作。

**手动灰度建议：** 默认 off。灰度由**运维修改全局配置** `profile_bait.mode` 完成（进程级开关，作用于所有开启了 LLM 拦截的 ForwarderBot；per-bot 的 LLM 开关仍由 Superuser 控制、同时影响正文与资料两层）。建议先在运维授权的测试实例 / 测试 Bot 上运行 `observe`，期间既看 `profile_bait_observed` 命中，也人工抽样已转发的纯问候消息评估漏判；人工确认后再把生产实例切到 `block`。本文不基于模拟测试给出任何真实准确率承诺。

## 🧪 测试

### 运行测试

```bash
# 运行所有测试
go test ./...

# 运行特定包的测试
go test ./internal/utils/...
go test ./internal/service/message/...

# 运行测试并显示覆盖率
go test -cover ./...
```

### 测试覆盖

当前测试覆盖：
- ✅ 加密/解密功能
- ✅ 限流器（Telegram API 和 Guest 消息）
- ✅ 重试机制（各种错误场景）

## 📁 项目结构

```
go-telegram-forwarder-bot/
├── cmd/
│   └── bot/
│       └── main.go                 # 应用入口
├── internal/
│   ├── bot/                        # Bot 实例管理
│   │   ├── manager_bot.go          # ManagerBot 实现
│   │   ├── forwarder_bot.go        # ForwarderBot 实现
│   │   └── manager.go              # BotManager：动态管理 ForwarderBot 生命周期
│   ├── config/                     # 配置管理
│   │   ├── config.go               # 配置结构
│   │   └── loader.go               # 配置加载
│   ├── database/                   # 数据库层
│   │   ├── connection.go           # 数据库连接
│   │   ├── migration.go            # 数据库迁移
│   │   └── redis.go                # Redis 连接
│   ├── models/                     # 数据模型（9个）
│   │   ├── user.go
│   │   ├── forwarder_bot.go
│   │   ├── recipient.go
│   │   ├── guest.go
│   │   ├── blacklist.go
│   │   ├── blacklist_approval_message.go  # 审批消息映射
│   │   ├── bot_admin.go
│   │   ├── message_mapping.go
│   │   └── audit_log.go
│   ├── repository/                 # 数据访问层（9个）
│   │   └── *_repo.go
│   ├── service/                    # 业务逻辑层
│   │   ├── manager_bot/            # ManagerBot 服务
│   │   ├── forwarder_bot/          # ForwarderBot 服务
│   │   ├── message/                # 消息处理
│   │   │   ├── forwarder.go        # 消息转发
│   │   │   ├── rate_limiter.go     # 限流
│   │   │   └── retry.go            # 重试
│   │   ├── blacklist/              # 黑名单服务
│   │   ├── statistics/             # 统计服务
│   │   ├── adfilter/               # LLM 广告分类器（Judge 接口 + Anthropic/OpenAI 实现 + 时间窗 Batcher）
│   │   ├── error_notifier.go       # 错误通知
│   │   └── group_monitor.go        # 群组监控
│   ├── logger/                     # 日志封装
│   └── utils/                      # 工具函数
│       ├── encryption.go           # Token 加密
│       ├── proxy.go                # Proxy 工具
│       └── markdown.go             # Markdown 转义工具
├── configs/                        # 配置文件
│   └── config.yaml.example
└── go.mod                          # Go 模块定义
```

## 🔒 安全特性

1. **Token 加密**：Bot Token 使用 AES-256-GCM 加密存储
2. **权限控制**：多级权限体系，操作需授权，权限检查贯穿所有命令和回调
3. **审计日志**：关键操作永久记录
4. **错误通知**：关键错误自动通知 Superuser
5. **限流保护**：防止 API 滥用和消息轰炸
6. **Markdown 安全**：自动转义用户输入，防止 Markdown 注入和格式错误
7. **输入验证**：所有用户输入都经过验证和清理
8. **消息映射安全**：通过消息映射准确识别用户，防止误操作
9. **黑名单逻辑**：正确处理 ban/unban 组合，确保状态准确
10. **广告拦截**：可配置的广告拦截功能，自动拦截包含 @用户名、链接、按钮或通过其他 Bot 发送的消息，防止广告骚扰
11. **LLM 广告拦截**：可选的二级语义广告过滤，仅 Superuser 可针对单个 ForwarderBot 开启；拦截命中（正文逐消息、profile-bait 逐批次）与开关变更写入审计日志

## 🐛 故障排除

### 常见问题

#### 1. 无法解密 Token
**问题**：启动时提示无法解密 Token。

**解决方案**：
- 确保配置文件中 `encryption_key` 与创建 Bot 时使用的密钥一致
- 如果密钥丢失，需要重新添加所有 ForwarderBot

#### 2. Redis 连接失败
**问题**：Redis 连接失败。

**解决方案**：
- 检查 Redis 服务是否运行
- 检查配置中的 Redis 地址和密码
- 如果不需要 Redis，可以设置 `redis.enabled: false`

#### 3. 消息转发失败
**问题**：消息转发失败，收到失败通知。

**可能原因**：
- Bot 被 Recipient 阻止
- 群组已删除或 Bot 被移除
- 网络问题

**解决方案**：
- 检查 Bot 是否被阻止
- 检查群组状态
- 系统会自动检测并清理无效的 Recipient

#### 4. 限流问题
**问题**：消息发送被限流。

**解决方案**：
- 检查配置中的限流设置
- 对于 Guest 消息限流，系统会延迟发送
- Telegram API 限流会等待后重试

#### 5. Proxy 连接失败
**问题**：配置了代理但无法连接 Telegram API。

**可能原因**：
- 代理地址配置错误
- 代理服务未运行
- 代理认证信息错误
- 代理不支持 HTTPS 连接

**解决方案**：
- 检查代理服务是否正常运行
- 验证代理地址和端口是否正确
- 如果使用认证，检查用户名和密码
- 尝试使用 `curl` 测试代理连接：
  ```bash
  curl -x http://127.0.0.1:7890 https://api.telegram.org
  ```
- 查看日志中的 proxy 相关错误信息

#### 6. Guest 回复找不到消息
**问题**：Guest 回复消息时提示找不到对应的消息。

**可能原因：**
- 消息映射记录不完整
- 回复的消息已被删除

**解决方案：**
- 系统会自动记录所有消息映射，包括 bot 发送给 guest 的消息 ID
- 如果问题持续，检查数据库中的 `message_mappings` 表
- 确保系统正常运行，不要手动删除消息映射记录

#### 7. 黑名单状态不正确
**问题**：用户被 ban 后 unban，但状态显示不正确。

**解决方案：**
- 系统已优化黑名单逻辑，正确处理 ban/unban 组合
- 如果遇到问题，检查数据库中的 `blacklists` 表记录
- 系统会查找最新的 approved unban 和 active ban 来判断当前状态

#### 8. 广告拦截功能
**问题**：如何启用或禁用广告拦截功能？

**配置方式：**
在配置文件中设置 `ad_filter.enabled: true` 即可启用广告拦截。

**拦截规则：**
- 拦截包含 `@用户名` 的消息（mention 或 text_mention 类型的 Entity）
  - 支持纯文字消息（检查 `Entities`）和媒体消息的说明文字（检查 `CaptionEntities`）
- 拦截包含链接的消息（url 或 text_link 类型的 Entity）
  - 支持纯文字消息（检查 `Entities`）和媒体消息的说明文字（检查 `CaptionEntities`）
- 拦截包含按钮的消息（ReplyMarkup，包括内联键盘按钮和回复键盘）
- 拦截通过其他 Bot 发送的消息（ViaBot）
- 拦截外部回复消息的引用内容（ExternalReply + Quote）
  - 当消息回复来自其他聊天或论坛主题的消息时（ExternalReply 存在）
  - 检查引用文本（Quote.Text）中是否包含 `@用户名` 或链接
  - 优先检查 `Quote.Entities`，如果没有则使用正则表达式精确匹配

**注意事项：**
- 广告拦截对 Guest 发送的普通消息和 Guest 回复消息都生效；Recipient 的回复不受影响
- 命令（以 `/` 开头）不受广告拦截影响
- 系统消息会被系统消息过滤器处理，不会触发广告拦截
- 被拦截的消息会向发送者发送通知，说明拦截原因
- 支持检测纯文字消息和带说明的媒体消息（图片、视频等）
- 对于外部回复消息（ExternalReply），会检查引用文本（Quote.Text）中的广告内容
- 广告检测优先使用 Telegram 的 Entity 系统（更准确），如果没有 Entity 则使用正则表达式精确匹配
- 正则表达式匹配避免误判（如邮箱地址中的 `@` 不会被识别为用户名）

**禁用广告拦截：**
设置 `ad_filter.enabled: false` 或删除该配置项（默认为 false）。

#### 9. LLM 广告拦截

**问题**：纯文本广告（VPN、虚拟货币、频道买卖等）绕过了规则拦截怎么办？

**解决方案：**
启用可选的 LLM 二级过滤——在 `config.yaml` 配置 `llm_ad_filter` 块（provider/api_key/model），再由 **Superuser** 在 ManagerBot 的 `/manage → 选 Bot → Enable LLM Ad Filter` 中针对具体 ForwarderBot 开启。详见上文「LLM 广告拦截（可选二级过滤）」一节。

**常见疑问：**
- **开关在哪？** 只有 Superuser 能在 `/manage` 进入某个 Bot 的详情页看到开关，Manager / Admin 看不到也无法调用。
- **为什么消息延迟几秒才到？** 启用 LLM 拦截的 Bot 会按 `batch_window_seconds`（默认 5 秒）合并同一 Guest 的消息再统一判断：批内消息等待固定窗口（由首条消息启动）+ 正文 LLM 判定耗时（+ 触发资料检查时的资料检查耗时），这是接入 LLM 的固有代价；后续消息加入同一批次，不各自再等满一个窗口。想降低延迟可调小该值，但抓拆分广告的能力会下降。
- **LLM 服务挂了会怎样？** fail-open——超时或报错时消息按正常转发，不会因为 LLM 故障误伤正常用户，只在日志里记 warning。
- **配了 key 但所有 Bot 都没拦？** 检查是否已由 Superuser 对目标 Bot 打开开关（默认全部关闭）；全局配了 `llm_ad_filter` 不等于自动生效。
- **想换更便宜的模型？** Anthropic 用 `claude-haiku-4-5-20251001`，或用 `provider: openai` 接自建/第三方 OpenAI 兼容端点（vLLM、ollama 等）。
- **怎么复盘判定？** 查 `audit_logs` 表：`llm_ad_blocked` 是正文拦截记录（含原因与截断文本，逐消息）；`profile_bait_observed` / `profile_bait_blocked` 是资料命中记录（逐批次）；`llm_ad_filter_toggle` 是开关变更记录。正文 NORMAL 不产生正文拦截审计，但后续资料 AD 仍会产生资料审计；只有正文与资料均未命中 AD，才没有这类拦截/命中审计记录——评估漏判要在观察期人工抽样已转发的问候消息。
- **有人只发"你好"钓人，资料里全是广告怎么办？** 由运维配置全局 `llm_ad_filter.profile_bait.mode`：`observe` 先在授权测试实例上观察命中（写 `profile_bait_observed` 审计）并人工抽样已转发消息评估漏判，确认后再切 `block` 拦截（写 `profile_bait_blocked`）。默认 `off`。详见「Profile-bait 资料广告检查」一节。
- **profile_bait 会拦正常用户吗？** 只对私聊纯问候批次生效；判定需要资料中有显式推广证据（仅链接/@用户名/职业描述不够），有实质讨论内容的消息不会仅因资料被拦；资料检查整体不可用时 fail-open。但 Bio 查询失败本身不清空判定——有效昵称仍可能单独构成证据。
- **Guest 回复也会被 LLM 审查吗？** 会——Guest 回复与普通消息走同一套规则 / LLM 审查（`profile_bait.mode: off` 时也一样）；Recipient 的回复不受影响。

**禁用 LLM 广告拦截：**
删除或留空 `llm_ad_filter` 块（`provider`/`api_key`/`model` 都为空）即全局禁用；或保留全局配置、仅由 Superuser 关闭单个 Bot 的开关。仅关闭资料检查则设 `profile_bait.mode: "off"`（默认）。

## 📝 开发指南

### 代码规范

- 遵循 Go 官方代码规范
- 使用 `gofmt` 格式化代码
- 使用有意义的变量和函数名
- 添加必要的注释

### 添加新功能

1. 在相应的 `service` 包中添加业务逻辑
2. 在 `repository` 包中添加数据访问方法
3. 在 `models` 包中添加数据模型（如需要）
4. 更新配置结构（如需要）
5. 添加单元测试

### 数据库迁移

数据库迁移使用 GORM 的 `AutoMigrate`，在应用启动时自动执行。

**注意**：生产环境建议先备份数据库。

## 🚢 部署

### 单实例部署

项目设计为单实例部署，ManagerBot 和所有 ForwarderBot 运行在同一进程中。

### 动态 Bot 管理

系统支持运行时动态管理 ForwarderBot：
- **添加 Bot**：通过 `/addbot` 命令添加后，Bot 会立即启动，无需重启应用
- **删除 Bot**：通过管理界面删除 Bot 后，Bot 会立即停止并清理资源
- **自动恢复**：应用重启后会自动加载并启动所有已注册的 ForwarderBot

### 部署步骤

1. **构建二进制文件**
```bash
go build -o bot ./cmd/bot
```

2. **准备配置文件**
```bash
cp configs/config.yaml.example configs/config.yaml
# 编辑配置文件
```

3. **运行**
```bash
./bot
```

### 使用 systemd（Linux）

创建 `/etc/systemd/system/telegram-forwarder-bot.service`：

```ini
[Unit]
Description=Telegram Forwarder Bot
After=network.target

[Service]
Type=simple
User=your-user
WorkingDirectory=/path/to/go-telegram-forwarder-bot
ExecStart=/path/to/go-telegram-forwarder-bot/bot
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

启动服务：
```bash
sudo systemctl enable telegram-forwarder-bot
sudo systemctl start telegram-forwarder-bot
```

## 📊 监控和日志

### 日志级别

- **development**：DEBUG 级别，记录所有操作细节
- **production**：INFO 级别

### 日志输出模式

支持三种输出模式：
- **stdout**：仅输出到控制台（默认）
- **file**：仅输出到文件
- **both**：同时输出到控制台和文件

**使用场景：**
- `stdout`：开发环境，方便查看日志
- `file`：生产环境，节省控制台输出
- `both`：生产环境，既需要查看实时日志，又需要持久化存储

### 日志内容

系统提供详细的 debug 级别日志，包括：
- 所有消息接收、转发、发送操作
- 命令执行和参数
- Callback 处理和执行结果
- 错误和重试信息
- 数据库操作
- Bot 启动和停止事件

### 关键错误通知

以下错误会自动通知 Superuser：
- 数据库连接失败
- Bot Token 失效（401 错误）
- Redis 连接失败（如果启用）
- 系统级错误（panic）

通知防抖：同一错误类型 1 小时内最多通知一次。

## 🤝 贡献

欢迎提交 Issue 和 Pull Request！

## 📄 许可证

MIT License

## 🙏 致谢

- [gotgbot](https://github.com/PaulSonOfLars/gotgbot) - Telegram Bot API 客户端
- [GORM](https://gorm.io/) - Go ORM
- [Viper](https://github.com/spf13/viper) - 配置管理
- [Zap](https://github.com/uber-go/zap) - 结构化日志

---

**注意**：本项目仅供学习和研究使用。使用 Telegram Bot API 时请遵守 Telegram 的服务条款。
