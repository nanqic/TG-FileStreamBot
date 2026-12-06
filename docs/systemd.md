# 用 systemd 部署与管理 fsb

本文说明如何把 fsb 作为 systemd Service 运行，以及日常的配置、更新、排障方法。

## 为什么要用 systemd

- **开机自启、崩溃自动拉起**：不用再 `nohup` 手动启动，SSH 断开也不影响。
- **工作目录固定**：`fsb.env`、`fsb.session`、`sessions/`、`logs/` 都按工作目录解析，在其他目录直接执行二进制会报 `ENV file not found: fsb.env` / `required key API_ID missing value`。
- **配合自愈机制**：同一个 bot 连续出现 Telegram 连接错误（如 `CONNECTION_NOT_INITED`、`AUTH_KEY_UNREGISTERED`）达到 `TG_ERROR_EXIT_THRESHOLD` 次（默认 5）时，进程会主动退出，由 systemd 重新拉起，用全新连接恢复服务。**没有 systemd/docker 这类守护进程时，进程退出后就不会再起来。**

> 补充：现在直接执行 `/opt/fsb/fsb-linux-amd64 run` 时，如果当前目录没有 `fsb.env` 而二进制旁边有，程序会自动切换到二进制所在目录。但正式运行仍建议走 systemd。

## 目录约定

```
/opt/fsb/
├── fsb-linux-amd64     # 二进制
├── fsb.env             # 配置（含 BOT_TOKEN 等敏感信息）
├── video-index.json    # 两个 Telegram 群组共用的播放索引
├── fsb.session         # 主 bot 会话（自动生成）
├── sessions/           # 多 bot worker 会话（USE_SESSION_FILE=true 时）
└── logs/app.log        # 应用日志（自动轮转：10MB × 3 份，保留 7 天）
```

权限建议：

```bash
cp /home/ubuntu/fsb.service  /etc/systemd/system/
chmod +x /opt/fsb/fsb-linux-amd64
chmod 600 /opt/fsb/fsb.env /opt/fsb/fsb.session
```

## 安装 Service

1. 把仓库里的 [`deploy/fsb.service`](../deploy/fsb.service) 复制到服务器：

   ```bash
   cp fsb.service /etc/systemd/system/fsb.service
   ```

   路径不是 `/opt/fsb` 的话，改 `WorkingDirectory` 和 `ExecStart` 两行。

2. 如果之前是手动 / `nohup` 启动的，先停掉旧进程，避免两个进程抢端口：

   ```bash
   pkill -f 'fsb-linux-amd64 run'
   ```

3. 启用并启动：

   ```bash
   systemctl daemon-reload
   systemctl enable --now fsb
   systemctl status fsb
   ```

## 配置管理

所有配置都在 `/opt/fsb/fsb.env`，模板见 [`fsb.sample.env`](../fsb.sample.env)。修改后重启生效：

```bash
vim /opt/fsb/fsb.env
systemctl restart fsb
```

与本 fork 相关的配置项：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `VIDEO_INDEX_FILE` | `video-index.json` | 播放索引路径。相对路径基于 FSB 的工作目录 |
| `TG_ERROR_EXIT_THRESHOLD` | `5` | 同一 bot 连续连接错误多少次后退出进程交给 systemd 重启；`0` 关闭 |
| `TRAFFIC_MONTHLY_LIMIT_GB` | `0` | 每月出站流量上限，整数 GB，1 GB = 10 亿字节。`0` 关闭 |
| `TRAFFIC_INTERFACE` | 空 | 公网网卡名，例如 `eth0` 或 `ens3`。启用限额时必填 |
| `TRAFFIC_REDIRECT_URL` | 空 | 备用服务的 HTTP(S) 地址，例如 `https://backup.example.com`。启用限额时必填 |

建议：

