# llm-gateway

一个用 Go 编写的 **LLM 统一网关**：提供 OpenAI 兼容的统一入口，把请求转发到多个大模型 provider，并附带成本可见性与预算护栏。

## 为什么做这个（动机）

我在多个项目里同时使用 DeepSeek、OpenAI、通义、智谱等大模型 API，实际痛点很集中：

1. **配置分散**：每个 provider 的 key、base_url、调用方式散落在各个项目里，改一处要动多处。
2. **成本不透明**：每次调用花了多少钱、用了多少 token，完全看不到。
3. **重复造轮子**：重试、超时、限流、故障切换，每个项目都要重写一遍。
4. **重复付费**：相同或相似的问题反复问，重复花钱。

于是我做了这个网关：**所有 AI 项目都指向它**——既能统一转发到任意 provider，又能看到成本、控制花费，并在主 provider 挂掉时自动切换。

## 功能特性

- **[Cockpit 自动切号](#cockpit-自动切号)**：Codex 始终连接同一个网关。当前 ChatGPT 账号额度用尽时，Cockpit 可切到池中其他可用账号，无需在客户端手动换号。
- **[调用 WorkBuddy 账号额度](#调用-workbuddy-账号额度)**：通过外部 WorkBuddy2API-Hub 接入，多个项目共用网关地址，由 Hub 选择账号并管理配额轮转。
- **OpenAI 兼容 API**：`POST /v1/chat/completions`（支持 SSE 流式）、`POST /v1/embeddings`、`GET /v1/models`。
- **Responses API 透传**：`POST /v1/responses` 支持非流式与 SSE 流式、工具调用和上游 4xx 原样透传；可直接作为 Codex 0.166 的 `wire_api = "responses"` 后端。
- **多 provider 转发与故障转移**：非流式请求遇到网络错误、超时、5xx 等可重试错误时，先在同一 provider 上按指数退避重试（默认共尝试 3 次），仍失败才尝试备用 provider。不可重试的错误直接返回。**网关不会把订阅请求转给普通付费 provider**。
- **流式故障转移与首帧保护**：SSE 请求在首帧超时（`STREAM_FIRST_FRAME_TIMEOUT`，默认 `30s`）或上游空回复时可切换到备用。首帧一旦转发，网关就不再重放请求，避免重复输出。流式熔断按**协议、provider 和模型**隔离，单个模型连续失败不影响同一上游的其他模型。
- **成本 / Token 落库**：每次调用写入 SQLite，可通过 `/v1/admin/usage` 查询历史用量与当月成本。
- **预算护栏**：当月花费接近上限时**降级**到便宜模型，超上限时**拒绝**（`429`）；降级只在存在**更便宜的、已配置的模型**时发生，否则保持原模型不变。
- **降本缓存**：精确缓存（request hash）+ 语义缓存（embedding 余弦相似度）；命中会写入用量记录（`cache_hit=true`）并按**原模型价格**计算 `saved_cost`，`/v1/admin/usage` 返回 `month_saved`。
- **分时计价与价格热更新**：价格表支持高峰/空闲两档价（按请求时刻、北京时间判定），并可从 `PRICING_URL` 指向的 JSON 启动时 + 定时热更新，无需重编译；不配置则用内置默认价。
- **可观测**：Prometheus `/metrics` + 极简用量看板页 `/`；流式请求的指标与用量按**实际服务的 provider / model** 归属，精确缓存命中记为 0 首帧耗时且不计上游尝试；`gateway_cache_hits_total{layer=exact|semantic|coalesced}` 分层统计缓存收益来源。
- **固定 token 鉴权**：防止网关裸奔，`Authorization: Bearer <GATEWAY_TOKEN>`。

## 架构

```
[上游: AI 应用 / OpenAI SDK / curl]
        │  OpenAI 兼容 REST + SSE
┌───────▼──────────────────────────────────────┐
│  API 层 (Gin)                                   │
│   POST /v1/chat/completions  (SSE)              │
│   GET  /v1/models                               │
│   GET  /v1/admin/usage  GET /metrics  /healthz  │
│   GET  /  (用量看板)                             │
│   中间件: 鉴权(固定 token) / RequestID / recover │
├───────────────────────────────────────────────┤
│  业务编排                                       │
│   缓存(精确→语义) → 预算(放行/降级/拒绝)         │
│   → 路由 + 故障转移 → 调用上游                   │
│   → 计量落库(SQLite) + 指标(Prometheus)          │
├───────────────────────────────────────────────┤
│  基础设施                                       │
│   Provider(OpenAI 兼容, stdlib net/http)        │
│   UsageRepo(modernc.org/sqlite)  Metrics        │
└───────────────────────────────────────────────┘
```

一次请求的数据流：**鉴权 → request_id → 精确缓存 → 语义缓存 → 预算校验 → 路由 → 调用(失败则重试/切换备用) → 输出 → 落库 + 打指标 + 写回缓存**。

目录结构：

```
llm-gateway/
  cmd/server/main.go        # 装配依赖 + 启动 HTTP
  internal/
    api/                    # Gin handler + 中间件 + 内嵌看板
    proxy/                  # 转发编排 + 故障转移
    provider/               # OpenAI 兼容适配 (接口 + 实现)
    cache/                  # 精确缓存 + 语义缓存
    budget/                 # 预算规则
    usage/                  # SQLite 记录 + 查询
    metrics/                # Prometheus 指标
    pricing/                # 模型单价表
    config/                 # 配置加载
  configs/.env.example      # 配置样例
  tests/                    # 集成测试
  Dockerfile
  docker-compose.yml
```

## 快速开始

### 最快上手（TL;DR）

```bash
cp configs/.env.example .env              # 填 DASHSCOPE_API_KEY 和自定义 GATEWAY_TOKEN
docker compose up --build                 # 启动网关，监听 :8080
pip install openai && python examples/python_openai_client.py   # 跑示例（先设 GATEWAY_TOKEN）
```

Windows 一键启动（读取 `.env` 的 `LISTEN_ADDR`、编译、后台启动，并打印免填 token 的看板链接）：

```powershell
.\start.cmd            # 或: powershell -ExecutionPolicy Bypass -File scripts\start.ps1
.\scripts\stop.ps1     # 停止
.\status.cmd           # 查看端口 / PID / 健康状态
```

登录自启 + 崩溃自动拉起（可选，计划任务，无需第三方工具）：

```powershell
powershell -ExecutionPolicy Bypass -File scripts\install-autostart.ps1              # 默认注册计划任务（需管理员）
powershell -ExecutionPolicy Bypass -File scripts\install-autostart.ps1 -StartupFolder  # 免管理员：写入用户启动文件夹
powershell -ExecutionPolicy Bypass -File scripts\uninstall-autostart.ps1
```

守护进程（`scripts\supervise.ps1`）的行为：

- 单实例锁：重复启动的守护进程会直接退出，不会出现两个守护抢着拉起网关。
- 日志：`bin\supervisor.log`，超过 1MB 自动轮转为 `bin\supervisor.log.old`。
- `start.ps1` 释放端口时只结束**本目录的** `bin\gateway.exe`，不会误杀 `go` / Docker 等进程；其它占用需显式加 `-Force`（会提示 Docker 转发风险）。

> 端口被占用时脚本会直接报出占用进程。若 `:8080` 被 Docker 转发占用（`/healthz` 也会返回 ok，容易误判），把 `.env` 的 `LISTEN_ADDR` 改成其它端口（如 `:8090`）并同步修改客户端 baseURL。
> 客户端（如 opencode）只在发送请求时才连接网关，**重启网关不需要重启客户端**；只有修改了客户端配置才需要重启客户端。
> 注意：若你的 AI 助手本身也走这个网关，重启网关会中断它正在进行的请求，先确认再操作。

### 1. 准备配置

```bash
cp configs/.env.example .env
```

编辑 `.env`，至少填入一个 provider 的 key，并把 `GATEWAY_TOKEN` 改成你自己的。默认示例走阿里云 DashScope（通义千问）的 OpenAI 兼容端点：

```dotenv
GATEWAY_TOKEN=change-me
DASHSCOPE_API_KEY=sk-xxxxxxxx
DASHSCOPE_BASE_URL=https://dashscope.aliyuncs.com/compatible-mode/v1
DASHSCOPE_MODEL=qwen-plus
DASHSCOPE_EMBED_MODEL=text-embedding-v3
```

如需 DeepSeek / OpenAI，另填 `DEEPSEEK_API_KEY` / `OPENAI_API_KEY` 即可（见 `configs/.env.example`）。

一个 provider 可以挂多个模型。用 `DASHSCOPE_MODELS` / `DEEPSEEK_MODELS` / `OPENAI_MODELS`（逗号分隔）追加，主模型自动包含。登记的模型会出现在 `/v1/models`。对于未登记的模型，`/v1/responses` 优先交给已挂载的订阅后端，未挂载时使用首个普通 provider 的默认模型。建议给不同上游登记不同的模型名。

```dotenv
DASHSCOPE_MODELS=deepseek-v4.1-flash,deepseek-v4.1-flash-1017
```

### 2. 用 Docker 一键启动

```bash
docker compose up --build
```

服务监听 `http://localhost:8080`。数据（SQLite）持久化在命名卷 `gateway_data` 中，容器内路径 `/app/data/gateway.db`。

> 构建时默认使用 `GOPROXY=https://goproxy.cn,direct`（便于国内网络拉取依赖）。若处于其它网络环境，可用环境变量覆盖：
> `GOPROXY=https://proxy.golang.org,direct docker compose build`。

### 3. 本地运行（不用 Docker）

```bash
go run ./cmd/server
```

配置全部来自环境变量（`GATEWAY_TOKEN`、`DB_PATH`、`*_API_KEY` 等）。启动时若当前工作目录存在 `.env`，会被自动加载；不存在则直接从 shell 环境读取。当前**不**支持 YAML 配置文件（`configs/config.yaml` 尚未实现）。

流式首帧超时：`STREAM_FIRST_FRAME_TIMEOUT`（默认 `30s`）。它约束从发起请求到收到首个可用 SSE 帧的整段等待（含建立连接、等待响应头和首帧），首帧到达后不再限制流的时长；设为非法值、`0` 或负数时回退到默认值。

数据保留：`RETENTION_DAYS`（默认 `0` = 永久保留）。设为正数时，网关启动时及之后每天清理早于该天数的用量记录，避免 SQLite 无限增长。文件库自动启用 WAL + `busy_timeout=5000`，看板读取不会阻塞写入（`:memory:` 测试库仍用单连接）。

## API 示例

### 非流式

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer change-me" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "qwen-plus",
    "messages": [{"role": "user", "content": "用一句话解释什么是网关"}]
  }'
```

### 流式（SSE）

```bash
curl -N http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer change-me" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "qwen-plus",
    "stream": true,
    "messages": [{"role": "user", "content": "写一个 Go 的 hello world"}]
  }'
