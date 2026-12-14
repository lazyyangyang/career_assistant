# Career Assistant

以 [Python 版本 4e0a710](https://github.com/lazyyangyang/ai_assistant/tree/4e0a7109d10ed9f5bb590910777e8cb6e3b6e4a4) 为接口基线，逐个模块迁移到 Go 和 MySQL。当前仓库已实现 M01 至 M03，原前端继续使用 Python。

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
