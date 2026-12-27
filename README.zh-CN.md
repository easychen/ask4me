# Ask4Me

> [English](README.md) | 中文



https://github.com/user-attachments/assets/9258e5f1-4d00-4c76-8637-8fff220c14dc



Ask4Me 是一个自建的小服务：你通过 API 发起一个“请求”，服务端把交互链接推送到你的通知渠道（Server酱 / Apprise）。你在手机或浏览器里点开链接，按按钮或输入文字提交后，发起请求的那条 HTTP 长连接会拿到最终结果（JSON 或 SSE）。

从概念上说，这是一种 Human-in-the-Loop：这可能是你能自建的最简单的 Human-in-the-Loop 方案之一。

## 一个请求示例（curl）

请提供 `mcd` 或 `jsonforms.schema` 其中之一。不加任何交互控件虽然也能收到通知，但用户没有任何可提交的部分（没按钮/没输入框），因此也就拿不到有意义的数据。

```bash
curl -sS --max-time 120 \
  -X POST 'http://localhost:8080/v1/ask' \
  -H 'Authorization: Bearer change-me' \
  -H 'Content-Type: application/json' \
  -d '{"title":"Ask4Me Demo","body":"请点一个按钮回复。","mcd":":::buttons\n- [OK](ok)\n- [Later](later)\n:::"}'
```

你会收到一条带交互链接的通知。点开链接并点一下按钮后，这条 curl 请求会返回：

```json
{
  "request_id": "req_xxx",
  "last_event_type": "user.submitted",
  "data": { "action": "ok", "text": "" },
  "last_event_id": "evt_xxx"
}
```

本仓库包含：

- Go 版 server（二进制名：`ask4me`）
- JavaScript SDK：`ask4me-sdk`（目录：`sdk-js/`）
- JavaScript CLI：`ask4me-cli`（目录：`packages/cli/`）
- Node 封装的 server 启动器：`ask4me-server`（目录：`packages/server/`，用于下载/启动二进制）

## 多平台二进制

推荐从 GitHub Releases 下载对应平台的二进制（由 GoReleaser 产出），或使用 `ask4me-server` 自动下载并启动。

## 启动 Server

### 1) 准备配置（.env）

复制一份示例配置：

```bash
cp .env.example .env
```

至少需要：

- `ASK4ME_BASE_URL`：外部可访问的 base URL，用于拼接交互链接（会发到通知里）
- `ASK4ME_API_KEY`：API 鉴权 key（单用户模式必填；开启 `multi_user.enabled` 后会被忽略，旧 key 要写进 `multi_user.auth.keys`；见下文“多用户 / 试用模式”）
- 通知渠道二选一（否则请求会很快以 `notify.failed` 结束）：
  - `ASK4ME_SERVERCHAN_SENDKEY`（支持 Server酱 Max `scx-...`、Server酱³ `sctp...`、Server酱 Turbo `SCT...`）
  - 或 `ASK4ME_APPRISE_URLS`
- `ASK4ME_TERMINAL_CACHE_SECONDS`：终态结果的内存缓存时间（秒）。当客户端 nonStream/SSE 长连接中途断开时，可在这段时间内用同一个 `request_id` 再请求一次拿到终态结果；也用于 SSE 订阅者退出后的短期回查。

### 2) 启动

推荐使用 `ask4me-server` 自动下载/启动：

```bash
npm install -g ask4me-server
ask4me-server --config ./.env
```

或直接运行已下载/已编译的 `ask4me`：

```bash
./ask4me -config ./.env
```

启动后默认监听 `:8080`（可用 `ASK4ME_LISTEN_ADDR` 修改）。

### 3) Docker（amd64 / arm64）

每次发布 Release 时会自动构建并推送到 Docker Hub 和 GHCR：

```bash
# Docker Hub
docker pull easychen/ask4me:latest

# GitHub Container Registry
docker pull ghcr.io/easychen/ask4me:latest
```

自己构建极简镜像（`scratch`，无 shell，只留静态二进制 + CA + zoneinfo）：

```bash
docker build --target slim -t ask4me:slim .
```

使用 env 文件启动：

