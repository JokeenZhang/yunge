# Design: 离线富媒体无损保真与失败配图可恢复锚点（P1 裁剪版）

> 日期：2026-12-27 ｜ 契约修订号：v2 ｜ 参审角色：UX（`APPROVE`）、Dev（`APPROVE`）、QA（`APPROVE`）；主协调者按 PM 视角起草收敛 ｜ 状态：已拍板待实施（尚未改代码）

## 1. 架构总览与处理流水线

整条采集与阅读链路严格维持零 CGO（`CGO_ENABLED=0`）、Storage-First（`vault/` 为第一真相源）、禁远程追踪像素与 `CSP: sandbox` 红线不变：

1. **`PreprocessHTML`（前置抢救与哨兵化）**：
   - 保留 `<noscript>` 内的 `<picture>` 节点；
   - 在既有步骤 `2a` 上增强 `<picture><source>` 分值择优（跳过 AVIF 与暗色/窄屏/打印/减动效源）；
   - 按 RFC 2397 前置抢救非 SVG 光栅 `data:image/...;base64,...`（流式解码 + `security.CheckImageDimensions`），合规图存入 `PreprocessResult.InlineImages` 并替换为带随机 nonce 的合成地址 `https://yunge-inline.invalid/<nonce>/<idx>.<ext>`；
   - 对 `<video>` / `<audio>` 及 11 域精确白名单 `<iframe>` 执行 `resolveURL`（补全协议相对 `//`）与安全/噪音过滤，替换为随机 nonce 哨兵 `<p>YUNGEMEDIA_<nonce>_<idx>END</p>`（若 `content_selector` + `remove_selectors` 命中容器或裸标签，在 `content_selector` 路径先执行 `removeSelectors` 再处理媒体降级）。
2. **正文提取（`content_selector` 或 `go-trafilatura`）**：
   - `https://yunge-inline.invalid/...` 带真实扩展名，安全穿过 `go-trafilatura`（侧边栏/页脚 Base64 图自动被丢弃）；
   - 随机 nonce 媒体哨兵文本安全穿过 `go-trafilatura`，不会被剥离属性。
3. **`ExtractAndLocalize`（CAS 入库、失败锚点与双轨落地）**：
   - 命中合成域的图直接从 `PreprocessResult.InlineImages` 送 `mediaStore.Ingest`（绝不走 `httpClient`，扣减 `50 MB` 单篇预算，`BlobEntry.OriginalURL` 记 `"inline:data-uri"`）；
   - 有效 `http`/`https` 远程图下载或入库失败时，生成随机 nonce 哨兵记录进 `FailedImages`（上下文感知：唯一子图 `<a>` 先解包防嵌套；`<td>`/`<th>`/`<li>`/`h1-h6`/图文混排 `<a>` 退化为单行内联占位）；
   - `plainText` / `WordCount` / `Excerpt` / `CheckQualityGate` 计算前先剥离所有失败配图与媒体哨兵；
   - 经 `security.SanitizeHTML` 与 `articleMDConverter` 后，将哨兵安全还原为 `article.md` 注释块与 `clean.html` 语义元素（全程二次校验 `http`/`https` 与 `stdhtml.EscapeString`）；`<video poster>` 本地化成功时同包展示，失败静默略过。
4. **阅读器渲染、FTS5 索引与 `adclean`**：
   - `render.go` 跳过 fenced code block 后解析注释块，全程使用 `golang.org/x/net/html` 节点构造 `.yunge-failed-img-card` 与 `.yunge-media-fallback`（零原始 HTML 字符串拼接），并由 `RenderOptions` 透传 `meta.json` `FailedImages` 原因映射；
   - `BuildSearchBodyWithHighlights` 剥离失败配图与媒体注释块后再写 `search.sqlite`；
   - `adclean/clean.go` 三处统一保护三类系统卡片；
   - `LocalizeExternalImages` 成功后置 `art.FTSIndexed = false` 并触发 `p.onArchived()`。

