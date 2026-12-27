# 芸阁（Yunge）产品与研发评审 Profile

> 配套全局技能 `/product-review`（`~/.gemini/config/skills/product-review/SKILL.md`）使用。

## 1. 产品品味与架构边界

- **产品定位**：面向 NAS 自托管、纯 Go（`CGO_ENABLED=0`）单静态二进制构建的个人博客批量剪藏与离线归档系统（Storage-First、嵌入式 100% 离线 Web UI + 运维后台 + MCP Server + 可选独立 Playwright 渲染容器 `renderer/` + Chrome MV3 扩展 `extension/`）。
- **主标杆 / 克制参照**：
  - 主标杆：**ArchiveBox**（整站历史发现、抗原站失联、多级抓取兜底与离线资产完备性）+ **Readwise Reader**（划词摘录、批注沉淀、专题治理与高效全文检索）；
  - 克制参照：**Wallabag / Karakeep / Readeck / Obsidian Web Clipper**（单机 NAS 无人值守、纯离线明文 Markdown + 图片可脱离软件打开、安静阅读界面与顺手扩展剪藏）。
- **核心用户旅程（4 条）**：发现、剪藏与整站归档 / 离线保真与长期治理 / 深度阅读、知识沉淀与流转 / NAS 自托管、多用户与运维可控。
- **绝对反模式（严禁 Discovery 提议）**：
  - 泛化「强制接外部 LLM 做 AI 摘要 / 个性化推荐流 / 社区广场 / 社交分享」等脱离离线归档核心基因的点子；
  - 引入破坏零 CGO 单二进制与 NAS 无人值守低维护的重型外部依赖（如强制外部搜索集群、外部消息队列，或把 `renderer/` 变成默认必选强依赖）；
  - 绕过 `vault/` 只写 SQLite 的「数据库唯一源」捷径，或塞入密集工具栏/噪音卡片破坏安静阅读体验。
- **默认裁剪档位**：涉及 Web 前台 / 运维后台 / Chrome 扩展或跨模块数据契约走完整档（`UX + Dev + QA`，必要时加防守型 `PM`）；纯采集管线 / 队列 / 存储 / CLI / `renderer/` / 部署改动走 `PM + Dev + QA`；仅局部 UI 调整且不改 API/DB/Vault 走 `UX + Dev/QA`。

## 2. 必读基线与提案沉淀路径

- **权威基线清单**：
  - [AGENTS.md](../AGENTS.md)、[yunge_v2.md](../yunge_v2.md)、[docs/README.md](../docs/README.md)
  - [docs/design-system.md](../docs/design-system.md)、[docs/terminology.md](../docs/terminology.md)（涉及 UI / 后台 / 扩展 / 文案必读；参考 [docs/ui-polish-roadmap.md](../docs/ui-polish-roadmap.md) 避免重复提已落地项）
  - [docs/webdav-backup.md](../docs/webdav-backup.md)、[docs/external-integrations.md](../docs/external-integrations.md)（涉及备份与思源/Linkding 联动必读）
  - [openspec/specs/](../openspec/specs/) 与 [openspec/changes/](../openspec/changes/) 同主题在飞变更
- **提案沉淀目录**：`openspec/changes/<change-id>/`（含 `proposal.md`、`design.md`、`specs/<capability>/spec.md`、`tasks.md`）。
- **子端 / 子服务边界（触碰时必读）**：[renderer/AGENTS.md](../renderer/AGENTS.md)、[extension/README.md](../extension/README.md)。

## 3. 术语与 UX 硬禁令

- **统一术语（一词一义）**：严格遵守 [docs/terminology.md](../docs/terminology.md)——`站点`（禁用「博主/源」）、`标准 / 紧凑 / 卡片`、`摘录与笔记`（三分`划词摘录`/`摘录批注`/`全文笔记`）、`剪藏`/`整站归档`/`抓取`（禁用「收割/批抓」）、`待处理异常`、`多次失败`（禁用「死信」）、`专题合集`、`备份与同步`/`外部联动`、`账号与 API 密钥`、`退出登录`；禁用 `Dry-Run`、`HEAD` 与裸露英文枚举（前后台统一走 [assets.go](../internal/server/ui/assets.go) 中文化）；`<title>` 严格为 `<页名> · 芸阁` / `<页名> · 芸阁管理后台`，统一全角括号、`…` 与盘古空格。
- **视觉 / 交互禁令**：
  1. 唯一品牌色素笺青 `#1f6373`，严禁遗留蓝 `#0969da` / `#2563eb`、主题块外裸色值、未定义 CSS 变量及模板内联 `style="..."`（受 [design_guard_test.go](../internal/server/ui/design_guard_test.go) 硬门禁）；
  2. 严禁 `window.confirm` / `alert` / `prompt`，统一走 `yungeConfirm()` + 破坏性操作分层（轻量乐观 + `5000ms` 撤销 vs 危险确认框默认聚焦「取消」）；
  3. 全站唯一 `OverlayManager` 管理 `Escape` 栈序与焦点陷阱；严守 9 层 `--z-*` Token（划词浮条低于模态框、吸顶栏不锁死下拉菜单）；快捷键显式绑定根容器 `data-page` 防跨页误触；
  4. 全站仅 2 套 Tab、每页/卡最多 1 个 `.btn-primary`（禁用于筛选/分段器）；全走 `{{icon "..."}}` 偶数线性 SVG（禁混搭裸 Unicode/Emoji）；
  5. 局部 DOM 更新优先（禁后台队列归零/批量撤销无提示整页 `location.reload()`）；异步操作必带防连点锁；笔记/批注统一防抖保存 + `pagehide keepalive` + `beforeunload` 防丢字。