```bash
docker run -d \
  --name ask4me \
  -p 8080:8080 \
  -v $(pwd)/ask4me.db:/data/ask4me.db \
  --env-file .env \
  easychen/ask4me:latest
```

或直接传入环境变量：

```bash
docker run -d \
  --name ask4me \
  -p 8080:8080 \
  -v $(pwd)/ask4me.db:/data/ask4me.db \
  -e ASK4ME_BASE_URL=https://your-domain.com \
  -e ASK4ME_API_KEY=your-key \
  -e ASK4ME_SERVERCHAN_SENDKEY=your-sendkey \
  easychen/ask4me:latest
```

SQLite 数据库存放在容器内的 `/data/ask4me.db`，挂载宿主机目录可在重启后保留数据。

Ubuntu 部署教程（Docker Compose + Caddy 自动 HTTPS，标准镜像和 `scratch` 极简镜像）：[docs/ubuntu-deploy.md](docs/ubuntu-deploy.md)。

多架构 GHCR 镜像的 Compose 示例：[docs/docker-compose.ghcr.yml](docs/docker-compose.ghcr.yml)。

## 多用户 / 试用模式（默认关闭）

默认仍是单用户：一个全局 `api_key` + 一套全局通知渠道。把 `multi_user.enabled` 设为 `true` 后，服务变成一个**无账号的多租户模式**：每个 API key 就是一个租户，key 只用来做请求隔离和配额，不需要注册/登录。

### 1) 配置

```yaml
multi_user:
  enabled: true
  auth:
    mode: allowlist          # allowlist | open
    # allowlist：管理员在配置里列 key
    keys:
      - key: "a4m_replace_me_123456"
        name: "alice"
        requests_per_day: 500
        max_pending: 10
    # open：用户自助生成，key 必须以 a4m_<invite>_<random> 开头
    invite_codes: ["trial2026"]
  defaults:
    requests_per_day: 200
    max_pending: 5
    max_expires_in_seconds: 86400
  limits:
    per_ip_requests_per_hour: 60
    per_ip_new_keys_per_day: 10
    global_requests_per_day: 5000
    trust_proxy: false       # 在反向代理后面且已正确覆盖 XFF 时才开
  allowed_apprise_schemes: ["schan","tgram","discord","slack","ntfy","gotify"]
```

- `allowlist`：只有配置里列出的 key 能用；多用户模式下 `api_key` **不再自动生效**。
- `open`：allowlist 的 key 仍可用；另外接受 `a4m_<invite>_<random>`，`invite` 必须在 `invite_codes` 里，`random` 至少 16 位。删掉某个 invite 就能整批停用。
- `enabled: false` 时完全保持原来的单用户行为，`api_key` 仍必填。
- 多用户下 `api_key` 会被忽略；要保留旧 key，把它显式加进 `multi_user.auth.keys`。多用户下没有 owner 的旧请求默认不可通过 API 读取，会自然过期。

**升级兼容**：旧版单用户配置不需要改。不写 `multi_user` 或 `enabled: false` 时，`api_key`、全局通知渠道、`?key=`、无渠道时的 `notify.failed` 行为都与原来一致；只有显式开启 `multi_user` 才进入新规则。开启时如果还留着旧 `api_key`：`open` 模式会打印 warning，`allowlist` 模式会直接报配置错误（因为没有 `auth.keys`），按提示把它加到 `auth.keys` 即可。

生成一个 `open` 模式的自助 key：

```bash
printf 'a4m_%s_%s\n' 'trial2026' "$(openssl rand -hex 16)"
```

### 2) 通知渠道随请求传

多用户下所有 key **必须**带 `notify`；全局 `serverchan_sendkey` / `apprise_urls` 只在单用户模式生效，避免任何用户往运营者自己的手机推送。每次请求带 `notify`：

```bash
curl -sS --max-time 120 -X POST 'https://your-domain.com/v1/ask' \
  -H 'Authorization: Bearer a4m_trial2026_xxxxxxxxxxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{
    "title": "Approve deploy",
    "body": "Please confirm.",
    "notify": { "serverchan_sendkey": "scx-..." },
    "mcd": ":::buttons\n- [OK](ok)\n- [Later](later)\n:::"
  }'
```

