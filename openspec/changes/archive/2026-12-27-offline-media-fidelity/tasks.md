# Tasks: offline-media-fidelity（P1 裁剪版）

> 验证档位：**跨模块 + 持久化 + 安全**（实施后必跑全套静态/并发测试、零 CGO 构建、本地重启校验 `GET /healthz` 及独立只读复核）。
> 当前状态：**已实施并通过 `go vet`、受影响包 `-race` 测试、`CGO_ENABLED=0 go build`、独立复核（`dsh-reviewer` 缺陷已全修）与本地 `127.0.0.1:8088` `/healthz` 重部署校验。**

## 1. Vault 与历史快照契约

- [x] 1.1 在 `internal/vault/layout.go` 新增 `FailedImageEntry` 并为 `ArticleMeta` 增加 `FailedImages`（`omitempty`），确保 `SyncArticleMeta` 原样保留既有 `FailedImages` 不覆盖。
- [x] 1.2 在 `internal/vault/revisions.go` 为 `RevisionSnapshot` 增加可选 `ArchiveStatus`、`ArchiveDetail`、`FailedImages`（`omitempty`），同步核对 `ColdBundle` 序列化与 `RebuildIndex` 透传。
- [x] 1.3 在 `internal/vault/rebuild.go` `BuildSearchBodyWithHighlights` 中复用统一解析器剥离 `<!-- yunge-failed-img:start:... -->` 与 `<!-- yunge-media:start:... -->` 注释块，避免污染 FTS5。

## 2. 预处理：`<picture>`、非 SVG Base64 与媒体/白名单 `<iframe>`

- [x] 2.1 在 `internal/capture/preprocessor.go` 增强 `<noscript>` 解包保留 `<picture>`，并升级既有步骤 `2a`：`pickHighestSrcset` 内部过滤占位与 AVIF（含 `format=avif`/`fm=avif`/`f_avif`）并返回 `(url, score)`；跳过暗色/`max-width`/`max-device-width`/`print`/`prefers-reduced-motion` 源；桌面裸 `src` 不被低宽 `300w` 反向降级；仅 `imgs.Length() == 1` 时解包。
- [x] 2.2 实现 RFC 2397 非 SVG 光栅 Base64 前置抢救：`< 128 B` 移除、流式 `io.LimitReader(base64.NewDecoder(...), MaxImageBytes+1)` 解码、调用 `security.CheckImageDimensions` 先行阻断伪装 SVG 与像素炸弹；合规项存入 `PreprocessResult.InlineImages` 并替换为带随机 nonce 的 `https://yunge-inline.invalid/<nonce>/<idx>.<ext>`；坏/超限/伪装项直接 `img.Remove()`。
- [x] 2.3 实现 `<video>`、`<audio>` 与 11 域精确主机名白名单 `<iframe>`（支持 `data-src`、`resolveURL` 补全 `//`、拒模糊后缀/`userinfo`/私网 IP/`blob:`/`srcdoc`/`0×0`/隐藏 iframe）随机 nonce 哨兵 Token 降级，并兼容 `content_selector` + `remove_selectors` 顺序。

## 3. 提取、本地化与历史恢复管线

- [x] 3.1 在 `internal/capture/extractor.go` 消费 `PreprocessResult.InlineImages` 入 CAS（扣减 `50 MB` 预算，`BlobEntry.OriginalURL` 记 `"inline:data-uri"`，超预算直接移除不锁死 `partial`）。
- [x] 3.2 在 `ExtractAndLocalize` 为有效远程失败配图生成上下文感知锚点（唯一子图 `<a>` 先解包防嵌套；`<td>`/`<th>`/`<li>`/`h1-h6`/图文混排 `<a>` 退化为单行内联占位；`<figure>` 内用 `<div class="yunge-failed-img">`）；`plainText`/`WordCount`/`Excerpt`/`CheckQualityGate` 剔除全部哨兵；`article.md` 锚点仅固化 `id`/`alt`/`url`（不写 `reason`），`clean.html` 二次校验 `http`/`https` 并全程 `stdhtml.EscapeString`。
- [x] 3.3 还原媒体哨兵为 `article.md` 注释块与 `clean.html` `.yunge-media-fallback`；`<video poster>` 成功同包、失败静默略过。
- [x] 3.4 在 `buildCleanHTMLDoc` 保持 `CSP: sandbox` 不放宽，补齐浅/暗自包含背景、高对比卡片色（≥ `4.5:1`）及沙盒外跳引导提示。
- [x] 3.5 在 `internal/capture/localize.go` 统一按唯一有效远程 URL 计 60 张上限、合并 `am.FailedImages` 与旧外链、成功后一次替换全部 `<id>` 并差量移除、置 `art.FTSIndexed = false` 并触发 `p.onArchived()`；0 可恢复项且为 `partial` 时禁止转正；`localizedCount == 0` 冷层不升热。
- [x] 3.6 在 `internal/capture/pipeline.go` 的 `processAndStore` 与 `RestoreRevision` 双向透传 `ArchiveStatus`、`ArchiveDetail`、`FailedImages`，补齐旧快照锚点反解析与无锚点回落 `"archived"`。

