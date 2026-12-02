# TG-FileStreamBot

Telegram 群组视频直链流媒体服务，配套 MTProto 批量上传与核对工具。

## 1. 批量上传（MTProto）

直接通过 MTProto 读取 `fsb.env`（`API_ID` / `API_HASH` / `BOT_TOKEN`）向群组上传大文件，跳过已索引文件，按 512KB 分片上传（带实时进度、分片级断点续传与断线自动重连），每传完一个文件立即写入 `video-index.json`：

```powershell
go run ./scripts/mtproto_upload --dir "D:\upload_manual" --chat-id "-1003976780065" --index "video-index.json" --threads 4
```

常用参数：
- `--dir`：待上传目录（必填）
- `--chat-id`：目标群组 ID（必填）
- `--index`：索引文件路径，默认 `video-index.json`
- `--threads`：单文件并发上传分片线程数，默认 `4`
- `--interval`：相邻文件发送间隔秒数，默认 `3.5`
- `--session`：专用上传会话文件，默认 `upload.session`（不占用 `fsb.session`）
- `--state`：分片断点续传状态文件，默认 `upload-state.json`
- `--env`：环境变量文件路径，默认 `fsb.env`

## 2. 群组消息核对（只读）

使用独立内存会话只读扫描群组历史（不占用或修改 `fsb.session`），用于排查未入库空洞、尾段新消息以及与本地目录比对文件大小：

```powershell
go run ./scripts/check_group --chat-id "-1003976780065" --dir "D:\upload_manual" --gap-start 28600
```

常用参数：
- `--chat-id`：目标群组 ID（必填）
- `--dir`：可选，用于核对文件名与字节大小的本地目录
- `--gap-start`：空洞扫描起始消息 ID，默认 `maxID - 1000`
- `--index`：索引文件路径，默认 `video-index.json`
- `--env`：环境变量文件路径，默认 `fsb.env`

## 3. 交叉编译 Linux AMD64

```powershell
$env:GOOS="linux"; $env:GOARCH="amd64"; $env:CGO_ENABLED="0"; go build -trimpath -ldflags="-s -w -extldflags '-static'" -o fsb-linux-amd64 ./cmd/fsb/
```

编译完成后恢复当前终端的 Windows 环境变量：

```powershell
Remove-Item Env:\GOOS, Env:\GOARCH, Env:\CGO_ENABLED -ErrorAction SilentlyContinue
```

## 4. 部署与配置文档

- [systemd 部署文档](docs/systemd.md)：Linux 服务器部署、索引发布与 `systemd` 管理
- [nginx 反代文档](docs/nginx.md)：HTTPS 反代、分片缓存与证书签发顺序
- 配置模板：[fsb.sample.env](fsb.sample.env)、[video-index.example.json](video-index.example.json)