- 改配置前先备份：`cp fsb.env fsb.env.bak.$(date +%F)`。
- `fsb.env` 含 token，**不要提交到 git**（仓库 `.gitignore` 已忽略）。
- 不想把 token 放文件里，也可以用 systemd 的 `Environment=` / `EnvironmentFile=`。环境变量会和 `fsb.env` 合并；同名时以 systemd 设置的为准（加载 `fsb.env` 时不会覆盖已存在的环境变量）。

### 用一个 FSB 播放两个 Telegram 群组

`video-index.json` 以 Telegram 群组 ID 为第一层键，每个群组下直接存放「播放键 → 消息 ID」。可参考 [示例](../video-index.example.json)。

```json
{
  "-1001111111111": {
    "S0001": 42,
    "S0001-ld": 43
  },
  "-1002222222222": {
    "22000": 42
  }
}
```

- 播放键须全局唯一。保留前导零和画质后缀，例如 `00001`、`S0001-ld`。接口支持 `/v/S0001` 和 `/v/S0001.mp4`。
- 上传成功后找到 `result.chat.id` 对应的群组，在该组下添加播放键，值填 `result.message_id`。群组须为超级群组或频道。主 bot 和所有取流 worker 都需要能读取索引中的群组及对应消息。
- `LOG_CHANNEL` 继续负责 Bot 转发和旧版 `/stream/<消息ID>?hash=...` 链接。两个群组共用 `/v/<播放键>`，直接以 `200` / `206` 流式输出（含 `HEAD` 支持）并共用同一套 Nginx 分片缓存；同时兼容旧版 `/stream/index/<播放键>` 直链。
- 服务启动时把索引一次性加载到内存。索引缺失、格式错误、群组 ID 重复或播放键冲突会阻止启动。需要先单独运行转发命令时，可以用有效的空索引 `{}`。


#### 发布索引

首次切换先备份旧索引和 FSB 二进制，再把支持按群组分组的 FSB 程序和新索引一起发布。把同一份完整的 `video-index.json` 上传到每台媒体服务器，例如 `/opt/fsb/video-index.json.new`，然后在同一目录替换并重启。

```bash
cd /opt/fsb
mv video-index.json.new video-index.json
systemctl restart fsb
journalctl -u fsb -n 30 --no-pager
```

