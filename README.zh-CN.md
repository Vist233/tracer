# Tracer

[English](README.md) | 简体中文 · [API 文档（英文）](docs/API.md) · [部署（英文）](DEPLOY.md)

Tracer 是一个自托管、兼容 OpenAI 接口的 LLM 网关，用 Go 编写。它把多家模型服务商放在同一个入口后面，每个使用者一个
key，在服务商之间自动故障切换，并按实际用掉的 token 精确计费。每个请求只增加约 0.1 毫秒。

它适合同时使用多家服务商（DeepSeek、Command Code、OpenCode 或任何兼容 OpenAI 的 API）的个人或小团队：把自己的额度
分给自己的工具、agent 或少数几个人用，同时管住限流和花费。

## 解决什么问题

- **服务商多，key 也多。** 每家都有自己的 key、地址、模型名和参数写法（光是"不要思考"就有七种写法），每个客户端都得
  知道这些。
- **服务商会拒绝。** 限流、5 小时额度和宕机，会变成失败的请求和盲目的重试。
- **分享就要花钱。** 给别人的 key 需要自己的限流和预付余额，而且余额绝不能超支，即使有多个网关进程同时在服务它。
- **代理不能成为慢的那一环。** 模型回答要几秒，网关应该只加几微秒，并且在过载时依然能工作。

## 功能

- 一个兼容 OpenAI 的入口（`/v1/chat/completions`，支持流式和非流式；`/v1/models`）。
- 每个客户端 key 可以设每分钟请求数、每分钟 token 数和并发数限制；账户有预付余额，按 token 计费（每个模型分别设输入、
  缓存、输出价格）。
- 每个模型可以配多个通道：被拒绝或失败的通道冷却到它的恢复时间，请求在客户端收到任何内容之前转到下一个通道。
- 提示词缓存亲和（`-route affinity`）：同一段对话固定在同一家服务商，命中它对前几轮的缓存；不同对话分散到各通道，只有
  所在通道冷却时才临时换走。
- 每家服务商一个 JSON profile，负责翻译参数、解读错误；不认识的参数写法直接拒绝，不会被悄悄忽略。
- 公平队列：所有通道都在冷却且很快恢复时，请求按轮次等待，而不是直接失败。
- 可选的加密请求日志（journal），记录每个请求和回答（AES-256-GCM，保留 30 天）；明文日志里没有提示词。
- 多个网关进程可以共享一个 PostgreSQL（key、余额）和一个 Redis（限流）。
- 单个静态二进制文件，带管理 API 和命令行客户端 `tracerctl`。

## 实测数据

| | 结果 |
|---|---|
| 网关增加的时间 | 每个请求约 0.1 毫秒（在真实服务商前面 p50 为 0.08–0.09 毫秒） |
| 吞吐，2 个物理核（4 vCPU），3.5 GB 内存 | 每秒 6,000 个流式请求、10,000 个非流式请求，全部成功 |
| 过载 | 超出能力的请求快速返回 503，其余照常服务：每秒提交 8,000 个流式请求时，每秒成功 5,600 个，p50 为 21 毫秒 |
| 提示词缓存 | agent 对话经过三家各自有缓存的服务商：`-route affinity` 时 80% 的输入 token 命中缓存（这个负载下的理论上限），轮询时 54–58%（线上实测 56.4%） |
| 故障切换（真实服务商） | 三家服务商放在一个路由里，1,000 个请求第一次就全部成功（只用限额最小的那家时为 4.4%） |
| 余额 | 两个网关，一个只够 100 个请求的账户，同时发 300 个：正好成功 100 个，余额为 0 |
| 计费 | 每家真实服务商各 1,000 个请求：计费的 token 数与服务商报告的完全一致 |
| 正确性 | 资金协议的所有执行顺序都检查过（5,900 万种历史）；1/4/8 核 race 测试；故意改坏的 36 处代码全部被测试抓到；语句覆盖率 93% |

除特别说明外，都在 Linux 虚拟机上用瞬间返回的模拟上游测得；压测器运行在单独的 CPU 上，每个速率都同时测了不经过网关的
直连作为对照。

## 快速开始

需要 Go 1.26。使用 key 和计费时需要 PostgreSQL 18（Redis 7 可选）。

```bash
go build -o bin/tracer ./cmd/tracer
go build -o bin/tracerctl ./cmd/tracerctl
```

不接数据库（本地使用，不需要 key，只监听本机地址）：

```bash
export COMMANDCODE_API_KEY=...          # 服务商的 key，名字由通道的 key_env 指定
bin/tracer -config configs/tracer.example.json
```

然后像调用 OpenAI API 一样调用它：

```bash
curl -N http://127.0.0.1:8080/v1/chat/completions \
  -d '{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

```python
from openai import OpenAI
client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key="sk-...")  # 配置了数据库时填 Tracer 的 key
print(client.chat.completions.create(model="deepseek-flash", messages=[{"role": "user", "content": "hi"}]))
```

完整接口（每个字段、错误码、管理接口）见 [docs/API.md](docs/API.md)（英文）。

## key 和计费

在配置里加上 `store` 部分，启动 PostgreSQL（和 Redis），然后设置价格、注册用户：

```json
"store": {
  "postgres_env": "TRACER_PG_URL",
  "redis_env": "TRACER_REDIS_URL",
  "admin_token_env": "TRACER_ADMIN_TOKEN",
  "instance": "gw1"
}
```

```bash
make stores                              # 本地容器：PostgreSQL 在 15432，Redis 在 16379
export TRACER_PG_URL='postgres://postgres@127.0.0.1:15432/tracer?sslmode=disable'
export TRACER_REDIS_URL='redis://127.0.0.1:16379/0'
export TRACER_ADMIN_TOKEN=$(openssl rand -hex 24)
bin/tracer -config my-config.json        # 启动时自动迁移数据库结构

