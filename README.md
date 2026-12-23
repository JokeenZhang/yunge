# 芸阁 (Yunge)

面向 NAS 自托管、纯 Go（`CGO_ENABLED=0`）构建的独立个人博客批量剪藏与离线归档系统。

## 核心特性

- **文件系统为第一真相源**：每篇文章以固定 4 层目录明文落盘为 `article.md`（带 YAML Frontmatter）、去毒语义正文 `clean.html` 与 `meta.json`，所有图片经全局 CAS 内容寻址池（`_blobs/xx/yy/<sha256>.<ext>`）去重存储；SQLite 索引可随时通过 `yunge rebuild-index`（含热层与冷层 `.vpack`）无损重建。
- **整站历史发现与 GitHub 仓库适配**：支持 Sitemap（递归含 `.xml.gz`）→ 同域名归档分页 → RSS/Atom 三级探测，内置路径前缀聚类 Dry-Run 筛选与本地化 Favicon；对 GitHub 仓库主页（如 `github.com/owner/repo/tree/master`）自动识别 `article.markdown-body` 并批量发现仓库内全部 Markdown 文档。
- **三级获取与质量门禁**：L1 静态直抓（`Referer` 401/403 剥离重试）→ 质量门禁自动降级 L2 隔离 Playwright 渲染容器（`renderer/`，拦截图片二进制流零二次请求）→ L3 Chrome Manifest V3 扩展直推（`extension/`，对接 `/api/v1/ingest/clip`）。
- **低内存稳跑与冷层治理**：双 SQLite（`meta.sqlite` + `search.sqlite` FTS5 trigram）显式限制页缓存，配合 `GOMEMLIMIT=384MiB`、`GOGC=50` 及短生命周期 `cwebp`/`gif2webp` 子进程；支持 `yunge pack-cold` 按站/年将旧文章打包为 O(1) 随机读取的 Zstd `.vpack` 及 `yunge gc` 离线 CAS 回收。
- **安全防线与 100% 离线 Web UI**：Socket 级 `net.Dialer.Control` 防 SSRF（防 DNS Rebinding）、逐跳重定向校验、HTML/XML SVG 去毒、响应/解压/像素炸弹限制、`clean.html` CSP 沙箱预览、零外链 CDN 内嵌 UI（智能视图、博主分组与专属时间轴主页、专题合集、双模式阅读器、便携 ZIP 导出、书签导入）。

## 多用户与权限架构

- **首次初始化**：启动后访问 `/setup` 创建系统**唯一管理员**账号（数据库部分唯一索引硬锁仅允许 1 个管理员，完成后 `/setup` 永久关闭且不开放公开注册）。
- **角色隔离**：
  - **管理员（`/admin`）**：管理普通用户（创建/禁用/重置密码/删除）、查看全员追踪博主并批量导出 OPML 2.0、管理全局抓取队列（含暂停/恢复），**不具备**个人阅读/抓取/剪藏权限。
  - **普通用户（`/`）**：各自拥有独立物理隔离的 Vault（`vault/users/<id>/`）与双 SQLite（`db/users/<id>/{meta,search}.sqlite`），使用个人 API 密钥（PAT，在「账号与 API 密钥」创建）接入 Chrome 扩展、`/mcp` 与 REST API。
- **历史单用户数据迁入**：若根目录存在旧版 `meta.sqlite` 与 `sites/`，管理员登录后可在 `/admin` 或创建首个普通用户时一键原子迁入该账号（平时浏览与抓取零检测开销）。
- **NAS Docker 重置管理员密码**（双方式，均会自动吊销旧管理员会话）：
  - CLI 主推：`docker exec -it yunge yunge reset-admin-password`
  - 环境变量兜底：临时设置 `YUNGE_RESET_ADMIN_PASSWORD=<新密码>` 重启容器生效，日志告警提示后务必立即删除该环境变量并再次重启。

## CLI 子命令

```bash
# 启动多用户 Web UI + REST API + 全局抓取队列 + FTS5 异步索引器
./yunge serve

# 重置唯一管理员密码（同时吊销全部管理员会话）
./yunge reset-admin-password

# 立即剪藏单篇文章（多用户模式传 --user <用户名或ID>）
./yunge capture --user alice https://example.com/posts/hello

# 对博客主页或 GitHub 仓库执行 Dry-Run 发现
./yunge discover --user alice https://github.com/leavesczy/AndroidGuide/tree/master

# 无损重建 meta.sqlite 与 search.sqlite（支持 --user 或 --all-users）
./yunge rebuild-index --all-users

# 冷归档打包（默认超过 90 天）
./yunge pack-cold --user alice -days 90 -dry-run

# 离线 CAS 垃圾回收（支持 --user 或 --all-users）
./yunge gc --all-users -grace-hours 24 -dry-run

# 从 Netscape bookmarks.html 导入待抓队列
./yunge import-bookmarks --user alice bookmarks.html

# 探测本机 /healthz（Docker healthcheck）
./yunge healthcheck

# 以 stdio 模式运行 MCP Server（日志仅走 stderr，stdout 为纯净 JSON-RPC）
./yunge mcp --user alice
./yunge mcp --user alice -read-only

# 查看构建版本号与提交短哈希
./yunge version
```

