# Proposal

## Why

当前离线归档管线在富媒体保真与失败恢复链路存在四类真实缺陷：

1. **失败配图蒸发与假转正**：`ExtractAndLocalize` 在图片下载或入库失败后保留原 `<img src="https://...">`，随后被 `security.SanitizeHTML`（`isSafeAttrURL`）出于防远程追踪像素的目的剥离 `src`，再被 `html-to-markdown` 丢弃，导致 `article.md` 与 `clean.html` 双双丢失原图链接。用户点击「重试保存配图」（原「本地化外链图片」）时，`LocalizeExternalImages` 扫出 0 条外链并命中 `canPromoteToArchived`，将缺图文章错误改标为「已归档」；历史版本 `RevisionSnapshot` / `RestoreRevision` 也未携带失败清单与归档状态。
2. **`<picture>` 响应式源图择优不足**：`PreprocessHTML` 既有步骤 `2a` 仅在兜底 `<img>` 缺失可用 URL 时读取 `<source>`，尚未处理 `<noscript><picture>` 保留、混合 AVIF `srcset` 过滤、暗色/窄屏 `media` 跳过及按分辨率得分升级。
3. **非 SVG 光栅 Base64 内联图片丢失或膨胀正文**：`go-trafilatura` 仅按 URL 扩展名识别图片，会在提取阶段提前吞掉 `data:image/...;base64,...`；而走自定义 `content_selector` 时 `ExtractAndLocalize` 又直接跳过 `data:` 前缀，导致大体积 Base64 膨胀进 `article.md`（且若直接存入 `BlobEntry.OriginalURL` 会拖慢 FTS5、历史 Diff 与冷包）。
4. **`<video>` / `<audio>` 与常见技术嵌入静默蒸发**：`go-trafilatura` 与 `security.SanitizeHTML` 直接丢弃 `<video>` / `<audio>` / `<iframe>`，导致技术文章里的演示视频、录屏与代码沙盒连原始跳转链接都不留。

本提案在严守 Storage-First、零 CGO、防远程追踪像素、`CSP: sandbox` 与安静阅读体验的前提下，建立完整的离线富媒体无损保真与失败配图可恢复闭环，并作为后续 P2 批量修复队列的硬前置。

## What Changes

- **失败配图可恢复锚点、防假转正与前端闭环（D2=A）**：
  - `vault.ArticleMeta` 新增可选字段 `FailedImages []FailedImageEntry`（`id`、`url`、`alt`、`reason`），`SyncArticleMeta` 保留不覆盖，不改动 `meta.sqlite` Schema；`vault.RevisionSnapshot` 新增可选 `ArchiveStatus`、`ArchiveDetail`、`FailedImages` 并在归档与 `RestoreRevision` 间双向透传。
  - 维持 `security.isSafeAttrURL` 禁止 `img[src]` 走 `http`/`https` 的安全红线不变；失败配图在 `article.md` 与 `clean.html` 落盘为带 `crypto/rand` 随机 nonce 边界的安全锚点（`article.md` 仅固化 `id`、`alt`、`url`，易变 `reason` 仅存 `meta.json`）。
  - `LocalizeExternalImages` 与 `render.go` 统一按**唯一有效远程 URL** 计数（单批上限 `60`），成功后一次替换对应全部 `<id>` 并按 `id` 差量移除 `FailedImages`；0 可恢复项且为 `partial` 时严禁转正，前端 `app.js` 改弹 `warn` Toast 并展开带「重新抓取」按钮的告警横幅。
  - 阅读器顶部与溢出菜单补图按钮文案统一改为 **「重试保存配图」** 并使用独立计数胶囊（Loading 文案为「保存配图中…」；内部类名 `.js-localize-images-btn` 与接口路径 `/localize-images` 保持不变）；`docs/terminology.md` 同步登记该标准微文案。
- **`<picture><source>` 响应式源图增强**：
  - 在既有 `PreprocessHTML` 步骤 `2a` 基础上补齐 `<noscript><picture>` 解包保留、`pickHighestSrcset` 内部过滤占位图与 AVIF（含查询/路径变体）并返回 `(url, score)`、跳过暗色与窄屏/打印/减动效 `<source>`、以及仅在 `<img>` 无效/AVIF 或无条件/桌面 `<source>` 显式更高分时替换。