## 2. 关键模块契约

### 2.1 失败配图锚点与 `ArticleMeta`（不改 SQLite Schema）

- `internal/vault/layout.go` 新增结构体 `FailedImageEntry`（字段：`id`、`url`、`alt`、`reason`），`ArticleMeta` 新增可选 `FailedImages []FailedImageEntry`（`json:"failed_images,omitempty"`）。
- `SyncArticleMeta` 修改阅读/分组/标签/星标等字段时**原样保留既有 `FailedImages`**，不覆盖清空。
- **防碰撞与安全清洗**：
  - 每次提取使用 `crypto/rand` 生成随机 nonce，同时应用于 `InlineImages` 合成域名、媒体哨兵与失败配图哨兵；
  - 仅对 `isHTTPImageURL(src)` 且 `url.Parse` 合法（拒绝控制字符、换行、尖括号、空白）的远程图片生成 `FailedImageEntry` 与锚点；
  - `alt` 压平单行、剥离控制字符 / `-->` / `[` / `]` / `<` / `>` 并截断，经 `isMeaningfulAlt` 过滤无意义文件名后回落为「原图」。
- **`article.md` 稳定化（避免冗余历史版本）**：
  - 块级与受限行内降级**统一共用同一对注释边界** `<!-- yunge-failed-img:start:<id> -->` 与 `<!-- yunge-failed-img:end:<id> -->`，使 `LocalizeExternalImages`、`render.go`、`BuildSearchBodyWithHighlights` 共享同一解析器。
  - `article.md` 锚点**仅固化稳定字段（`id`、`alt`、`url`），不写入易变 `reason`**；动态中文 `reason` 仅保存在 `meta.json` `FailedImages[].Reason` 中（由 `RenderOptions` 透传回显，缺省时优雅省略原因括号）。
  - 块级形态：`> **配图未离线保存**：<alt>` +（可选 ` · [查看原图](<<url>>)`）；
  - 受限容器（`<td>`/`<th>`/`<li>`/`h1-h6`/图文混排 `<a>`）退化为单行内联占位（禁多行 blockquote 与 `<figure>`），严禁击穿 GFM 表格或产生嵌套 `<a>`（唯一子图 `<a>` 先解包外层 `<a>`；`<figure>` 内用 `<div class="yunge-failed-img">` 防嵌套 `<figure>`）。
- **`clean.html` 落地形态**：
  - `<figure class="yunge-failed-img" id="yunge-failed-img-<id>">`（`<figure>` 内用 `<div>`），仅展示「配图未离线保存」+ `alt` +（可选 `<a href="<url>" rel="noopener noreferrer" target="_blank">查看原图</a>`）+ 沙盒外跳提示；不依赖任何远程资源，`security.isSafeAttrURL` 仍严格禁止 `img[src]` 走 `http`/`https`。

### 2.2 防假转正与 `LocalizeExternalImages` 60 张分批口径

- **统一去重口径**：`maxLocalizeImagesPerRun = 60` 与前后端按钮计数 `ExternalImageCount` 统一按**唯一有效远程 URL 数**计算（合并 `am.FailedImages` 中的合法 `http`/`https` URL 与兼容旧版的 `collectArticleExternalImageURLs`）。
- **差量恢复**：同一 URL 在一篇文章出现多次（多个 `<id>`）时，下载阶段仅发起 1 次 HTTP 请求；成功后一次性原位替换 `article.md` 与 `clean.html` 中该 URL 对应的全部 `<id>` 锚点，并按 `id` 差量移除 `am.FailedImages`（第 `61..N` 项原样保留）。
- **防假转正**：仅当本次实际存在可恢复项且 `len(remainingFailedImages) == 0 && len(remainingLegacyExternalURLs) == 0 && !truncated` 时，才允许 `canPromoteToArchived` 将状态转为 `archived`。
- **0 可恢复项与全失败处理**：
  - 若文章为历史 `partial` 且扫描可恢复项为 `0`，**严禁转正**，保持 `partial`；`LocalizeImagesSubmit` 返回提示「未发现可原地恢复的原图链接（可能为旧版归档），请点击「重新抓取」恢复配图」。
  - 当 `localizedCount == 0` 时，冷层 `.vpack` 不升热，仅通过 API `failures` 返回最新失败原因。
  - 当 `localizedCount > 0` 时，原子写盘、更新 `article_blobs`、置 `art.FTSIndexed = false` 并调用 `p.onArchived()`。

