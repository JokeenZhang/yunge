# WebDAV 配置备份与恢复指南

> 日期：2026-12-24 ｜ 状态：生效 ｜ 执行者：yunge

本文说明芸阁（Yunge）如何通过 WebDAV 或本地 JSON 文件进行配置导出、导入与覆盖，重点阐明**用户数据**与**客户端界面偏好**的分文件架构、Web 与未来桌面端命名空间隔离以及 `merge` / `overwrite` 行为边界。

## 一、双文件分离架构

芸阁将可迁移配置拆分为两个彼此独立的 JSON 文件，默认上传至 WebDAV 远端目录下的 `<remote_dir>/`（默认 `/yunge/`）：

| 文件名 | 类型标识 `kind` | 内容范围 | 不包含 |
| --- | --- | --- | --- |
| `yunge-user-data.json` | `yunge-user-data` | 博主分组、追踪站点与提取规则、巡检周期/更新监测开关、专题合集、分拣规则、广告净化全局开关与规则 | 用户密码、API 密钥（PAT）、登录会话、WebDAV 凭据、文章正文与 `_blobs/` 图片 |
| `yunge-ui-prefs.json` | `yunge-ui-prefs` | 客户端界面偏好，按 `web` 与 `desktop` 两个命名空间分开记录 | 博主/合集/规则数据、任何凭据 |

拆分原则：
1. 跨设备更换浏览器或未来接入桌面端时，可以只同步 `yunge-ui-prefs.json`，不影响后台抓取规则与站点清单。
2. 迁移到新的 NAS 实例时，可先导入 `yunge-user-data.json` 恢复博主、分组、合集与净化规则，再按需决定是否同步界面偏好。
3. 两个文件均严格限制大小上限为 **5 MB**，并带 `schema_version: 1` 与 `kind` 校验，上传错文件会被直接拒绝。

## 二、JSON 结构说明

### 1. `yunge-user-data.json`

```json
{
  "schema_version": 1,
  "kind": "yunge-user-data",
  "exported_at": "2026-12-24T01:35:00Z",
  "site_groups": [
    { "name": "Go 博客", "icon": "🐹", "sort_order": 1 }
  ],
  "sites": [
    {
      "site_key": "tonybai.com",
      "host": "tonybai.com",
      "group_name": "Go 博客",
      "title": "Tony Bai",
      "description": "",
      "base_url": "https://tonybai.com",
      "mode": "tracked",
      "sort_order": 0,
      "config": {
        "content_selector": "article.post",
        "remove_selectors": [],
        "include_patterns": [],
        "exclude_patterns": [],
        "sitemap_url": "",
        "rss_url": "",
        "rate_limit_ms": 0
      },
      "sync_enabled": true,
      "watch_enabled": false,
      "watch_interval_hours": 24
    }
  ],
  "collections": [
    { "name": "系统设计", "description": "架构精选", "sort_order": 0 }
  ],
  "triage_rules": [],
  "ad_clean": {
    "default_enabled": true,
    "rules": []
  }
}
```

### 2. `yunge-ui-prefs.json`

```json
{
  "schema_version": 1,
  "kind": "yunge-ui-prefs",
  "exported_at": "2026-12-24T01:35:00Z",
  "web": {
    "theme": "dark",
    "sidebar_width": 280,
    "font_size": "md",
    "list_view": "card",
    "rewrite_internal_links": true
  },
  "desktop": {
    "window_width": 1440,
    "window_height": 900
  }
}
```

- `web` 命名空间字段（均经过服务端边界校验）：
  - `theme`：`light` | `dark`
  - `sidebar_width`：像素整数，自动钳制在 `200`–`480`
  - `font_size`：`sm` | `md` | `lg`
  - `list_view`：`list` | `compact` | `card`
  - `rewrite_internal_links`：布尔值，控制站内已归档链接是否默认跳转本地阅读页
- `desktop` 命名空间：为后续桌面客户端预留的 JSON 对象。Web 端修改偏好与合并导入时**原样保留** `desktop` 字段，不会覆盖或清空桌面端配置。

## 三、合并（`merge`）与覆盖（`overwrite`）行为矩阵

无论选择哪种模式，**导入操作都绝对不会删除任何已归档文章（`articles`）或 Vault 媒体文件（`_blobs/`）**。