- **高风险主题 / 端矩阵**：素笺（`light`）/ 芸纸（`sepia`）/ 松烟（`dark`，主按钮 `--accent-fg` 对比度 ≥ `4.5:1`）+ `auto`；`.clean-frame` / Callout / Diff / Chroma 三主题与登录/初始化独立页防闪白；四端一致（用户前台、运维后台 `admin_layout.html`、登录/初始化页、Chrome 扩展）；断点 `<= 1024px` / `<= 640px` 且触控热区 ≥ `40px × 40px`。

## 4. 架构、数据与历史踩坑红线

1. **Storage-First 第一真相源与无损重建**：热文章固定 4 层目录深度使图片相对路径恒为 `../../../../_blobs/<p1>/<p2>/<sha256>.<ext>`；落盘须先写 `.staging/job_<id>/` + `fsync` + 原子 `os.Rename` 后提交 DB；UI 修改分组/星标/阅读状态/合集/标签/摘录批注/规则/偏好须同步覆写 Vault JSON，确保 `yunge rebuild-index`（含热层与冷层 `.vpack`）无损重建。
2. **受保护离线资产与 GC / 备份安全**：`yunge gc` 绝不误删仍被热文章、历史版本或冷包引用的 `_blobs/`；WebDAV `merge` / `overwrite` 导入**绝不删除**已归档文章与 `_blobs/`，且严守 `yunge-user-data.json` 与 `yunge-ui-prefs.json` 双文件分离（Web 修改/合并导入原样保留 `desktop` 命名空间）。
3. **多用户物理隔离与 RBAC 硬边界**：`system.sqlite` 硬锁系统唯一管理员（完成后 `/setup` 永久关闭）；Admin 壳（`/admin`）严禁混入个人阅读/剪藏路由；普通用户经 `internal/tenant` LRU 租户池隔离到独立 `vault/users/<id>/` 与双 SQLite，严禁跨用户越权或短链/Blob 存在性泄露；只读 PAT 写操作与 MCP 只读模式写工具返回 `403`；全局队列暂停/恢复仅限管理员。
4. **双库 SQLite 零 CGO 与低内存纪律**：严守 `CGO_ENABLED=0`（`modernc.org/sqlite`）；`meta.sqlite` 写池 `1` / 读池 `4` / WAL / `busy_timeout=5000` / 列表统一游标分页（禁大 `OFFSET`）；`search.sqlite` FTS5 trigram（`< 3` 字符降级 `meta.sqlite` LIKE）；外部 `cwebp` / `gif2webp` 短生命周期硬超时，缺失时平滑降级保留原图。
5. **出站 SSRF、资源限额与渲染隔离**：出站请求全走 `internal/security` Socket 级 `net.Dialer.Control` 拦截私网/环回/链路地址并逐跳校验重定向（≤ 5 跳）；WebDAV 开启局域网选项后仍强制阻断云元数据与链路本地地址、跨主机重定向剥离 `Authorization`、拒收 URL 内嵌凭据；响应体受 `io.LimitReader`（HTML ≤ 10 MB / 单图 ≤ 20 MB / 单篇 ≤ 50 MB）与 `2500` 万像素限制；HTML/SVG 去毒、`clean.html` 强制 `CSP: sandbox` + `nosniff`；`renderer/` 仅内网通信且不承担提取/入库。
6. **队列礼貌限速与租约自愈**：单 Host 并发硬锁为 `1`（`host_rate_limits`），任务 `120s` 租约自愈，优先级分层（手动 `10` / 整站 `80` / 巡检 `95`），禁止引入破坏单 Host 串行礼貌的并发抓取。
7. **历史数据与演进兼容**：保持旧 26 位 ULID 短链 `301` 跳转至 10 位短链、legacy 单用户数据一键迁入兼容、内部 DB 列名与 API 枚举值保持不变（仅界面展示中文化）。
8. **可观测性、脱敏与验收闭环**：统一走 `internal/logging` 结构化日志，禁止静默吞错，严禁日志或接口明文泄露 `YUNGE_API_TOKEN`、PAT、WebDAV 密码或会话 Cookie；改核心代码或 Web UI 交付前须通过 `go vet ./...`、`go test -race ./...`、`CGO_ENABLED=0 go build ./cmd/yunge` 并重启本地测试服务校验 `GET /healthz`。
