# 芸阁 Yunge 浏览器扩展 (Manifest V3)

用于在强风控、登录墙或防盗链站点中直接读取当前浏览器标签页的活 DOM 与图片 Blob，并推送到自托管芸阁服务的 `POST /api/v1/ingest/clip` 接口。

## 安装方式

1. 打开 Chrome / Edge 扩展管理页 `chrome://extensions/`
2. 开启右上角「开发者模式」
3. 点击「加载已解压的扩展程序」，选择本仓库下的 `extension/` 目录
4. 打开扩展弹窗，填入芸阁服务地址（如 `http://192.168.1.10:8080`）与 `YUNGE_API_TOKEN` 后保存即可使用
