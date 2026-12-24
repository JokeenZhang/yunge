# 芸阁（Yunge）UI 与交互专业化改造路线图（P0–P3）

> 日期：2026-12-25 ｜ 状态：参考（改造跟踪台账） ｜ 执行者：Antigravity

本文汇总对 Web 前台、运维后台、独立认证页与 Chrome 扩展的全面体检结论，按 **P0 → P3** 分阶段落地。全部改造均以 [design-system.md](design-system.md) 与 [terminology.md](terminology.md) 为验收准则；完成一项勾选一项。

---

## P0：硬伤与真实 Bug 修复（预计 1–2 天）

目标：消除对比度失格、主题闪白、层叠遮挡、失效动效与高频交互 Bug。

- [x] **修复暗色模式主按钮对比度失格**（`internal/server/ui/static/app.css`）：在 `[data-theme="dark"]` 引入 `--accent-fg`，消除 `.btn-primary` 在 `#58abc0` / `#73bdd0` 上使用 `#ffffff` 导致的低对比度（`2.62:1` / `2.12:1`）。
  - 验收：暗色模式主按钮默认与悬停态对比度均 ≥ `4.5:1`。
- [x] **修复 `.clean-frame` 暗色模式白屏**（`internal/server/ui/static/app.css`）：补齐 `[data-theme="dark"] .clean-frame` 背景适配。
  - 验收：松烟主题切换至「语义原貌」无纯白闪烁。
- [x] **补齐独立页首屏主题防闪烁**（`internal/server/ui/templates/login.html`、`setup.html`）：引入与 `layout.html` 一致的 `<head>` 主题初始化脚本。
  - 验收：暗色或芸纸用户访问登录/初始化页直接呈现对应主题。
- [x] **修复未定义 CSS 变量 `--bg-subtle`**（`internal/server/ui/templates/account.html`、`admin_account.html`）：替换为已定义语义 Token（如 `--surface-alt`）。
  - 验收：一次性 API 密钥代码块具备正常背景区分且无未定义变量引用。
- [x] **管理后台补齐 Toast 容器**（`internal/server/ui/templates/admin_layout.html`）：新增 `#toast-container`。
  - 验收：后台触发 `showToast()`（如切换主题）可正常弹出提示。
- [x] **修复 `z-index` 遮挡与层叠上下文冲突**（`internal/server/ui/static/app.css`）：落地 9 层 `--z-*` Token，修复 `.selection-popover`（原 `160`）盖过 `.ui-modal`（原 `150`）及 `.reader-topbar`（原 `45` + `backdrop-filter`）锁死下拉菜单层级的问题。
  - 验收：文章页选中文案后按 `n` / `,` / `?`，弹窗完整盖住划词浮条；阅读器 `Aa` 与更多菜单不被任何吸顶栏遮挡。
- [x] **修复 `.read-resume-bar` 媒体查询顺序反转**（`internal/server/ui/static/app.css`）：将移动端覆写规则移至默认规则之后。
  - 验收：移动端 `bottom: 62px` 正确生效，不与底部元素撞车。
- [x] **修复 `.bulk-action-bar` 过渡失效**（`internal/server/ui/static/app.css`、`app.js`）：移除同步 `display: none` 切换导致的跳过过渡问题。
  - 验收：勾选/清空文章时批量操作栏平滑滑入滑出。
- [x] **修复 `history.html` 快捷键页面误判**（`internal/server/ui/static/app.js`、相关模板）：改用根容器 `data-page` 识别页面类型，停止用 `.reader-article` 探测 `inReader`。
  - 验收：历史版本页按 `f` / `[` / `s` / `j` / `k` 不再误触发阅读器快捷键；`n` / `p` 仅在 `data-page="diff"` 下生效。
- [x] **修复队列角标 `0 → N` 轮询死区**（`internal/server/ui/static/app.js`）：将 `setupQueueAutoRefresh` 的轮询启动封装为幂等 `ensureQueuePolling()`，在 AJAX 入队后主动调用。
  - 验收：队列初始为 `0` 时通过快捷剪藏批量入队，侧栏角标会自动轮询递减至 `0`。
- [x] **移除首页队列归零时的静默整页刷新**（`internal/server/ui/static/app.js`、`list.html`）：将 `location.reload()` 改为非侵入式「有新文章已归档 · 点击刷新」提示条。
  - 验收：正在筛选或勾选文章期间，后台任务归零不会丢失筛选词、滚动位置与勾选项。

---

## P1：Design Token 地基 + 术语统一 + 模板收口（预计 3–4 天）

目标：建立唯一视觉真相源，完成全站术语统一并消除遗留差异。