| 数据类别 | `merge`（合并导入，默认） | `overwrite`（覆盖导入） |
| --- | --- | --- |
| 博主分组（按名称匹配） | 同名更新图标与排序，缺失则新增；保留本地其他分组 | 同名更新，缺失新增；**删除**备份中不存在的本地分组（已归档站点仅解除分组关联，不删文章） |
| 追踪站点（按 `site_key` 匹配） | 更新备份中存在的站点配置、分组、巡检与监听开关；保留本地其他站点 | 更新备份中存在的站点；备份中不存在的本地站点**保留站点记录与文章**，仅关闭 `sync_enabled`/`watch_enabled` 并清除分组 |
| 专题合集（按名称匹配） | 同名更新描述与排序，缺失新增；保留本地其他合集 | 同名更新，缺失新增；**删除**备份中不存在的本地合集（不删文章） |
| 内容分拣规则（按 `id` 匹配） | 内置规则仅同步启停；自定义规则新增/更新；保留本地其他规则 | 内置规则仅同步启停；自定义规则以备份为准，**删除**多余自定义规则 |
| 正文广告净化规则与开关 | 同步全局默认开关、内置规则启停与自定义规则；保留本地其他规则 | 同步全局默认开关与内置规则启停；**删除**多余自定义规则 |
| `ui_prefs` 的 `web` 命名空间 | 仅覆盖备份中非空/非 `null` 的字段，保留其余字段 | 完整替换为备份中的 `web` 对象 |
| `ui_prefs` 的 `desktop` 命名空间 | 按顶层键合并，保留未出现在备份中的桌面键 | 备份显式提供 `desktop` 对象时完整替换；省略（`null`）时**保留现有桌面配置**，Web 端同步不会改动它 |
| Vault 元数据同步 | 同步更新 `site.json`、`triage_rules.json`、`ad_clean_rules.json`、`ui_prefs.json` | 同左；删除本地多余合集时同步更新受影响文章的 `meta.json`（冷文章按需升热并清理旧冷索引），确保重建索引后不复活旧合集 |

> 提示：导入界面偏好后，服务端会立即更新 `app_settings` 与 `vault/ui_prefs.json`；在 `/backup` 页面点击「从服务端应用到当前浏览器」，即可把最新 `web` 偏好写入当前浏览器的 `localStorage` 并生效。

## 四、WebDAV 安全边界与服务商配置

- **凭据保护**：WebDAV 密码只保存在当前用户的隔离库 `app_settings` 中，API/UI 仅返回 `has_password: true/false`，保存时留空密码会保留原值，如需移除需显式勾选「清除已保存密码」。
- **禁止 URL 内嵌凭据**：请勿填写 `https://user:pass@dav.example.com`，系统会拒绝此类地址，请统一使用用户名/密码字段。
- **SSRF 与内网策略**：
  - 默认关闭「允许访问局域网 / NAS 内网地址」，严格阻断私有/环回/链路本地 IP。
  - 若连接同一局域网下的群晖/威联通/Alist/Nextcloud，请勾选该选项；系统仍会**强制阻断云元数据与链路本地地址**（`169.254.0.0/16`、`fe80::/10` 等），并在跨主机重定向时自动剥离 `Authorization` 头。
- **常见服务商示例**：
  - 坚果云：`https://dav.jianguoyun.com/dav/` + 邮箱 + 应用专用密码（不要使用登录密码），建议远程目录设为 `/yunge`。
  - Nextcloud：`https://<域名>/remote.php/dav/files/<用户名>/`，建议使用应用密码。
  - 群晖 NAS（WebDAV Server）：`https://<NAS-IP>:5006/`，如在内网访问需勾选允许局域网。
  - Alist：`https://<host>/dav/`。

## 五、相关 API 接口

所有接口复用现有鉴权（多用户模式下严格隔离在当前登录用户的工作区；只读 PAT 仅可访问 `GET` 导出/查询接口，写操作返回 `403`）：

- `GET /api/v1/preferences/ui` / `PUT /api/v1/preferences/ui`
- `GET /api/v1/backup/webdav/config` / `PUT /api/v1/backup/webdav/config`
- `POST /api/v1/backup/webdav/test`
- `POST /api/v1/backup/webdav/export`（`{"scope":"all"|"user_data"|"ui_prefs"}`）
- `POST /api/v1/backup/webdav/import`（`{"scope":"all"|"user_data"|"ui_prefs","mode":"merge"|"overwrite"}`）
- `GET /api/v1/backup/export/user-data` / `POST /api/v1/backup/import/user-data?mode=merge|overwrite`
- `GET /api/v1/backup/export/ui-prefs` / `POST /api/v1/backup/import/ui-prefs?mode=merge|overwrite`