```

请求体与响应体均与 OpenAI Chat Completions 兼容，因此可以直接把 OpenAI SDK 的 `base_url` 指向本网关。

### 其他端点

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/chat/completions` | 对话补全（`stream: true` 时走 SSE） |
| POST | `/v1/responses` | OpenAI Responses API 透传（支持流式与工具调用） |
| POST | `/v1/embeddings` | 文本向量化（`input` 可以是字符串或字符串数组） |
| GET | `/v1/models` | 列出已配置的模型 |
| GET | `/v1/admin/usage` | 用量查询：当月成本 `month_cost`、当月节省 `month_saved` + 最近记录 `records` |
| GET | `/v1/admin/summary` | 月度用量、预算状态和直连 ChatGPT 最近返回的订阅额度（`codex_quota`） |
| GET | `/v1/admin/pricing` | 查看当前价格表（`source` / `last_refresh` / `models`） |
| GET | `/metrics` | Prometheus 指标（需 `Authorization: Bearer <token>`） |
| GET | `/` | 极简用量看板页 |
| GET | `/healthz` | 健康检查 |

`/v1/admin/usage` 示例：

```bash
curl http://localhost:8080/v1/admin/usage -H "Authorization: Bearer change-me"
```

```json
{
  "month_cost": 0.0123,
  "month_saved": 0.0004,
  "records": [
    {"id": "...", "model": "qwen-plus", "provider": "cache",
     "prompt_tokens": 20, "completion_tokens": 40, "cost": 0, "saved_cost": 0.00003,
     "cache_hit": true, "created_at": "..."}
  ]
}
```

