# Design

## Context

当前芸阁（yunge）已有 `is_starred`（星标）、`read_status`（`unread`/`reading`/`read`）与 `archive_status`（抓取技术状态），仅在整站发现阶段通过 `internal/discovery/cluster.go` 排除 `/about` 等固定路径前缀；已归档文章和单篇剪藏缺乏内容级价值分拣机制与规则管理界面。同时仓库遵循 Storage-First 硬红线：所有用户状态与配置必须落盘 `vault/`，确保 `yunge rebuild-index` 无损重建。

**Goals:**
- 以与既有维度正交的 `triage` 字段组区分「正常（`normal`）」与「不重要（`low_value`）」，并预留未来扩展（如 `high_value`、加标签/入合集动作）。
- 首批内置「关于我们 / 自我介绍」与「商单 / 推广」适配规则，支持自定义规则与存量 Dry-Run/Apply 重扫。
- 保障人工决定（`triage_source = 'manual'`）在重抓、规则重扫和 DB Upsert 时均不被自动覆盖。
- 保持 `vault/` 4 层目录结构不变，规则与文章分拣状态均可从磁盘无损重建。

**Non-Goals:**
- 不实现 LLM/云端语义分类（保持 100% 离线、低内存、零外部依赖）。
- 不在本变更中实现文章历史版本与 Diff UI（由下一独立 OpenSpec 变更 `article-revisions` 承接）。
- 不在规则匹配后自动删除文章或媒体文件，仅归入「不重要」清单以便随时检索和恢复。

## Decisions

### 1. 使用正交字段组 `triage_status` / `triage_reason` / `triage_source`
- **选择**：在 `articles` 表新增 `triage_status`（`normal` | `low_value`）、`triage_reason`、`triage_source`（`""` | `auto` | `manual`）。
- **原因**：若命名为「可读/不可读」，易与 `read_status`（阅读进度）或 `archive_status`（抓取是否成功）混淆；`triage` 语义清晰且与星标、阅读状态、抓取状态正交。
- **被否决方案**：复用 `tags` 打「不重要」标签——无法提供清晰的「人工锁定不被规则覆盖」语义，也容易污染用户主动管理的标签列表。

### 2. 双重防覆盖锁（Pipeline 层 + SQL Upsert 层）
- **选择**：人工操作（一键移入/恢复、或对 `low_value` 文章加星标）统一将 `triage_source` 置为 `manual`。`pipeline.go` 跳过对 `manual` 文章的规则评估，且 `UpsertArticle` 的 `ON CONFLICT(url_hash) DO UPDATE` 通过 SQL `CASE WHEN articles.triage_source = 'manual'` 再次兜底保留人工状态。
- **原因**：避免并发重抓或未来其他写入入口意外冲掉用户判断。

### 3. 商单规则拆分为「显式强特征」+「促销导流组合特征」
- **选择**：内置 3 条规则：
  1. `builtin-about-page`（`about_page`）：URL 常见关于/自介/友链/联系路径或标题精确匹配。
  2. `builtin-sponsored-explicit`（`sponsored`）：标题或正文明确标注商单/推广/广告/恰饭/赞助/Sponsored/Paid Partnership。
  3. `builtin-sponsored-promo-combo`（`sponsored`，`match_mode: all`）：正文同时命中优惠/折扣/邀请码/aff 等与点击下单/扫码领券/推广链接/返佣等两类信号。
- **原因**：单靠「优惠」或「赞助」字样容易误伤正常技术评测或开源项目致谢，组合匹配显著降低误杀率。

### 4. Storage-First 同步策略
- **选择**：`ArticleMeta`（hot `meta.json` 及 cold `ColdBundle`）新增 `triage_status` / `triage_reason` / `triage_source`；规则配置写入 `vault/triage_rules.json`；`RebuildIndex` 恢复规则后补调 `EnsureBuiltinTriageRules` 保证内置规则齐全。

### 5. 默认视图隐藏 + 搜索隐藏命中提示
- **选择**：`ListArticles` 默认追加 `a.triage_status = 'normal'`（除非显式传入 `triage_status` 或 `include_low_value=true`）；`GetViewCounts`、`ListSiteYears` 与 `GetAdjacentArticles` 同步口径；搜索默认隐藏 `low_value`，但返回/展示 `hidden_low_value` 数量与一键查看链接；`ExportSite` 与合集元数据同步设置 `IncludeLowValue: true`。

## Risks / Trade-offs

- **风险**：正则规则可能导致误判或正则语法错误。
  - **缓解**：写入前调用 `triage.ValidateRule` 强制编译校验；UI 提供 Dry-Run 预览与一键恢复；人工恢复即永久锁定 `manual`。
- **风险**：大库存量重扫读取 `article.md` 可能耗时。
  - **缓解**：仅扫描 `triage_source != 'manual'` 的文章，并在 `Dry-Run` 模式仅返回统计与前 30 条样本；读取异常时降级使用 `excerpt` 并在日志留痕。
