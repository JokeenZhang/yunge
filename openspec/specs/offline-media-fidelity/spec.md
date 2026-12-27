# offline-media-fidelity Specification

## Purpose

定义芸阁离线配图与多媒体保真基线：失败配图可恢复锚点、响应式 `<picture>` 选优、非 SVG 光栅 Base64 入 CAS、音视频与白名单 `<iframe>` 中性降级及阅读器/沙盒一致性约束。

## Requirements

### Requirement: Recoverable failed-image anchors prevent silent loss and false promotion
系统 SHALL 在保持 `security.isSafeAttrURL` 禁止 `clean.html` 中远程 `img[src]` 的前提下，为下载或入库失败的合法 `http`/`https` 远程配图写入 `meta.json` 的 `FailedImages`（`id`、`url`、`alt`、`reason`），并在 `article.md` 与 `clean.html` 落地带 `crypto/rand` 随机 nonce 边界的安全锚点；`article.md` 锚点仅固化稳定字段（`id`、`alt`、`url`），易变 `reason` 仅存于 `meta.json`。系统 SHALL 在仅当存在可恢复项且全部成功时才允许 `LocalizeExternalImages` 将文章转正为 `archived`。

#### Scenario: Red-team XSS, forged comments, and fenced code blocks stay safe
- **WHEN** 恶意网页包含 `<img src="https://evil.test/x.png?a=1&gt;&lt;script&gt;alert(1)&lt;/script&gt;" alt="图1\n-->\n</figcaption><img src=x onerror=alert(1)>">`，且正文含伪造的 `<!-- yunge-failed-img:start:fake -->` 注释与 `javascript:alert(1)` 链接，以及 fenced code block 内同类注释
- **THEN** `clean.html` 与主阅读器均无未转义 `<script>`、`onerror` 或 `javascript:` 链接，代码块内注释原样保留，正文无截断，且伪造注释不被计入 `ExternalImageCount`

#### Scenario: Wrapped links, GFM table cells, and duplicate failed URLs recover atomically
- **WHEN** 同一失败图片 URL 在文章内出现 3 次，分别位于 `<a href="https://img.test/big.png"><img src="https://img.test/a.png"></a>`、`<td><img src="https://img.test/a.png"></td>` 与普通段落，首次抓取失败落盘后原图恢复并执行一次 `LocalizeExternalImages`
- **THEN** 首次落盘不产生嵌套 `<a>`（含图文混排 `<a>`）且不破坏 GFM 表格结构；补图时按唯一 URL 仅发起 1 次 HTTP 下载并一次性原位恢复全部 3 处锚点，`FailedImages` 清空，文章标记 `FTSIndexed = false` 并触发重建，搜索「配图未离线保存」不再命中该文

#### Scenario: Legacy partial article with zero recoverable anchors never falsely promotes
- **WHEN** 一篇旧版归档 `archive_status = "partial"` 且 `article.md` 与 `meta.json` 均无外链与 `FailedImages`，用户点击「重试保存配图」
- **THEN** 系统保持 `archive_status = "partial"` 绝不转正为 `archived`，响应明确文案引导「重新抓取」，前端弹出 `warn` Toast 并展开 `flash-warn`（`role="alert"`）横幅及带防连点锁的「重新抓取」按钮

#### Scenario: Batch cap of 60 unique URLs preserves remaining items across cold promotion
- **WHEN** 一篇冷层文章包含 65 个唯一失败 URL，连续执行两次 `LocalizeExternalImages`
- **THEN** 第 1 次仅处理前 60 个唯一 URL，升热后保留剩余 5 个 `FailedImages` 且保持 `partial`，横幅显示已保存数量与剩余失败数并引导刷新；第 2 次全部成功后转 `archived`，经 `RebuildIndex` 与 `RunGC` 校验无损

#### Scenario: Sentinels and ad-clean rules do not distort word count, quality gate, or cards
- **WHEN** 页面仅含 80 字正文与 10 张失败配图（`alt` 含「关注微信公众号获取全文」），且外层 `<div class="promo">` 命中 CSS 广告规则
- **THEN** `WordCount` 仅计 80 字并正确触发 `thin_content` 质量门禁，`Excerpt` 不含哨兵或系统提示语；`adclean.CleanHTML` 不删除 `.yunge-failed-img`、`.yunge-failed-img-card`、`.yunge-media-fallback` 及其子节点，也不连坐删除包含它们的容器

### Requirement: Picture responsive source selection prefers valid desktop non-AVIF assets
系统 SHALL 在既有 `PreprocessHTML` 步骤 `2a` 基础上保留 `<noscript>` 内的 `<picture>` 节点，在 `pickHighestSrcset` 内过滤占位图与 AVIF 变体并返回 `(url, score)`，跳过暗色与窄屏/打印/减动效 `<source>`，避免低清小图反向覆盖高清桌面 `<img>`。

#### Scenario: Mobile narrow source never overrides desktop high-res image
- **WHEN** `PreprocessHTML` 解析含 `image/avif`、`media="(prefers-color-scheme: dark)"`、`media="(max-width: 600px)"` `400w` `<source>` 与 `2000w` 桌面 `<img>`（或无描述符桌面裸 `src` `<img>`）的 `<picture>`
- **THEN** 最终 `<img>` 保留桌面高清图而不被移动端小图、暗色图或 AVIF 覆盖，且仅在 `imgs.Length() == 1` 时解包 `<picture>`