- `notify.serverchan_sendkey` 或 `notify.apprise_urls` 二选一；也可以同时传，优先 ServerChan。
- 通知凭据只在本次请求的内存里使用，不写数据库、不进事件；多用户下 `notify.failed` / `notify.sent` 也会脱敏。
- 多用户下 API key 只从 `Authorization` header 读，`?key=` 会被拒绝，避免 URL 日志泄漏。
- 多用户下没有 `notify` 的请求会在创建前返回 `400`；单用户模式没有渠道仍然走 `notify.failed`。

### 3) 配额

- 每个 key：`requests_per_day`、`max_pending`
- 每个 IP：`per_ip_requests_per_hour`、`per_ip_new_keys_per_day`
- 全局：`global_requests_per_day`
- `expires_in_seconds` 会被 clamp 到 `max_expires_in_seconds`
- 超限返回 `429` + `Retry-After` + JSON `{"error":"quota_exceeded",...}`

注意：`open` 模式下 per-key 配额可以被“换一个新 key”绕过，真正兜底的是每 IP / 全局限制。公网试用建议再加一层 Cloudflare 或网关限流。

### 4) 请求隔离

多用户下 `requests` 表会记录 `api_key_hash`，所有 `request_id` 续接、SSE replay 都会校验 owner；用别的 key 查同一个 `request_id` 会得到 `404`，不会读到别人的答案。迁移前没有 owner 的旧请求默认读不到，会自然过期。

### 5) 环境变量

`ASK4ME_MULTI_USER_ENABLED`、`ASK4ME_MULTI_USER_MODE`、`ASK4ME_MULTI_USER_KEYS`、`ASK4ME_MULTI_USER_INVITE_CODES`、`ASK4ME_MULTI_USER_REQUESTS_PER_DAY`、`ASK4ME_MULTI_USER_MAX_PENDING`、`ASK4ME_MULTI_USER_MAX_EXPIRES_IN_SECONDS`、`ASK4ME_MULTI_USER_PER_IP_REQUESTS_PER_HOUR`、`ASK4ME_MULTI_USER_PER_IP_NEW_KEYS_PER_DAY`、`ASK4ME_MULTI_USER_GLOBAL_REQUESTS_PER_DAY`、`ASK4ME_MULTI_USER_TRUST_PROXY`、`ASK4ME_ALLOWED_APPRISE_SCHEMES`。

> E2EE（端到端加密）是下一阶段，当前版本尚未实现；配置里暂时没有 `e2ee` 段。

## 端到端加密（E2EE，默认关闭）

E2EE 开启后，发起方在 SDK/CLI 里用口令加密，服务端只存密文；回答也在浏览器里加密，发起方收到后解密。服务端不接触密码，也不做加解密。完整格式、威胁模型和测试向量见 [E2EE.md](E2EE.md)。

### 配置

```yaml
e2ee:
  enabled: true
  kdf_iterations: 310000
  encrypt_answers_default: true
```

- `enabled: true` 只是允许这台服务器使用 E2EE，**不强制**任何请求；每个请求自己带 `e2ee.enabled: true` 才加密，其他请求照常明文工作。
- 同一个多用户实例上可以混用：愿意加密的用户加密，不愿意的用户不加密。
- 必须 HTTPS（`http://localhost` / `127.0.0.1` 仅供开发）。
- 默认关闭；服务端关闭时带 `e2ee` 的请求会返回 `400`。

### 请求形态

```json
{
  "title": "enc:v1:...",
  "body": "enc:v1:...",
  "jsonforms": {
    "schema": { "type": "object", "properties": { "name": { "type": "string", "title": "enc:v1:..." } } },
    "data": "enc:v1:..."
  },
  "e2ee": {
    "enabled": true,
    "salt": "base64url-16B",
    "iterations": 310000,
    "answers": true
  },
  "notify": { "serverchan_sendkey": "SCT..." }
}
```

