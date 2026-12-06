# 用 nginx 反代 fsb 并做分片缓存

本文说明如何给 fsb 配 HTTPS 反代、怎么开 1 MB 分片缓存，以及缓存到底能解决什么问题、不能解决什么。

模板文件：

- [`deploy/nginx/fsb-cache.conf`](../deploy/nginx/fsb-cache.conf) —— http 上下文，定义 `proxy_cache_path` 和缓存日志格式
- [`deploy/nginx/fsb-site-http.conf`](../deploy/nginx/fsb-site-http.conf) —— **纯 HTTP 引导模板**，首次部署/换域名时先用它，避免卡在证书文件不存在
- [`deploy/nginx/fsb-site.conf`](../deploy/nginx/fsb-site.conf) —— 正式 server 块，含 TLS 和 `/v/`、`/stream/` 的 slice + proxy_cache

## 部署步骤

先确认域名解析到这台服务器、公网可访问 80 端口，并用 `nginx -V` 确认 Nginx 带有 `--with-http_slice_module` 和 `--with-http_auth_request_module`。以下命令在仓库目录下以 root 执行。

```bash
# 遇到失败就停止，避免签发或加载后续配置
set -e

# 1. 用纯 HTTP 引导模板提供 HTTP-01 校验
mkdir -p /var/www/letsencrypt
sed 's/__DOMAIN__/media.example.com/g' deploy/nginx/fsb-site-http.conf \
  > /etc/nginx/sites-available/media.example.com
ln -sf /etc/nginx/sites-available/media.example.com /etc/nginx/sites-enabled/media.example.com
nginx -t
systemctl reload nginx

# 2. 用 webroot 签发证书，把邮箱换成证书维护人的邮箱
certbot certonly --webroot -w /var/www/letsencrypt \
  --cert-name media.example.com -d media.example.com \
  --agree-tos --email ops@example.com --non-interactive

# 3. 安装缓存配置，再换成正式的 TLS 模板
install -d -o www-data -g www-data /var/cache/nginx/fsb
cp deploy/nginx/fsb-cache.conf /etc/nginx/conf.d/fsb-cache.conf
sed 's/__DOMAIN__/media.example.com/g' deploy/nginx/fsb-site.conf \
  > /etc/nginx/sites-available/media.example.com
nginx -t
systemctl reload nginx

# 4. 续期成功后让 Nginx 加载新证书，并验证续期流程
install -d /etc/letsencrypt/renewal-hooks/deploy
cat > /etc/letsencrypt/renewal-hooks/deploy/reload-fsb-nginx <<'EOF'
#!/bin/sh
set -e
nginx -t
systemctl reload nginx
EOF
chmod +x /etc/letsencrypt/renewal-hooks/deploy/reload-fsb-nginx
certbot renew --cert-name media.example.com --dry-run --run-deploy-hooks
```

`fsb.env` 里的 `HOST` 必须与新域名一致（`HOST=https://media.example.com`），否则 bot 生成出来的链接仍然指向旧地址。

正式模板会在 80 端口直接提供 `/.well-known/acme-challenge/`，其余 HTTP 请求跳转到 HTTPS。确认安装 Certbot 时提供的自动续期任务已启用。续期钩子会平滑重载 Nginx。

## 流量限额与缓存