#### Scenario: Noscript picture and mixed AVIF srcset resolve cleanly
- **WHEN** `<noscript>` 内包含 `<picture><source srcset="ok.webp 1200w, bad.avif 2400w"><img src="data:image/gif;base64,..."></picture>`
- **THEN** 解包 `<noscript>` 后不丢 `<source>`，`pickHighestSrcset` 跳过 `bad.avif`（含 `format=avif`/`fm=avif`/`f_avif` 查询变体）选中 `ok.webp` 并解析为绝对 URL

### Requirement: Non-SVG raster Base64 images ingest into CAS before trafilatura extraction
系统 SHALL 在 `PreprocessHTML` 中按 RFC 2397 流式解码非 SVG 光栅 `data:image/(png|jpeg|jpg|gif|webp);base64,...`（兼容参数、折行空白与无 padding），在进 `media.Store.Ingest` 前通过 `security.CheckImageDimensions` 拦截伪装 SVG 与像素炸弹，并以带随机 nonce 的合成地址穿过 `go-trafilatura` 入 CAS；坏/超限/伪装 SVG 与 `< 128 B` 占位图直接移除且不锁死 `partial`。

#### Scenario: Disguised SVG, pixel bomb, over-budget, and tiny placeholder Base64 are removed safely
- **WHEN** 页面同时包含 `< 128 B` 透明 PNG Base64、合法 5 KB PNG Base64、`data:image/png;base64,<SVG>`、超过 2500 万像素 PNG Base64 以及已占 `49 MB` 预算后的 2 MB PNG Base64
- **THEN** 合法 5 KB PNG 成功入 CAS 并改写为 `../../../../_blobs/...` 且 `BlobEntry.OriginalURL` 记为 `"inline:data-uri"`；其余 4 类均从 `article.md` 与 `clean.html` 移除 `<img>`，不发生 OOM，且不写入 `FailedImages` 或锁死 `partial`

### Requirement: Video, audio, and 11-host allowlisted iframes degrade to neutral cards
系统 SHALL 在 `PreprocessHTML` 对 `<video>`、`<audio>` 与 11 域精确主机名白名单 `<iframe>`（`www.youtube.com`、`youtube.com`、`www.youtube-nocookie.com`、`youtube-nocookie.com`、`youtu.be`、`player.bilibili.com`、`player.vimeo.com`、`vimeo.com`、`asciinema.org`、`codepen.io`、`codesandbox.io`）使用随机 nonce 哨兵 Token 穿过提取与清洗，在 `article.md`、`clean.html` 与主阅读器还原为纯中性卡片 `.yunge-media-fallback`，并严禁残留任何 `<iframe>` 标签。

#### Scenario: Default trafilatura path preserves valid media, resolves protocol-relative URLs, and rejects spoofs
- **WHEN** 无自定义 `content_selector` 的博客正文含 `<video poster="https://dead.test/p.jpg"><source src="/demo.mp4"></video>`、`<video src="blob:https://site.test/uuid"></video>`、`<iframe src="//player.bilibili.com/player.html?bvid=BV1xx"></iframe>`、`<iframe src="https://evilyoutube.com/embed/1"></iframe>` 与隐藏 `<iframe width="0" height="0" src="https://www.youtube.com/embed/trk"></iframe>`
- **THEN** `<video>` 产出含绝对 URL `https://site.test/demo.mp4` 的中性卡片（失败 `poster` 静默忽略不叠失败图卡）；`blob:`、`evilyoutube.com` 与 `0×0` 隐藏 iframe 全部丢弃；`//player.bilibili.com/...` 解析为 `https://` 中性卡片展示平台中文名与「前往原站查看」，且 `article.md` 与 `clean.html` 均零 `<iframe>` 残留

### Requirement: Reader UI, sandbox preview, and selection engine stay consistent and accessible
系统 SHALL 将阅读器顶部与溢出菜单补图按钮文案统一为「重试保存配图」并配独立计数胶囊（Loading 为「保存配图中…」，保留胶囊子元素）；`.yunge-failed-img-card`（`--surface-alt` + 左 `3px` `--warn` 边线）与 `.yunge-media-fallback`（纯中性 `--surface-alt` + `--border`）须适配素笺/芸纸/松烟三主题、零内联 `style`、隔离划词引擎并满足 `<= 640px` `40px` 触控热区；`clean.html` 保持 `CSP: sandbox` 不放宽并补齐浅/暗自包含样式。

#### Scenario: Reader card interactions respect theme tokens, selection isolation, and sandbox constraints
- **WHEN** 用户在松烟暗色或手机窄屏（`<= 640px`）打开含失败配图与视频降级卡片的文章，选中卡片文本并切换「语义原貌」预览，且运行 `TestDesignSystemRegressionGuards`
- **THEN** 选中卡片文字不弹出划词工具条、按钮为「重试保存配图」配独立胶囊且旧 `.broken-img-fallback` 不再使用 `.btn-primary`、外链按钮 `.reader-body a.btn` 高度 ≥ `40px` 且无下划线冲突、`clean.html` 暗底高对比可读且附沙盒外跳提示，并顺利通过设计门禁测试