- 结构（`schema` / `uischema` / MCD 块）保持明文，所以 JSON Forms 还能正常渲染。
- 正文、标题、表单展示文本、初始 `data`、回答是密文。
- 按钮 `action`、MCD 的 value 仍是明文（ServerChan Action Link 也依赖它）。
- 通知里只显示“加密消息 + 链接”，不会带正文。

### SDK / CLI

```js
const { result } = await ask({
  endpoint: "https://your-domain.com/v1/ask",
  apiKey: "a4m_...",
  e2ee: { password: "shared-out-of-band" },
  payload: {
    title: "审批",
    body: "请确认发布",
    notify: { serverchan_sendkey: "SCT..." }
  }
});
// result.data.text / result.data.payload 已由 SDK 解密
```

```bash
ASK4ME_E2EE_PASSWORD='...' ask4me-cli -h https://your-domain.com -k a4m_... \
  --title '审批' --body '请确认发布' --notify-sendkey 'SCT...'
```

- 口令必须**另行**告知回答者，不要和通知链接放在同一条消息里；否则加密没有意义。
- 服务端不保存口令，忘记后无法找回。
- 页面 JS 由服务端提供，服务端被攻破后可以替换 JS 窃取口令；E2EE 防的是数据库/备份/推送链路/日志，不是恶意服务端。元数据（谁、何时、多大、哪个渠道）仍然可见。

## 最简单用法：nonStream 模式 + 裸请求（curl）

nonStream 是默认模式：不带 `stream=true` 时，`/v1/ask` 会一直阻塞，直到用户在网页端提交或请求过期，然后一次性返回 JSON。

### 1) POST 裸请求（推荐）

```bash
curl -sS --max-time 120 \
  -X POST 'http://localhost:8080/v1/ask' \
  -H 'Authorization: Bearer change-me' \
  -H 'Content-Type: application/json' \
  -d '{"title":"Ask4Me Demo","body":"请点一个按钮回复。","mcd":":::buttons\n- [OK](ok)\n- [Later](later)\n:::"}'
```

说明：

- 请提供 `mcd` 或 `jsonforms.schema`。如果两者都没提供，服务端会降级成一个默认的 OK 按钮。
- `--max-time 120` 是一个示例值：避免你在终端里“无限等”。如果 120 秒内你还没点开通知并提交，curl 会超时退出；你可以用 `request_id` 重新发起“续接等待”（见下文）。
- nonStream 模式下，响应不会返回交互链接（interaction_url）；交互链接会通过通知渠道发到你手机/客户端。
- Server酱 Max 支持 **ActionMotion 动作按钮**（独占段落大按钮、`sccall://` / `scopen://` / `https://` 网页按钮化、`sc.style` / `sc.icon` / `sc.title`）。使用 Max SendKey（`scx-...`）并传 `serverchan_action_links=true` 或 `serverchan_action_motion=true` 时，会自动按 ActionMotion 规范渲染大按钮（底部的交互页面链接也会通过 `#sc.button=1` 按钮化，不破坏 `?k=` 参数）；老 Key 接管到 Max 时可显式传 `serverchan_action_motion=true` 启用。Server酱³（`sctp...`）仅传 `serverchan_action_links=true` 时继续保持原有 `sccallback://` 列表语法兼容。要求 `ASK4ME_BASE_URL` 为公网 `https`。

返回示例（终态后返回）：

```json
{
  "request_id": "req_xxx",
  "last_event_type": "user.submitted",
  "data": { "action": "ok", "text": "" },
  "last_event_id": "evt_xxx"
}
```

启用 Server酱 Max ActionMotion 动作按钮的示例（POST，支持 MCD 按钮属性 `style` / `icon` / `title`，以及附加 `action_motion` 数组）：

```bash
curl -sS --max-time 120 \
  -X POST 'https://your-domain.com/v1/ask' \
  -H 'Authorization: Bearer change-me' \
  -H 'Content-Type: application/json' \
  -d '{
    "title": "发布审批",
    "body": "确认将 v2.0 发布到生产环境？",
    "serverchan_action_motion": true,
    "mcd": ":::buttons\n- [批准发布](approve) style=\"primary\" icon=\"check\" title=\"确认批准发布？\"\n- [拒绝](reject) style=\"danger\" icon=\"zap\" title=\"确认拒绝？\"\n:::",
    "action_motion": [
      {
        "kind": "https",
        "label": "查看变更清单",
        "url": "https://example.com/releases/v2.0?sig=abc",
        "param_place": "hash",
        "style": "default",
        "icon": "globe"
      }
    ]
  }'
```