### 2.3 历史版本透传（`RevisionSnapshot` / `RestoreRevision`）

- `internal/vault/revisions.go` `RevisionSnapshot` 新增可选字段：`ArchiveStatus`、`ArchiveDetail`、`FailedImages []FailedImageEntry`（`omitempty` 兼容旧快照）。
- `processAndStore` 归档旧版与 `RestoreRevision` 恢复旧版均双向透传上述 3 个字段，冷打包 `ColdBundle` 自动携带。
- `RestoreRevision` 恢复时以目标快照状态重建 `ArchiveStatus` / `ArchiveDetail` / `FailedImages`，不再强行把含未恢复失败锚点的快照改为 `archived`；若目标为无新字段的旧快照且 `article.md` 含合法失败锚点，则从锚点反解析合法 `http`/`https` URL 兜底重建 `FailedImages`；若无新字段且无失败锚点（`ArchiveStatus == ""`），则回落为 `"archived"` 而非继承当前文章的 `partial`。

### 2.4 `<picture><source>` 响应式源图增强

- 在既有 `PreprocessHTML` 步骤 `2a` 基础上增强：
  - 步骤 1 解包 `<noscript>` 时优先保留内部 `<picture>` 节点而非直接抽裸 `<img>`；
  - `pickHighestSrcset` 内部过滤 `isPlaceholderImageURL` 与 AVIF 变体（`.avif` 后缀及 `format=avif` / `fm=avif` / `f_avif` 查询或路径参数），返回 `(url, score)`；
  - 跳过 `type="image/avif"` 及 `media` 含 `prefers-color-scheme: dark`、`max-width`、`max-device-width`、`print`、`prefers-reduced-motion` 的 `<source>`；
  - 替换规则：当 `<img>` 无有效源 / 为占位图 / 为 AVIF 时必替换；当 `<img>` 已有有效非 AVIF `srcset` 且显式带较低 `w`/`x` 描述符时，才允许无条件或桌面 `min-width` `<source>` 以更高 `score` 升级；**当 `<img>` 仅有无描述符裸 `src` 时，禁止被低宽 `300w` `<source>` 反向降级**；仅在 `imgs.Length() == 1` 时解包 `<picture>`。

### 2.5 非 SVG 光栅 Base64 前置抢救

- 在 `PreprocessHTML` 按 RFC 2397 通用解析 `data:<mime>[;...];base64,<payload>`（忽略大小写、剔除 RFC 2397 折行空白、兼容带参数与无 `=` padding），仅接受 `image/png`、`image/jpeg`、`image/jpg`、`image/gif`、`image/webp`（显式排除 SVG）。
- 解码走流式 `io.LimitReader(base64.NewDecoder(...), security.MaxImageBytes+1)`，解码后立即执行 `security.CheckImageDimensions(raw)`（在进 `media.Store.Ingest` 之前拦截伪装成光栅 MIME 的 SVG 字节与 `> 2500` 万像素炸弹）。
- `< 128 B` 占位图、超限/损坏/伪装 SVG 及非支持的其余大 `data:image/` 一律 `img.Remove()`，**彻底与可恢复远程 `FailedImages` 解耦**（记录结构化日志，不计入 `ExternalImageCount`、不锁死 `partial`）。
- 合规项存 `PreprocessResult.InlineImages`，`img[src]` 临时改为 `https://yunge-inline.invalid/<nonce>/<idx>.<ext>`；`ExtractAndLocalize` 命中该合成域时直接送 `mediaStore.Ingest`（扣减 `50 MB` 单篇预算，超单篇预算则移除 `<img>` 并记日志不锁死 `partial`），`BlobEntry.OriginalURL` 记 `"inline:data-uri"`。

