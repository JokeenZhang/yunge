# Change Proposal: Global Search (`global-search`)

## Background
当前芸阁的搜索入口仅存在于首页（`/`）和博主主页（`/sites/{id}`），且只检索文章；短词（`< 3` 字符）LIKE 降级仅匹配标题与标签，未覆盖作者、摘要、个人笔记与站点名；`articles_fts` 索引未纳入个人笔记（`user_note`）；也缺少按作者筛选与跨实体（博主/站点、作者、专题合集、标签）统一检索能力。

## Goals
1. 新增共享全局检索服务 `internal/globalsearch`，统一支撑 Web UI、REST API 与后续 MCP `yunge_search` 工具。
2. 覆盖文章（标题、正文、摘要、标签、**个人笔记**）、作者、博主/站点、专题合集、标签五类实体。
3. 将 `user_note` 纳入 FTS5 索引及异步重索引触发（`UpdateArticle` + `NotifyFTS`），并扩展短词 LIKE 回退匹配字段。
4. 提供三合一全局搜索体验：侧边栏与移动端顶栏全局入口、`Cmd/Ctrl+K` 快捷搜索弹层、独立 `/search` 全局搜索结果页。
5. 新增 `/?author=...` 与 `GET /api/v1/articles?author=...` 按作者筛选，并将文章详情页作者信息改为可点击链接。

## Non-Goals
- 不做破坏性 SQLite Schema 变更（不新增或删除表列）。
- 不移除或破坏既有 `GET /api/v1/search` 向后兼容性。
- 不在本变更中实现 MCP 服务器（归属下一阶段 `mcp-server`）。
- 不引入任何外部第三方依赖，保持 `CGO_ENABLED=0` 纯 Go。

## Impact
- 数据层：`internal/db/meta/types.go`、`internal/db/meta/repo.go`、`internal/queue/worker.go`、`internal/vault/rebuild.go`
- 领域层：`internal/globalsearch/service.go`
- 服务层：`internal/server/server.go`、`internal/server/api/handlers.go`、`internal/server/ui/handlers.go`
- 前端：`internal/server/ui/templates/{layout,search,list,article}.html`、`internal/server/ui/static/{app.js,app.css}`
- 测试：`internal/globalsearch/service_test.go`、`internal/db/meta/meta_test.go`、`internal/server/server_test.go`