`action_motion` 支持全部三种协议：`sccall`（支持 `{{{sc:user_id}}}` / `{{{sc:user_name}}}` 占位符）、`scopen`（支持 `package` / `extras` / `fallback` / `market` / `action` / `component` / `flags`）与 `https`（支持 `param_place: "query" | "hash"`）。

### 1b) 使用 JSON Forms（schema 驱动表单）

`jsonforms` 仅支持 POST JSON（不支持通过 GET query 参数传入）。当提供 `jsonforms.schema` 时，交互页会渲染表单并忽略 `mcd`。

```bash
curl -sS --max-time 120 \
  -X POST 'http://localhost:8080/v1/ask' \
  -H 'Authorization: Bearer change-me' \
  -H 'Content-Type: application/json' \
  -d '{
    "title": "JSON Forms Demo",
    "body": "请填写表单。",
    "jsonforms": {
      "schema": {
        "type": "object",
        "properties": {
          "name": { "type": "string", "minLength": 1 },
          "age": { "type": "integer", "minimum": 0 }
        },
        "required": ["name"]
      },
      "uischema": {
        "type": "VerticalLayout",
        "elements": [
          { "type": "Control", "scope": "#/properties/name" },
          { "type": "Control", "scope": "#/properties/age" }
        ]
      },
      "data": { "age": 18 },
      "submit_label": "提交"
    },
    "expires_in_seconds": 600
  }'
```

当用户提交表单，终态事件 `user.submitted` 的 `data` 类似：

```json
{
  "action": "",
  "text": "",
  "payload": { "name": "Alice", "age": 18 }
}
```

`last_event_type` 可能的终态值：

- `user.submitted`：用户提交成功（按钮或输入）
- `request.expired`：到期未提交
- `notify.failed`：通知发送失败（通常是没配置通知渠道或渠道异常）

### 1c) JSON Forms 扩展用法（折叠 / 长文本 / Markdown）

除了 JSON Forms 内置的 `Control` / `Group` / `VerticalLayout` / `Label` 等元素，Ask4Me 额外内置了三个自定义渲染器，**全部通过 `options` 字段触发**，不引入非标准的 `type`，所以 UI schema 仍然是合法的 JSON Forms。未命中触发条件时，行为会回落到 vanilla 默认渲染器。

**1. 可折叠分组（Collapsible Group）** —— 把若干表单项打包到一个折叠区，默认收起。适合"高级设置"或想让长表单更紧凑的场景。

```json
{
  "type": "Group",
  "label": "高级设置",
  "options": { "collapsible": true, "defaultOpen": false, "maxHeight": 320 },
  "elements": [
    { "type": "Control", "scope": "#/properties/foo" },
    { "type": "Control", "scope": "#/properties/bar" }
  ]
}
```

- `collapsible: true` → 用原生 `<details><summary>` 渲染，`label` 作为标题
- `defaultOpen`（默认 `false`） → 初始是否展开
- `maxHeight`（数字或 CSS 字符串） → 内容区最大高度，超出自动滚动

**2. 静态长文本说明（Long Label）** —— 不绑定数据字段，仅展示一段长说明 / 须知 / 协议。可以加 `maxHeight` 滚动，也可以用 `collapsible` 默认收起。

```json
// 仅滚动
{
  "type": "Label",
  "text": "<这里是一段很长的说明>",
  "options": { "maxHeight": 240 }
}

// 默认收起，点击展开
{
  "type": "Label",
  "text": "<这里是一段很长的说明>",
  "options": {
    "collapsible": true,
    "defaultOpen": false,
    "summary": "查看完整说明",
    "maxHeight": 280
  }
}
```

