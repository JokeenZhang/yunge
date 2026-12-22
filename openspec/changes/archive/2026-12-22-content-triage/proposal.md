# Proposal

## Why

在整站历史收割与日常剪藏过程中，部分文章（如商单/软文推广、「关于我们」/自我介绍、友链/留言板等）对阅读价值较低，混杂在「全部归档」「待阅读」和博主时间轴里增加了信息噪音。需要建立与现有星标/已读/抓取状态正交的内容分拣机制与可扩展规则引擎，将低价值内容默认收纳至独立的「不重要」清单，同时保护人工决定不被自动规则覆盖。

## What Changes

- 新增文章内容分拣字段：`triage_status`（`normal` / `low_value`）、`triage_reason`（命中原因或自定义规则名）、`triage_source`（`""` / `auto` / `manual`），并同步写入 `vault/` 内 `<article_dir>/meta.json` 与冷包 `ColdBundle`。
- 新增 `triage_rules` 表与 `vault/triage_rules.json` 持久化文件，内置 3 条可开关的默认规则覆盖「关于我们 / 自我介绍」与「商单 / 推广」（显式标识与促销导流组合），并支持用户自定义全局或按域名生效的规则。
- 抓取/剪藏管线在落盘前自动评估启用规则，遇到 `triage_source = 'manual'` 的文章时绝不覆盖人工标记。
- 智能视图新增「不重要」（`/?view=low_value`）；默认列表、待阅读、零散单篇、博主主页、合集、标签与搜索默认隐藏 `low_value` 文章；搜索有隐藏命中时提供提示与一键查看入口。
- 提供列表与阅读器一键「移入不重要 / 恢复正常」操作；给 `low_value` 文章点星标时自动恢复为 `normal`（`manual`）。
- 在管理页（`/manage`）提供规则管理、自定义规则增删、启用切换，以及存量文章 Dry-Run 预览与应用重扫能力。
- 扩展 REST API：支持按 `triage_status` / `include_low_value` 筛选与更新，并新增 `/api/v1/triage/rules` 与 `/api/v1/triage/rescan`。

契约修订号：v1（2026-12-22），当前状态：已批准实施。

## Capabilities

### New Capabilities
- `content-triage`: 文章内容价值分拣（`normal` / `low_value`）、可扩展规则引擎（内置规则与自定义规则）、人工覆盖保护锁、默认隐藏与「不重要」智能视图、存量重扫与 Storage-First 灾难重建。

### Modified Capabilities
<!-- 仓库此前尚无 openspec/specs/ 基线规格 -->

## Impact

- 数据库：`internal/db/meta/migrations.go`（v5 迁移）、`internal/db/meta/db.go`、`internal/db/meta/types.go`、`internal/db/meta/repo.go`、`internal/db/meta/triage_rules.go`。
- 新包：`internal/triage/`（规则校验、评估、标签映射、存量 Dry-Run/Apply 重扫）。
- Vault 与抓取：`internal/vault/layout.go`、`internal/vault/rebuild.go`、`internal/capture/pipeline.go`。
- 服务端与 UI：`internal/server/api/handlers.go`、`internal/server/server.go`、`internal/server/ui/handlers.go`、模板（`layout.html`、`list.html`、`site_home.html`、`article.html`、`sites.html`）、`app.css`、`app.js`。
- 兼容与回退：所有新增字段具备默认值与 `omitempty`，旧数据零迁移损耗；`yunge rebuild-index` 可从 `vault/` 无损重建规则与分拣状态。
