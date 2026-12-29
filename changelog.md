# TG-FileStreamBot 改造更新日志

## [2026-12-29]

### Added

- 新增 `scripts/purge_variants` 与 `scripts/audit_channels` 运维脚本（支持 `USER_SESSION` MTProto 批量清理指定后缀变体及全量频道历史与 `video-index.json` 核对/清理未索引多余文件）。

### Changed

- 从 `video-index.json` 及对应 Telegram 频道中移除全部 `-ld`、`-aac`、`-opus` 变体条目（共移除 26,505 条，保留 12,955 条主资源映射）。

## [2026-12-06]

### Changed

- `/v/:filename` 改为直接流式输出媒体内容（不再 `302` 重定向至 `/stream/`），全量流路由支持 `HEAD` 请求并输出强 `ETag`，越界 `Range` 规范返回 `416`。
- `/_fsb/stream-gate` 新增 `/v/` 路径 HMAC 验签并静默高频探针访问日志；Nginx 模板新增 `upstream fsb_backend` 长连接池、单处 `$fsb_exempt_secret` 开关及 `proxy_cache_key` 路径/参数归一化规则，同步更新 `docs/nginx.md` 与 `docs/systemd.md`（巡检改用签名 `HEAD` 请求、补充同键换源清缓存脚本）。

## [2026-12-02]

### Added

- 新增直连节点播放 HMAC-SHA256 两段式鉴权（`internal/playauth`），支持 `PLAY_AUTH_MODE`（`off` | `warn` | `enforce`）、`PLAY_HMAC_SECRET` 与 `PLAY_AUTH_EXEMPT_HOSTS`（支持对 CDN 域名免鉴权）。
- 新增 `/_fsb/stream-gate` 内部网关：在查分片缓存前串联 HMAC 验签与月度流量限额检查，验签失败返回 `401` 直接拦截，超限仍返回 `403` 触发备用域名 302 跳转。

### Changed

- 更新 Nginx 模板与文档（`deploy/nginx/fsb-site.conf`、`deploy/nginx/fsb-cache.conf`、`docs/nginx.md`）：`/stream/` 接入 `auth_request /_fsb/stream-gate` 并将 `proxy_cache_key` 剔除 `exp`/`sig` 以共享 1MB 分片缓存，补充 UA 白名单与限频/限速配置。

### Fixed

- 修复免签 CDN 节点触发月度流量超限 302/403 跳转到 `enforce` 备用节点时缺少签名导致 401 的问题（自动补签 4 小时有效 `exp`/`sig`，Nginx `@fsb_traffic_redirect` 直接跳往网关返回的完整 `Location`）。
- 同步更新 `docs/nginx.md` 升级指南，将缓存与鉴权说明切换至 `/_fsb/stream-gate` 与新版 `proxy_cache_key`。
- 收紧 CDN 免签信任边界：新增 `PLAY_AUTH_EXEMPT_SECRET`，免签请求必须同时携带可信代理注入的 `X-FSB-Exempt-Secret` 请求头（恒定时间比对），防止客户端伪造 `Host` 绕过鉴权。
- 修复 `PLAY_AUTH_MODE=warn|enforce` 时 Telegram Bot 返回未签名 `/stream/` 失效链接的问题（自动附带 24 小时有效签名）。
- 为 Nginx `/stream/` 的 `proxy_cache_key` 补充显式字段分隔符（`$scheme://$host$uri?hash=$arg_hash&title=$arg_title&d=$arg_d|$slice_range`），消除拼接歧义。

## [2026-11-30]

- 支持用 vnStat 按自然月统计公网网卡的出站流量。达到限额后，播放请求和 Nginx 分片缓存请求会以 302 跳转到备用域名，保留路径和查询参数。

## [2026-11-26]

### Changed

- 使用按 Telegram 群组分组的 JSON 索引。单个 FSB 可通过原有 `/v/<播放键>` 接口读取两个群组，索引包含 12,539 条已迁移映射。
- 当前节点所属群组沿用原有的流媒体直链和 Nginx 分片缓存键。跨群组请求走同一缓存位置，并保留 Range 和下载参数。
- 补充 Windows 本地 Bot API 的获取和运行说明，忽略本地程序、会话和临时文件。


## 2026-05-18 - 新增自定义 title 下载重命名与 Attachment 强制下载功能

本次更新为大文件流式和图片媒体响应新增了 `title` 自定义下载名称的支持，并且在 `/v/:filename` 文件名直链路由中完美支持了参数透传。当接收到 `title` 参数时，接口会自动将响应包装为 `attachment` 下载模式，并采用传入的 `title` 加上正确的原文件后缀名作为下载文件名，同时对不安全字符进行了过滤净化。

---

### 🛠️ 改造工作总结

1. **自定义 `title` 下载与强转 Attachment 下载**
   - **参数解析**：提取 `title := ctx.Query("title")` 参数。
   - **重命名与后缀追加**：获取原文件的正确后缀名 `ext := filepath.Ext(file.FileName)`（如 `.mp4`, `.png` 等），若传入的 `title` 中尚未包含该后缀，则在尾部自动拼装，确保文件能被本地播放器或阅读器正确识别并打开。
   - **安全参数过滤（防注入）**：为防止 HTTP 头注入（Header Injection）或因特殊字符导致浏览器崩溃，自动对 `title` 中的双引号 `"` 替换为下划线 `_`，并过滤掉回车换行符 `\r` 和 `\n`。
   - **强转附件下载**：只要传入 `title` 参数，不论原请求是否有 `?d=true`，均会自动将 `Content-Disposition` 设为 `attachment` 下载模式。

2. **多响应端点完美适配**
   - 改造逻辑同时适配了**视频/大文件流媒体串流响应**（`/stream/:messageID`）以及**图片小媒体响应**（`file.FileSize == 0` 的情况），在两个分支中统一支持 `title` 参数，体验极佳。

3. **重定向路由无损参数透传**
   - 升级 `/v/:filename` 直链路由（`StreamByFileName`），通过内部获取 `c.Request.URL.Query()`，将外部传入的所有 Query 参数（包含 `title`、`d` 等自定义下载参数）以及动态生成的 `hash` 校验码完美组合，优雅重定向至 `/stream/:messageID?...`，实现链路无损透传。

---

### 🚀 效果与接口流程展示

#### 请求流程示例：
* **不带 title 默认播放/预览**：
  `http://127.0.0.1:8080/v/S0107.mp4` -> 302重定向 -> 默认行内播放（inline）。
* **带 title 强制触发重命名下载**：
  `http://127.0.0.1:8080/v/S0107.mp4?title=亮剑第一集` -> 302重定向至 `/stream/1524?hash=xxx&title=亮剑第一集` -> 浏览器弹出下载窗口，下载文件名为 `亮剑第一集.mp4`，响应模式为 `attachment`。
* **带后缀的 title 下载**：
  `http://127.0.0.1:8080/v/S0107.mp4?title=亮剑第一集.mp4` -> 同样触发下载，下载文件名为 `亮剑第一集.mp4`，不会重复追加后缀（如 `.mp4.mp4`）。