`/metrics` 需要鉴权（与 `/v1` 相同的 token），未带 token 返回 401：

```bash
curl http://localhost:8090/metrics -H "Authorization: Bearer <token>"
```

Prometheus 抓取配置示例：

```yaml
scrape_configs:
  - job_name: llm-gateway
    authorization:
      credentials: <token>
    static_configs:
      - targets: ["localhost:8090"]
```

暴露的关键指标：

- `gateway_requests_total{provider,status}`：按 provider / 状态码的请求计数。
- `gateway_request_duration_seconds{provider}`：调用延迟直方图（分桶 0.05s–120s）。
- `gateway_tokens_total{provider,kind}`：按 provider 累计的 prompt / completion token。
- `gateway_stream_attempts_total{protocol,provider}`：流式上游尝试次数，包含首帧前失败的尝试，用于观察故障转移的真实开销。
- `gateway_stream_first_event_seconds{protocol,provider}`：从请求开始到首个 SSE 事件转发的耗时。
- `gateway_stream_first_text_seconds{protocol,provider}`：从请求开始到首个非空文本增量的耗时（Chat 看 `content`，Responses 看 `response.output_text.delta`）。
- `gateway_stream_breaker_open{protocol,provider}`：`1` 表示该协议/provider 的流式熔断器正在拒绝新尝试，`0` 表示闭合。
- `gateway_stream_breaker_failures{protocol,provider}`：连续流式失败数，达到阈值后熔断器打开，成功探针后归零。

