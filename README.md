# 芸阁 (Yunge)

面向 NAS 自托管、纯 Go（`CGO_ENABLED=0`）构建的独立个人博客批量剪藏与离线归档系统。

## 核心特性

- **文件系统为第一真相源**：每篇文章以固定 4 层目录明文落盘为 `article.md`（带 YAML Frontmatter）、去毒语义正文 `clean.html` 与 `meta.json`，所有图片经全局 CAS 内容寻址池（`_blobs/xx/yy/<sha256>.<ext>`）去重存储；SQLite 索引可随时通过 `yunge rebuild-index`（含热层与冷层 `.vpack`）无损重建。
- **整站历史发现与 GitHub 仓库适配**：支持 Sitemap（递归含 `.xml.gz`）→ 同域名归档分页 → RSS/Atom 三级探测，内置路径前缀聚类 Dry-Run 筛选与本地化 Favicon；对 GitHub 仓库主页（如 `github.com/owner/repo/tree/master`）自动识别 `article.markdown-body` 并批量发现仓库内全部 Markdown 文档。
- **三级获取与质量门禁**：L1 静态直抓（`Referer` 401/403 剥离重试）→ 质量门禁自动降级 L2 隔离 Playwright 渲染容器（`renderer/`，拦截图片二进制流零二次请求）→ L3 Chrome Manifest V3 扩展直推（`extension/`，对接 `/api/v1/ingest/clip`）。
- **低内存稳跑与冷层治理**：双 SQLite（`meta.sqlite` + `search.sqlite` FTS5 trigram）显式限制页缓存，配合 `GOMEMLIMIT=384MiB`、`GOGC=50` 及短生命周期 `cwebp`/`gif2webp` 子进程；支持 `yunge pack-cold` 按站/年将旧文章打包为 O(1) 随机读取的 Zstd `.vpack` 及 `yunge gc` 离线 CAS 回收。
- **安全防线与 100% 离线 Web UI**：Socket 级 `net.Dialer.Control` 防 SSRF（防 DNS Rebinding）、逐跳重定向校验、HTML/XML SVG 去毒、响应/解压/像素炸弹限制、`clean.html` CSP 沙箱预览、零外链 CDN 内嵌 UI（智能视图、博主分组与专属时间轴主页、专题合集、双模式阅读器、便携 ZIP 导出、书签导入）。

## CLI 子命令

```bash
# 启动 Web UI + REST API + 抓取队列 + FTS5 异步索引器
YUNGE_API_TOKEN=change-me ./yunge serve

# 立即剪藏单篇文章
./yunge capture https://example.com/posts/hello

# 对博客主页或 GitHub 仓库执行 Dry-Run 发现
./yunge discover https://github.com/leavesczy/AndroidGuide/tree/master

# 无损重建 meta.sqlite 与 search.sqlite（临时库构建完原子替换）
./yunge rebuild-index

# 冷归档打包（默认超过 90 天）
./yunge pack-cold -days 90 -dry-run

# 离线 CAS 垃圾回收
./yunge gc -grace-hours 24 -dry-run

# 从 Netscape bookmarks.html 导入待抓队列
./yunge import-bookmarks bookmarks.html

# 探测本机 /healthz（Docker healthcheck）
./yunge healthcheck

# 以 stdio 模式运行 MCP Server（日志仅走 stderr，stdout 为纯净 JSON-RPC）
./yunge mcp
./yunge mcp -read-only

# 查看构建版本号与提交短哈希
./yunge version
```

## MCP 接入

芸阁内置纯 Go（零第三方 SDK 依赖）Model Context Protocol 服务器，同时支持 **Streamable HTTP**（`POST /mcp`，与 `yunge serve` 同端口并复用 `YUNGE_API_TOKEN` 鉴权）与本地 **stdio**（`yunge mcp`）。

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
# 编辑 deploy/.env，填入 YUNGE_API_TOKEN，并分别指定固态盘 DB 与机械盘 vault 路径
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