- `summary`（可选） → 折叠时始终可见的标题文字。不填则回落为 `"详情"`。
- `markdown: true` → 把 `text` 当 Markdown 渲染（GFM：标题 / 列表 / 表格 / 代码块 / 链接 / 图片 / 引用）。结果经 DOMPurify 净化，`<script>`、事件属性、`javascript:` 协议都会被剥离。该选项单独存在也能触发本渲染器（无需 `collapsible` 或 `maxHeight`）。

**3. 绑定数据的只读长文本（Read-only Block）** —— 把一个字符串字段渲染为不可编辑的滚动块（例如服务端生成的长描述需要回显给用户审阅）。通过 `readonlyBlock: true` 显式开启。

```json
{
  "type": "Control",
  "scope": "#/properties/description",
  "label": "系统说明",
  "options": {
    "readonlyBlock": true,
    "collapsible": true,
    "defaultOpen": false,
    "maxHeight": 200
  }
}
```

- 不传 `readonlyBlock: true` 时不会触发，照旧走默认 Control 渲染器。
- 折叠模式下，summary 标题默认用控件的 `label`；可用 `options.summary` 覆盖。
- `markdown: true` → 把绑定字段的字符串当 Markdown 渲染（解析与净化同 Long Label）。

**Markdown 示例** —— 把发布说明（含图片 / 列表 / 链接）作为 Markdown 展示：

```json
{
  "type": "Label",
  "text": "## 发布 v1.4.0\n\n- 新增 **可折叠** 表单分组\n- 修复 [issue 42](https://example.com/issues/42)\n\n![logo](https://example.com/logo.png)",
  "options": { "markdown": true, "maxHeight": 280 }
}
```

**组合示例** —— 顶部放一段折叠的长须知，下面是普通的提交表单：

```bash
curl -sS --max-time 120 \
  -X POST 'http://localhost:8080/v1/ask' \
  -H 'Authorization: Bearer change-me' \
  -H 'Content-Type: application/json' \
  -d '{
    "title": "确认发布",
    "jsonforms": {
      "schema": {
        "type": "object",
        "properties": {
          "approve": { "type": "boolean" },
          "comment": { "type": "string" }
        }
      },
      "uischema": {
        "type": "VerticalLayout",
        "elements": [
          {
            "type": "Label",
            "text": "本次操作将把 v1.4.0 发布到生产环境。\n\n变更日志: ...(很长)...",
            "options": { "collapsible": true, "summary": "查看变更日志", "maxHeight": 240 }
          },
          { "type": "Control", "scope": "#/properties/approve", "label": "我已确认并同意发布" },
          { "type": "Control", "scope": "#/properties/comment", "label": "备注" }
        ]
      },
      "submit_label": "确认发布"
    }
  }'
```

### 2) GET 裸请求（无 header 环境）

如果你所在环境不方便设置 `Authorization: Bearer ...` 头，可以用 GET 并在 URL 上带 `key`：

```bash
curl -sS --max-time 120 -G 'http://localhost:8080/v1/ask' \
  --data-urlencode 'key=change-me' \
  --data-urlencode 'title=Ask4Me Demo' \
  --data-urlencode 'body=请点一个按钮回复。' \
  --data-urlencode $'mcd=:::buttons\n- [OK](ok)\n- [Later](later)\n:::'
```

安全提示：URL 参数可能被代理/日志记录；能用 POST + Authorization 时优先用 POST。多用户模式下 `?key=` 会被拒绝，必须用 `Authorization` header。

### 3) 超时后续接等待（用 request_id）

当你用 `--max-time 40` 这类客户端超时后，可以用 `request_id` 续接等待：

```bash
curl -sS --max-time 40 -G 'http://localhost:8080/v1/ask' \
  --data-urlencode 'key=change-me' \
  --data-urlencode 'request_id=req_xxx'
```

### 4) 预先生成 request_id（推荐在“非交互环境”使用）

你可以自行生成一个 `request_id`（例如在任务队列里预先分配），然后让 server 复用这个 ID 创建请求。这样做有两个好处：

- 即使 nonStream 长连接中途断开，你也能用同一个 `request_id` 重新请求并取回终态结果
- 你可以把 `request_id` 当作外部系统里的幂等键/关联键使用

规则：