- [x] **建立完整 CSS Token 层**（`internal/server/ui/static/app.css`）：补齐颜色（三主题全语义层）、间距、字体栈、7 档字阶、5 档圆角、3 档阴影、`z-index` 与动效 Token，逐步清理主题块外 200+ 处裸 Hex/RGBA、遗留蓝色（`.flash`、`.callout-note`、`.table-wrap tbody tr:hover`、`.internal-archive-link::after`）及死代码（`.article-card`、重复 `.badge-star` / `.reader-body blockquote` / `.clean-frame`）。
- [x] **补齐「芸纸（sepia）」全套适配与 `auto` 主题**（`app.css`、`layout.html`、`app.js`）：
  - 补齐 Callout、Diff 统计色、Chroma 配色、弹窗遮罩、划词浮条、Toast 在 sepia 下的规则；
  - 修复 `.diff-mod .diff-del` 覆盖 `[data-theme="sepia"] .diff-del` 的优先级顺序问题；
  - 增加「跟随系统（`auto`）」主题选项（`prefers-color-scheme`）。
- [x] **统一跨端品牌主色**（`internal/server/ui/static/icon.svg`、`icon-192.png`、`icon-512.png`、`manifest.json`、`login.html`、`setup.html`）：将遗留 `#0969da` / `#f6f8fa` 全部替换为素笺青 `#1f6373` 与纸白 `#f7f6f2`。
- [x] **全站术语与微文案统一清扫**（22 个 HTML 模板 + `internal/server/ui/*.go` + `account_handlers.go` + `admin_handlers.go` + `app.js`）：
  - 订阅来源主体统一为「站点」（「站点分组」「追踪站点」「站点主页」）；
  - 列表视图统一为「标准 / 紧凑 / 卡片」；
  - 队列重试耗尽状态 `dead_letter` 统一展示为「多次失败」（tooltip 保留说明，禁用「死信」）；
  - 采集动作统一区分「剪藏」「整站归档 / 批量发现」「抓取」（淘汰「收割」「批抓」）；
  - 入口/Tab 统一「摘录与笔记」，对象三分「划词摘录」「摘录批注」「全文笔记」；
  - `admin_jobs.html` 复用前台队列中文映射与状态色徽章，补齐「时间」列与「重置」按钮；
  - 统一 `<title>` 格式（前台 `页面名 · 芸阁`，后台 `页面名 · 芸阁管理后台`）；
  - `sites.html` 规则卡片改为中文自然语言展示，移除下拉框冗余英文括号；清除 `Dry-Run`、`HEAD` 等工程词；
  - 统一全角括号、中文省略号 `…`、中英文数字盘古空格及「退出登录」文案；
  - 统一 `site_home.html` 与 `sites.html` 的域名迁移表单默认值与文案。
- [x] **抽取共享徽章模板 `article_meta_badges`**（`internal/server/ui/templates/layout.html`）：供 `list.html`、`site_home.html`、`search.html` 共同复用（完整 `article_row` 因各页勾选/摘要结构不同暂不强抽），补齐 `site_home.html` 与 `search.html` 缺失的笔记/摘录数/归档异常/原站失联徽章及 `site_home.html` 的 `FlashError` 渲染。
- [x] **收口控件权重与 Tab 组件**（`app.css`、`list.html`、`site_home.html`、`jobs.html`、`search.html`、`sites.html`、`article.html`）：
  - 排序/视图切换统一走 `.seg-group`，年份/队列状态/近期动态筛选统一走 `.filter-pill`，释放 `.btn-primary` 专用于核心写操作；
  - 收口 4 套散落 Tab 为标准 2 套（页面级 Tab + 卡片内分段 Tab）。
- [x] **一次性 API 密钥补充一键复制按钮**（`account.html`、`admin_account.html`）：复用 `data-copy-text`。
- [x] **表单输入类型补全**（`app.css`）：补齐 `input[type="number"]`、`search`、`email` 基础样式（解决 `.page-jump input[type="number"]` 暗色模式异常）。
- [x] **新增 UI 回归检查单测**（`internal/server/ui/`）：编写 Go 单测自动扫描模板与 CSS，拦截：未定义 `var(--...)`、遗留品牌蓝 `#0969da` / `#2563eb`、新增 `confirm(` / `alert(` / `prompt(`。

---

## P2：交互升级、动效系统与跨端对齐（预计 4–5 天）

目标：建立丝滑动效与一致的交互反馈闭环，让核心高频链路顺手无卡顿。

- [x] **替换全部 22 处原生 `window.confirm()`**（`layout.html`、`admin_layout.html`、`app.js` 及相关模板）：新增全局 `#confirm-modal` 与 `yungeConfirm()` / `data-confirm` 声明式接入。
- [x] **统一划词摘录删除保护**（`app.js`、`article.html`、`highlights.html`）：阅读器与摘录中心统一采用「立即删除 + 5s 可撤销 Toast」（或按需确认），不再出现一边弹窗一边直接永久删除的分裂。
- [x] **落地动效系统与 MPA 转场**（`app.css`、`app.js`）：
  - 为按钮、导航、下拉菜单、模态框、抽屉+遮罩、Toast 补齐统一进退场过渡；
  - 统一复制反馈复位时长为 `1800ms`；
  - 移除 `.hl-review-item` 死 `transform` 过渡；
  - 启用 `@view-transition { navigation: auto; }`；
  - 新增 `@media (prefers-reduced-motion: reduce)` 并让 JS `scrollIntoView` / `window.scrollTo` 同步降级。
