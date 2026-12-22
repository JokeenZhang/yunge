# Design

## Context

`yunge` 要求热文章目录保持固定 4 层深度使图片相对路径恒为 `../../../../_blobs/<p1>/<p2>/<sha256>.<ext>`；`rebuild.go` 与 `gc.go` 遍历 `sites/` 和 `adhoc/` 下的 `meta.json` 识别文章。现有 `WriteArticleAtomic` 在重抓时直接把旧目录移走并删除，`pipeline.go` 直接覆盖 `article_blobs`，且队列只有 30 天原站存活 `check_origin`。

**Goals:**
- 在不破坏 4 层目录结构、不引入多余 `meta.json` 的前提下保存完整历史版本及历史配图引用。
- 确保 GC 永不误删历史版本引用的图片，冷打包与灾难重建 100% 保留历史记录。
- 提供 100% 离线、纯 Go 实现的类 IntelliJ Git Diff 对比 UI 与无损恢复。
- 复用现有持久化队列与限速机制实现礼貌的周期性正文变更监听（支持 ETag / Last-Modified 304）。

**Non-Goals:**
- 不引入 CGO 或前端外链 Diff CDN 库。
- 不自动删除历史版本（由用户按需保留；单篇存储体积由 CAS 图片去重天然控制）。
- 不新增 `crawl_jobs.job_type` 枚举值（避免破坏性表重建），直接复用 `capture_static` + `PriorityContentWatch = 90`。

## Decisions

### 1. `_revisions/rev_<04d>_<id>.json` 内嵌单文件快照
- **选择**：将历史快照存放在 `<article_dir>/_revisions/rev_<04d>_<id>.json`，内含完整 `article_md`、`clean_html`、`blobs` 与统计元数据；冷包 `ColdBundle` 扩展 `revisions` 数组。
- **原因**：不产生额外 `meta.json`，不会干扰现有 `WalkDir`；单文件 JSON 便于原子写入、校验与冷热统一读取。
- **被否决方案**：单独建 `_revisions/` 顶层目录或存 `meta.json` 子目录——前者破坏文章自包含可移植性，后者会被 `rebuild-index` 误认作独立文章。

### 2. 正文去噪判变与短路策略
- **选择**：计算 `StripFrontmatter(article.md)` 的 SHA-256 作为 `body_sha256`；当 `oldBodySHA == newBodySHA` 且标题未变且原 `archive_status == "archived"` 时短路跳过（仅刷新存活时间），不制造无实质改动的空历史。
- **原因**：YAML frontmatter 每次抓取都会刷新 `archived_at`，直接比对整文件会制造大量虚假修订。

### 3. Fail-Closed 三重 GC 保护
- **选择**：`RunGC` 同时从 `article_revision_blobs` 表、磁盘 `_revisions/rev_*.json` 与冷包 `bundle.Revisions` 收集存活图片 SHA-256，并在删除前 DB 双检中加入 `article_revision_blobs`。
- **原因**：即使作者在最新版删除了关键配图，只要历史快照仍在引用，GC 绝不删除。

### 4. 纯 Go Myers/LCS Diff + 折叠行内嵌
- **选择**：在 `internal/diff` 实现纯 Go Myers 行级 Diff（超大图/大改动安全退化到简化前后块）与行内 rune 级 LCS 高亮；未变更长段折叠成 `collapse` 行并附带 `CollapsedRows`/`CollapsedLines`，前端零请求展开。
- **原因**：保持 `CGO_ENABLED=0` 单静态二进制与 100% 离线特性。

### 5. 无损回滚与监听复用
- **选择**：`RestoreRevision` 恢复旧版前先把当前版另存为一条新修订再写入旧版；周期监听复用 `capture_static`（`PriorityContentWatch = 90`），在 `worker.go` 分流调用 `CheckAndCaptureWatched`（带 `If-None-Match` / `If-Modified-Since`）。

## Risks / Trade-offs

- **风险**：大文本极端差异可能导致 Myers Diff 或行内 LCS 耗时过长。
  - **缓解**：为 Myers 搜索深度 `maxD` 与行内 LCS 长度设硬上限，超限时平滑降级为块级 delete/insert 对比。
- **风险**：历史快照包含完整 `clean_html` 占用一定空间，但文章正文通常几十 KB 且图片走 CAS 去重。
  - **缓解**：冷打包 `pack-cold` 时经 Zstd 压缩整体封装。