- `request_id` 必须以 `req_` 开头，且只包含小写字母、数字与下划线

示例（GET + 预生成 request_id）：

```bash
curl -sS --max-time 40 -G 'http://localhost:8080/v1/ask' \
  --data-urlencode 'key=change-me' \
  --data-urlencode 'request_id=req_myjob_20260131_0001' \
  --data-urlencode 'title=Ask4Me Demo' \
  --data-urlencode 'body=请回复确认。' \
  --data-urlencode $'mcd=:::buttons\n- [OK](ok)\n- [Later](later)\n:::'
```

## 参数一个一个加（nonStream）

下面用 GET 方式演示“逐步加参数”，并用 `--data-urlencode` 避免手写 URL encode。注意：GET 模式下可交互主要依赖 `mcd`（JSON Forms 仅支持 POST）。

### 1) 加 title

```bash
curl -sS --max-time 40 -G 'http://localhost:8080/v1/ask' \
  --data-urlencode 'key=change-me' \
  --data-urlencode 'title=Ask4Me Demo'
```

### 2) 加 body

```bash
curl -sS --max-time 40 -G 'http://localhost:8080/v1/ask' \
  --data-urlencode 'key=change-me' \
  --data-urlencode 'title=Ask4Me Demo' \
  --data-urlencode 'body=这是一条测试消息，请点一个按钮或输入一段话。'
```

### 3) 加 expires_in_seconds

```bash
curl -sS --max-time 40 -G 'http://localhost:8080/v1/ask' \
  --data-urlencode 'key=change-me' \
  --data-urlencode 'title=Ask4Me Demo' \
  --data-urlencode 'body=请在 10 分钟内回复。' \
  --data-urlencode 'expires_in_seconds=600'
```

### 4) 加 mcd（重点）

```bash
curl -sS --max-time 40 -G 'http://localhost:8080/v1/ask' \
  --data-urlencode 'key=change-me' \
  --data-urlencode 'title=Ask4Me Demo' \
  --data-urlencode 'body=请选择一个动作，或输入一段话。' \
  --data-urlencode 'expires_in_seconds=600' \
  --data-urlencode $'mcd=:::buttons\n- [OK](ok)\n- [Later](later)\n:::\n\n:::input name="note" label="补充说明" submit="提交"\n:::'
```

## MCD 语法（详细）

MCD 是“交互控件描述”。server 会把 `mcd` 存到数据库，并在交互页 `/r/<request_id>/?k=<token>` 里解析它，渲染按钮和输入框。

当前实现是“按行解析”，只识别两类结构，其它内容会被忽略（不会渲染成 Markdown）。

### 1) Buttons 块

语法：

```text
:::buttons
- [<label>](<value>)
- [<label2>](<value2>)
:::
```

规则：

- `label`：按钮显示文本
- `value`：按钮提交值，最终会出现在终态结果的 `data.action`
- 可选尾部属性（用于 Server酱 Max ActionMotion 与交互页样式）：`style="primary|default|danger"`、`icon="<lucide图标名>"`、`title="<确认弹窗标题，最多30字>"`
- 结束行必须是单独一行 `:::`

示例：

```text
:::buttons
- [OK](ok)
- [Later](later)
:::
```

当用户点击 `OK`，终态事件 `user.submitted` 的 `data` 类似：

```json
{ "action": "ok", "text": "" }
```

### 2) Input 行

语法：

```text
:::input name="<name>" label="<label>" submit="<submit>"
:::
```

规则：

- `label`：输入框上方的提示文本
- `submit`：提交按钮文本
- `name`：当前版本会被解析并保存，但提交时服务端仍固定使用 `data.text` 作为结果字段（`name` 预留给后续扩展，不会改变返回 JSON 的字段名）

示例：

```text
:::input name="note" label="补充说明" submit="提交"
:::
```

当用户提交输入，终态事件 `user.submitted` 的 `data` 类似：

```json
{ "action": "", "text": "用户输入的内容" }
```

### 3) 同时使用 buttons + input

你可以同时提供按钮与输入框：用户点按钮或输入文本都能完成一次提交；提交后页面会显示 “Submitted.”。