熔断器的状态除了指标，还可以通过运维接口直接查看和复位：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v1/admin/breakers` | 按协议、provider 和模型查看失败数、阈值、熔断状态和下次探测时间 |
| POST | `/v1/admin/breakers/reset` | 传 `{"protocol":"chat","provider":"primary"}` 复位该上游的所有 Chat 模型，或用 `"provider":"primary:模型名"` 限定一个模型 |

```bash
curl http://localhost:8080/v1/admin/breakers -H "Authorization: Bearer change-me"

# 上游修复并确认可用后，只复位 chat/primary
curl -X POST http://localhost:8080/v1/admin/breakers/reset \
  -H "Authorization: Bearer change-me" -H "Content-Type: application/json" \
  -d '{"protocol":"chat","provider":"primary"}'
```

同一请求在首帧前多次重试失败，对同一个熔断器只计一次失败。连续失败触发冷却，冷却结束后只放行一个探测请求。

复位时可以只传一个筛选字段。**body 为空或字段全空会复位所有熔断器**，会把全部冷却中的上游立刻重新放流量，调用前先确认上游已经恢复。复位会清除冷却和探针状态，并让复位前已发出的请求结果失效，避免迟到失败把刚复位的熔断器再次打开。

### 缓存行为

缓存只在请求没有 `tools`、`n<=1` 且未请求 `logprobs` 时启用；否则命中缓存会丢掉多选结果或对数概率字段。命中不会调用上游，但仍会写入用量记录并按原模型价格计算 `saved_cost`。

- **精确缓存**：key 覆盖模型、完整消息列表、`temperature`，以及原始请求体里的其余生成参数（`max_tokens`、`response_format`、`stop`、`top_p`、`seed` 等）。`stream` 只影响传输方式，不参与 key，因此相同请求的流式与非流式调用可以共享结果；JSON 字段顺序不同也不会造成额外 miss。
- **语义缓存**：以最后一条 user 消息作为查询，scope 由模型、生成参数和**这条消息之前的全部对话历史**（system、历史轮次、工具结果）组成。同一句追问出现在不同对话里时不会互相命中，避免把另一段对话的答案返回给用户。
- **过期与容量**：精确缓存与语义缓存默认 TTL 都是 10 分钟，条目上限分别为 5000 和 2000。过期条目不会命中，新写入会顺带清理过期数据。
- **并发合并**：多个客户端在同一时刻请求同一条尚未缓存的可缓存 prompt 时，只有第一个请求会真正调用上游，其余请求等待并复用这次结果（记为一次缓存命中），避免缓存击穿把突发并发直接放大到上游。流式请求、带 `tools` 的请求以及 `n>1` / `logprobs` 请求不参与合并。
- **指标拆分**：看板在“缓存命中次数”中展示本次启动以来的精确命中、语义命中和并发合并次数，数据来自 `/v1/admin/health` 的 `cache_hits_by_layer`，与 Prometheus 的 `gateway_cache_hits_total` 共用计数器。重启后这三项从零开始，本月命中率和节省金额按 SQLite 用量记录计算。

### 冷缓存并发基准

每档并发跑 40 轮。每轮同时向单个网关实例的 `/v1/chat/completions` 发送同一个非流式请求，下一轮换一个新问题。本地 HTTP 模拟上游等待 50 ms 后回显问题，客户端收到 HTTP 200 且答案对应本轮才算成功。使用内存 SQLite，关闭语义缓存。以下为 Windows amd64、i7-14650HX、Go 1.26.7 上的一次实测。

| 每轮并发 | 客户端请求 | 实际上游调用 | 并发合并命中 | 精确命中 | 成功率 | 客户端 P95 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 40 | 40 | 0 | 0 | 100% | 52.10 ms |
| 8 | 320 | 40 | 280 | 0 | 100% | 52.99 ms |
| 32 | 1280 | 40 | 1240 | 0 | 100% | 57.69 ms |

32 并发时，96.9% 的客户端请求复用了同轮的上游响应（1240 / 1280）。P95 从该轮客户端统一放行计到收到并校验完整响应，包含模拟上游等待时间。

```powershell
go test ./tests -run '^$' -bench '^BenchmarkChatColdBurst$' -benchtime=40x -count=1
```

## 故障注入基准

`tests/stream_benchmark_test.go` 用两个本地假上游（主 + 备用）复现五类流式故障，统计每个请求实际打到上游的次数、客户端完成率和首帧后截断数：

```powershell
go test ./tests -run '^$' -bench '^BenchmarkResponsesStream$' -benchtime=20x -count=1
```

| 场景 | 上游尝试/请求 | 完成率 | 首帧后截断 |
| --- | ---: | ---: | ---: |
| healthy | 1.0 | 100% | 0 |
| sustained_503 | 1.2 | 100% | 0 |
| empty_eof | 1.2 | 100% | 0 |
| silent_stall | 1.2 | 100% | 0 |
| partial_eof | 1.0 | 80% | 4/20 |

`sustained_503`、`empty_eof`、`silent_stall` 都发生在首帧提交前，网关会切到备用上游并完整返回；连续失败触发熔断后，后续请求直接走备用，所以平均尝试次数从 2 降到约 1.2。`partial_eof` 在首个文本增量之后断开，重放会产生重复输出，因此网关保留已转发内容并以错误结束，这 20% 的失败是协议约束下的预期结果。`silent_stall` 子基准把首帧超时缩到 80ms 以缩短测试时间，生产默认仍是 30s。

## 接入自己的项目

网关是 OpenAI 兼容的，所以任何支持自定义 `base_url` 的客户端都能接入：**base_url 指向网关，api_key 填 `GATEWAY_TOKEN`**。

Python：

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://localhost:8080/v1",   # 指向网关
    api_key="my-secret-123",               # 即你的 GATEWAY_TOKEN
)

resp = client.chat.completions.create(
    model="qwen-plus",
    messages=[{"role": "user", "content": "你好"}],
)
print(resp.choices[0].message.content)
```