### 2.6 `<video>` / `<audio>` 与 11 域精确白名单 `<iframe>` 降级（D1=A）

- 精确主机名白名单（先经 `resolveURL(base, raw)` 补全协议相对 `//`，强校验 `http`/`https` 且 `u.User == nil`，拒私网/环回/链路地址、`blob:`、`srcdoc`、`0×0`/隐藏 iframe 及无点模糊后缀绕过；支持 `iframe[data-src]`）：
  - YouTube：`www.youtube.com`、`youtube.com`、`www.youtube-nocookie.com`、`youtube-nocookie.com`、`youtu.be`
  - 哔哩哔哩：`player.bilibili.com`
  - Vimeo：`player.vimeo.com`、`vimeo.com`
  - 终端录屏与代码沙盒：`asciinema.org`、`codepen.io`、`codesandbox.io`
- 合规 `<video>` / `<audio>` / 白名单 `<iframe>` 替换为随机 nonce 哨兵 `<p>YUNGEMEDIA_<nonce>_<idx>END</p>`；其余 `<iframe>` 维持原逻辑丢弃子树，**`article.md` 与 `clean.html` 均零 `<iframe>` 标签残留**。
- `article.md` 落地注释边界 `<!-- yunge-media:start:<kind>:<id> --> ... <!-- yunge-media:end:<kind>:<id> -->`，主阅读器还原为纯中性 `.yunge-media-fallback` 卡片（`--surface-alt` + `--border`，绝不用告警黄/红），仅展示平台中文名 + 标题（缺省用平台默认名）+ 次级按钮「前往原站查看」（不裸露超长 embed URL）。
- `<video poster>` 若为有效远程图则尝试本地化：成功则将 `<img>` 与原链一并包进 `<figure class="yunge-media-fallback">`，失败则静默忽略不叠加失败配图卡。

### 2.7 阅读器 UI、无障碍、沙盒与 `adclean`（D2=A）

- **按钮文案与胶囊（D2=A）**：顶部与溢出菜单统一改为 **「重试保存配图」** + 独立计数胶囊 `<span>`（Loading 文案为「保存配图中…」；须确保 `setButtonLoading` / `resetButtonLoading` 保留或重建计数胶囊子元素，不被 `textContent` 压扁）；内部类名 `.js-localize-images-btn` 与接口路径 `/localize-images` 保持不变。
- **`app.js` 状态闭环**：
  - `d.total_external === 0 && d.archive_status !== "archived"` 时改弹 `type: "warn"` Toast 并展开 `#localize-result-banner`（`flash-warn` + `role="alert"`），横幅内附提交 `POST /articles/{publicID}/recapture` 的次级按钮「重新抓取」（防连点锁）；
  - 部分成功（`localized_count > 0 && failed_count > 0`）时刷新按钮剩余计数胶囊，并在横幅提示「已保存 X 张，仍有 Y 张失败 · 点击刷新查看已恢复配图」（附刷新按钮，禁静默整页刷新）。
- **划词隔离、图标与样式**：
  - `app.js` `shouldSkipNode` 追加 `.yunge-failed-img-card`、`.yunge-media-fallback`、`.broken-img-fallback`；
  - `assets.go` `svgIconPaths` 复用既有 `"external"`，仅新增 `image-off`、`video`、`audio`（`viewBox="0 0 24 24" stroke-width="1.75"`）并由 `renderSVGIcon` 输出；
  - `.yunge-failed-img-card` 采用紧凑单行横向布局（`--surface-alt` + 左侧 `3px` `--warn` 边线，严守三主题 Token 零裸色值）；旧 `.broken-img-fallback` 按钮从 `.btn-primary` 降级为 `.btn.btn-sm` 并统一视觉基座；
  - 卡片动作统一 `<a class="btn btn-sm yunge-fallback-action">`，`app.css` 显式声明 `.reader-body a.btn`（重置下划线与文字色、继承 `:focus-visible`、`<= 640px` `min-height: 40px` 与 `overflow-wrap: anywhere`）。