bin/tracerctl price add deepseek-flash 280000 28000 1100000 8192   # 每百万 token：输入、缓存、输出
bin/tracerctl user add alice -credit 5000000                       # 账户 + 5 美元 + key，只按钱限制
bin/tracerctl user add bob -credit 1000000 -rpm 60 -tpm 100000 -concurrency 5   # 所有限制都可选
```

key 只显示一次；客户端用 `Authorization: Bearer sk-...` 发送。没有设价格的模型是免费的。
客户只为自己的缓存未命中付钱：网关把一段对话挪到另一家服务商时，原来那家已缓存的部分按缓存价计费。

## 部署

[DEPLOY.md](DEPLOY.md)（英文）：密钥、配置、systemd、PostgreSQL、多个网关、热重载、监控指标、过载保护和上线检查清单。
`deploy/compose.yaml` 用 Docker 运行两个网关、PostgreSQL、Redis 和一个模拟上游（`make deploy-test` 会运行并测试它）。
网关保证什么、哪些要你自己把关（上游 provider 是信任边界）：[DEPLOY.md 安全模型](DEPLOY.md#15-security-model)。

## 配置

`configs/tracer.example.json` 列出了所有部分。`-route ordered|affinity|round-robin` 决定一个路由里先试哪个通道
（DEPLOY.md 里有对比）。密钥从不写在配置文件里：通道写明存放它的 key 的环境变量名（`key_env`），
`store` 写明存放数据库地址和管理 token 的环境变量名。通道的 `profile` 可以是 `"openai"`、内置名字（`"commandcode"`、
`"opencode-go"`）或一个 profile 对象。

## 一个请求的流程

| 步骤 | 包 | 做什么 |
|---|---|---|
| 入口 | `server`、`auth` | 三个监听端口（公开、管理、运维）；读请求体之前先检查 key；限制请求体大小、同时打开的请求数和 CPU 过载 |
| 解析 | `parse`、`jsonscan`、`protocol` | 对请求体走一遍，同时校验并找出需要的字段 |
| 预算 | `budget` | 在内存里扣除 key 的限流额度和账户的最坏情况花费；拒绝时返回 429、402 或 503，并带 `Retry-After` |
| 分派 | `dispatch`、`route`、`capacity`、`provider` | 给服务这个模型的通道排序；被拒绝的通道进入冷却；翻译请求；在第一个字节之前故障切换 |
| 代理 | `proxy` | 回答到一点转发一点；客户端断开时取消上游请求 |
| 收尾 | `budget`、`observe`、`journal` | 按实际用量扣费一次；每个请求一行日志和一条 journal 记录；指标 |

余额保持精确，而且每个请求不需要访问数据库：每个网关持有一份租约（从 PostgreSQL 里账户余额中划出的一块），在内存里扣；
每个网关一个后台循环，每秒写一次扣费、补充租约、归还用不到的部分并发送心跳。一个网关挂掉后，它的租约在一分钟没有心跳后被收回。

## 接口

| 监听端口 | 路径 | |
|---|---|---|
| 公开 | `POST /v1/chat/completions`、`GET /v1/models` | 兼容 OpenAI |
| 管理 | `/admin/users`、`/admin/accounts`、`/credit`、`/debit`、`/entries`、`/admin/keys`、`/revoke`、`/admin/prices`、`/admin/usage`、`/admin/channels`、`/admin/audit` | Bearer `TRACER_ADMIN_TOKEN`；只监听本机；每次写入都有审计记录 |
| 运维 | `/healthz`、`/readyz`、`/metrics`、`/debug/pprof/` | 只监听本机；Prometheus 文本格式 |

## 测试

| 命令 | 耗时 | 内容 |
|---|---|---|
| `make quick` | 几秒 | 格式、vet、架构规则 |
| `make check` | 几分钟 | race 检测、端到端测试、资金协议的所有执行顺序、数据库测试、短时模糊测试（推送前钩子；CI） |
| `make release` | 1–2 小时 | 多轮 race、深度穷举、变异测试、压力测试、故障实验、基准测试 |
| `make stress`、`make stress-money` | 几分钟 | 真实进程的压力测试 |
| `make docker-test`、`make deploy-test` | 几分钟 | 4 GB 的 Linux 容器；Docker compose 里的两个网关 |
| `make live`、`make live-load` | 几分钟，少量付费调用 | 通过网关调用真实服务商 |

`tools/mockllm` 是兼容 OpenAI 的模拟上游；`tools/loadgen` 运行开环和闭环压测实验（`experiments/*.json`）；
`tools/storebench` 测量数据库和 Redis 的往返时间。

## 目录

```
cmd/tracer       网关                 cmd/tracerctl   管理客户端
internal/...     上面列出的各个包      tools/...       模拟上游、压测器、存储基准
configs/         示例配置             deploy/         Dockerfile、compose
scripts/         测试和基准脚本        experiments/    压测实验规格
```