## MCP 接入

芸阁内置纯 Go（零第三方 SDK 依赖）Model Context Protocol 服务器，同时支持 **Streamable HTTP**（`POST /mcp`，与 `yunge serve` 同端口并复用普通用户个人 API 密钥 `yg_...` 鉴权）与本地 **stdio**（`yunge mcp --user <name>`）。

- **只读开关**：设置环境变量 `YUNGE_MCP_READONLY=1`、YAML 字段 `mcp_read_only: true` 或 CLI 参数 `-read-only`，即可在 `tools/list` 中隐藏并在 `tools/call` 中拒绝写工具（`yunge_capture_url`、`yunge_update_article`、`yunge_restore_revision`、`yunge_discover_site`）。
- **只读工具**：`yunge_search`、`yunge_get_article`、`yunge_list_articles`、`yunge_list_sites`、`yunge_list_authors`、`yunge_list_collections`、`yunge_list_tags`、`yunge_get_revisions`、`yunge_diff_revisions`。
- **只读资源**：`yunge://sites`（JSON）与 `yunge://articles/{id}`（Markdown）。
- **独立 stdio 说明**：`yunge mcp` 在写操作（如 `yunge_update_article`、`yunge_restore_revision`、`yunge_capture_url` `mode="immediate"`）后会同步刷新 `search.sqlite` FTS5 索引；`yunge_capture_url` 默认 `mode="enqueue"` 会将任务持久化到 `crawl_jobs`，由运行中的 `yunge serve` 消费。

Streamable HTTP 客户端配置示例：

```json
{
  "mcpServers": {
    "yunge": {
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer change-me"
      }
    }
  }
}
```

本地 stdio 客户端配置示例：

```json
{
  "mcpServers": {
    "yunge-stdio": {
      "command": "/path/to/yunge",
      "args": ["mcp", "-config", "/path/to/config.yaml"],
      "env": {
        "YUNGE_MCP_READONLY": "1"
      }
    }
  }
}
```

## 部署（NAS Docker Compose）

参考 [deploy/Dockerfile](deploy/Dockerfile)、[deploy/docker-compose.yml](deploy/docker-compose.yml)（Playwright 渲染容器位于 `profiles: ["browser"]`）、[deploy/.env.example](deploy/.env.example) 以及 [extension/README.md](extension/README.md)。根目录 [.dockerignore](.dockerignore) 已排除 `data/`、`docs/` 等目录，构建镜像时不会打包本地归档数据。

```bash
cp deploy/.env.example deploy/.env
# 编辑 deploy/.env，分别指定固态盘 DB 与机械盘 vault 路径（多用户模式无需填写 YUNGE_API_TOKEN，启动后访问 /setup 初始化）
mkdir -p /volume1/ssd-docker/yunge/db /volume2/archives/yunge/vault
# 容器以非 root UID/GID 1000:1000 运行，首次空库部署前确保两个目录均可写
chown -R 1000:1000 /volume1/ssd-docker/yunge/db /volume2/archives/yunge/vault

# 默认直接拉取 GHCR 多架构镜像（可在 deploy/.env 中通过 YUNGE_IMAGE 锁定版本，如 :0.1.0）
docker compose -f deploy/docker-compose.yml --env-file deploy/.env up -d

# 如需在本地从源码自行构建主镜像（无需远程仓库）
docker build -f deploy/Dockerfile -t yunge:local .

# 按需启用 L2 浏览器渲染容器（首次未推送 renderer 镜像时需保留 --build，并在 .env 设置 YUNGE_RENDERER_URL=http://yunge-renderer:3000）
docker compose -f deploy/docker-compose.yml --env-file deploy/.env --profile browser up -d --build
```

> **独立窗口使用（PWA）**：在 Chrome、Edge 或 Safari 打开芸阁后，选择「安装应用 / 添加到程序坞」，即可作为独立桌面窗口启动（无需打包 Electron/Wails 桌面壳）。

## 开发与测试

```bash
CGO_ENABLED=0 go build ./cmd/yunge
go vet ./...
go test -race ./...
```

## 延伸文档

- [WebDAV 配置备份与恢复指南](docs/webdav-backup.md)（`yunge-user-data.json` 与 `yunge-ui-prefs.json` 双文件分离、Web / Desktop 命名空间隔离及 `merge` / `overwrite` 规则）
- [外部跳转、思源笔记与 Linkding 联动指南](docs/external-integrations.md)（`YUNGE_PUBLIC_BASE_URL`、`/go` 短链跳转、`/api/v1/resolve` 批量解析、思源主动拉取/被动推送与 Linkding 油猴脚本）