- **`clean.html` 沙盒样式**：严守 `sandbox=""` 与 `CSP: sandbox` 不放宽；`buildCleanHTMLDoc` 显式声明浅底 `#ffffff`/`#1f2328` 与 `@media (prefers-color-scheme: dark)` 暗底 `#181b20`/`#e3e6eb` 及卡片不透明高对比色（≥ `4.5:1`），附次级文案「沙盒预览禁外跳，可切至「纯净图文」查看原链」。
- **`adclean` 保护**：`internal/adclean/clean.go` 抽取统一选择器常量，同步覆盖 `isProtectedNode`、`containsProtectedContent` 与 `sel.ParentsFiltered(...)` 三处。

---

## 3. 对抗评审决策与否决记录

| 决策项 | 最终选型 | 被否决方案 | 否决依据（规格 / 源码 / 评审编号） | 决策日期 |
| --- | --- | --- | --- | --- |
| D1：`<iframe>` 语义降级范围 | 纳入 11 域精确主机名白名单，降级为纯中性外链卡片，零 `<iframe>` 残留 | 方案 B：本轮完全不做 `<iframe>`；或无过滤任意 `<iframe>` 降级 | 用户 Gate 2 拍板选 A；精确集合 + `u.User == nil` + 协议相对补全 + `0×0` 过滤消除域绕过与追踪风险（UX-B3、Dev-R6、QA-R-4） | 2026-12-27 |
| D2：阅读器补图按钮文案 | 统一改为「重试保存配图」+ 独立计数胶囊（内部类名与 API 不变） | 方案 B：沿用「本地化外链图片」；或硬拼 `（N）` | 用户 Gate 2 拍板选 A；对齐 `docs/terminology.md` 去工程黑话与独立胶囊计数规范（UX-R3） | 2026-12-27 |
| 正文内联 `<svg>` 抽离转 `<img>` | 本轮裁掉，列入 Non-Goals | Stage D1 原提案：提取正文 `<svg>` 经 `SanitizeSVG` 入 CAS 转 `<img>` | `internal/security/sanitize.go` `filterSVGXMLAttrs` 丢弃 `style` 且脱离页面 CSS/`currentColor` 易致图表发黑空白，同时易把装饰小图标灌爆 `_blobs/`（Dev/QA 快筛 `TRIM`） | 2026-12-27 |
| 易变失败原因 `<reason>` 存储位置 | 仅存 `meta.json` `FailedImages[].Reason`，`article.md` 锚点仅固化 `id` / `alt` / `url` | 将 `<reason>` 直接写入 `article.md` 锚点文本 | `processAndStore` 按 `BodySHA256` 判重，写入易变原因会反复产生冗余历史修订并引发冷层 `localizedCount == 0` 漂移（Dev-R5、Dev-B4） | 2026-12-27 |
| 非 SVG Base64 穿越提取管线 | `PreprocessHTML` 前置 RFC 2397 流式解码 + `CheckImageDimensions` + 随机 nonce `yunge-inline.invalid` 合成地址；`OriginalURL` 记 `"inline:data-uri"` | 仅在 `ExtractAndLocalize` 解析 `data:` 并保留原串进 `OriginalURL` | `go-trafilatura` `isImageFile` 仅认扩展名会提前吞掉全部 Base64 图；原串写 `OriginalURL` 会膨胀 `meta.json`/历史/冷包（Dev-B1、QA-B-3） | 2026-12-27 |
| 坏/超限/伪装 SVG Base64 失败策略 | 直接 `img.Remove()` 并记结构化日志，与 `FailedImages` / `partial` 彻底解耦 | 写入无远程 URL 的 `FailedImages` 或保留 `data:` 串 | 会生成空 URL 死卡片、触发「0 可恢复项」假重试循环并永久锁死 `partial`（UX-B4、Dev-B4、QA-B-2） | 2026-12-27 |
| `clean.html` 沙盒安全策略 | 严守 `sandbox=""` 与 `CSP: sandbox` 不放宽，补浅/暗自包含背景与沙盒引导提示 | 为卡片外链放开 `allow-popups` | 违背 `AGENTS.md` 硬红线第 2 条，沙盒外跳仅作离线磁盘打开兜底（UX-B2、Dev-R2、QA-R-4） | 2026-12-27 |
| 历史版本 `FailedImages` 持久化 | `RevisionSnapshot` 新增可选 `FailedImages` / `ArchiveStatus` / `ArchiveDetail` 双向透传 + 旧快照锚点反解析兜底 | 仅在 `ArticleMeta` 保存且 `RestoreRevision` 强制改 `archived` | 恢复带失败图快照会产生死锚点，回滚完整快照会被锁在 `partial`（Dev-B2、QA-B-2） | 2026-12-27 |
| `<picture><source>` 选源策略 | 仅在 `<img>` 无效/AVIF 或无条件/桌面 `<source>` 显式更高分时替换；裸 `src` 不被低宽 `300w` 覆盖 | 按文档顺序用首个非 AVIF/非暗色 `<source>` 覆盖 `<img>` | 会导致移动端窄屏小图反向覆盖桌面高清图（Dev-R1、QA-B-4） | 2026-12-27 |
| `render.go` 卡片构造方式 | 跳过 fenced code block 后全程 `golang.org/x/net/html` 节点构造 + 二次 `http`/`https` 校验 | 字符串拼接原始 HTML 后注入 Goldmark 输出 | 存在主站同源 Stored XSS 与代码块注释误解析风险（Dev-B3、QA-B-1） | 2026-12-27 |

