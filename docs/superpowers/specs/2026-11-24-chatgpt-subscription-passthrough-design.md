# ChatGPT 订阅后端（Codex 登录态）接入设计

- 日期：2026-11-24
- 状态：已实现（Phase 1，薄中继）
- 范围：单账号、自用；不含 OAuth 登录页、不含多账号轮换

## 1. 背景与目标

网关现有 provider 全部是 `OpenAICompat{BaseURL, APIKey}`，即"静态 Bearer key + OpenAI 兼容端点"。
本设计新增第三种形态：**用 Codex 的 ChatGPT 订阅登录态调用 Responses 后端**，
让 Codex 经由网关使用订阅额度，同时保留 deepseek/dashscope 作为付费 fallback。

目标（按优先级）：

1. Codex 能把 `wire_api = "responses"` 指向网关，请求最终打到 `chatgpt.com/backend-api/codex/responses`。
2. 订阅请求按 0 成本记账，且不被月度预算守卫拦截。
3. 订阅额度耗尽时给出明确错误，不静默回退到付费 provider。

非目标：多账号、网关自持 OAuth 刷新、把 chat/completions 翻译成 responses。

## 2. 协议事实（从本机 codex.exe 26.1117.4957 提取）

| 项 | 值 |
|---|---|
| 上游路径 | `https://chatgpt.com/backend-api/codex` + `/responses` |
| OAuth 端点 | `https://auth.openai.com/oauth/token`（`/oauth/revoke`） |
| client_id | `app_EMoamEEZ73f0CkXaXp7hrann` |
| 必需/关键头 | `Authorization: Bearer <access_token>`、`chatgpt-account-id`、`originator: codex_cli_rs`、`OpenAI-Beta` |
| 会话头 | `session_id`、`conversation_id` |
| 请求约束 | 只支持流式；`store` 必须为 false |

Codex 侧还支持 provider 级 `requires_openai_auth` / `http_headers` / `env_http_headers`，
但没有把它作为本方案的依赖——网关自己补齐头部，避免依赖客户端行为。

## 3. 架构

```
Codex (wire_api=responses)
  └─> POST /v1/responses            (Authorization: Bearer <GATEWAY_TOKEN>)
        └─ auth middleware
        └─ 预算守卫（订阅模型直接放行）
        └─ proxy.ResponsesWithFailover
              └─ chatGPTProvider
                    ├─ 补头：chatgpt-account-id / originator / OpenAI-Beta /
                    │        session_id / conversation_id
                    ├─ 改体：model 重写、stream=true、store=false
                    └─> POST https://chatgpt.com/backend-api/codex/responses
                          └─ SSE 原样回传；非流式则在网关内聚合成完整 JSON
```

新增/修改的单元：

- `internal/provider/chatgpt.go`：`chatGPTProvider`，实现 `Provider` + `ResponsesProvider`；
  `Chat`/`ChatStream` 返回 `ErrUnsupported`。
- `internal/provider/factory.go`：`New(cfg)` 按 `Kind` 分派。
- `internal/provider/provider.go`：`ErrUnsupported` 哨兵；`ResponsesRequest.SessionID/ConversationID`；
  `ResponsesChunk.Final`（终态 response 对象）。
- `internal/proxy/failover.go`：遇到 `ErrUnsupported` 跳过该 target 继续 failover。
- `internal/api/router.go`：provider 工厂化；订阅感知的记账与预算放行。
- `internal/api/responses.go`：透传 `session_id` / `conversation_id`。
- `internal/api/chat.go`：`ErrUnsupported` 映射为 400。
- `internal/api/router.go` 里 chat 闭包对订阅模型先行拒绝（早于 failover），避免被当成备选丢给付费 provider。

## 4. 关键行为

### 4.1 非流式聚合

上游只出 SSE。`Responses()` 内部调用 `ResponsesStream()` 并排空，取最后一个
`response.completed` / `response.incomplete` 事件里的 `response` 对象作为返回体，
usage 也取自该对象。`response.failed` 转成 error。

### 4.2 头部与账号 ID

`chatgpt-account-id` 优先用配置值；为空时解析 access token 的 JWT claim
（`https://api.openai.com/auth` → `chatgpt_account_id`，兼顶层同名 claim）。
解析失败则不发送该头（Codex 会自己带），不影响主流程。

### 4.3 记账与预算

- `ProviderConfig.Subscription = true` 的 provider，`recordUsage` 里 cost 记 0，token 照记。
- `subscriptionModel(model)` 为真时跳过 `budget.Evaluate`（既不降级也不拒绝）。
  理由：包月不按 token 计费，用月度花费去判断它必然误判。

### 4.4 错误语义

| 上游 | 处理 |
|---|---|
| 429 且 body 命中 `usage_limit_reached` / `quota` / `limit reached` | 不可重试，明确报错，不 failover |
| 其它 429 / 5xx | 保持原有可重试语义，可 failover 到备用 provider |
| 4xx 其它 | 原样透传上游 body（沿用 `writeResponsesError`） |

### 4.5 chat 接口的边界

`/v1/chat/completions` 指向订阅模型时，在进入 failover 之前就返回 400 `unsupported_endpoint`。
否则 `targetsForModel` 会把它当成"备选"丢给付费 provider（并换成那个 provider 自己的模型名），
等于既替用户花钱、又悄悄换了模型。

## 5. 配置

```dotenv
CHATGPT_ACCESS_TOKEN=      # 必填，启用开关
CHATGPT_ACCOUNT_ID=        # 可选，缺省从 JWT 解析
CHATGPT_BASE_URL=https://chatgpt.com/backend-api/codex
CHATGPT_MODEL=gpt-5-codex
CHATGPT_MODELS=            # 额外可路由模型，逗号分隔
CHATGPT_ORIGINATOR=        # 默认 codex_cli_rs
CHATGPT_BETA=              # 默认 responses=experimental
```

## 6. 测试

- `internal/provider/chatgpt_test.go`：头注入、body 改写（stream/store/model/未知字段保留）、
  JWT 账号解析、非流式聚合、流式帧透传、plan-limit 不可重试、chat 接口报 unsupported。
- `internal/proxy/failover_unsupported_test.go`：不支持 chat 的 target 被跳过。
- `internal/config/config_test.go`：token 缺失时不注册 provider；默认模型 + 额外模型顺序。
- `internal/api/subscription_test.go`：chat 命中订阅模型返回 400 且不落到付费 provider；
  订阅模型绕过预算拒绝；用量记 0 成本且不污染月度花费；plan limit 429 不切付费 provider。
- 全量 `go test ./...` 通过。

## 7. 风险

- **ToS**：把订阅额度经第三方网关复用，是否合规由使用者判断。
- **私有不稳定**：`backend-api/codex` 是内部接口，字段随 Codex 升级可能变化；
  provider 层已集中在单文件，改动面可控。
- **凭据**：access token 明文存于 `.env`，与其它 API key 同等对待；勿提交。
- **无自动刷新**：token 过期后需手工更新（Phase 2 再做刷新）。

## 8. 后续（未做）

1. 网关自持 OAuth（PKCE + 刷新 + SQLite 存 token），顺带解决过期问题。
2. `/v1/models` 的订阅模型元数据（context window / reasoning 支持）下发给 Codex。
3. 订阅用量与付费花费在看板上分列展示。
