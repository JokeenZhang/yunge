# 外部跳转、思源笔记与 Linkding 联动指南

本文说明如何把芸阁（yunge）作为个人知识库的离线剪藏外挂，与 **思源笔记**、**Linkding** 及其他书签工具协同使用。

## 1. 对外基准地址（`YUNGE_PUBLIC_BASE_URL`）

若芸阁部署在反向代理域名或内网固定端口下，推荐在 `.env` 中配置：

```env
YUNGE_PUBLIC_BASE_URL=https://yunge.example.com
```

未配置时，芸阁会按当前请求的 `Host` 与 `X-Forwarded-Proto` 自动拼接外部引用链接与 `/api/v1/resolve` 返回的 `article_url` / `go_url`。

## 2. 外部跳转与归档反查「基础套件」

| 入口 | 说明 |
| --- | --- |
| `GET /articles/<short_id>` | 文章永久短链（10 位小写十六进制，碰撞安全；旧 26 位 ULID 会 `301` 跳转） |
| `GET /go/<short_id>` | 短链别名，`302` 跳转至 `/articles/<short_id>` |
| `GET /go?url=<原始URL>` | 按原始网页 URL（自动规范化并兼容尾斜杠差异）反查归档；已归档 `302` 直达文章，未归档返回提示页并提供「一键剪藏此网页到芸阁」 |
| `GET /api/v1/resolve?url=<原始URL>` | 返回单条归档状态 `{archived, short_id, article_id, title, archived_at, article_path, article_url, go_url}` |
| `POST /api/v1/resolve` | 批量查询（最多 100 条），请求体 `{"urls": ["https://..."]}`，返回 `{"items": [...]}` |

认证方式：`/api/v1/resolve` 与其他 API 一致，使用 `Authorization: Bearer <个人 API Token>` 或同源登录态 Cookie。

## 3. 思源笔记双向联动

### 3.1 从思源跳转到芸阁
1. 在芸阁文章页右上角 `⋯` 菜单点击 **「复制思源/Linkding 外链」**、**「复制 Markdown 引用」** 或 **「复制归档短链」**。
2. 粘贴到思源笔记即可；若只知道原始文章链接，也可直接拼接 `https://yunge.example.com/go?url=<URL编码原链接>`。

### 3.2 从芸阁跳回思源
在文章右侧栏 **「思源笔记块 ID（可选）」** 填写思源块或文档 ID（如 `20261223144307-mt893b2`）并保存后，文章页会出现 **「在思源中打开 ↗」** 按钮（`siyuan://blocks/<id>` 协议唤起）。

### 3.3 思源批注 / 备注同步到芸阁（两种模式）

1. **主动拉取（适合本机或同一局域网）**：
   - 进入 **「配置备份 → 思源笔记联动配置」**，填写思源 Kernel API 地址（如 `http://192.168.1.20:6806`）与 API Token，按需勾选允许局域网地址并测试连接。
   - 回到文章页点击 **「从思源同步批注」**，芸阁会优先调用 `/api/export/exportMdContent`，失败或空内容时自动回退 `/api/block/getBlockKramdown`（自动剥离末尾 IAL 属性）。
2. **被动推送（适合 NAS 无法反连电脑端思源）**：
   - 在思源侧脚本、快捷键或插件中调用：

```bash
curl -X POST "https://yunge.example.com/api/v1/articles/<short_id>/sync-note" \
  -H "Authorization: Bearer <API_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "source": "push",
    "mode": "merge",
    "siyuan_block_id": "20261223144307-mt893b2",
    "note": "这里是从思源推送过来的阅读批注"
  }'
```

- `mode`: `"merge"`（默认，使用 `<!-- yunge-siyuan-sync:start -->` / `<!-- yunge-siyuan-sync:end -->` 标记原地幂等更新，不破坏手写笔记）或 `"replace"`（整体替换）。
- 所有同步结果会同时写入 `meta.sqlite`、`meta.json` 并触发全文检索（FTS5）更新。

## 4. Linkding 油猴脚本（Tampermonkey / Violentmonkey）

无需修改 Linkding 源码。安装以下脚本并修改顶部 `YUNGE_BASE` 与 `YUNGE_TOKEN` 后，Linkding 列表中的每条书签会自动显示 **「芸阁归档」**（已归档直达）或 **「跳转/剪藏」**（未归档进 `/go?url=...` 提示页）。

```javascript
// ==UserScript==
// @name         Linkding × 芸阁离线归档快捷跳转
// @namespace    yunge.archive
// @version      1.0.0
// @description  在 Linkding 书签列表批量查询芸阁归档状态，提供一键打开离线版或剪藏入口
// @match        https://linkding.example.com/*
// @grant        GM_xmlhttpRequest
// @connect      yunge.example.com
// ==/UserScript==

(function () {
  "use strict";
  const YUNGE_BASE = "https://yunge.example.com";
  const YUNGE_TOKEN = "REPLACE_WITH_YOUR_API_TOKEN";

  function collectBookmarkLinks() {
    const anchors = Array.from(document.querySelectorAll("ul.bookmark-list li .title a[href]"));
    return anchors.filter((a) => /^https?:\/\//i.test(a.href) && !a.dataset.yungeChecked);
  }

  function injectBadge(anchor, item) {
    anchor.dataset.yungeChecked = "1";
    const badge = document.createElement("a");
    badge.target = "_blank";
    badge.rel = "noopener noreferrer";
    badge.style.marginLeft = "8px";
    badge.style.fontSize = "12px";
    badge.style.padding = "1px 6px";
    badge.style.borderRadius = "4px";
    badge.style.textDecoration = "none";
    if (item && item.archived && item.article_url) {
      badge.textContent = "芸阁归档";
      badge.href = item.article_url;
      badge.title = item.title || "打开芸阁离线归档";
      badge.style.background = "#dafbe1";
      badge.style.color = "#116329";
    } else {
      badge.textContent = "剪藏到芸阁";
      badge.href = YUNGE_BASE + "/go?url=" + encodeURIComponent(anchor.href);
      badge.title = "尚未归档，点击前往芸阁一键剪藏";
      badge.style.background = "#eaeef2";
      badge.style.color = "#57606a";
    }
    anchor.parentElement.appendChild(badge);
  }

  function run() {
    const anchors = collectBookmarkLinks();
    if (!anchors.length) return;
    const urls = anchors.map((a) => a.href);
    GM_xmlhttpRequest({
      method: "POST",
      url: YUNGE_BASE + "/api/v1/resolve",
      headers: {
        "Content-Type": "application/json",
        Authorization: "Bearer " + YUNGE_TOKEN,
      },
      data: JSON.stringify({ urls: urls.slice(0, 100) }),
      onload: function (resp) {
        if (resp.status !== 200) return;
        try {
          const data = JSON.parse(resp.responseText);
          const items = Array.isArray(data.items) ? data.items : [];
          anchors.slice(0, 100).forEach((a, idx) => injectBadge(a, items[idx]));
        } catch (err) {
          console.warn("yunge resolve parse failed", err);
        }
      },
    });
  }

  run();
})();
```