Node.js：

```js
import OpenAI from "openai";

const client = new OpenAI({
  baseURL: "http://localhost:8080/v1",
  apiKey: process.env.GATEWAY_TOKEN,
});

const resp = await client.chat.completions.create({
  model: "qwen-plus",
  messages: [{ role: "user", content: "你好" }],
});
console.log(resp.choices[0].message.content);
```

Codex 0.166 可以直接使用 Responses 协议：在 `~/.codex/config.toml` 中把
`model_provider` 的 `base_url` 指向 `http://127.0.0.1:8090/v1`，并设置
`wire_api = "responses"`。

完整可运行的最小示例见 [`examples/python_openai_client.py`](examples/python_openai_client.py)。

接入后，你的多个 AI 项目都只需指向这一个网关，无需各自保存 provider 的 key；成本、预算、缓存与故障转移都由网关统一处理。

## 多账号与订阅额度

客户端的 `base_url` 指向网关，`api_key` 填网关的 `GATEWAY_TOKEN`。下列示例假设网关与账号管理工具在同一台主机上运行。请按实际配置替换端口和模型名，服务密钥只填在网关侧。

### Cockpit 自动切号

1. 在 [Cockpit Tools](https://github.com/jlcodes99/cockpit-tools) 的「Codex → API 服务」中添加多个有权使用目标模型的 ChatGPT 账号，启动服务，确认服务密钥的轮转范围包含这些账号。
2. 在网关的 `.env` 中填写 Cockpit API 服务提供的密钥和地址。用 `COCKPIT_MODEL` 指定主模型，其他模型用 `COCKPIT_MODELS` 追加。

   ```dotenv
   COCKPIT_API_KEY=<Cockpit 服务密钥>
   COCKPIT_BASE_URL=http://127.0.0.1:50063/v1
   COCKPIT_MODEL=gpt-6.3-astra
   COCKPIT_MODELS=gpt-6.2-sol
   ```

3. 用 `go run ./cmd/server` 启动网关，在 Codex 中设置 `wire_api = "responses"`，选择上面登记的模型。Windows 的 `start.cmd` 预检查会漏掉仅配置 Cockpit 且没有本地 Codex 登录态的情况。

例如，Codex 始终向网关的 `/v1/responses` 请求同一个模型。当账号 A 的额度用尽，Cockpit 可以让账号 B 接手后续请求。账号选择、冷却和续期都由 Cockpit 管理。若没有可用账号，请求仍可能失败，已经开始输出的流也不会自动重放。

网关将 `cockpit` 作为订阅后端，记录 token 数，按 0 成本记账，不受月度预算降级或拦截。若只想使用订阅额度，请将 Cockpit 的轮转范围限定为订阅账号。默认 `COCKPIT_SKIP_BREAKER=true`，由 Cockpit 单独处理故障账号，避免整个账号池被网关熔断。若同时挂载了直连 ChatGPT，请将希望优先走 Cockpit 的模型显式列在上面的配置里。

### 调用 WorkBuddy 账号额度

在 [WorkBuddy2API-Hub](https://github.com/niyouqianma/workbuddy2api-hub) 中添加已授权的 WorkBuddy 账号，从 Hub 的 `GET /v1/models` 选择模型。网关可复用普通 OpenAI 兼容配置来转发请求。

```dotenv
OPENAI_BASE_URL=http://127.0.0.1:8788/v1
OPENAI_API_KEY=<Hub 服务密钥>
OPENAI_MODEL=<Hub 返回的模型 ID>
```

客户端可以通过网关的 `/v1/chat/completions` 或 `/v1/responses` 请求该模型。Hub 根据可用额度和调度策略选择账号，多个账号可用时可自动轮换。各账号的剩余额度和实际扣减请在 Hub 或 WorkBuddy 中查看。

**这会替换原有的 `openai` 上游**，网关仍按普通 provider 执行预算和故障转移规则。如果还配置了其他普通 provider，Hub 遇到可重试错误时，请求可能转到付费 API。若只想消耗 WorkBuddy 额度，可将 Hub 的可用账号限定为 WorkBuddy 账号，并使用仅配置该 Hub 的网关实例。

### 确认实际走了哪个上游

`GET /healthz` 可查看已挂载的后端。发起一次成功且未命中缓存的请求后，用网关令牌查询 `GET /v1/admin/usage`，检查对应记录的 `provider`。Cockpit 显示为 `cockpit`，上述 Hub 配置显示为 `openai`，直连 ChatGPT 显示为 `chatgpt`。具体使用了池中的哪个账号，请在相应工具中确认。

## ChatGPT 订阅后端（自用）

除了按 token 计费的 API key provider，网关还能挂一个 **ChatGPT 订阅**后端：用 `codex login` 得到的
OAuth 凭据走 `https://chatgpt.com/backend-api/codex/responses`，把订阅额度接进同一个入口。

**默认不需要手工粘贴 token**：网关启动时会读 `~/.codex/auth.json`（`CODEX_HOME` 存在时读
`$CODEX_HOME/auth.json`），发现登录态就自动挂上 `chatgpt` provider。access token 快过期或用上游
401 拒绝时，用同一个 `refresh_token` 调 `https://auth.openai.com/oauth/token` 续期，把轮换后的
token 存到 `chatgpt-token.json`（已 gitignore，权限 0600）。所以典型流程是：

```bash
codex login                 # 只做一次
# 重启网关
./start.cmd
```

重启后不用网关 token 就能确认有没有挂上：

```powershell
curl http://localhost:8090/healthz
# {"status":"ok","providers":[{"name":"dashscope"},{"name":"deepseek"},{"name":"chatgpt","subscription":true}]}
```

`start.cmd` 也会直接打印 `ChatGPT 订阅: 已检测到登录态 (...)` 或提示还没登录。
带 token 再查 `/v1/models`，可以看到登记的模型名（默认为 `gpt-5-codex`）。实际可用性以请求结果为准。

使用本地登录文件时，已挂载的 `chatgpt` 后端会在后续请求中识别 Codex 切换后的账号，无需重启网关。直连方式只跟随当前登录态，需要按额度自动轮换多个账号时可使用 [Cockpit](#cockpit-自动切号)。

网关看板的“Codex 订阅剩余额度”展示直连请求最近返回的剩余百分比和重置时间。该数据来自上游响应，不汇总 Cockpit 或 WorkBuddy 的账号池余额。

```dotenv
CHATGPT_ENABLED=true            # 可选：强制启用（还没登录时也能先把 provider 挂上）
CHATGPT_AUTH_FILE=              # 可选：覆盖 auth.json 路径
CHATGPT_TOKEN_CACHE=chatgpt-token.json  # 续期后的凭据副本
CHATGPT_AUTH_WRITEBACK=false    # true 时把轮换后的 token 写回 auth.json
CHATGPT_MODEL=gpt-5-codex       # /v1/models 里展示的主模型
CHATGPT_MODELS=gpt-5,gpt-5.1-codex      # 额外展示的模型
CHATGPT_USER_AGENT=             # 可选：覆盖上游 User-Agent（默认透传客户端的）
CHATGPT_BETA=                   # 可选：覆盖 OpenAI-Beta；设为 off 则完全不发该头
```

订阅 provider 对任意 model slug 都放行（`AnyModel`）：Codex 的模型目录随版本变化，
写死 slug 会在你升级 CLI 后失效；真正的校验交给上游。

行为约定：

- 该 provider **只实现 `/v1/responses`**；`/v1/chat/completions` 打到订阅模型会直接返回 400，
  既不做协议翻译，也不会在 failover 里悄悄换成付费 provider。
- 上游只支持 SSE，所以非流式 `/v1/responses` 请求会由网关**内部聚合**流式结果后返回完整 JSON。
- 请求会自动补 `chatgpt-account-id`（从 token 的 JWT claim 解析，可用 `CHATGPT_ACCOUNT_ID` 覆盖）、
  `originator: codex_cli_rs`、`OpenAI-Beta`、`store:false`，并强制 `stream:true`；
  客户端的 `session_id` / `conversation_id` 头会原样转发。
- `User-Agent` 优先透传 Codex 自己发的 `codex_cli_rs/<version>`（其次 `CHATGPT_USER_AGENT`，
  最后是内置默认值）——订阅后端在边缘会拒绝 `Go-http-client` 这类通用 UA。
  另外只透传 `x-codex-beta-features` / `x-codex-turn-state` / `x-codex-routing-hint` /
  `x-codex-parent-thread-id` 四个头，其余客户端头一律不转发。
- 凭据缺失时返回 401 + OpenAI 错误形状（`authentication_error`），提示重新 `codex login`，
  不会静默回退到付费 provider。
- 用量按 **0 成本** 记账（token 数照记），且不受 `BUDGET_MONTHLY_LIMIT` 的降级/拦截影响——
  包月额度不按 token 计费，把它算进月度花费会让预算判断失真。
- 订阅额度耗尽（429 `usage_limit_reached`）**不重试、不自动切到付费 provider**，直接返回错误：
  静默回退会替你花钱。

Codex 侧配置（`~/.codex/config.toml`）：订阅和国内模型都走同一个 provider，
切换时只换 `model`，网关按 slug 决定路由——显式列出的国内模型优先，其余（GPT 系列）进订阅后端。

```toml
[model_providers.local-gateway]
name = "Local LLM Gateway"
base_url = "http://localhost:8090/v1"
wire_api = "responses"
env_key = "CODEX_GATEWAY_TOKEN"   # 网关自己的鉴权 token，不是 ChatGPT 的

# 国内模型（按 token 计费，受 BUDGET_MONTHLY_LIMIT 约束）
[profiles.ds]
model = "deepseek-v4.1-flash-1017"
model_provider = "local-gateway"

# GPT 订阅模型（0 成本记账，不受预算守卫影响）
[profiles.gpt]
model = "gpt-5-codex"      # 登录后按 Codex 实际目录里的 slug 填
model_provider = "local-gateway"
```

用 `codex --profile ds` / `codex --profile gpt` 切换（字段以你升级后的 Codex 为准）。
桌面版的模型选择器读 `model_catalog_json`，要在里面能选到 GPT 模型，需要把对应 slug 也加进
`~/.codex/models.json`；网关侧不依赖这个文件，任何 slug 都能路由。

## 测试与验收

```bash
go test ./...
```

- 领域逻辑（预算规则、成本计算、缓存匹配、故障转移）有单元测试。
- `tests/integration_test.go` 用一个 `httptest` 假上游跑通全链路：`NewRouter` 装配 → 鉴权 → 转发到 fake provider → 断言返回内容。

### 手动验收清单

1. `docker compose up --build`，`curl /healthz` 返回 `{"status":"ok","providers":[...]}`，`providers` 里能看到已挂载的后端。
2. 用真实 key 发一次非流式 + 一次流式请求，确认有回复。
3. 访问 `/v1/admin/usage`，确认出现用量记录与当月成本；重复发一次相同请求触发缓存命中，确认用量记录出现 `cache_hit=true`（且 `saved_cost` / `month_saved` 大于 0）。
4. 带 token 访问 `/metrics`，确认 `gateway_requests_total` 等指标有数；不带 token 应返回 401。
5. 打开 `/`，确认看板能出图。

## 技术栈与取舍

- **Go + Gin**：唯一 Web 框架，SSE 用 `c.Stream`。
- **上游转发用标准库 `net/http`**：直接反向代理，不引任何 LLM SDK。
- **`modernc.org/sqlite`（纯 Go，无 CGO）**：单文件、零依赖，容器内 `CGO_ENABLED=0` 也能跑。
- **不引 Redis / ORM**：单用户场景 SQLite + 内存足够，减少部署依赖。
- **单用户定位**：不做多租户 / 计费后台，把精力集中在网关核心与成本护栏。
