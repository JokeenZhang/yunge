# 芸阁 (Yunge)

面向 NAS 自托管、纯 Go（`CGO_ENABLED=0`）构建的独立个人博客剪藏与离线归档系统。

## 核心特性

- **文件系统为第一真相源**：每篇文章以固定 4 层目录明文落盘为 `article.md`（带 YAML Frontmatter）、去毒语义正文 `clean.html` 与 `meta.json`，所有图片经全局 CAS 内容寻址池（`_blobs/xx/yy/<sha256>.<ext>`）去重存储；SQLite 索引可随时通过 `yunge rebuild-index` 无损重建。
- **低内存稳跑**：双 SQLite（`meta.sqlite` + `search.sqlite` FTS5 trigram）显式限制页缓存，配合 `GOMEMLIMIT=384MiB`、`GOGC=50` 及短生命周期 `cwebp`/`gif2webp` 子进程转码，日常阅读常驻内存极低。
- **安全防线**：Socket 级 `net.Dialer.Control` 防 SSRF（防 DNS Rebinding）、逐跳重定向校验、HTML/SVG 去毒、响应体与解压炸弹限制、图片像素炸弹预检，以及 `clean.html` 预览强制 CSP `sandbox`。
- **100% 离线 Web UI**：全部 CSS/JS 静态资源经 `go:embed` 内嵌，无外部 CDN 依赖；内置智能视图、博主分组、专题合集、标签、全文检索、双模式阅读器（纯净图文 / 语义原貌）、星标/阅读状态与个人批注同步。

## 快速开始

### CLI 子命令

```bash
# 启动 Web UI + REST API + 抓取队列 + FTS5 异步索引器
YUNGE_API_TOKEN=change-me ./yunge serve

# 立即剪藏单篇文章
./yunge capture https://example.com/posts/hello

# 仅依据 vault/ 目录无损重建 meta.sqlite 与 search.sqlite
./yunge rebuild-index

# 探测本机 /healthz（供 Docker healthcheck 使用）
./yunge healthcheck
```

### 环境变量

| 变量 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `YUNGE_LISTEN_ADDR` | `:8080` | HTTP 监听地址 |
| `YUNGE_DB_DIR` | `./data/db` | `meta.sqlite` 与 `search.sqlite` 目录（建议放本地 SSD） |
| `YUNGE_DATA_DIR` | `./data/vault` | 归档 `vault/` 目录 |
| `YUNGE_API_TOKEN` | 空（仅本地开发免鉴权） | Bearer Token 与 Web UI 登录密码 |
| `YUNGE_WORKERS` | `2` | 抓取队列并发 Worker 数（单域名硬锁并发=1） |
| `YUNGE_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `YUNGE_LOG_FORMAT` | `text` | `text` / `json` |
| `YUNGE_LOG_FILE` | 空 | 可选日志文件轮转路径（10 MB × 3） |
| `YUNGE_CWEBP_PATH` | `cwebp` | 可选 `cwebp` 路径（缺失时平滑降级保留原图） |
| `YUNGE_GIF2WEBP_PATH` | `gif2webp` | 可选 `gif2webp` 路径 |
| `YUNGE_CONFIG_FILE` | 空 | 可选 YAML 配置文件路径 |

### Docker 部署

参考 [deploy/Dockerfile](deploy/Dockerfile) 与 [deploy/docker-compose.yml](deploy/docker-compose.yml)。镜像内置 `libwebp-tools`，默认以非 root UID `1000:1000`、只读根文件系统及 `cap_drop: ALL` 运行。

## 开发与测试

```bash
CGO_ENABLED=0 go build ./cmd/yunge
go vet ./...
go test -race ./...
```
