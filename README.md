# Career Assistant

以 [Python 版本 4e0a710](https://github.com/lazyyangyang/ai_assistant/tree/4e0a7109d10ed9f5bb590910777e8cb6e3b6e4a4) 为接口基线，逐个模块迁移到 Go 和 MySQL。当前仓库已实现 M01 至 M04、M05-1 至 M05-4、M06-1 至 M06-5、M07-1 至 M07-5 和 M08-1 至 M08-4c，原前端继续使用 Python。

## M01 服务健康与 MySQL 连接

使用 Go 1.26 或更高版本。进入 backend，先运行以下检查。

```powershell
go mod download
go test ./...
go vet ./...
```

启动前还需按 M03 配置 JWT_SECRET。通过环境变量 MYSQL_DSN 提供连接信息，格式为 USER:PASSWORD@tcp(127.0.0.1:3306)/DATABASE?charset=utf8mb4。使用已有的测试库和专用账号，凭证不要提交到仓库。程序不读取 .env，也不会自动建库、建表或导入数据。默认仅监听 127.0.0.1:8080，可用 HTTP_ADDR 覆盖。

```powershell
go run .
```

在另一个终端检查以下接口。

| 请求 | 正常结果 | MySQL 不可用 |
| --- | --- | --- |
| GET /api/health | 200 {"status":"ok"} | 仍返回 200，兼容原 FastAPI 接口 |
| GET /api/ready | 200 {"status":"ready"} | 503 {"status":"unavailable"} |

就绪检查只验证数据库连接，超时为 2 秒。业务表结构与读写权限需要在对应模块验证。

## M02 用户注册

仅在独立 MySQL 测试库验证。使用支持 utf8mb4_0900_bin 的 MySQL，在确认当前库后，从 backend 目录启动的 MySQL 客户端中执行以下语句一次。

```sql
SELECT DATABASE();
SOURCE migrations/001_users.sql
```

程序使用参数化单条 INSERT 和 MySQL 默认自动提交。保持 autocommit=1。用户名和邮箱分别有唯一索引，区分大小写，邮箱域名由服务规范化。邮箱列扩展至 254 字符。未进行历史数据迁移。

向 POST /api/auth/register 发送 JSON 字段 username、email、password，并提供 X-CSRF-Protection 头，值为 1。允许无 Origin、同源或白名单来源。AUTH_ALLOWED_ORIGINS 为逗号分隔列表，默认允许 http://localhost:5173 和 http://127.0.0.1:5173。前端保持同源代理，尚未启用跨域访问。

- 201 只返回 id、username、email，不创建会话或签发凭证。
- 403 表示请求保护校验失败。409 表示用户名或邮箱重复。422 表示字段或 JSON 无效。其他数据库错误返回 500。
- 用户名 2 至 64 个字符。密码至少 6 个字符，bcrypt 成本 12。Go 对 UTF-8 超过 72 字节的密码返回 422，与 Python 声明的 128 字符上限不同。每进程最多同时执行 4 个注册哈希，超出返回 503。请求体限制为 16 KiB。
- 邮箱使用 net/mail 和 IDNA 规范化，特殊邮箱格式与 Python EmailStr 的完全一致性尚未验证。

集成测试默认跳过。仅为全新的空测试库设置 M02_EMPTY_TEST_DSN 后运行 go test -count=1 -v ./...。测试会创建 users 表并保留合成账号，重复测试请使用新的空库。不要指向业务库。

## M03 登录与会话

启动前配置 MYSQL_DSN 和 JWT_SECRET。后者必须是至少 32 字节的随机密钥，由各 API 实例共享，不能使用 Python 示例默认值。服务仅支持 HS256。密钥或配置变化后重启实例。更新密钥会使现有访问令牌失效，刷新会话独立存储。

确认目标为独立测试库。在已完成 001_users.sql 的库中，从 backend 目录启动 MySQL 客户端执行一次以下命令。

```sql
SELECT DATABASE();
SOURCE migrations/002_auth_sessions.sql
```

| 配置项 | 默认值 | 用途 |
| --- | --- | --- |
| JWT_EXPIRE_MINUTES | 15 | 访问令牌有效分钟数 |
| REFRESH_EXPIRE_DAYS | 7 | 固定登录期限，1 到 30 天 |
| REFRESH_COOKIE_SECURE | false | 本地 HTTP 调试，HTTPS 部署设为 true |
| AUTH_MAX_ACTIVE_SESSIONS_PER_USER | 20 | 每个用户的有效会话上限 |

写请求遵循 M02 的来源和请求头约定。以下路径相对于 /api/auth。

- POST /login 接收 email 和 password，返回 access_token、session_id、token_type 和 expires_in。邮箱或密码错误返回 401。事务锁定用户行并复核凭证与会话数，配额满返回 409。登录校验最多同时运行 4 个 bcrypt，服务忙返回 503。
- GET /me 使用 Bearer 访问令牌，并核对用户、会话和数据库到期时间。会话失效返回 401。
- POST /sessions/{sid}/refresh 校验该路径的 ai_career_tab_refresh Cookie 和数据库中的 SHA-256 摘要，签发新访问令牌，不延长会话。Cookie 为 HttpOnly、SameSite=Strict，路径限定为 /api/auth/sessions/{sid}/。
- POST /sessions/{sid}/logout 删除目标会话及对应 Cookie，返回 204。已退出可重复调用。活跃会话凭证不匹配时返回 401。旧 POST /refresh 和 /logout 返回 410。

集成测试使用 M03_EMPTY_TEST_DSN 指向另一个全新空库，执行 go test -count=1 -v ./... 会建立两张表并写入合成数据。不要与 M02_EMPTY_TEST_DSN 共用库。自动化覆盖同账号会话配额、跨会话凭证拒绝、刷新、过期与退出。浏览器标签页恢复和前端切换仍待验证。历史登录会话不导入。

## M04 简历与版本管理

确认目标为已完成 001 和 002 的独立 MySQL 测试库，从 backend 目录启动 MySQL 客户端并执行一次。

```sql
SELECT DATABASE();
SOURCE migrations/003_resumes.sql
```

所有接口均需 M03 Bearer 令牌。列表仅返回本人数据，其他用户的简历与不存在的简历均返回 404。

| 请求 | 行为 |
| --- | --- |
| POST /api/resumes | JSON 传入 title、content 和可选布尔值 is_active，默认启用，返回 201 |
| POST /api/resumes/upload | multipart 表单传入 file 和可选 title，提取正文并启用新版本，返回 201 |
| GET /api/resumes | 按版本号降序返回含正文的数组 |
| GET /api/resumes/{id} | 返回指定版本 |
| PATCH /api/resumes/{id} | 修改 title 或 is_active，正文变动须创建新版本 |
| DELETE /api/resumes/{id} | 删除后返回 204，若删除当前版本则启用剩余的最高版本 |

同一用户的写入先锁定 users 行，再按现存最大版本号加一分配版本。删除最高版本后编号可能复用，引用请使用 id。唯一索引限制每人每个版本号仅一条，每人最多一份启用的简历。显式停用允许没有当前版本。

### 上传范围与兼容性

- 新建 JSON 和单个文件各限 10 MiB。新建标题和正文去除首尾空白后不能为空，标题最长 128 个字符。上传未提供标题时使用文件名。仅保存正文和版本信息。
- TXT 使用 UTF-8，DOCX 读取主文档的正文段落，主 XML 上限 20 MiB。PDF 使用独立 Go 子进程读取文本层，最多 100 页、3 秒、同时 2 个任务。内存目标为软限制。无 OCR，复杂排版、字体与原 Python 提取效果可能有差异。
- M04_EMPTY_TEST_DSN 指向单独的新空库，连接参数须包含 parseTime=true。运行 go test -count=1 -v ./... 会创建三张表和合成数据，不能与 M02、M03 测试共用库。
- Windows 临时 MySQL 9.0.1 验证了同账号 8 路并发创建、跨账号拒绝、重命名、启用、删除回退和未启用草稿。另用编译后的服务上传中文 TXT、中文 DOCX 和简单英文 PDF 并核对正文。未切换前端或导入历史简历。

## M05-1 聊天会话与历史消息

确认使用已完成 001 至 003 的独立测试库。在 backend 目录启动 MySQL 客户端并执行一次。

```sql
SELECT DATABASE();
SOURCE migrations/004_chat_history.sql
```

接口沿用 M03 的 Bearer 身份校验。聊天会话 ID 与认证会话 ID 独立。

| 请求 | 行为 |
| --- | --- |
| GET /api/chat/sessions | 仅返回本人会话，最近更新的排在前面，时间相同时用 ID 排序 |
| GET /api/chat/sessions/{sid}/messages | 按会话内序号读取消息。已存在的空会话返回空数组 |
| DELETE /api/chat/sessions/{sid} | 删除会话和所属消息，成功返回 204。待生成的会话返回 409 |

无效或失效的访问令牌返回 401。会话不属于当前账号或不存在时均返回 404。删除关联简历会将 resume_id 置空，保留聊天历史。

### 供后续任务模块使用

- beginChatTurn 在调用方事务中创建会话或锁定本人已有会话，校验简历和业务类型，按顺序写入用户消息、助手占位消息，并记录 pending_message_id。首条消息的前 40 个字符作为标题。
- finishChatTurn 仅接受匹配当前占位消息的回复并清除待处理标记。两个函数都由调用方决定提交或回滚。M05-2 已将任务受理、结束和失败状态与对应写入放在同一事务中。
- 本阶段没有单独创建会话或写入消息的公共接口。任务和 Worker 见 M05-2。没有导入旧历史时，新库的会话列表为空。
- M06-5 已接入附件历史回读和引用释放。M08-2 同时保护面试快照引用。

设置 M051_EMPTY_TEST_DSN，指向单独的空库并带 parseTime=true。在 backend 运行 go test -count=1 -v ./...，测试会创建 001 至 004 的表及合成账号。不要与其他模块的测试库共用。

## M05-2 异步聊天任务与 Worker

目前仅供隔离联调。应用默认关闭受理，未配置执行服务时请保持关闭。在已完成 001 至 004 的独立 MySQL 测试库，从 backend 目录启动 MySQL 客户端执行一次。

```sql
SELECT DATABASE();
SOURCE migrations/005_chat_runs.sql
```

API 和 Worker 使用同一 MYSQL_DSN 并显式设置 CHAT_RUNS_ENABLED=true。API 另需 JWT_SECRET。默认本机执行模式下，Worker 另需 RUN_EXECUTOR_URL，指向可信的本机 HTTP 服务，地址必须使用 127.0.0.1 或 [::1] 和明确端口，不跟随重定向。启动该服务后，在两个终端从 backend 分别运行 go run . 和 go run . --worker。

执行服务接收 POST JSON，包含 request、history、agent_type、raw_jd、jd_version、resume_context、jd_context 和 end_interview。快照可能包含简历和完整聊天内容，只用合成数据联调。成功响应为 HTTP 200 JSON，result_text 为非空正文，structured_json 可为 null 或序列化后的 JSON 字符串。JD、简历和普通面试可按 M07-1 至 M07-3 切换至 Go 内置模型调用。执行服务故障返回 failed，错误码 executor_error。

| 接口 | 说明 |
| --- | --- |
| POST /api/chat/runs | 提交普通文本任务，返回当前任务快照 |
| GET /api/chat/runs/{id} | 查询本人任务，其他账号返回 404 |
| GET /api/chat/runs?session_id=... | 返回本人会话最新一条任务组成的数组，无记录返回空数组 |

请求示例（使用 M03 Bearer 令牌）

```json
{"client_request_id":"demo-001","mode":"new","agent_type":"jd","content":"招聘 Go 开发工程师"}
```

- 同账号相同请求 ID 和相同输入返回原任务，输入变化返回 409。删除会话会级联删除其任务，幂等范围以记录存续期为限。可选 agent_type 为 jd、resume、interview。followup 与 JD 的 update 需要 session_id。附件配置见 M06-5。项目面试尚未开放。
- 受理事务锁定 chat_admission 单行，检查用户及总配额，原子保存消息、输入快照和任务。CHAT_RUNS_PER_USER 默认 3，CHAT_RUNS_CAPACITY 默认 100。配额统计 queued 和 running，超限返回 429。关闭开关仍允许读取已存在的任务。
- Worker 使用 FOR UPDATE SKIP LOCKED 领取任务。RUN_WORKER_CONCURRENCY 默认每进程 2，范围 1 到 16。RUN_LEASE_SECONDS 默认 60，每秒检查并续约。RUN_TIMEOUT 默认 600 秒。完成时校验 Worker、尝试次数和租期，原子更新任务与回复。
- 实时观察见 M05-3。取消、重试和超时处理见 M05-4。

给 M052_EMPTY_TEST_DSN 指定独立空库并带 parseTime=true，运行 go test -count=1 -v ./... 会建立 001 至 005 的表。Windows 临时 MySQL 9.0.1 上另用本地 HTTP 替身、两个独立 Worker 各一个并发槽，验证 8 个合成任务各执行一次并写入历史。该结果不覆盖进程崩溃、真实模型或长时续约。

## M05-3 Redis Streams 与 SSE

沿用 001 至 005 的测试库，无新增 MySQL 迁移。API 和 Worker 使用相同的 REDIS_URL、RUN_ENVIRONMENT，并按 M05-2 启动。开启任务时默认连接 redis://127.0.0.1:6379/0，环境名默认 development。请使用隔离的测试实例。事件中含回复正文，需限制 Redis 访问权限。RUN_EVENT_LIMIT 默认每个任务 2000 条，RUN_EVENT_TTL 默认终态保留 86400 秒。活动快照和流每次发布刷新至少 24 小时的过期时间。删除 MySQL 会话后接口不再允许读取，Redis 副本按过期时间清除。

使用 Bearer 令牌请求 GET /api/chat/runs/{id}/events?after=0-0。前端用 fetch 读取 text/event-stream。连接时始终发送最新完整 snapshot 及其 Redis 游标，替换客户端状态，再读取游标之后的增量。after 接受 Redis 数字游标格式，重连不会逐条重发快照之前的旧事件。

- status 携带 phase，token 携带 content。原子更新快照和事件，按 attempt 拒绝旧尝试覆盖。若裁剪导致事件不连续，则用新快照恢复。无法恢复时发 unavailable 并结束连接。
- MySQL 提交后才确认终态。成功发 completed，其他终态使用对应状态名。完成后重连读取 MySQL 快照和终态，无需 Redis。
- 等待 Redis 时不占用数据库连接。每批发送前复核认证和归属，认证失效发 auth_expired。断开观察不会取消 Worker。Redis 发布失败时本次执行停止增量推送，仍尝试写入 MySQL 终态。部分正文由 M05-4 的 Worker 定期保存。
- 原执行服务的普通 JSON 响应继续受支持，只在完成后提供正文。实时模式要求执行服务返回 application/x-ndjson，逐行写入并及时刷新，例如

```jsonl
{"token":"第一段"}
{"token":"第二段"}
{"done":true}
```

最后一行可以附带 structured_json 字符串。未收到 done 就断流按执行失败处理。真实模型、浏览器页面及反向代理缓冲尚未联调。

将 M053_TEST_REDIS_URL 指向独立 Redis，再运行 go test -count=1 -v ./... 可验证裁剪、旧尝试保护、游标读取和过期时间。数据库测试仍需各模块单独的空库。

## M05-4 取消、重试与故障恢复

沿用 001 至 005 的 MySQL 迁移。更新 API 和所有 Worker，保持各进程的超时设置一致。使用 M03 的 Bearer 令牌调用 POST /api/chat/runs/{id}/cancel，不需要请求体。其他账号收到 404。关闭任务受理后仍可查询和请求取消已有任务。

| 情况 | 结果 |
| --- | --- |
| 取消排队任务 | 直接返回 cancelled，释放会话和配额 |
| 取消运行中任务 | 先返回 cancel_requested=true。Worker 检测后取消上游 HTTP 请求，保留部分正文并提交 cancelled |
| 重复取消或与正常完成同时发生 | 按事务顺序决定，已提交的终态不会被覆盖 |
| 排队超时 | failed，错误码 queue_timeout，过期任务不能再被领取 |
| 运行超时 | failed，错误码 run_timeout |
| Worker 失联 | 租约过期后标为 interrupted，错误码 worker_lost。已有取消请求则标为 cancelled |

RUN_QUEUE_TIMEOUT 默认 300 秒，允许 10 至 86400 秒。运行中的 Worker 每秒检查取消、续租并保存已收到的文本。进程崩溃时只能保留最近一次成功提交的内容。上游 HTTP 连接断开后，外部服务是否继续计算取决于该服务的实现。终态以 MySQL 为准，Redis 只用于观察。

每个 Worker 有独立的恢复循环，每轮最多检查 50 个过期任务，逐条加锁复核。全部 Worker 停止时自动检查暂停，重启后继续。尚未开始且未超时的任务仍可领取。已开始的任务不会由其他 Worker 自动重新执行。

- 提交响应丢失时，使用相同 client_request_id 和相同请求体再次提交，取回原任务。
- 用户主动重新生成时，通过 POST /api/chat/runs 使用新的 client_request_id。沿用会话时指定 session_id 和对应 mode，按新一轮写入消息。旧任务和部分回复保留在历史中。重复提交 JD 补充信息时应注意 update 会追加内容。
- MySQL 检查点、终态和取消事务遇到死锁或锁等待超时，在上下文有效期内最多重试两次。数据库重试不会重新调用执行服务。

用 M052_EMPTY_TEST_DSN 指向新的空测试库，运行 go test -count=1 -v ./... 可运行取消、过期、迟到写入保护及重新提交测试。其他模块仍需各自独立的测试库。

## M06-1 附件元数据、本地存储与配额

上传初始化默认关闭。仅在已完成 001 至 005 的独立测试库中，从 backend 目录启动 MySQL 客户端执行一次。

```sql
SELECT DATABASE();
SOURCE migrations/006_attachments.sql
```

迁移创建七张业务表，覆盖原件、上传、分片、处理任务、文本段、消息引用和附件聊天请求。另有 attachment_admission 单行锁表，供共用数据库和存储卷的 API 实例串行预留空间。此锁独立于聊天任务受理锁。

| 配置 | 默认值 | 作用 |
| --- | --- | --- |
| CHAT_ATTACHMENTS_ENABLED | false | 打开初始化、写入分片及完成接口，关闭时已登录请求返回 503 |
| ATTACHMENT_STORAGE_ROOT | .attachment-data | 默认相对服务工作目录，多个进程请指向同一专用绝对路径 |
| ATTACHMENT_MIN_FREE_BYTES | 268435456 | 保留 256 MiB 磁盘空间 |
| ATTACHMENT_LIMITS | 下表所列字段 | JSON 对象，可覆盖部分字段 |

| 字段 | 默认值 |
| --- | --- |
| document_bytes | 104857600（100 MiB） |
| user_bytes | 1073741824（1 GiB） |
| active_uploads_per_user | 4 |
| chunk_bytes | 4194304（4 MiB） |
| upload_ttl_seconds | 86400（24 小时） |
| files_per_message | 5 |
| message_bytes | 209715200（200 MiB） |
| unlinked_ttl_seconds | 604800（7 天） |

POST /api/attachments/uploads 使用 M03 Bearer 认证。提交 client_upload_id、filename、size_bytes、sha256（64 位小写十六进制）和可选 declared_media_type。当前接受 TXT、MD、PDF、DOCX 的上传声明。声明校验不能证明实际文件类型。旧 DOC 尚未开放。

- 201 返回上传和附件 ID、分片参数、过期时间及确认进度。同账号相同请求编号和元数据重放不会再次占用配额。改用同一编号提交不同文件返回 409，过期返回 410。
- 账号用量包括未删除的已上传文件、未过期的上传预留、校验中预留。文件或账号超限返回 413，格式不支持返回 415，参数无效返回 422，活跃数量超限返回 429。磁盘不足返回 503。
- 磁盘检查按全部活跃预留和新请求的两倍估算分片及合并空间，再加最低剩余空间。该检查不阻止其他应用写入同一磁盘。存储卷须支持同目录硬链接。文件名只作元数据，磁盘键由服务端 ID 和序号生成。
- 到期后上传预留不再计入配额，记录仍保留。自动清理和聊天引用尚未接入。

设置 M061_EMPTY_TEST_DSN 指向独立空库，进入 backend 运行 go test -count=1 -v ./...。测试会创建 001 至 006 的表。Windows 本地临时目录验证并发写入和 SHA-256 校验，MySQL 验证初始化幂等与配额并发。跨账号争用磁盘测试使用模拟剩余字节数。

## M06-2 分片上传、暂停与续传

沿用 006 表结构和 Bearer 认证。下列路径均相对 /api/attachments/uploads。关闭 CHAT_ATTACHMENTS_ENABLED 后，仍允许查询和取消本人已有上传。保留原存储路径以便清理文件。

| 方法和路径 | 行为 |
| --- | --- |
| GET 根路径 | 按创建顺序列出本人未过期的 uploading 任务 |
| GET /{id} | 查询状态、confirmed_indices 和 confirmed_bytes。非本人返回 404，过期返回 410 |
| PUT /{id}/chunks/{index} | 序号从 0 开始，Content-Type 为 application/octet-stream，X-Chunk-SHA256 为该分片的小写 SHA-256。末片按剩余长度发送 |
| POST /{id}/complete | 缺片返回 409 和 details.missing_indices。齐全后返回 202，进入 verifying，重复提交不会重复排队 |
| DELETE /{id} | 取消上传、释放预留、撤销任务并清理分片。可重试，成功返回 204。已上传的原件返回 409 |

暂停时客户端中止当前请求。恢复时先查询服务端进度，只补传未确认的分片。分片请求时限为两分钟，流式校验期间不持有数据库行锁。发布前重新加锁检查状态。相同序号和内容可重传，内容冲突返回 409，超长返回 413，长度不足或摘要不符返回 422。

M061_EMPTY_TEST_DSN 的 TestAttachmentMySQL/transfer 覆盖乱序续传、并发重传、重复完成和取消清理。完成接口仅将 finalize 任务写入 MySQL，整文件校验和解析由 M06-3 Worker 处理。尚未切换前端。

## M06-3 原件合并与异步解析

API 和附件 Worker 共用 006 表结构、MySQL 库和专用存储卷。仅在完成迁移的测试环境启用。分别为两个进程设置 MYSQL_DSN、CHAT_ATTACHMENTS_ENABLED=true、相同的 ATTACHMENT_STORAGE_ROOT 绝对路径和容量参数。从 backend 在独立终端启动附件 Worker。

```powershell
go run . --attachment-worker
```

附件 Worker 直接从 MySQL 领取任务，无需 Redis、聊天执行器或 JWT 密钥。每个进程一次处理一项，可启动多个进程。未启动时，完整上传将停在 verifying。

1. finalize 按序读取分片，校验各片长度和整文件 SHA-256。发布时检查租约和上传版本，原件通过硬链接发布。若发布后数据库提交中断，重试先验证已有原件。上传状态变为 uploaded、释放预留和排入 parse 同事务提交，随后清理分片文件。
2. parse 再次验证原件，在独立子进程中提取文本。按版本保存片段、页码或章节、覆盖范围与警告。上传成功仍可能解析失败，需独立检查 parse_status。
3. 租约 30 秒，每 10 秒续期。租约过期可接管，最多领取四次。文件无效直接失败，暂时性错误可重试。合并与解析分别使用 120 秒任务预算。Windows 解析子进程通过 Job Object 限制为 512 MiB 和单进程，Linux/macOS 使用 Go 软内存限制。

支持 UTF-8 TXT/MD、PDF 和 DOCX 正文与表格。最多提取 500 万字符、4096 段，每段最多 16384 字符。PDF 最多检查 500 页，全为空白时标记 needs_ocr，不执行 OCR。DOCX 最多 10000 个条目、单项 100 MiB、展开共 200 MiB。达到截断条件或含未提取结构时可返回 partial。旧 DOC 和聊天引用写入尚未接入。

使用 M061_EMPTY_TEST_DSN 独立空库运行 go test -count=1 -v ./...，TestAttachmentMySQL/leases 覆盖过期接管、取消、重试上限与版本写入。解析库与 Python 不同，复杂版面、字体和图片的提取结果可能不同。

## M06-4 附件管理与过期清理

沿用 006 表结构和 Bearer 认证。以下路径相对 /api/attachments/{id}，id 使用 attachment_id。非本人、已删除或不存在的附件返回 404。关闭上传开关后仍允许管理已有附件，解析重试返回 503。

| 请求 | 行为 |
| --- | --- |
| GET 根路径 | 返回上传与解析状态、版本、覆盖范围、警告、失败原因和允许的操作 |
| GET /preview?cursor=0 | 只读 ready 或 partial 的当前解析版本，每页最多十段。使用 next_cursor 继续，null 表示结束 |
| GET /download | 下载本人已上传的原件，支持范围请求，禁止缓存和内容类型嗅探 |
| GET /sessions | 返回本人关联聊天会话，按创建时间倒序去重 |
| POST /retry | 未受引用保护的解析失败附件可重试，返回 202 和新 generation，由附件 Worker 处理 |
| DELETE 根路径 | 正在处理或被引用时返回 409。成功返回 204，清除文本和原件，保留删除标记以便补清文件 |

当前引用保护检查 chat_message_attachments。附件聊天写入与保留期刷新见 M06-5。面试快照和索引表尚未迁移，接入前需补齐引用保护。

从 backend 使用与 API 一致的 MYSQL_DSN 和专用 ATTACHMENT_STORAGE_ROOT。先执行只读预览，核对数据库、目录、过期数、配额修复数、缺失原件和待删除文件数量。不同数据库不得共用附件根目录，旧的无记录目录可能被视为孤立文件。

```powershell
go run . --maintain-attachments
```

仅在确认目标和清理范围后才可追加 --execute --confirm-database "<预览中的 database>" --confirm-root "<预览中的 root>"。未设置定时任务。上传过期按 expires_at 判断，已上传或失败且未关联的附件按 updated_at 计算，默认保留七天。跳过有聊天引用、排队或运行中任务的附件。先提交删除标记，再清理对应文件。重复运行可补清中断后残留的原件。维护只识别服务端约定的文件名，跳过符号链接。

设置 M061_EMPTY_TEST_DSN 指向独立空库后，go test -count=1 -v ./... 中的 TestAttachmentMySQL/management 验证账号隔离、原件下载、分页、引用保护和清理幂等。

## M06-5 聊天任务中的附件全文

使用 001 至 006 的 MySQL 表、Redis、附件 Worker 和聊天 Worker。附件上传与模型容量独立。GET /api/attachments/capabilities 需要登录，返回格式、上传限制和全文模式可用性。该接口检查配置，不探测执行器、模型或 Worker 在线状态。

在 API 和聊天 Worker 上统一配置 CHAT_ATTACHMENTS_ENABLED=true、OPENAI_MODEL、OPENAI_BASE_URL、ATTACHMENT_VERIFIED_MODEL、ATTACHMENT_VERIFIED_BASE_URL。仅在实际核验提供方容量后填写对应模型与端点，并设置 ATTACHMENT_CONTEXT_TOKENS（默认 0，关闭）大于 ATTACHMENT_OUTPUT_TOKENS（默认 2048）。端点不得含凭证、查询串或片段。Worker 执行前复核已保存的模型、端点与预算。

POST /api/chat/runs 支持 JD、简历和普通模拟面试。沿用原请求字段，增加以下可选字段。

| 字段 | 约束 |
| --- | --- |
| attachment_ids | 有序且不重复，默认每条最多 5 个，原件合计不超过 200 MiB |
| attachment_versions | 附件 ID 到当前 result_version 的映射，须与 ID 列表完全对应 |
| accepted_partial_versions | 对部分解析结果逐个确认具体版本 |
| history_attachment_message_id | 仅可引用本人当前会话中已有附件的用户消息，与新附件互斥 |
| context_mode | 仅支持 full_text |

可单独发送附件。结束面试须另发一轮。超预算时整轮回滚，不截断附件。任务、消息与附件引用在同一事务写入。聊天历史返回来源、context_usage 和 generation_status，SSE 通过 attachment_context 返回同一份来源与用量，不含附件正文。删除最后一个关联会话后重新计算原件保留期。

执行器收到的 input_json 快照包含 attachment_messages（按顺序排列的 role/content 数组，用户问题在最后）、attachment_usage、verified_model 和 verified_endpoint。执行器须按此消息顺序调用对应模型，并遵守 reserved_output_tokens 上限。估算使用 UTF-8 字节数加消息开销。JD 新建和更新会把附件数据计入 raw_jd，累计上限 50000 字符，单独保存 attachment_extraction 预算。快照含敏感全文，避免记录请求体。

使用 M061_EMPTY_TEST_DSN 指向独立空库运行 TestAttachmentMySQL/chat。Windows 本地使用合成资料和 HTTP 执行器替身验证 Go 聊天任务、SSE 和引用释放。真实模型、浏览器和 Python 旧版同步流入口未覆盖。全文模式不提供向量检索。

## M07-1 JD 分析与结构化提取

复用 M05 的 /api/chat/runs、MySQL 任务表、Redis 事件和取消接口，无新增迁移。仅迁移 agent_type=jd。Worker 默认 JD_EXECUTOR=local，继续使用 RUN_EXECUTOR_URL。需要启用 Go 直接调用时，在聊天 Worker 进程设置以下环境变量，再运行 go run . --worker。

| 变量 | 用途 |
| --- | --- |
| JD_EXECUTOR | openai 启用内置 JD 执行器 |
| OPENAI_BASE_URL | 兼容服务的 HTTPS 基地址，包含服务要求的版本路径。程序追加 /chat/completions。仅本机回环允许 HTTP，不跟随重定向 |
| OPENAI_MODEL | 提供方的模型标识 |
| OPENAI_API_KEY | 仅通过运行环境提供，禁止提交到仓库 |
| RUN_EXECUTOR_URL | 可选。配置时，其他任务继续交给本机执行服务。未配置时，该 Worker 只领取已启用内置执行器的任务 |

同一队列中的所有通用 Worker 都能领取 JD，请统一配置后再启用。仅启动 JD Worker 时不要提交其他类型的任务，否则可能排队超时。继续使用 CHAT_RUNS_ENABLED 和 M05 的 MySQL、Redis 与超时设置。附件需额外满足 M06-5 的模型和预算配置。启用后会向所选提供方发送岗位信息、对话上下文和选定的附件全文。

- new 和 update 先流式生成分析，收到 [DONE] 后保存分析正文并进入 structured 阶段，再用累计岗位原文独立提取 JSON。update 将补充信息追加到原文。followup 仅生成答复，保留原结构化结果。
- skills、responsibilities、hard_requirements 必须为字符串数组，summary 必须为字符串。移除额外字段，拒绝没有有效内容的结果。只有成功提交的结果会更新 chat_sessions.jd_content。
- 提取失败保留分析正文，任务返回 failed、structured 和 structured_failed。取消和租约检查沿用 M05，两个阶段共用 RUN_TIMEOUT。不会自动重试提供方调用。

go test ./... 覆盖字段校验和断流。设置 M052_EMPTY_TEST_DSN 指向独立空库后，TestRunMySQL/JD 通过本机 HTTP 替身验证新建、追问、更新失败和专用 Worker 领取范围。尚未验证真实提供方的输出质量和浏览器交互。

## M07-2 简历诊断与优化

沿用 M04 简历版本、M05 聊天任务和 M06 附件表，无新增数据库迁移。原前端仍连接 Python。

在聊天 Worker 进程设置 RESUME_EXECUTOR=openai，按 M07-1 配置 OPENAI_BASE_URL、OPENAI_MODEL 和 OPENAI_API_KEY，运行 go run . --worker。默认使用 local。JD_EXECUTOR 与 RESUME_EXECUTOR 独立选择，内置执行器共用同一组模型配置。

- 仅启用 RESUME_EXECUTOR=openai 且不设置 RUN_EXECUTOR_URL 时，该 Worker 只领取简历任务。两个内置执行器都启用时可同时处理 JD 和简历。
- 设置 RUN_EXECUTOR_URL 后，未启用内置执行器的任务仍由本机服务处理。通用 Worker 可领取所有类型，同一队列需统一路由配置。启用模型调用前确认允许向所选服务发送简历、岗位、历史和本轮附件。

向 POST /api/chat/runs 提交 agent_type=resume。新建会话示例使用合成数据，实际请求请生成唯一 client_request_id，resume_id 使用本人已有版本的 ID。

```json
{
  "client_request_id": "resume-demo-1",
  "agent_type": "resume",
  "mode": "new",
  "resume_id": "0123456789abcdef0123456789abcdef",
  "jd_context": {"skills": ["Go", "MySQL"], "summary": "后端开发"},
  "content": "请指出项目经历中缺少哪些证据，并给出改写建议。"
}
```

- resume_id 和 jd_context 可选。普通请求按简历顾问提示词、简历前 8000 个 Unicode 字符、会话 JD、历史消息、当前问题排序。带附件时复用 M06-5 已校验的消息和输出预算。任务快照仍包含原始简历，截取范围仅适用于模型消息中的简历上下文。
- 追问使用新请求 ID、原 session_id 和 mode=followup。切换当前简历不会改变旧会话绑定，若要使用另一版本请新建会话。
- 每轮只发起一次流式生成，回复以 Markdown 文本保存，structured_json 为空。缺少流结束标记时任务失败，保留已收到的文字。
- 诊断不会自动写入简历。用户选择保存时，沿用 POST /api/resumes 提交标题、最近一次助手回复全文和 is_active=true，创建新的当前版本并保留原件。

在独立空库配置 M052_EMPTY_TEST_DSN 后运行 go test -count=1 -v ./...。TestRunMySQL/resume 覆盖专用 Worker 领取范围、简历绑定、追问、保存版本及断流。合成数据已通过本机 HTTP 模型替身联调，未验证真实模型建议质量或浏览器交互。

## M07-3 普通模拟面试与评价

复用聊天任务、MySQL 的 chat_sessions.feedback 和 Redis 事件，无新增迁移。仅支持普通面试。个人项目资料的检索、引用和报告属于 M08。

在聊天 Worker 设置 INTERVIEW_EXECUTOR=openai，按 M07-1 配置模型、端点和密钥，运行 go run . --worker。默认仍为 local。三个内置执行器独立启用，共用 OPENAI_MODEL、OPENAI_BASE_URL 和 OPENAI_API_KEY。未设置 RUN_EXECUTOR_URL 时，Worker 只领取启用的类型。设置该地址后，未启用的类型仍交给本机执行服务。

通过 POST /api/chat/runs 发送 agent_type=interview 的请求。每一轮使用独立 client_request_id。同一请求重发时保留原 ID。

1. 首轮使用 mode=new，content 可填“开始面试”，可选 resume_id 与 jd_context。追问使用 mode=followup、原 session_id 和本轮回答。模型按普通面试提示词流式生成问题，支持 M06-5 的本轮附件。
2. 结束时单独提交一轮，设置 end_interview=true、content 为“结束面试”，不携带附件。兼容正文包含“结束面试”或“面试结束”，或去除首尾空白后等于“结束”的触发方式。
3. 内置 Worker 进入 feedback 阶段，非流式请求评价。沿用 Python 的字符上限，每条消息取前 2000 个字符，带角色标签的合并文本取前 12000 个字符，长对话末尾可能不参与评分。另传目标 JD 和前 8000 个简历字符，评价时不重复附加文件全文。
4. 成功时把助手摘要、任务 structured_json、会话 feedback 和 completed 状态写入同一事务。通过 GET /api/chat/sessions 读取本人报告。摘要最多展示六条建议和五项评分，结构化结果保留完整列表。

内置评价要求总体和分项评分为 0 至 10 的整数，总结、分项名称和理由、改进标题和详情非空，至少一项评分和一条建议。优先级为 high、medium 或 low。模型返回无效结果时任务失败，错误码为 feedback_failed，不生成兜底零分。失败或取消后会话仍为 active，可用新请求 ID 重试。完成后拒绝追加新一轮。

M052_EMPTY_TEST_DSN 指向独立空库时，go test -count=1 -v ./... 中的 TestRunMySQL/interview 覆盖多轮对话、失败重试、报告读取和完成状态。Windows 临时环境使用合成数据和本机模型替身，未验证真实模型评分质量与浏览器页面。

## M07-4 语音识别 STT

API 进程提供 POST /api/stt/transcribe，使用现有 Bearer 登录会话。无需聊天 Worker、Redis 或新表。传入 multipart/form-data 表单，file 为录音文件，language 为可选语言，默认 zh。成功时返回 {"text":"转写内容"}。前端仍连接 Python。

在 API 进程启动前显式配置转写地址和密钥，修改后重启 API。请确认录音可以发送至指定服务。Go 不自动选择外部提供方。

| 环境变量 | 用途 |
| --- | --- |
| OPENAI_API_KEY | 服务商凭证，通过运行环境注入，勿提交到仓库 |
| STT_TRANSCRIBE_URL | 完整转写地址，优先于下方两项。远程使用 HTTPS，仅回环测试允许 HTTP，不跟随重定向 |
| OPENAI_BASE_URL | 未指定完整地址时必填，包含版本路径 |
| STT_TRANSCRIBE_PATH | 默认 /audio/transcriptions |
| STT_MODEL | 默认 whisper-1 |
| STT_TIMEOUT_SECONDS | 服务商请求超时，默认 120 秒，允许 0.001 至 3600 秒 |
| FFMPEG_BIN | FFmpeg 可执行文件或所在目录，不填则从 PATH 查找 |

- 按 RIFF/WAVE 文件头判断 WAV 并透传。其他录音经 FFmpeg 管道转成 16 kHz、单声道、16 位 PCM WAV，音量系数 1.5。转码最长 30 秒。API 不将录音或转写结果写入业务库或临时文件。
- 每个 API 进程最多同时处理四个请求。上传和转码结果各限制 25 MiB，上传至少 1024 字节，转码后的 WAV 至少 5000 字节。超限返回 413，并发繁忙返回 429。未配置返回 503，无法启动 FFmpeg 返回 500。
- 兼容 text、transcript、transcription、transcript_text、result 字符串字段。上游错误或空结果返回 502，超时返回 504，不回传上游响应原文。
- 在 backend 设置 STT_TEST_FFMPEG 为支持 libopus 的 FFmpeg 可执行文件路径，运行 go test -count=1 -v -run TestSpeech ./...。未设置时跳过实际转码测试。Windows 已用合成音频、真实 FFmpeg 和本机转写替身验证；未验收浏览器麦克风和真实服务商识别效果。

## M07-5 语音合成 TTS

在 API 进程配置语音服务并重启。POST /api/tts/synthesize 沿用 Bearer 登录会话，无需新表、聊天 Worker 或 FFmpeg。原前端仍连接 Python。

```json
{"text":"请介绍一个你参与的项目。"}
```

text 必填，接受 1 至 4000 个 Unicode 字符，拒绝纯空白。可选 voice 和 model 覆盖本次请求的默认值。API 使用 input 字段发送原文，向客户端返回音频二进制，供前端按 Blob 播放。API 不持久化文本和音频。启用前请确认允许向服务商发送待朗读内容。

| API 环境变量 | 用途 |
| --- | --- |
| OPENAI_API_KEY | 与 STT 共用的服务商凭证，只通过环境配置注入 |
| TTS_SPEECH_URL | 完整合成地址，优先于基地址与路径。远程使用 HTTPS，HTTP 仅限回环，不跟随重定向 |
| OPENAI_BASE_URL | 未配置完整地址时必填，包含版本路径 |
| TTS_SPEECH_PATH | 默认 /audio/speech |
| TTS_MODEL | 默认 tts-1 |
| TTS_VOICE | 默认 alloy |
| TTS_RESPONSE_FORMAT | 默认 mp3，可配置 wav、opus、aac、flac、pcm、ogg、webm 或 m4a。需服务商支持，浏览器播放建议优先使用 MP3 |
| TTS_TIMEOUT_SECONDS | 默认 120 秒，允许 0.001 至 3600 秒 |

每个 API 进程最多四个并发合成请求。JSON 请求上限 64 KiB，音频上限 25 MiB。响应禁止缓存。上游未指明音频类型或只返回通用二进制类型时按配置补充。未配置返回 503，上游失败、空响应或非音频媒体类型返回 502，超时返回 504。错误响应不包含服务商返回的原文。

进入 backend 运行 go test -count=1 -run TestSynthesis ./...。Windows 临时环境使用本机 HTTP 替身与 FFmpeg 测试音频验证二进制传输和解码。真实语音合成质量和浏览器播放尚未验收。

## M08-1 项目面试准备页查询

三个 GET 接口都需要登录，响应禁止缓存。沿用 MySQL 迁移 001 至 006，无新增表。

- `/api/interviews/capabilities` 返回 interview-v1。`INTERVIEW_PROJECT_ENABLED` 默认关闭。开启且 007 表和快照配置就绪后返回 `preparation_enabled=true`。执行开关 `enabled` 仍为 false。
- `/api/interviews/upload-capabilities` 在项目开关开启且已启用 M06 附件服务（`CHAT_ATTACHMENTS_ENABLED=true`）时提供 TXT、MD、PDF、DOCX 的上传限制。复用附件上传接口和解析 Worker，无需聊天模型容量配置。修改开关后重启 API。
- `/api/interviews/materials?offset=0` 在关闭开关时仍允许查询本人未删除的资料。每页最多 50 条，使用返回的 `next_offset` 继续，null 表示结束。`can_prepare` 仅表示文件格式、上传和解析状态符合要求，partial 仍需按版本确认。索引状态见 M08-3e。



## M08-2 项目面试准备快照

在确认目标 MySQL 测试库已完成 001 至 006 后，从 backend 启动的 MySQL 客户端执行 `SOURCE migrations/007_interview_snapshots.sql`。部署时先更新 API 和附件维护程序，再开启 `INTERVIEW_PROJECT_ENABLED=true` 并重启 API。已有快照时保留两张表，勿回退至不识别快照引用的清理程序。

- `POST /api/interviews/preparations` 需要登录，JSON 上限 1 MiB。传入 `client_request_id`、`resume_id`、`resume_version`、可选的 `jd_context` 对象及 1 至 5 项不重复的 `materials`。每项提供 `attachment_id` 和 `result_version`。部分解析还需明确提交同版本的 `accepted_partial_version`。
- 同一用户以同一请求 ID 和相同清单重试会返回原快照，清单变化返回 409。会话、快照和资料引用在一个事务内保存。快照保存确认时的简历正文、岗位信息、资料元数据、端点和检索配置，不保存模型密钥或附件全文。
- `GET /api/interviews/preparations/by-request/{request_id}` 未找到时返回 null。`GET /api/interviews/{session_id}/snapshot` 仅返回本人快照。关闭项目开关后仍可查询和删除历史。资料版本过期时返回 invalidated 和失效列表。
- `INTERVIEW_RETRIEVAL` 使用 JSON 对象，例如 `{"model":"demo","embedding_model":"demo-embedding","embedding_dimensions":1024}`。公开端点来自 `OPENAI_BASE_URL` 和 `EMBEDDING_BASE_URL`，向量地址与密钥都未配置时沿用聊天地址。准备阶段不调用模型。项目面试尚未接入检索与执行，普通面试入口不能继续项目会话。

附件关联会话查询包含项目引用。引用期间禁止删除或过期清理原件。删除会话会级联删除快照与引用，最后一条聊天或面试引用解除后重新计算保留期。

## M08-3a 项目资料分块

`interview_chunks.go` 实现 `source-slices-v1`。输入为同一附件解析版本按序排列的片段、可选的解析字符总数和准备快照中的 config。每个片段单独切分，按 Unicode 码点记录从零开始、左闭右开的原文区间，保留页码、章节和片段 ID。仅跳过全空白块，保留其他块的原始空白并对 UTF-8 原文计算 SHA-256。

默认每块 1200 个字符，单块最多 16000 字节，每份资料最多 512 块。超限、来源顺序或字符总数异常时整份失败。分块函数由索引 Worker 调用，函数本身不写入向量或调用模型。可在 backend 运行 `go test -run 'TestInterviewSourceSlices|TestInterviewChunkFailures' .` 验证。


## M08-3b MySQL 向量及索引存储

确认目标为已经完成 001 至 007 的 MySQL 测试库后，从 backend 目录启动的 MySQL 客户端执行 `SOURCE migrations/008_interview_indexes.sql`。两张表应一起安装。附件删除和过期清理会在原事务内删除关联索引，并级联清除分块和向量。存在索引数据时请使用支持 008 的 API 与维护程序。

- `interview_indexes` 按用户、附件、解析版本、配置摘要唯一标识一次索引。配置仅包含分块策略、版本、向量模型、维数、端点和分块限制。不同端点的索引不能复用。
- `interview_index_chunks` 按索引 ID 和序号保存正文、SHA-256、来源 JSON 和向量。`vector_data` 为小端 IEEE 754 binary64 的 BLOB，每维 8 字节，支持 1 至 4096 维。拒绝全零、非有限数和维数不匹配的向量。摘要以 Go 的序列化格式计算，旧 SQLite 索引不能直接复制。
- 分批写入只对持有效租约的当前任务开放。发布时重读来源，校验分块和向量清单，原子更新为 ready。内部读取在同一数据库快照内检查归属、解析版本、配置、状态、数量与摘要。未通过校验时不返回部分数据。

本阶段仅实现存储层。测试使用合成向量和临时 MySQL 库。可为 `M061_EMPTY_TEST_DSN` 指定独立空测试库（含 `parseTime=true`），运行 `go test -count=1 -run '^TestAttachmentMySQL$' -v .` 验证从 001 至 008 的迁移和存储行为。


## M08-3c Embedding 客户端

`interview_embedding.go` 使用 OpenAI 兼容的 `POST /embeddings`，发送模型、维数、文本列表和 `encoding_format=float`。生产地址使用 HTTPS，HTTP 仅限本机回环。客户端不跟随重定向、不自动重试，也不在错误中返回上游正文。

- 单独使用向量服务时，同时设置 `EMBEDDING_BASE_URL` 和 `EMBEDDING_API_KEY`。两项均为空才使用 `OPENAI_BASE_URL` 和 `OPENAI_API_KEY`。仅填一项会拒绝调用。
- 在 `INTERVIEW_RETRIEVAL` JSON 中设置 `embedding_model` 和 `embedding_dimensions`（1 至 4096）。`embedding_batch_size` 默认 10（1 至 64），`embedding_input_bytes` 默认每条 16000 字节，`timeout_seconds` 默认每批 30 秒（1 至 300）。模型、端点、维数和分块配置须与索引一致。
- 每批请求前可续租，响应按 index 还原输入顺序，整批校验通过后才交给存储层。拒绝缺失或重复序号、维数不符、非数字、非有限值及全零向量。任一批失败立即停止，已暂存的批次仍不可检索。

在 backend 运行 `go test -count=1 -run '^TestEmbedding' .` 可用本地 HTTP 替身验证客户端。M08-3b 的临时库测试也使用该替身验证向量入库和回读。真实向量服务未联调。


## M08-3d 独立项目资料索引 Worker

在已完成 001 至 008 迁移的 MySQL 测试库中验证。为独立进程配置 `MYSQL_DSN`、`INTERVIEW_PROJECT_ENABLED=true`、`INTERVIEW_INDEX_ENABLED=true`，按 M08-3c 设置向量服务和 `INTERVIEW_RETRIEVAL`，然后在 backend 目录执行 `go run . --interview-index-worker`。两个开关默认关闭。此进程使用 MySQL 任务表，无需 Redis、聊天任务开关或附件存储目录。只应在允许将资料片段发送给所配向量服务的环境中启动。

- 每个进程一次处理一项任务。使用 `FOR UPDATE SKIP LOCKED` 领取排队或租约过期的任务。共用任务表的各实例应保持相同索引配置，配置或解析版本不匹配的任务会被标记为 stale。
- 每批请求前续租，租约长度为 `timeout_seconds` 加 15 秒。调用模型时已释放数据库事务。每批暂存和最终发布均核对任务代次与租约，已失去租约的进程不能再清除新批次。发布前核对来源与全部分块。
- `INTERVIEW_RETRIEVAL` 中的 `index_timeout_seconds` 默认 600 秒，`max_attempts` 默认 3 次，包含首次领取和故障接管。临时故障及构建超时在预算内重新排队，来源或向量校验失败直接终止。只保存允许的错误码。
- Ctrl+C 停机或进程中断后，未发布数据不可用于检索。租约过期后其他实例可以清除暂存批次并从头重建。已完成的上游调用可能重复计费。

M08-3b 的完整临时库测试会编译并启动独立 Worker，通过本地 HTTP 替身模拟中断与接管。索引受理和显式重试接口见 M08-3e。


## M08-3e 项目资料索引查询与重试

沿用 MySQL 迁移 001 至 008。API 与独立 Worker 使用相同的库、向量服务和索引配置。两端都需开启 `INTERVIEW_PROJECT_ENABLED` 和 `INTERVIEW_INDEX_ENABLED` 并在配置变更后重启。仅在允许发送资料的环境中开启。受理请求只写入 MySQL，批量模型调用由 Worker 执行。

- `GET /api/interviews/materials/{attachment_id}/index` 查询本人未删除资料的索引。状态包括 not_built、queued、building、ready、failed、stale。解析版本或向量配置变化后旧索引显示为 stale。只有 ready 返回实际分块数。
- `POST /api/interviews/materials/{attachment_id}/index/retry` 用于首次构建和显式重试。请求体示例为 `{"result_version":3}`。partial 资料须预览后明确提交同版本的 `accepted_partial_version`。版本变化、未就绪或未确认 partial 返回 409。关闭开关、向量配置不完整或缺少 008 时拒绝排队。
- 同一账号、附件、解析版本和索引配置下，重复提交复用 queued、building 或 ready 任务。失败或失效的匹配任务清除暂存分块、重置尝试次数并重新排队。不同账号或已删除资料返回 404。
- `GET /api/interviews/materials` 分页返回 `index_status`、`index_error`、`can_build_index`。开关关闭后仍可查询历史状态。可构建只表示配置、表和资料满足条件，不探测 Worker 在线状态。索引完成后 `can_start` 仍为 false，面试检索和执行尚未接入。

M08-3b 的临时库测试覆盖认证、并发受理、Worker 构建失败、显式重试与发布回读。向量服务使用本地 HTTP 替身。


## M08-4a 检索范围与快照校验

`interview_retrieval_scope.go` 为服务内部的读取入口，沿用 MySQL 迁移 001 至 008。`loadRetrievalScope` 在同一个可重复读事务中校验会话、快照和选中的已发布索引。返回前关闭事务。调用方应传入认证用户或已核验任务的用户 ID。后续在模型调用后保存证据前仍需重新校验。

- 仅允许本人处于 active 状态的项目面试。使用确认时冻结的简历和 JD，修改当前简历不改变历史快照。
- 核对项目及索引开关、向量服务配置、检索参数、聊天与向量端点。旧快照缺少端点时仍可回读历史，但不能用于新检索。
- 先核对快照内所有资料的归属、引用、版本、文件 SHA-256、解析状态及 partial 确认版本。再按本轮指定的顺序读取最多五份不重复的资料。空列表不会扩大为全部资料。
- 未加入本次面试的文件即使属于同一账号也不能读取。选中的任一索引未发布或清单校验失败时不返回部分结果。

完整临时库测试见 `TestAttachmentMySQL/retrieval_scope`，随 M08-3b 的完整测试命令运行。本阶段未新增 HTTP 接口，排序见 M08-4b。


## M08-4b 向量检索与排序

`retrieveInterviewBlocks` 接收服务端组装的完整查询字符串和本轮资料 ID。先校验会话和已发布索引，再在数据库事务外生成查询向量。查询超过 `embedding_input_bytes` 时拒绝调用，不截断正文。返回前重新校验快照，资料版本变化会使本轮结果失效。

按余弦相似度降序排列，同分按附件 ID 和块序号升序。依次排除低于 `min_score` 的块、正文 SHA-256 与已选块相同的块、超出 `top_k` 的块。默认阈值 0，默认最多 5 块。候选记录保留分数与排除原因，选中块保留来源和索引标识，返回值不含向量。

空选择跳过检索并进入澄清状态。实际检索后没有符合条件的资料时返回 `no_evidence`。模型调用失败单独返回错误。历史问答与上下文预算见 M08-4c。

在 backend 运行 `go test -run 'TestRetrievalRanking|TestScaledCosine' .` 检查排序和数值边界。临时库联调沿用 M08-3b 的完整测试命令。


## M08-4c 历史问答配对与上下文预算

在确认目标是已完成 001 至 008 迁移的 MySQL 测试库后，从 backend 目录启动的 MySQL 客户端执行 `SOURCE migrations/009_interview_turns.sql`。新增 `interview_turns`，同一任务的每次尝试只能保存一条记录，同一快照和逻辑轮次最多有一条 completed 记录。删除会话时关联轮次随快照和任务级联清理。

- `loadTurnContext` 在调用方事务中验证本人会话与快照，按逻辑轮次读取已完成问答。首轮没有上一题，后续回答须属于当前任务并对应最近有效问题。拒绝角色、顺序或归属不符的消息及空回答、结束口令。
- 查询使用冻结的 JD、本轮项目和考察维度、上轮问题、本轮回答以及已问主题。历史回答属于其记录中的上一题。调用方在事务结束后才能发起 Embedding 请求。
- `turnContext.budget` 沿用 project-question-v4 提示词。只有服务端固定的考察维度可以追加系统指令。按消息正文的 UTF-8 字节数估算输入，每条消息另加 32，整体再加 32，并预留输出额度。该算法不等同于真实模型分词计数。
- 完整简历、JD、历史和当前查询优先保留。证据按排名整块加入，放不下的块记录 budget 原因后继续尝试下一块。基础内容超限或有候选但全部放不下时返回 422，容量未配置时返回 503。

在 backend 运行 `go test -run TestInterviewBudget .` 验证预算边界。M08-3b 的完整临时库测试覆盖 009 迁移、历史排序、问答配对和级联删除。当前提供内部函数，未开放项目面试任务或调用出题模型。


## 分阶段迁移

每个模块独立提交，先对照 Python 接口的请求、响应、错误码和权限，再用独立 MySQL 测试库验证。未经验证的路由继续由 Python 提供。涉及共享数据的接口成组切换，切换前确认数据同步、备份和回退方式。

1. M01 健康检查和 MySQL 连接。
2. M02 用户表与注册。验证邮箱与用户名唯一性、并发冲突、密码哈希兼容及注册不自动登录。仅在测试库验证，认证组完成前保持原入口。
3. M03 登录、当前用户、定向刷新与退出。验证标签页隔离、Cookie、CSRF、会话配额和失效行为。
4. M04 简历版本与当前版本。验证数据归属、并发写入和版本选择。
5. M05 聊天会话、消息、异步任务与 SSE。逐项验证取消、重试和恢复。
6. M06 附件分片、解析和引用保护。
7. M07 分别迁移 JD、简历优化、普通面试和语音服务。
8. M08 按准备、索引、检索、出题和报告拆分项目面试。

历史 SQLite 数据搬迁、正式流量切换和部署需分别安排。当前未执行。
