# Career Assistant

以 [Python 版本 4e0a710](https://github.com/lazyyangyang/ai_assistant/tree/4e0a7109d10ed9f5bb590910777e8cb6e3b6e4a4) 为接口基线，逐个模块迁移到 Go 和 MySQL。当前仓库只包含第一阶段的后端，原前端继续使用 Python。

## M01 服务健康与 MySQL 连接

使用 Go 1.23 或更高版本。进入 backend，先运行以下检查。

```powershell
go mod download
go test ./...
go vet ./...
```

启动前通过环境变量 MYSQL_DSN 提供连接信息，格式为 USER:PASSWORD@tcp(127.0.0.1:3306)/DATABASE?charset=utf8mb4。使用已有的测试库和专用账号，凭证不要提交到仓库。程序不读取 .env，也不会自动建库、建表或导入数据。默认仅监听 127.0.0.1:8080，可用 HTTP_ADDR 覆盖。

```powershell
go run .
```

在另一个终端检查以下接口。

| 请求 | 正常结果 | MySQL 不可用 |
| --- | --- | --- |
| GET /api/health | 200 {"status":"ok"} | 仍返回 200，兼容原 FastAPI 接口 |
| GET /api/ready | 200 {"status":"ready"} | 503 {"status":"unavailable"} |

就绪检查只验证数据库连接，超时为 2 秒。业务表结构与读写权限需要在对应模块验证。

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