- [x] **阅读器体验打磨**（`article.html`、`app.js`、后端 API）：
  - 笔记修改后支持原地刷新 Markdown 预览（不再禁用「预览」按钮逼用户刷新页面）；
  - 复用列表整理弹窗的 `.chip-editor` 到阅读器侧栏，支持自动补全；
  - 补齐阅读器快捷键 `t`（标签）、`c`（合集）、`e`（不重要）；
  - 将 `Cmd/Ctrl+S` 限定为笔记/批注框聚焦或存在脏数据时拦截，停止全局劫持浏览器保存网页；
  - `setupReaderBackNavigation` 增加 `/highlights` 与 `/manage` 返回路径记忆。
- [x] **摘录中心防丢字保护**（`highlights.html`、`app.js`）：`.hl-feed-note` 补齐 `700ms` 防抖自动保存、`pagehide` `keepalive` 兜底与 `beforeunload` 提醒。
- [x] **异步反馈与局部更新闭环**（`app.js`）：
  - 列表弹窗保存标签/合集后原地更新对应行徽章与 `data-filter-text`；
  - 批量星标撤销改为原地恢复 DOM（移除 `location.reload()`）；批量移入不重要撤销留待后续收口；
  - 所有异步按钮（星标、不重要、监听开关、批量操作、摘录操作）补齐防连点锁；
  - Toast 补齐 semantic 变体、关闭按钮、错误态 `≥ 6000ms` 与同屏最多 3 条限制，合并 `showInlineError` 策略；
  - 整理弹窗的 `bulk_collection` 按 `/api/v1/articles/batch` 接口契约保持单选并及时失效 `cachedCols` 缓存（多选批量改合集需同步扩展后端接口，留待后续）。
- [x] **拆分「备份与同步」与「外部联动」**（`backup.html`、`layout.html`、双 Tab）：把思源笔记联动配置与 Linkding / 扩展 / MCP 外部入口独立到「外部联动」Tab，降低发现成本。
- [ ] **运维后台体验对齐**（`admin_layout.html`、`admin_jobs.html`）：已补齐 `#toast-container`、侧栏宽度拖拽、`admin_jobs.html` 中文化与重置按钮；主题卡片弹窗待后续收口。
- [x] **Chrome 剪藏扩展升级**（`extension/popup.html`、`extension/popup.js`）：
  - 切换为素笺青品牌色并支持系统暗色模式；
  - 配置完成后默认折叠「服务地址 / API 密钥」到设置区，首屏聚焦一键剪藏；
  - 增加按钮 Loading 防连点态、剪藏成功后「在芸阁中打开」直达链接、测试连接，以及批量剪藏进度条与取消按钮（可选标签/合集留待后续）。

---

## P3：专业级精细打磨（预计 2–3 天）

目标：完成图标一致性、键盘无障碍、移动端触控与细节质感收尾。

- [x] **图标体系收口与清退混搭符号**（`internal/server/ui/assets.go`、`render.go`、`app.css`、`templates/*`、`app.js`）：
  - 扩充 `svgIconPaths`（补齐 `shield`、`sparkles`、`check`、`info`、`lightbulb`、`alert-triangle`、`alert-octagon`、`arrow-right`、`copy`、`link`）；
  - 统一 `.ui-icon` 为偶数 `16px` / `stroke-width: 1.75` 与统一 `16px` `.site-fav`；
  - 替换 `layout.html`/`article.html` 徽章与横幅 Unicode/Emoji 及 `render.go` Markdown Callout 彩色系统 Emoji。
- [x] **全局键盘焦点与 `OverlayManager` 收口**（`app.css`、`app.js`）：
  - 补齐所有按钮、链接、Tab、主题卡片、色点按钮的 `:focus-visible` 样式与 `.gsearch-input-row:focus-within`；
  - 收口统一 `Escape` 分层栈、Tab 焦点陷阱、`openUIModal`/`closeUIModal` 焦点还原与 `body.modal-open` 滚动锁。
- [x] **移动端响应式与触控热区治理**（`app.css`）：
  - 合并冲突的 `.sidebar` 移动端规则（消除多余 `border-bottom`、恢复 `border-right`）；
  - 修复 `.reader-aa-menu` 负右偏移溢出风险与窄屏 Toast 遮挡吸顶阅读器顶栏问题；
  - 在 `pointer: coarse` / `<= 640px` 下将按钮、色点与复选框可点击热区扩充至 `≥ 40px × 40px`（`960px/720px/640px/520px` 断点全合并留待后续）。
- [x] **阅读器图片灯箱升级**（`layout.html`、`app.js`、`app.css`）：支持 `←` / `→` 切换上下图、显示图序与 `alt` 题注、点击缩放、右上角关闭按钮及 `aria-hidden` 焦点管理。
- [x] **轻量骨架屏与加载状态**（`app.css`、`app.js`）：为全局搜索等异步区域补充克制的骨架占位动画（尊重 `prefers-reduced-motion`）。