## 4. 评审漏网追踪（实施后回填）

> 实施完成并跑完代码复核/测试后回填，用于每隔 5–10 个需求反哺优化 `.agents/product-review-profile.md` 红线。

| 发现来源（代码复核 / 单测 / 实测） | 问题类别与简述 | 为何设计评审未拦住 | 是否沉淀回 Profile 红线 |
| --- | --- | --- | --- |
| 代码复核（`dsh-reviewer`） | 契约遗漏（HIGH）：60 张分批截断时 `LocalizeImagesResult` 缺 `RemainingCount`/`Truncated`，致前端误报全成功并静默刷新（已修复） | 设计阶段写了「60 张上限 + 差量保留」但未把 `remaining_count`/`truncated` 显式写入 API 响应字段契约 | 是（建议后续补充：凡有单批上限/截断的异步或同步接口，响应须显式携带 `remaining_count` 与 `truncated`） |
| 竞态单测 | 管线边界：`html-to-markdown` 将哨兵下划线转义为 `\_`；持久化锚点 `id` 混入随机 `nonce` 会触发重抓冗余修订（已修复） | 评审锁定了随机 `nonce` 防碰撞，未区分「内部瞬态哨兵 Token（无下划线 + 随机 nonce）」与「持久化锚点 `id`（确定性哈希）」 | 否（已由单测固化回归） |
| 代码复核（`dsh-reviewer`） | 细节收口（MEDIUM/LOW）：Loading 态胶囊保留、`insideAnchor` Markdown 去嵌套、`legacyURLs` 安全校验、`posterRelPath` 正则、表格 `|` 清洗、行内反引号跳过、末尾 `.` 主机名剥离、全失败热层写回 `Reason`、丢弃 Base64 日志（已全部修复） | 属实施层精细边界 | 否 |
