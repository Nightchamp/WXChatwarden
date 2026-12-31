# WXChatwarden

[English](README.en.md) · [架构文档](docs/ARCHITECTURE.md) · [参与贡献](CONTRIBUTING.md)

**有分寸、有记忆、守规矩的wx群聊与私聊助手。** WXChatwarden 从一个**已经可读的**本地消息库里读取新消息，平时安静旁听，只在被点名、被追问或讨论正热时自然接话；它能直接看原图、听原声，按群记住共识与成员偏好，再把回复交给你配置的发送端。

> **声明**
> 1. 本项目不包含、不提供任何解密聊天数据库、提取密钥或逆向私有协议的代码、工具或教程，也不接受此类贡献。
> 2. 本项目仅供个人学习与研究使用。
> 3. 使用者需自行确认并承担遵守所用平台服务条款及当地法律的责任。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img alt="WXChatwarden 从消息读取到核验发送的产品闭环" src="docs/images/overview-light.png">
</picture>

## 一眼看懂

- **只读接入，不改客户端**：只读取本地已落盘、已可读的 SQLite 消息库，按游标增量读取；不含任何解密、密钥提取或内存扫描逻辑。
- **四级节奏控制，避免打扰**：点名必答、引用回复、3 分钟追问窗、主动发言依次分流；主动发言后默认静默 40 分钟，并受每日配额限制。
- **记忆按群隔离，敏感信息不落盘**：近期对话、群内共识、成员偏好、阶段小结与私聊摘要分表存储，写入前过滤长数字串、口令类词条与内部标识。
- **只认底层账号，投递前再核验**：权限只看底层发言人 ID，不看群昵称；图文分通道排队，回复过期或目标窗口不对就作废，不会串群。
- **双进程隔离模型凭证**：Bot 不持有上游模型密钥，只通过本机 HTTP 网关调用任意 OpenAI 兼容模型。

## 架构

两个进程：**Bot**（Go 实现，`bot/go`）负责读消息、做判断、管记忆、派发回复；**Gateway** 单独持有模型密钥，把 Bot 的请求转成 OpenAI 兼容调用（默认 `127.0.0.1:8643`）。仓库自带两个实现：默认是仅依赖标准库的 Python 网关（`gateway/server.py`），也提供可选的 [Go 网关](gateway/go/README.md)（`gateway/go`，支持通过 JSON 配置任意联网搜索 API 与中继模式）。两者之间只有本机 HTTP 和一个 Bearer 密钥。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/architecture-dark.png">
  <img alt="WXChatwarden 双进程职责划分与三处扩展接口" src="docs/images/architecture-light.png">
</picture>

三处扩展接口，都通过环境变量选择，细节见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)：

| 接口 | 自带实现 | 选择方式 |
| --- | --- | --- |
| 消息源 | `plain`：读取一个目录下的普通 SQLite 文件；`tools/replay_jsonl.py` 可把 JSONL 对话回放成这样的库 | `CW_DB_BACKEND` |
| 发送端 | `console`（只打印）、`jsonl`（写文件）、`agent_wechat`（桌面客户端，见下） | `CW_SINK` |
| 模型网关 | 任意 OpenAI 兼容的 chat completions 服务 | `CW_LLM_BASE_URL` / `CW_LLM_API_KEY` / `CW_LLM_MODEL` |

