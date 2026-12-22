# content-triage Specification

## Purpose

TBD - created by archiving change content-triage. Update Purpose after archive.

## Requirements

### Requirement: Built-in triage rules classify about and sponsored articles
系统 SHALL 在数据库初始化时自动种子化 3 条内置分拣规则（`builtin-about-page`、`builtin-sponsored-explicit`、`builtin-sponsored-promo-combo`），且内置规则支持启用/禁用但不可被删除。

#### Scenario: About or self-introduction page matched automatically
- **WHEN** 抓取或剪藏一篇文章，其 URL 路径为 `/about` 或 `/about-me/`，或标题为「关于我们」「自我介绍」「About Me」
- **THEN** 文章被自动标记为 `triage_status = "low_value"`、`triage_reason = "about_page"`、`triage_source = "auto"`

#### Scenario: Sponsored article matched by explicit marker or combo signals
- **WHEN** 文章标题/正文包含显式推广标识（如「【推广】」「本文为商业推广」「Sponsored post」），或正文同时命中优惠/折扣/aff 信号与下单/领券/推广链接信号
- **THEN** 文章被自动标记为 `triage_status = "low_value"`、`triage_reason = "sponsored"`、`triage_source = "auto"`

#### Scenario: Normal technical article is not falsely flagged
- **WHEN** 常规技术文章正文仅出现单个常见词（如仅提及「优惠」或「赞助」且无推广组合特征）
- **THEN** 文章保持 `triage_status = "normal"`

#### Scenario: Built-in rule cannot be deleted
- **WHEN** 用户尝试删除 `builtin = true` 的分拣规则
- **THEN** 系统拒绝删除并返回错误

### Requirement: Custom triage rules support host scoping and condition matching
系统 SHALL 允许用户创建、切换启停和删除自定义规则，支持按域名（`scope_host`）或全局生效、支持 `any`/`all` 匹配模式，并在保存前校验字段、运算符与正则表达式合法性。

#### Scenario: Create and apply host-scoped custom rule
- **WHEN** 用户创建一条限定 `scope_host = "blog.example.com"` 且包含 `title contains 周报` 的自定义规则
- **THEN** 仅匹配该域名及子域名下标题含「周报」的文章，其他域名不受影响

#### Scenario: Invalid regex is rejected before persistence
- **WHEN** 用户提交包含非法正则表达式的规则
- **THEN** API 与管理表单拒绝创建并返回明确错误

### Requirement: Manual triage decisions are locked against automatic overwrite
系统 SHALL 在用户手动标记文章为 `low_value` 或恢复为 `normal` 时记录 `triage_source = "manual"`，且后续重抓、数据库 `UpsertArticle` 或批量规则重扫 MUST NOT 覆盖该文章的分拣状态；当用户对 `low_value` 文章加星标时，系统 SHALL 自动将其恢复为 `normal`（`manual`）。

#### Scenario: Recapture preserves manual override
- **WHEN** 用户将某篇命中的文章手动恢复为 `normal`（`manual`），随后再次抓取同一 URL
- **THEN** 重抓后文章仍保持 `triage_status = "normal"` 且 `triage_source = "manual"`

#### Scenario: Starring a low-value article restores it to normal
- **WHEN** 用户对一篇 `triage_status = "low_value"` 的文章执行星标操作（`is_starred = true`）
- **THEN** 系统将其更新为 `triage_status = "normal"`、`triage_reason = ""`、`triage_source = "manual"`

### Requirement: Default views hide low-value articles while exposing a dedicated list
系统 SHALL 在左侧导航提供「不重要」（`/?view=low_value`）智能视图，默认在「全部归档」「待阅读」「零散单篇」「博主主页」「合集」「标签」及相邻翻页中隐藏 `low_value` 文章；搜索默认隐藏 `low_value` 并在存在隐藏命中时提示数量与查看入口。

#### Scenario: Low-value articles appear only in dedicated view by default
- **WHEN** 存在 1 篇 `normal` 文章和 1 篇 `low_value` 文章
- **THEN** 默认 `GET /` 与 `GET /api/v1/articles` 仅返回 `normal` 文章，`GET /?view=low_value` 与 `GET /api/v1/articles?triage_status=low_value` 返回 `low_value` 文章，侧栏计数准确反映各自数量

#### Scenario: Search surfaces hidden low-value hit count
- **WHEN** 搜索关键词命中了 `low_value` 文章且未传 `include_low_value=1`
- **THEN** 默认结果排除该文章，并在页面与 API 响应中提示隐藏的 `low_value` 命中数量及包含查看入口

### Requirement: Triage rescan supports dry-run preview and apply
系统 SHALL 支持通过 `POST /api/v1/triage/rescan` 与管理页对非 `manual` 锁定的存量文章执行规则重扫，区分 Dry-Run 预览与实际应用。

#### Scenario: Dry-run reports candidates without mutating data
- **WHEN** 调用 `POST /api/v1/triage/rescan` 并传入 `{"dry_run": true}`
- **THEN** 返回扫描数、命中数、拟变更数及样本列表，且数据库与 `vault/` 文件均未被修改

#### Scenario: Apply rescan updates non-manual articles and syncs metadata
- **WHEN** 调用 `POST /api/v1/triage/rescan` 并传入 `{"dry_run": false}`
- **THEN** 仅更新 `triage_source != "manual"` 且状态/原因发生变化的文章并同步写回 `meta.json`

### Requirement: Storage-First persistence and rebuild consistency
系统 SHALL 将文章分拣三字段同步写入热文章 `meta.json`（及冷包 `ColdBundle`），将规则列表同步写入 `vault/triage_rules.json`，并在 `yunge rebuild-index` 时无损恢复。

#### Scenario: Rebuild index restores triage rules and article statuses
- **WHEN** 存在自定义规则、手动锁定的正常文章与自动标记的 `low_value` 文章，随后执行 `yunge rebuild-index`
- **THEN** 重建后的数据库完整保留自定义规则、内置规则以及各文章的 `triage_status`、`triage_reason` 和 `triage_source`