从每个群组选一个样片，通过相同的 `/v/<播放键>` 接口验播。反代如果使用路径规则，需要把 `/v/` 和 `/stream/` 都转给 FSB。后续上传新视频只需发布更新后的索引并重启；若覆盖替换了**已有**播放键对应的视频，开启了 Nginx 分片缓存的节点还需按 [同播放键换源时清理旧分片缓存](nginx.md#同播放键换源时清理旧分片缓存) 清理该键的旧分片。

Docker Compose 使用此仓库构建镜像，并只读挂载项目目录下的 `video-index.json`。本地以文件替换方式更新索引后，用 `docker compose up -d --force-recreate` 重新挂载。

### 按月限制服务器出站流量

确认 `vnstat` 2.x 已在宿主机运行，并用 `vnstat --dbiflist` 找到纳入统计的公网网卡。FSB 运行用户需要能执行 `vnstat --showconfig` 和 `vnstat -i eth0 --json m 1`。确保 `vnstatd` 和 FSB 调用的 `vnstat` 使用相同的配置与时区。限额按自然月计算，要求 `MonthRotate 1` 且启用月统计（`MonthlyMonths` 不能为 `0`）。

```dotenv
TRAFFIC_MONTHLY_LIMIT_GB=1000
TRAFFIC_INTERFACE=eth0
TRAFFIC_REDIRECT_URL=https://backup.example.com
```

保存到 `fsb.env` 后重启 FSB。应用启动时检查一次，随后每小时检查。仅计该网卡发送的字节（TX），包括本机其他服务的出站流量。达到限额后，新的 `/v/` 和 `/stream/` 请求返回 302，保留原路径及查询参数。换月后，读取到有效数据但尚无本月记录时按 0 字节处理，恢复本机取流。读取失败或数据库更新时间超过两小时会写入日志并沿用上次成功的判断。首次读取失败时继续本机取流。由于按小时检查且 vnStat 定期落盘，限额可能在下一次检查前被超过。

备用节点需要能读取同一份播放索引及对应的 Telegram 群组，并使用相同的 `HASH_LENGTH`。若要接收旧式 `/stream/<消息ID>` 链接，备用节点还须使用相同的 `LOG_CHANNEL`。各节点的备用域名应避免互相指向。

使用 Nginx 分片缓存时，同时更新 [Nginx 站点配置](nginx.md#流量限额与缓存)，避免缓存命中时绕过限额。Docker Compose 部署时，启用模板中数据库、vnStat 配置和 `/etc/localtime` 的只读挂载。宿主机使用自定义 `DatabaseDir` 时，将实际数据库目录挂载到容器内相同路径。容器中的 vnStat 必须能读取宿主机数据库版本，部署时在容器内执行 `vnstat -i eth0 --json m 1` 验证。VPS 通过同机 Nginx 对外提供服务时，把 Compose 的端口发布绑定到 `127.0.0.1`，或用防火墙限制 FSB 端口，避免外部直连内部检查接口。

### 用 drop-in 覆盖，不改主文件

只想调某个参数（比如开启定期重启）时，用 drop-in，升级 service 文件时不会丢：

```bash
systemctl edit fsb
```

在打开的编辑器里写：

```ini
[Service]
# 每 7 天自动重启一次，刷新与 Telegram 的长连接
RuntimeMaxSec=7d
```

保存后执行 `systemctl restart fsb`。查看最终生效的配置：`systemctl cat fsb`。

## 日常操作

| 操作 | 命令 |
| --- | --- |
| 查看状态 | `systemctl status fsb` |
| 启动 / 停止 / 重启 | `systemctl start fsb` / `systemctl stop fsb` / `systemctl restart fsb` |
| 实时日志 | `journalctl -u fsb -f` |
| 最近 200 行 | `journalctl -u fsb -n 200 --no-pager` |
| 看某段时间 | `journalctl -u fsb --since "2026-11-10 06:00" --until "2026-11-10 07:00"` |
| 只看错误 | `journalctl -u fsb -p err` |
| 应用自己的 JSON 日志 | `tail -f /opt/fsb/logs/app.log` |
| 看重启次数 | `systemctl show fsb -p NRestarts` |
| 开机自启开关 | `systemctl enable fsb` / `systemctl disable fsb` |

## 更新二进制

```bash
cd /opt/fsb
cp fsb-linux-amd64 fsb-linux-amd64.bak          # 留一份回滚用
# 上传新的 fsb-linux-amd64 覆盖（scp / rsync 等）
chmod +x fsb-linux-amd64
systemctl restart fsb
journalctl -u fsb -n 50 --no-pager              # 确认出现 "Server started"
```

回滚：

```bash
mv fsb-linux-amd64.bak fsb-linux-amd64 && systemctl restart fsb
```

本地交叉编译 Linux 版本：

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o fsb-linux-amd64 ./cmd/fsb
```

## 排障

| 现象 | 原因 / 处理 |
| --- | --- |
| `ENV file not found: fsb.env` + `required key API_ID missing value` | 工作目录不对。检查 `WorkingDirectory`，或确认 `fsb.env` 在二进制旁边 |
| 页面报 `CONNECTION_NOT_INITED`，HTTP 503 | 与 Telegram 的连接坏了。程序会先换其他 worker 重试，连续失败到阈值后自动退出重启；也可以手动 `systemctl restart fsb` |
| `Too many consecutive Telegram connection errors, exiting` | 自愈机制触发的正常退出，systemd 会在 5 秒后拉起。如果频繁出现，检查服务器网络和 bot token 是否被重置 |
| `systemctl status` 显示 `start-limit-hit` | 10 分钟内重启超过 10 次，通常是配置错误。修好后执行 `systemctl reset-failed fsb && systemctl start fsb` |
| `Video mapping not found`，HTTP 404 | `video-index.json` 里没有对应的播放键，或更新索引后未重启 FSB |
| `this file was deleted`，HTTP 404 | 群组里对应的消息被删了 |
| 端口被占用 `bind: address already in use` | 还有手动启动的旧进程：`ps -ef \| grep fsb`，停掉后再 `systemctl restart fsb` |

## 可选：外部巡检

可选的 systemd timer 会定期对已知可用的 `/v/<key>` 发送 `HEAD` 请求（若配置了 `PLAY_HMAC_SECRET` 会自动计算短期签名以兼容 `PLAY_AUTH_MODE=enforce`）。`HEAD` 仅触发元数据获取而不拉取视频流字节，因此可低开销发现 Telegram 连接异常或取元数据失败。

| 巡检结果 | 含义 | 脚本操作 |
| --- | --- | --- |
| `2xx / 3xx` | 探测成功（正常返回 `200`，流量超限节点返回 `302`） | 退出 |
| `401` | 鉴权未通过，检查 `fsb.env` 中的 `PLAY_HMAC_SECRET` 读取权限或格式 | 记录，不重启 |
| `404` | 索引缺少播放键或 Telegram 消息已删除 | 记录，检查播放键 |
| `503` | `IsTGConnectionError` 匹配，内置自愈也使用这一判断并按 bot 计数 | 重启 |
| 其他 `5xx` 或连接失败 | 其他取元数据错误，或本机探测连接失败、超时 | 重启 |
| 其他状态码 | 探测收到意外响应 | 记录 |

`FLOOD_WAIT` 可能返回 500。自动重启无法解除 Telegram 限流，还会切断正在传输的流。遇到限流时可以使用 [Nginx 分片缓存](nginx.md) 减少回源量，配合告警观察。

`/opt/fsb/healthcheck.sh`：

```bash
#!/bin/sh
# 发送 HEAD 请求校验 /v/ 元数据，避免拉取整部视频导致超时误重启；
# 若配置了 PLAY_HMAC_SECRET，自动附带短期签名以兼容 PLAY_AUTH_MODE=enforce。
key="S0003"
url="http://127.0.0.1:8080/v/$key"
secret=$(sed -n 's/^[[:space:]]*PLAY_HMAC_SECRET=[[:space:]]*//p' /opt/fsb/fsb.env 2>/dev/null | tr -d '\r"'"'" | tail -n 1)
if [ -n "$secret" ]; then
    exp=$(( $(date +%s) + 300 ))
    sig=$(printf 'v:%s:%s' "$key" "$exp" | openssl dgst -sha256 -hmac "$secret" | awk '{print substr($NF,1,32)}')
    url="$url?exp=$exp&sig=$sig"
fi

if ! code=$(curl -sSI -o /dev/null -w '%{http_code}' --max-time 20 "$url"); then
    code=000
fi

case "$code" in
    2??|3??) exit 0 ;;
    401) echo 'fsb healthcheck: unauthorized (HTTP 401), check PLAY_HMAC_SECRET in fsb.env' ;;
    404) echo 'fsb healthcheck: video missing (HTTP 404), check the playback key' ;;
    000|5??)
        echo "fsb healthcheck failed (HTTP $code), restarting"
        systemctl restart fsb
        ;;
    *) echo "fsb healthcheck: unexpected HTTP $code" ;;
esac
```

`/etc/systemd/system/fsb-healthcheck.service`：

```ini
[Unit]
Description=fsb health check

[Service]
Type=oneshot
ExecStart=/bin/sh /opt/fsb/healthcheck.sh
```

`/etc/systemd/system/fsb-healthcheck.timer`：

```ini
[Unit]
Description=Run fsb health check every 10 minutes

[Timer]
OnBootSec=5min
OnUnitActiveSec=10min

[Install]
WantedBy=timers.target
```

启用：

```bash
chmod +x /opt/fsb/healthcheck.sh
systemctl daemon-reload
systemctl enable --now fsb-healthcheck.timer
systemctl list-timers | grep fsb
```

巡检用的播放键应对应 `video-index.json` 中仍可用的视频。收到 404 日志后，更新巡检用的播放键。