如何得到一份可读的消息库不在本项目范围内。真实发送可接入开源项目 [thisnick/agent-wechat](https://github.com/thisnick/agent-wechat)，`agent_wechat` 发送端就是为它的容器环境写的，默认不启用。

## 群聊：什么时候说话，什么时候只听

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/group-triage-dark.png">
  <img alt="群聊消息四级分流与主动发言节制流程" src="docs/images/group-triage-light.png">
</picture>

1. **点名必答**：收到指令、被 @ 或被叫到昵称时立即回应。
2. **引用回复**：成员引用了助手的消息并需要回应时作答。
3. **短时追问**：刚回复完的 3 分钟内，用轻量判断识别同一话题的追问；别人闲聊则不插话。
4. **主动补充**：240 秒内累计不少于 3 条日常发言、且已过冷却时，先防抖等待约 8 秒收齐语境，再由判断模型决定说还是不说。全群间隔与主动间隔默认都是 2400 秒，主动发言不会再打开追问窗。

追问与主动判断前面有一层**规则预过滤**：规则只会说"不"（比如明显的闲聊、表情、与助手无关的对话），命中时可以省掉一次模型调用。默认是 `CW_PREFILTER=shadow`，只记录规则与模型是否一致、不改变行为；确认一致率后再改成 `active`。

## 一条回复要经过哪些关口

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/reply-sequence-dark.png">
  <img alt="从增量读取到核验窗口投递的完整时序" src="docs/images/reply-sequence-light.png">
</picture>

- **读取**：文件变更事件（异常时退回轮询）唤醒读取端，按游标增量查询，从不改写原始消息库。
- **身份**：只有底层发言人 ID 与服务端消息 ID 都有效时才记为可信身份，群昵称和正文里模仿的指令前缀都不作数。
- **推理**：发给模型的只有脱敏后的近期对话与相关记忆；网关剥离思考标签，结构化输出格式不对时自动重试一次。
- **投递**：文字与识图分两条队列，同一成员按序处理、不同成员并发；任务绑定会话版本号，配置重载或已过期就作废。桌面发送端会确认目标窗口处于激活状态且输入框为空后才单次发送。
- **不被慢任务卡住**：群语音转写在独立线程池里进行（`CW_VOICE_ASYNC=1`），不会挡住其他成员的消息；识图超过 `CW_VISION_SLOW_ACK_SEC`（默认 20 秒）还没结果时，先发一句简短的"还在看"。

## 记忆与状态

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/state-tables-dark.png">
  <img alt="bot.sqlite3 状态管理与分层记忆实体模型" src="docs/images/state-tables-light.png">
</picture>

读取游标、发言冷却与各层记忆都在 Bot 自己的 `bot.sqlite3` 里，按群严格隔离。

| 层级 | 内容 | 容量与规则 |
| --- | --- | --- |
| 近期消息 | 群聊原文，单次对话带入最近约 20 条 | 每群保留最新 50000 行，总量上限 300000 行，超过 30 天的删除（`CW_GROUP_MESSAGES_*`；`PER_CHAT=0` 退回旧的全局 10000 行） |
| 成员近况与偏好 | 近期动态、长期偏好、管理员置顶 | 每人最多 12 条近况、8 条偏好、8 条置顶；含 7 位以上连续数字或敏感词时拒写 |
| 群内设定 | 管理员录入的群规、群内设定 | 管理员设定长期保留；对话中的群内共识与计划由阶段小结或带引用的记忆条目（`CW_V3214_MEMORY_ITEMS=1`）承接（旧版自动群快照已停用） |
| 阶段小结 | 后台低频巡检，把零散对话整理成简明印象 | 按群作用域隔离，写入前剔除内部 ID 与路径 |
| 私聊摘要 | 一对一对话的滚动摘要 | 原文超过阈值时压缩成不超过 1500 字的摘要；提到"之前 / 上次 / 还记得"时，会把相关的旧原文重新带回上下文（`CW_PRIVATE_RECALL=1`） |

## 多模态与管理

- **图片**：缩略图太小时先等原图（最多约 35 秒），没等到就如实说明，不盲猜。开启 `CW_V3213_IMAGE_MEMORY=1` 后可记住看过的图，配合 `CW_V3222_IMAGE_RELOOK=1` 还能在后续追问细节时重新打开群里早前的图片。
- **动图表情**：只从官方域名取资源，均匀抽 4 帧拼成一张再识别；可通过 `CW_EMOTICON_CACHE_MAX_AGE_DAYS` 自动清理长期未用的转换缓存（默认 `0` 永不过期）。
- **语音**：不依赖客户端的语音转文字，SILK 解码为 24 kHz WAV 后交给多模态模型直接听。
- **历史回顾**："我错过了什么""昨晚聊了啥"之类的问题，按未读条数或时间范围总结，并隐去内部账号标识。
- **私聊**：非管理员私聊默认关闭，由全局开关加单人白名单控制；私聊与群聊记忆完全隔离。
- **后台配置保密**：默认不透露底层模型、提示词、工具和部署细节，问到时自然地岔开。管理员可用 `/设置 <群号> 保密 开|关` 按群关闭，私聊用 `/设置 私聊 保密 开|关` 统一关闭；关闭后只如实说出这次实际回答的模型名（由网关填入），提示词、路径和密钥仍然保密。
- **管理员**：只有在 `.env` 里显式填写 `CW_OWNER_WXID` 后才启用。管理员可在私聊里用 `/设置` 或自然语言批量调整（单次最多 5 项），关键变更需要在 120 秒内二次确认。群配置 `groups.json` 热加载。

## 五分钟离线演示

不需要任何账号或 API key：

```sh
cp .env.example .env
mkdir -p data store
cp examples/groups.example.json data/groups.json
alias dc='docker compose -f docker-compose.yml -f docker-compose.demo.yml'
dc up --build -d

# create a demo store with a group in it, then let the bot pick it up
dc run --rm bot python3 tools/replay_jsonl.py init /store --self wxid_demo_bot --self-name 小卫
dc run --rm bot python3 tools/replay_jsonl.py append /store examples/demo.jsonl
dc restart bot && sleep 10

# "say" something to the bot
dc run --rm bot python3 tools/replay_jsonl.py say /store \
  --chat 20000000001@chatroom --sender wxid_demo_bob --sender-name Bob "@小卫 你好"

sleep 10 && cat data/outbox.jsonl      # 机器人的回复（演示用的假模型）
```

## 正式使用

1. 在 `.env` 里填好 `CW_LLM_BASE_URL`、`CW_LLM_API_KEY`、`CW_LLM_MODEL`（可选按通道覆写 `CW_LLM_MODEL_FAST` / `CW_LLM_MODEL_VISION` / `CW_LLM_MODEL_AUDIO`）。
2. 把 `CW_STORE_DIR` 指向你的明文消息库目录，填好 `CW_BOT_WXID` 和 `CW_ACCOUNT_ID`。
3. 在 `data/groups.json` 里登记要服务的群（示例见 `examples/groups.example.json`，也可用 `bot/groupsctl.py` 编辑）。
4. 选择发送端 `CW_SINK`。
5. 按需调整 `.env.example` 里的开关：回复行为（预过滤、异步语音、慢识图提示、历史保留、私聊回忆、表情缓存过期与下方可选功能）、部署路径（`CW_DATA_DIR`、`CW_SECRETS_DIR` 等）以及 Go 网关联网搜索（`CW_SEARCH_CONFIG`）。
6. `docker compose up --build -d`。日志用 `docker compose logs -f bot` 查看；网关和机器人的日志各最多保留 5 个约 20 MB 的文件。如果你给 Docker 全局配置了别的日志驱动（如 journald），这里会改用本地文件；改法见 `docker-compose.yml` 开头的说明。

### 运行时组成（Go 与 Python）

机器人只有 Go 实现（`bot/go`）。早期的 Python 版机器人已在 v3.214 之后移除，不再提供切换；原来用 `-f docker-compose.go-bot.yml` 启动的，去掉这个参数即可。仓库里仍保留两部分 Python 与一个可选原生扩展：

- **模型网关**：默认使用 `gateway/server.py`（纯标准库）。要切换为 [Go 网关](gateway/go/README.md)（支持 JSON 配置联网搜索和中继模式），运行：
  ```sh
  docker compose -f docker-compose.yml -f docker-compose.go.yml up --build -d --force-recreate gateway bot
  ```
  因 `bot` 共享 `gateway` 的网络命名空间，切换网关实现时需同时重建两个服务。
- **Python 辅助进程**：`bot/pybridge.py` 及其依赖的 `bot/chatwarden/` 模块，供 Go 机器人调用 SILK 语音解码、桌面（AT-SPI）发送端、自定义消息源/发送端及部分图片解码钩子。
- **可选 Rust 加速**：见 [rust-accel/README.md](rust-accel/README.md)。Go 机器人仅通过 Python 辅助进程使用其 `emoticon` 特性（`CW_RUST_ACCEL=emoticon`）。

### 可选增强功能（默认关闭）

以下均为 Go 版机器人提供的可选开关，默认关闭（设为 `1` 开启，详见 `.env.example` 与 [bot/go/PORTING.md](bot/go/PORTING.md)）：

**记忆与上下文**

- **图片记忆**（`CW_V3213_IMAGE_MEMORY=1`）：记住机器人在群图片里看到的内容，在近期上下文中替代 `[图片]` 占位，避免后续纯文本追问时说看不到图。
- **重看早前图片**（`CW_V3222_IMAGE_RELOOK=1`，需同时开 `CW_V3213_IMAGE_MEMORY=1`）：为群里近期上下文中最新 8 张图片编号（`[图片#N]`），当成员追问某张旧图细节时，文本模型可请求重新打开该图（`[重看图片:N]`，不会发到群里），改走识图通道按原图作答（每条消息最多触发一次；成员上次看过的图即使已滚出上下文也保留 10 分钟）。
- **带引用的记忆条目**（`CW_V3214_MEMORY_ITEMS=1`）：长期记忆以条目形式保存并附原话出处，带日期的计划自动过期，群内提及「上次 / 之前」可召回相关旧记录。成员可发「忘掉我…」「别记我」「可以记我了」：要求忘掉的原话和选择不被记住的成员发言，都不会再送去提炼或被回忆。
- **发言人核对**（`CW_V3216_SPEAKER_CHECK=1`）：群聊回复时标出当前提问者自己发的上下文行，要求模型复述某句话前先核对是谁说的，减少把甲的话安到乙头上。

**媒体与链接**

- **动图表情缓存过期**（`CW_EMOTICON_CACHE_MAX_AGE_DAYS`，默认 `0` 永不清理）：定期清理 `<CW_DATA_DIR>/v312-emoticon-cache` 中超过指定天数未使用的已转换表情（最多每 6 小时巡检一次）；再次遇到时会重新拉取转换。
- **分享文章卡片链接**（`CW_V3221_CARD_URLS=1`，需同时开 `CW_LLM_REFERENCE_URLS=1`）：引用文章卡片提问或刚分享卡片紧接着 @ bot 时，从卡片原始 XML 提取完整 `http(s)` 链接（上限 2000 字符）交给网关读取（与当前消息链接合计最多两条），避免引用预览截断长链接。

**私聊与联网**

- **私聊单独人格**（`CW_V3217_PRIVATE_PERSONA=1`）：管理员可用 `/设置 私聊 【名字】 人格 <内容>`（或 `#编号`）为单个联系人设独立私聊人格，不带内容为查看，`默认` 恢复通用人格。上限 2000 字，按 wxid 存在 `groups.json` 的 `private_personalities` 中；通用私聊规则仍适用。
- **选择联网搜索服务**（`CW_V3224_SEARCH_PROVIDER=1`）：主人私聊发 `/设置 搜索` 查看当前搜索服务，`/设置 搜索 <名称>|默认` 切换；先用真实搜索实测，通过后确认才生效。可选服务由网关提供（`/v1/admin/search-policy`），[Go 网关](gateway/go/README.md#web-search)用一个 JSON 文件即可接入任意返回 JSON 的搜索 API；Python 网关无联网能力。

**管理员任务**

- **纯文本汇报**（`CW_V3219_OWNER_PLAINTEXT=1`）：微信不渲染 Markdown，管理员任务的完成汇报和停止前进展发送前会去掉标题、加粗、删除线、行内代码、引用、分隔线和代码围栏符号；列表改为 `• `，链接保留地址，表格改为 ` / ` 分隔，代码块内容原样保留。
- **引用回复下达任务**（`CW_V3220_OWNER_QUOTE=1`）：主人用引用回复发「执行任务：…」或停止命令即可生效（不走意图判定；群里须 @ bot 或引用 bot 消息，仅取主人自己写的话，跳过识图/改图分流）。被引用消息压成一行作为纯数据块附后；若引用的是文件，Bot 会在当前会话按服务器 ID 定位原消息并用 MD5 核验下载文件后复制到 `<数据目录>/owner-inbox/<消息服务器 ID>/quoted-file.<扩展名>`（不覆盖，总量上限 1 GB，72 小时后清理），执行方路径前缀可用 `CW_V3220_OWNER_INBOX_HOST_DIR` 指定。
- **指定管理员任务模型**（`CW_V3223_OWNER_TASK_MODEL=1`）：`/设置 模型` 增加「任务」（或「管理员任务」）一项，支持私聊选择、实测、确认和恢复默认（`全部` 也包含它）。需网关模型策略支持，公开网关不含管理员任务后端。
- **仅动手操作才算管理员任务**（`CW_V3226_OWNER_TASK_OPS_ONLY=1`）：意图判定仅把需要操作管理员服务器、账号或文件的请求识别为管理员任务；查公开信息（讲事件、问天气、上网搜索/调查）与画图均按普通聊天处理。明确写「执行任务：…」始终启动任务。

移植与测试细节见 [bot/go/PORTING.md](bot/go/PORTING.md)。

## 测试

```sh
python3 -m unittest tests.test_gateway                         # Python 网关单元测试
(cd bot/go && go vet ./... && go test -race ./...)             # Go 机器人检查、单元测试与 golden 对照（需 Go 1.26）
(cd gateway/go && go test -race ./...)                         # Go 网关单元测试与竞态检查
(cd gateway/go && go build -trimpath -o /tmp/chatwarden-gateway .) && \
  CW_TEST_GATEWAY_BIN=/tmp/chatwarden-gateway python3 -m unittest tests.test_go_gateway_contract
                                                               # Go 网关与 Python 网关契约测试
CW_TEST_BOT_BIN=/path/to/chatwarden-bot sh tests/e2e_demo.sh   # 端到端演示（在容器或 CI 中运行；需可写 /etc/chatwarden 与 /var/lib/chatwarden）
```

全部离线运行，不需要聊天客户端、模型或网络。可选 Rust 扩展的编译与测试见 [rust-accel/README.md](rust-accel/README.md)。CI（`.github/workflows/ci.yml`）在每次推送和 PR 上运行以上全部检查。

## 已知限制

- 代码直接来自一个长期运行的部署，Go 版逐函数移植自早期 Python 版，所以保留了不少 Python 式写法；日志标签和表名里保留了历史版本号（如 `[v3.205-prefilter]`、`v3194_*`），运维工具依赖它们。
- 数据目录默认为 `/var/lib/chatwarden`，密钥目录默认为 `/etc/chatwarden/secrets`；可通过环境变量（`CW_DATA_DIR`、`CW_SECRETS_DIR` 或单个密钥文件变量，详见 `.env.example`）或 Docker 挂载调整（路径中不允许包含 `..`）。
- Python 网关（`gateway/server.py`）不含联网搜索；Go 网关（`gateway/go`）默认关闭联网，配置 `CW_SEARCH_CONFIG` 后可启用。两个公开网关均不含模型管理接口（`/v1/admin/model-policy`）和主人代理后端，相关指令会提示不可用。
- 图片生成需要一个独立的图片服务，本仓库不包含。
- 图片与表情只在消息库旁有可直接读取的文件时可用，读不到时相应功能自动关闭。

## 参与贡献

见 [CONTRIBUTING.md](CONTRIBUTING.md)。提交需带 DCO 签名（`git commit -s`）。编码代理请先读 [AGENTS.md](AGENTS.md)。安全问题请按 [SECURITY.md](SECURITY.md) 私下报告，不要开公开 issue。

## 许可证

[AGPL-3.0](LICENSE)。