更新 FSB 后，同步更新 `/etc/nginx/conf.d/fsb-cache.conf`（新增 `upstream fsb_backend` 长连接池与缓存键归一化 `map`），并合并正式模板 `deploy/nginx/fsb-site.conf` 中顶部的 `set $fsb_exempt_secret`、`location ~ ^/(?:v|stream)/` 网关检查（`auth_request /_fsb/stream-gate`、`proxy_cache_key`）以及 `/_fsb/stream-gate`、`@fsb_traffic_redirect` 两个 `location`，再运行 `nginx -t` 和 `systemctl reload nginx`。Nginx 在查找缓存前调用 `/_fsb/stream-gate` 完成 HMAC 验签（未授权返回 `401` 直接拦截，不触发限额跳转）并读取 FSB 内存中的限额状态；超限时由 FSB 返回 `403` 与完整的 `Location`（免签 CDN 请求在跳转至强制鉴权备用节点前会自动补签），再经 `@fsb_traffic_redirect` 以 `302` 跳往备用域名。缓存分片仍保留在磁盘。配置方式见 [按月限制服务器出站流量](systemd.md#按月限制服务器出站流量)。

验收时可暂时把限额调低至当前 TX 已达到的值，重启 FSB，然后对主域名发起一个已有缓存的 Range 请求。确认响应是 302，`Location` 的路径及查询参数和原链接一致（免签 CDN 还会附带 `exp` 与 `sig`），再恢复正式限额。

每个进入 `/v/` 或 `/stream/` 的客户端请求都会先发起一次本机 `auth_request /_fsb/stream-gate`（通过 `upstream fsb_backend` HTTP/1.1 长连接复用，透传 `X-Original-URI` 与 `$fsb_exempt_secret`；**直连专属节点务必将 `server` 块顶部的 `set $fsb_exempt_secret` 改为 `""` 剥离客户端伪造头**），包括缓存命中以及 FSB 限额设为 `0` 的情况。FSB 无法响应检查时，Nginx 会返回 500，已缓存的分片也会受影响。只有**同时关闭**流量限额且 `PLAY_AUTH_MODE=off` 的站点，才可移除 `location ~ ^/(?:v|stream)/` 中的 `auth_request`、`auth_request_set` 和 `error_page 403` 及相关专用 `location`，恢复直接读取缓存。

## 为什么用 slice 而不是普通 proxy_cache

`/v/` 与 `/stream/` 均支持 HTTP Range，客户端拖动进度条时只会请求某一段。如果按整文件缓存，一个 2 GB 的片子看到第 3 分钟就要先缓存 2 GB；用 `slice 1m` 后缓存粒度是 1 MB，看到哪里缓存到哪里，`proxy_cache_key` 带上 `$slice_range` 就不会互相覆盖。

## 参数说明

| 参数 | 作用 |
| --- | --- |
| `slice 1m` | 分片粒度。1 MB 足够细，40 GB 缓存约能放 4 万个片 |
| `upstream fsb_backend` (`keepalive 32`) | 复用本机 `127.0.0.1:8080` 长连接，避免每个 1 MB 分片调用 `stream-gate` 时频繁建连堆积 `TIME_WAIT` |
| `proxy_cache_key "fsb\|$fsb_cache_uri?hash=$fsb_cache_hash&title=$arg_title&d=$fsb_cache_dl\|$slice_range"` | 归一化 `/v/<key>[.<ext>]` 路径与参数并剔除 `exp`/`sig`，让 `/v/S0001` 与 `/v/S0001.mp4` 共享缓存，防止随机后缀或无效参数穿透缓存 |
| `proxy_cache_lock on` | 同一片并发请求只回源一次，避免一群人同时看同一部片把 Telegram 打满 |
| `proxy_cache_lock_timeout 30s` | **不要用默认的 5s**。Telegram 回源 1 MB 经常超过 5 秒，超时后等待者会绕过锁各自回源，锁就白开了 |
| `proxy_cache_use_stale ... updating` | 首个刷新请求携带 Range 回源，并发请求可先读旧片。遇到配置中列出的上游故障时也可回退到旧片 |
| `proxy_cache_background_update off` | 分片更新保留 Range，见下面的已知限制 |
| `proxy_cache_valid 200 206 7d` | 成功响应的缓存新鲜期为 7 天，磁盘空间不足时可能提前淘汰 |
| `proxy_set_header Accept-Encoding ""` | 上游若压缩，slice 的字节区间会错位，必须清掉 |
| `proxy_buffering` | `/v/` 与 `/stream/` 显式开启缓冲以写入缓存，其他路径直接透传 |
| 5xx 不进缓存 | 模板只写了 `proxy_cache_valid 200 206 7d` 和 `404 416 1m`，5xx 交给 `use_stale` 处理，避免把错误页缓存下来 |

容量按 `max_size` 控制，超出后按 LRU 淘汰；`inactive=7d` 表示 7 天没被访问的片会被清理。

### 已知限制：slice 不能和 background update 一起用

后台更新分片时，Nginx 不发送 `Range`，FSB 可能回传整文件。模板显式禁用后台更新，并允许并发请求在前台刷新期间读旧片。[Nginx 分片模块的已知限制](https://nginx.org/en/docs/http/ngx_http_slice_module.html#issues)

## 防爬虫、防 CC 与防恶意耗流量

[`deploy/nginx/fsb-cache.conf`](../deploy/nginx/fsb-cache.conf) 与 [`deploy/nginx/fsb-site.conf`](../deploy/nginx/fsb-site.conf) 默认集成了源站侧的防爬虫与防 CC 规则，即使请求绕过 Cloudflare 直连源站（或节点未开橙云代理），也能在 Nginx 层直接拦截并限制单客户端消耗：

- **真实 IP 识别（防伪造）**：通过 `geo $fsb_net_type` 区分本机/内网（`local`）、Cloudflare 回源 IP 段（`cf`）与公网直连（`direct`）。仅当请求来自 Cloudflare 回源段时读取 `CF-Connecting-IP`，直连请求强制使用 `$remote_addr`（避免伪造头绕过限流），本机与内网（如多节点缓存集群通信）豁免限流。
- **User-Agent 白名单（`403` 拦截）**：仅放行真实浏览器（`Mozilla/5.0`）及常见安卓/iOS 客户端与播放器（`Android`、`Dalvik/`、`dumedia`、`ExoPlayer`、`stagefright`、`okhttp`、`AppleCoreMedia`、`CFNetwork`），阻止 `curl`、`wget`、Python 脚本等自动化遍历工具直接消耗源站流量与 CPU。拦截放在 `server` 块顶层执行，避免触发 `/v/` 与 `/stream/` 内部 `error_page 403 = @fsb_traffic_redirect` 的限额跳转。
- **CC 限频与单连接限速（`429` + 限速）**：
  - 首页等普通入口：`limit_req zone=fsb_api_req burst=20 nodelay`（单 IP 10 req/s）。
  - `/v/` 与 `/stream/` 取流入口：`limit_req zone=fsb_stream_req burst=40 nodelay`（单 IP 20 req/s）、`limit_conn fsb_stream_conn 16`（单 IP 最多 16 个并发连接），并设置 `limit_rate_after 8m` + `limit_rate 1500k`（首段 8 MB 全速起播，之后单连接限速 1.5 MB/s，远高于 720p ~800 kbit/s 的码率，不影响正常播放拖动，同时限制单线程满速拉流）。

验收命令：

```bash
# 1. 默认 curl UA 应直接返回 403
curl -sI https://media.example.com/v/S0001

# 2. 浏览器 UA 与安卓原生 UA 应正常放行（返回 200 / 206 等，非 403）
curl -sI -A "Mozilla/5.0 (Linux; Android 14; Mobile) AppleWebKit/537.36" https://media.example.com/v/S0001
curl -sI -A "Dalvik/2.1.0 (Linux; U; Android 15)" https://media.example.com/v/S0001
```

## 验证缓存是否生效

```bash
u="https://media.example.com/v/S0001"          # 换成索引里真实存在的播放键（若开启 PLAY_AUTH_MODE=enforce，需附带 ?exp=...&sig=...）

# 同一个分片请求两次：第一次 MISS，第二次 HIT（直接返回 206，无 302）
curl -s -o /dev/null -r 0-1023 -D - -A "Mozilla/5.0 (Linux; Android 14; Mobile) AppleWebKit/537.36" "$u" | grep -iE 'HTTP/|x-cache-status'
curl -s -o /dev/null -r 0-1023 -D - -A "Mozilla/5.0 (Linux; Android 14; Mobile) AppleWebKit/537.36" "$u" | grep -iE 'HTTP/|x-cache-status'

du -sh /var/cache/nginx/fsb      # 缓存占用
tail -f /var/log/nginx/fsb.cache.log
```

日志格式（`fsb-cache.conf`）是：

```
192.0.2.4 - [29/Nov/2026:08:38:30 +0000] "GET /stream/71 HTTP/1.1" 206 1024 cache=HIT rt=0.000 urt=-
```

按状态统计主请求。一次请求可能跨多个分片，主请求的状态只反映首片。

```bash
awk '{for(i=1;i<=NF;i++) if ($i ~ /^cache=/) c[$i]++} END {for (k in c) print k, c[k]}' \
  /var/log/nginx/fsb.cache.log
```

如果前面还有 Cloudflare、又直接在浏览器里测，看到的 `X-Cache-Status` 可能是 CDN 缓存里的旧值；验证 origin 缓存要绕过 CDN 直连，例如 `curl --resolve media.example.com:443:<origin-ip> ...`。

### 同播放键换源时清理旧分片缓存

新增播放键无需清缓存。若重传并覆盖替换了 `video-index.json` 中**已有**播放键对应的视频（例如修复画质后把 `S0001` 指向新消息），尽管 FSB 输出的强 `ETag` 会阻止 Nginx 将新旧文件分片混拼，仍建议在替换索引并重启 FSB 后清理该播放键在磁盘中的旧分片（按 MD5 路径直接定位删除，耗时毫秒级且无需扫描整个缓存目录或重载 Nginx）：

```bash
python3 -c '
import hashlib, os, sys
for key in sys.argv[1:]:
    removed = 0
    for i in range(4096):
        k = f"fsb|/v/{key}?hash=&title=&d=|bytes={i*1048576}-{(i+1)*1048576-1}"
        h = hashlib.md5(k.encode()).hexdigest()
        p = f"/var/cache/nginx/fsb/{h[-1]}/{h[-3:-1]}/{h}"
        if os.path.exists(p):
            os.remove(p)
            removed += 1
    print(f"{key}: removed {removed} cached slices")
' S0001 S0001-ld
```

## 缓存能解决什么、不能解决什么

**能解决：**

- 重复播放可复用已缓存的媒体分片，减少 Telegram 文件请求
- 拖动进度条、多人同时看同一部片时的回源压力（配合 `proxy_cache_lock`）
- 上游抖动时用旧片顶住（`proxy_cache_use_stale`）

**不能解决：**

- **Telegram 的 `FLOOD_WAIT` 限流**。缓存只能减少请求量，冷门片首次播放照样要回源。真被限流了，重启 fsb 是没用的：限流绑在 bot session 上，`fsb.session` 不变，重启只是重建连接、丢掉正在传输的流，等待时间不会消失。
- **消息删除后的冷缓存访问**。冷门分片回源时 `/v/<key>` 会向 Telegram `fetchFile`，若消息已删且 FSB 内存里的元数据缓存已失效，回源请求直接失败（404）。
- 索引里没有的播放键，仍然是 404。

### 消息删除后，缓存到底还能救多少

只要这次请求的字节区间已经在 nginx 缓存里且未过期 —— 命中时 nginx 完全不问 FSB（仅走本地 `stream-gate` 验签与限额检查），消息删没删都无所谓；缺失的分片仍会回源，FSB 的元数据缓存失效后，已删除消息对应的回源请求会失败。

## 附：更严格的变体 —— 只缓存带 Range 的请求

`/stream/` 的整文件请求走 slice 时，冷缓存下也会按分片逐段回源。需要让整文件请求直接透传时，可以只让符合条件的单段 Range 请求走缓存。把两个 `map` 放进 `http` 上下文，再用以下两个 `location` 替换正式模板的 `location /stream/`。

```nginx
# http 上下文
map "$request_method|$http_range|$http_if_range|$http_authorization" $fsb_cache_range {
    default 0;
    ~*^GET[|]bytes=[0-9]+-[0-9]*[|][|]$ 1;
}

# 只写 206 的视频/音频/图片响应，错误页和 JSON 不进缓存
map "$upstream_status|$upstream_http_content_type" $fsb_skip_cache_write {
    volatile;
    default 1;
    "~*^206[|](video/|audio/|image/|application/(mp4|ogg)([;]|$))" 0;
}

# server 块
location ~ ^/stream/(?:[0-9]+|index/[^/]+)$ {
    error_page 418 = @fsb_uncached;
    if ($fsb_cache_range = 0) { return 418; }

    proxy_pass http://127.0.0.1:8080;
    slice 1m;
    proxy_set_header Range $slice_range;
    proxy_set_header If-Range "";
    proxy_set_header Accept-Encoding "";
    proxy_buffering on;
    proxy_cache fsb_cache;
    # 必须和主模板用不同的前缀：proxy_no_cache 只限制"写入"，管不住主模板已经写进去的旧条目。
    # 直接切换而不改前缀，旧的 200/404 响应仍会命中。
    proxy_cache_key "fsb-strict-v1|$scheme$host$request_uri$slice_range";
    proxy_cache_valid 206 7d;
    proxy_no_cache $fsb_skip_cache_write;
    proxy_cache_lock on;
    proxy_cache_lock_timeout 30s;
    proxy_cache_lock_age 30s;
    proxy_cache_use_stale error timeout invalid_header updating http_500 http_502 http_503 http_504;
    proxy_cache_background_update off;
    add_header X-Cache-Status $upstream_cache_status always;
    access_log /var/log/nginx/fsb.cache.log fsb_cache;
}

location @fsb_uncached {
    proxy_pass http://127.0.0.1:8080;
    proxy_buffering off;
}
```

变体的键前缀隔离了主模板的缓存条目。旧条目会按 `inactive` 自然淘汰。两条代理路径沿用主模板所需的回源请求头和超时设置。

取舍：

- **好处**：整文件播放延迟更低；`proxy_no_cache` 白名单让错误页、JSON、重定向彻底进不了缓存；带 `If-Range` 或 `Authorization` 的请求不进共享缓存，避免串内容。
- **代价**：整文件请求全部回源，包括客户端没发 `Range` 的情况。