- **非 SVG 光栅 Base64 前置抢救入 CAS**：
  - `PreprocessHTML` 按 RFC 2397 解析非 SVG 光栅 `data:image/(png|jpeg|jpg|gif|webp);base64,...`，流式解码（`io.LimitReader` 封顶 `20 MB`）并先行执行 `security.CheckImageDimensions` 拦截伪装成光栅 MIME 的 SVG 与像素炸弹；合规图像存入 `PreprocessResult.InlineImages` 并以带随机 nonce 的合成地址 `https://yunge-inline.invalid/<nonce>/<idx>.<ext>` 穿越 `trafilatura`，`ExtractAndLocalize` 直接入 CAS（禁走 `httpClient`，遵守 `50 MB` 单篇预算，`BlobEntry.OriginalURL` 写短标记 `"inline:data-uri"`）。
  - `< 128 B` 占位图及坏/超限/伪装 SVG Base64 直接移除 `<img>`，与可恢复远程失败图彻底解耦，绝不锁死 `partial`。
- **`<video>` / `<audio>` 与 11 域精确白名单 `<iframe>` 语义降级（D1=A）**：
  - `PreprocessHTML` 对 `<video>` / `<audio>` 及 11 域精确主机名白名单 `<iframe>`（`www.youtube.com` / `youtube.com` / `www.youtube-nocookie.com` / `youtube-nocookie.com` / `youtu.be` / `player.bilibili.com` / `player.vimeo.com` / `vimeo.com` / `asciinema.org` / `codepen.io` / `codesandbox.io`）执行协议相对补全与安全过滤，替换为随机 nonce 哨兵 Token 穿过提取与清洗后，落地双轨语义引用块与主阅读器纯中性卡片 `.yunge-media-fallback`；`<video poster>` 本地化成功则同包展示，失败则静默略过。
- **阅读器、沙盒、划词与广告净化协同保护**：
  - `render.go` 全程使用 `golang.org/x/net/html` 节点构造系统卡片；`app.js` `shouldSkipNode` 屏蔽三类系统卡片；`app.css` 严守三主题 Token 与 `.reader-body a.btn` 样式及 `40px` 触控热区；旧 `.broken-img-fallback` 按钮降级为 `.btn.btn-sm`；`assets.go` 复用既有 `"external"` 并新增 `image-off`、`video`、`audio` 线性 SVG。
  - `buildCleanHTMLDoc` 严守 `sandbox=""` 与 `CSP: sandbox` 不放宽，补齐浅/暗自包含背景、高对比卡片与沙盒外跳提示；`adclean/clean.go` 三处统一保护新卡片；`BuildSearchBodyWithHighlights` 与 `WordCount`/`Excerpt`/`CheckQualityGate` 剔除哨兵，补图成功后置 `FTSIndexed = false` 触发重建。

## Non-Goals

- 不做正文内联 `<svg>` 抽离转 `<img>`（`filterSVGXMLAttrs` 会剥离 `style` 且脱离页面 CSS/`currentColor` 易致图表发黑空白，且易误吞装饰图标）。
- 不做无过滤任意 `<iframe>` 降级，不保留任何 `<iframe>` 标签。
- 不做视频/音频二进制下载（严禁引入 `yt-dlp` 等破坏零 CGO 单静态二进制的重型依赖）。
- 不做批量补图队列或「部分缺图」列表视图改版（归 P2）。
- 不在阅读器正文内为单张失败配图塞入单图重试按钮（统一复用顶部与溢出菜单既有入口）。

契约修订号：v2（2026-12-27），当前状态：已拍板待实施（尚未改代码）。

## Capabilities

### New Capabilities
- `offline-media-fidelity`: 失败配图可恢复锚点与防假转正、`<picture>` 响应式高清图升级、非 SVG Base64 前置抢救入 CAS、`<video>`/`<audio>` 与 11 域精确白名单 `<iframe>` 语义降级、阅读器/沙盒/FTS5/广告净化协同保护。

### Modified Capabilities
- `article-revisions`: 扩展 `RevisionSnapshot` 与 `RestoreRevision` 以双向透传可选 `FailedImages`、`ArchiveStatus` 与 `ArchiveDetail`，消除历史恢复死锚点与状态误判。

## Impact

- Vault 与历史快照：`internal/vault/layout.go`、`internal/vault/revisions.go`、`internal/vault/rebuild.go`（`BuildSearchBodyWithHighlights`）。
- 采集与本地化：`internal/capture/preprocessor.go`、`internal/capture/extractor.go`、`internal/capture/localize.go`、`internal/capture/pipeline.go`。
- 净化：`internal/adclean/clean.go`。
- 服务端与 UI：`internal/server/ui/assets.go`、`internal/server/ui/render.go`、`internal/server/ui/handlers.go`、`internal/server/ui/templates/article.html`、`internal/server/ui/static/app.css`、`internal/server/ui/static/app.js`、`docs/terminology.md`（仅微文案对齐）。
- 兼容性与回退：所有新增 JSON 字段均为 `omitempty` 且不改 `meta.sqlite` Schema；旧归档、旧历史快照、旧 API 路径 `/localize-images` 与 `.js-localize-images-btn` 均向后兼容；回退时保持 `isSafeAttrURL` 与 `CSP: sandbox` 安全基线不受破坏。