## 4. 广告净化保护

- [x] 4.1 在 `internal/adclean/clean.go` 抽取受保护选择器常量，在 `isProtectedNode`、`containsProtectedContent`、`sel.ParentsFiltered(...)` 三处统一保护 `.yunge-failed-img`、`.yunge-failed-img-card`、`.yunge-media-fallback`。

## 5. 阅读器 UI、交互闭环与术语对齐（D2=A）

- [x] 5.1 在 `internal/server/ui/assets.go` `svgIconPaths` 复用既有 `"external"`，新增 `image-off`、`video`、`audio` 线性 SVG。
- [x] 5.2 在 `internal/server/ui/render.go` 跳过 fenced code block 后解析失败配图与媒体注释块，全程使用 `golang.org/x/net/html` 节点构造 `.yunge-failed-img-card` 与 `.yunge-media-fallback`（二次校验 `http`/`https`），经 `RenderOptions` 透传 `meta.json` `FailedImages` 原因映射，按唯一有效远程 URL 计入 `ExternalImageCount`。
- [x] 5.3 在 `internal/server/ui/handlers.go`（`LocalizeImagesSubmit` 与 `ArticleDetail`）透传 `FailedImages` 原因映射，并为旧版 0 锚点 `partial` 返回引导「重新抓取」提示。
- [x] 5.4 在 `internal/server/ui/templates/article.html` 将按钮文案改为「重试保存配图」并挂载独立计数胶囊 `<span>`（保持 `.js-localize-images-btn` 与 `/localize-images` 不变）；同步在 `docs/terminology.md` 补齐微文案记录。
- [x] 5.5 在 `internal/server/ui/static/app.js`：① 确保 `setButtonLoading`/`resetButtonLoading` 保留计数胶囊子元素（Loading 文案「保存配图中…」）；② 0 锚点 `partial` 改弹 `warn` Toast + `flash-warn`（`role="alert"`）横幅内置「重新抓取」次级按钮（防连点锁）；③ 部分成功更新剩余计数胶囊并提示点击刷新；④ `shouldSkipNode` 屏蔽 `.yunge-failed-img-card`、`.yunge-media-fallback`、`.broken-img-fallback`；⑤ 将旧 `.broken-img-fallback` 按钮降级为 `.btn.btn-sm`。
- [x] 5.6 在 `internal/server/ui/static/app.css` 新增三主题 Token 化卡片样式（`.yunge-failed-img-card` 左 `3px` `--warn` 边线、`.yunge-media-fallback` 纯中性）、`.reader-body a.btn`（重置下划线与文字色、保障 `<= 640px` `min-height: 40px`、`overflow-wrap: anywhere`）及独立计数胶囊样式（零裸色值、零未定义变量）。

## 6. 测试、验收与闭环

- [x] 6.1 补齐 `internal/capture/`、`internal/vault/`、`internal/adclean/`、`internal/server/ui/` 单元测试，完整覆盖 `specs/offline-media-fidelity/spec.md` 与 `specs/article-revisions/spec.md` 全部场景（XSS/伪造注释/代码块、嵌套 `<a>` 无 `a a`/表格/同 URL 3 处、旧版 0 锚点不假转正、65 图冷层分批+重建+GC、字数/质量门/`adclean` 保护、`<picture>` 择优与 `<noscript>`、Base64 伪装 SVG/像素炸弹/超预算/`< 128 B`、11 域精确白名单 `<iframe>` 与协议相对 URL/失败 `poster`、历史恢复双向透传、渲染器三主题与原因回显）。
- [x] 6.2 运行验证：`go vet ./...`、`go test -race`（全仓首轮除已修夹具外全过，复核修复后受影响包 `vault`/`capture`/`adclean`/`server/ui` 含 `TestDesignSystemRegressionGuards` 全过）、`CGO_ENABLED=0 go build ./cmd/yunge`，已重启本地 `YUNGE_LISTEN_ADDR=127.0.0.1:8088 ./yunge serve` 并校验 `GET /healthz` 返回 `status: ok`（真实文章三主题与 `<= 640px` 主观视觉待用户验收）。
- [x] 6.3 派独立只读子代理（`dsh-reviewer`）执行实施后复核，并在 `design.md` 的《评审漏网追踪》表回填复核结果。