## SSE 备用模式（stream=true）

当你需要实时拿到 `request.created`（包含 interaction_url）以及后续事件流时，使用 SSE：

```bash
curl -N -sS \
  -X POST 'http://localhost:8080/v1/ask?stream=true' \
  -H 'Authorization: Bearer change-me' \
  -H 'Content-Type: application/json' \
  -d '{"title":"Ask4Me","body":"Please respond.","mcd":":::buttons\n- [OK](ok)\n:::"}'
```

SSE 输出格式：

- 每个事件一行 `data: <Event JSON>\n\n`
- 结束标记：`data: [DONE]\n\n`
- 响应头会带 `X-Ask4Me-Request-Id`

## JavaScript SDK（ask4me-sdk）

SDK 目前默认使用 SSE 模式（会自动加 `stream=true`），适合在程序里实时消费事件。

多用户模式下，把 `notify` 放进 `payload` 即可，SDK 会原样透传（key 仍通过 `apiKey` 走 Authorization header）。

安装：

```bash
npm i ask4me-sdk
```

使用示例：

```js
import { ask } from "ask4me-sdk";

const endpoint = "http://localhost:8080/v1/ask";
const apiKey = "change-me";

const { requestId, result } = await ask({
  endpoint,
  apiKey,
  payload: {
    title: "Ask4Me Demo",
    body: "请随便点一个按钮或回一段话。",
    mcd:
      ":::buttons\n" +
      "- [OK](ok)\n" +
      "- [Later](later)\n" +
      ":::\n\n" +
      ":::input name=\"note\" label=\"补充说明\" submit=\"提交\"\n" +
      ":::",
    expires_in_seconds: 600
  },
  onEvent: (ev) => {
    process.stdout.write(`${JSON.stringify(ev)}\n`);
  }
});

console.log("request_id:", requestId);
console.log("final:", result);
```

SDK 同时导出 ActionMotion 辅助函数（`buildActionHref` / `buildActionMarkdown` / `appendActionMarkdown`，也可通过 `ask4me-sdk/action-motion.js` 单独引入）：

```js
import { appendActionMarkdown } from "ask4me-sdk";

const body = appendActionMarkdown(
  "请确认部署",
  { kind: "https", label: "查看变更", url: "https://example.com/diff?sig=1", paramPlace: "hash", icon: "globe" },
  { kind: "scopen", label: "打开监控 App", package: "com.example.monitor", style: "default", icon: "external-link" }
);
```

## CLI（ask4me-cli）

安装：

```bash
npm i -g ask4me-cli
```

调用示例：

```bash
ask4me-cli -h http://localhost:8080 -k change-me --title 'Ask4Me' --body 'Please respond.'
```

多用户模式下把通知渠道一起传：

```bash
ask4me-cli -h https://your-domain.com -k a4m_trial2026_xxxxxxxxxxxxxxxx \
  --title '审批' --body '请确认发布' \
  --notify-sendkey 'scx-...' --action-motion
# 也支持 sctp... / SCT...，或可重复的 --apprise-url 'schan://...'
```

## 从源码编译（可选）

需要 Go **1.27.3+**（`go.mod` 已声明；Go 1.21+ 会自动下载对应 toolchain）。本仓库提供了 GoReleaser 配置（[.goreleaser.yaml](./.goreleaser.yaml)）。如果你只想手动交叉编译，也可以用：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/ask4me-linux-amd64 .
```

## Node Server 启动器（ask4me-server）

用于自动下载/启动 Go server 二进制，并协助生成配置文件。

安装：

```bash
npm i -g ask4me-server
```

启动（默认写入配置到 `~/.ask4me/.env`）：

```bash
ask4me-server
```

指定配置路径：

```bash
ask4me-server --config ./.env
```

后台运行：

```bash
ask4me-server -d
```

## 贡献

欢迎提交 Issue / PR。开发与贡献约定请见 [CONTRIBUTING.md](./CONTRIBUTING.md)。

## 安全

如发现安全问题，请按 [SECURITY.md](./SECURITY.md) 的方式私下报告。

## License

[MIT](./LICENSE)
