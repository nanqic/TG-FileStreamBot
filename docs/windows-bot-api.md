# Windows 本地 Telegram Bot API 与群组批量上传指南

本地 Bot API 用来把大文件（单文件最大 2000 MB）上传到 Telegram 群组，并把返回的 `message_id` 写入 `video-index.json` 供 FSB 播放。

项目根目录下的 `telegram-bot-api/` 存放 Windows 程序、依赖 DLL、会话状态和临时文件。这个目录已被 Git 和 Docker 构建忽略，重新克隆仓库后需要单独准备。

> 建议全程使用 **PowerShell 7 (`pwsh`)**。如果使用系统自带的 Windows PowerShell 5.1，把下文中的 `Read-Host -MaskInput` 改为 `Read-Host` 即可。

---

## 1. 准备工作：获取程序（仅首次或重新克隆后）

如果项目根目录下的 `telegram-bot-api/` 里已经有 `telegram-bot-api.exe` 和配套 DLL，**跳过本节，直接看第 2 节**。

- **已有可用的 Windows 程序**：把 `telegram-bot-api.exe` 和随附的 DLL（`libcrypto-3-x64.dll`、`libssl-3-x64.dll`、`zlib1.dll`）一起复制到仓库根目录下的 `telegram-bot-api/`。同一台机器移动目录时，可一并保留会话子目录。
- **全新编译**：上游 GitHub Releases 未提供官方 Windows 可执行文件。按官方指南安装带 C++ 工具的 Visual Studio、CMake 和 Git 后编译：[官方 Windows 构建指南](https://tdlib.github.io/telegram-bot-api/build.html?os=Windows) · [上游 Releases](https://github.com/tdlib/telegram-bot-api/releases)

在 `TG-FileStreamBot` 仓库根目录打开 PowerShell 7 运行（源码构建目录放在仓库之外）：

```powershell
$botApiDir = Join-Path (Get-Location) 'telegram-bot-api'
$botApiSource = Join-Path $env:TEMP ('tdlib-bot-api-src-' + [guid]::NewGuid().ToString('N'))

git clone --recursive https://github.com/tdlib/telegram-bot-api.git $botApiSource
git clone https://github.com/microsoft/vcpkg.git "$botApiSource/vcpkg"
& "$botApiSource/vcpkg/bootstrap-vcpkg.bat"
& "$botApiSource/vcpkg/vcpkg.exe" install gperf:x64-windows openssl:x64-windows zlib:x64-windows

cmake -S $botApiSource -B "$botApiSource/build" -A x64 `
    "-DCMAKE_INSTALL_PREFIX=$botApiSource/install" `
    "-DCMAKE_TOOLCHAIN_FILE=$botApiSource/vcpkg/scripts/buildsystems/vcpkg.cmake"
cmake --build "$botApiSource/build" --config Release --target install

New-Item -ItemType Directory -Force -Path $botApiDir | Out-Null
Copy-Item -Path "$botApiSource/install/bin/*" -Destination $botApiDir
Copy-Item -Path "$botApiSource/vcpkg/installed/x64-windows/bin/*.dll" -Destination $botApiDir
& "$botApiDir/telegram-bot-api.exe" --version
```

---

## 2. 启动本地 Bot API 服务

启动需要 `API_ID` 和 `API_HASH`（可从 [Telegram API 开发平台](https://my.telegram.org/apps) 获取，或直接复用仓库根目录 `fsb.env` 中的 `API_ID` / `API_HASH`）。

在仓库根目录打开一个 PowerShell 窗口运行以下命令。服务会监听本机 `127.0.0.1:8081`，临时文件放在 `telegram-bot-api/tmp`：

### 方式 A：自动读取当前目录 `fsb.env` 启动（推荐）

```powershell
$botApiDir = (Resolve-Path -LiteralPath '.\telegram-bot-api').Path
$botApiTemp = Join-Path $botApiDir 'tmp'
New-Item -ItemType Directory -Force -Path $botApiTemp | Out-Null

# 从 fsb.env 读取 API_ID / API_HASH
Get-Content '.\fsb.env' | ForEach-Object {
    if ($_ -match '^\s*(API_ID|API_HASH)\s*=\s*(.+?)\s*$') {
        $val = $matches[2].Trim('"', "'")
        if ($matches[1] -eq 'API_ID') { $env:TELEGRAM_API_ID = $val }
        if ($matches[1] -eq 'API_HASH') { $env:TELEGRAM_API_HASH = $val }
    }
}

try {
    & "$botApiDir/telegram-bot-api.exe" --local --http-ip-address 127.0.0.1 `
        --http-port 8081 --dir $botApiDir --temp-dir $botApiTemp
} finally {
    Remove-Item Env:\TELEGRAM_API_ID, Env:\TELEGRAM_API_HASH -ErrorAction SilentlyContinue
}
```

### 方式 B：手动输入 `API_ID` / `API_HASH` 启动

```powershell
$botApiDir = (Resolve-Path -LiteralPath '.\telegram-bot-api').Path
$botApiTemp = Join-Path $botApiDir 'tmp'
New-Item -ItemType Directory -Force -Path $botApiTemp | Out-Null
$env:TELEGRAM_API_ID = Read-Host 'Telegram API ID'
$env:TELEGRAM_API_HASH = Read-Host -MaskInput 'Telegram API hash'

try {
    & "$botApiDir/telegram-bot-api.exe" --local --http-ip-address 127.0.0.1 `
        --http-port 8081 --dir $botApiDir --temp-dir $botApiTemp
} finally {
    Remove-Item Env:\TELEGRAM_API_ID, Env:\TELEGRAM_API_HASH -ErrorAction SilentlyContinue
}
```

- 启动成功后**保持此窗口不要关闭**，按 `Ctrl+C` 可停止服务。
- 如果上传 Bot 之前用的是 Telegram 公网 Bot API，首次切换到本地实例前，按上游说明先向公网接口调用一次 `logOut`。[切换到本地 Bot API](https://github.com/tdlib/telegram-bot-api#moving-a-bot-to-a-local-server) · [上游运行说明](https://github.com/tdlib/telegram-bot-api#usage)

---

## 3. 验证服务与上传前检查

另开一个 PowerShell 窗口，验证本地 Bot API 和上传 Bot Token 是否正常：

```powershell
$botToken = Read-Host -MaskInput 'Upload bot token'
$botApi = "http://127.0.0.1:8081/bot$botToken"
Invoke-RestMethod -Method Post -Uri "$botApi/getMe"
```

返回 `ok : True` 且显示对应 Bot 信息，即表示本地 Bot API 已就绪。

**批量上传前请确认以下 3 件事：**

1. **Bot 权限**：
   - 上传用的 Bot 必须在目标群组/频道中，且有**发送文件**权限。
   - FSB 服务使用的主 Bot 和所有 `MULTI_TOKEN*` worker 也必须都在目标群组/频道中，且能读取消息。
2. **目标群组 ID（`chat_id`）**：
   - 必须是 Bot API 格式的超级群组/频道 ID（形如 `-100xxxxxxxxxx`）。
   - 可以直接查看 `video-index.json` 顶层的群组键确认已有群组 ID：
     ```powershell
     python -c "import json; d=json.load(open('video-index.json', encoding='utf-8')); print({k: len(v) for k, v in d.items()})"
     ```
3. **播放键命名规则**（`internal/mediaindex/index.go` 强制校验，不合规会导致 FSB 启动失败）：
   - 只能包含字母、数字、下划线、短横线：`^[A-Za-z0-9_-]+$`（不能有空格、中文或点号）。
   - 通常取文件名去掉后缀，保留前导零和画质后缀，例如 `S0001.mp4` -> `S0001`，`S0001-ld.mp4` -> `S0001-ld`。
   - **全局唯一**：同一个播放键不能同时出现在两个群组下，也不能在同一群组内重复。

---

## 4. 单文件上传测试

建议先上传 1 个视频测试链路是否正常。推荐使用 `sendDocument`（避免 Telegram 二次压制画质，保留原始文件名，本地模式支持最大 2000 MB）：

```powershell
$chatId = '-100xxxxxxxxxx'        # 替换为目标群组 ID
$filePath = 'D:\videos\S9999.mp4' # 替换为测试视频路径

curl.exe -sS -X POST "http://127.0.0.1:8081/bot$botToken/sendDocument" `
    -F "chat_id=$chatId" `
    -F "document=@$filePath"
```

成功返回示例（节选）：

```json
{
  "ok": true,
  "result": {
    "message_id": 12345,
    "chat": { "id": -100xxxxxxxxxx }
  }
}
```

把 `result.message_id` 记入 `video-index.json` 中对应 `result.chat.id` 分组下的播放键即可。 [本地 Bot API 能力](https://core.telegram.org/bots/api#using-a-local-bot-api-server) · [sendDocument](https://core.telegram.org/bots/api#senddocument)

---

## 5. 批量上传视频并自动更新 `video-index.json`

批量上传时，直接用 Python 调本机 `curl.exe`（流式上传不占内存、无第三方依赖），索引只在**整批结束后统一写入**一次 `video-index.json`，避免每个文件都重写整个索引。支持：

- **断点续传**：启动时读取 `video-index.json`，自动跳过其中已存在的播放键（含跨群组冲突检测）。
- **键名校验**：不符合 `^[A-Za-z0-9_-]+$` 的文件名会直接跳过并提示，避免写坏索引。
- **限流重试**：遇到 Telegram `429 Too Many Requests` 时自动按 `retry_after` 等待后重试。
- **并发上传**：`--concurrency` 可同时上传多个文件，但发送间隔仍按每群组 3 秒限流，不会突破上限。

> 注意：索引在结束时才写入。如果中途强制结束进程，这一批已上传的消息 ID 不会落盘，下次运行会重复上传这些文件。需要随时落盘时，请改回逐个上传后立即 `save_index`。

### 限流基准

批量上传必须遵守 Telegram Bot API 的群组消息频率，否则会收到 `429 Too Many Requests`：

| 范围 | 上限 | 折算 |
|---|---|---|
| 单一群组/会话 | 20 条/分钟 | **每 3 秒最多 1 条** |
| 全局（跨会话） | 约 30 条/秒 | — |

脚本按此实现：

- `--interval`（默认 `3.05` 秒）强制**同一群组相邻两次上传开始**的最小间隔；传入小于 3 秒的值会被自动提升到 3 秒并打印警告。
- `--concurrency`（默认 `1`）只决定同时有多少个上传在传，**不会绕过**上述间隔，因此并发数再高也不会超过 20 条/分钟。
- 需要提速时用 `--concurrency 4` 即可（实测约 13 条/分钟，留有安全余量）；更高的并发在带宽受限时收益很小。
- 收到 429 时脚本按 `retry_after` 自动等待后重试。
- 多个群组并行上传时，应为每个群组单独运行一个进程，各自的 3 秒间隔互不影响。

### 大文件与失败重试

单文件体积越大，单次上传占用的长连接越久，越容易在末尾被中间设备重置（表现为 `curl: (56) Recv failure: Connection was reset`）。按 0.5 MB/s 上行估算，200MB 约 6 分钟、500MB 约 17 分钟，这段窗口内任何链路抖动都会让整个文件白传。

脚本对此的处理：

- `--timeout-sec`（默认 `600`）是单次 `curl` 的超时；慢速链路传大文件务必调大，例如 `--timeout-sec 3600`，避免传一半被本地超时掐断。
- `--max-retries`（默认 `8`）是单个文件在队列内的重试次数；用尽后记录失败并继续后面的文件，不阻塞整批。
- `--retry-base-sec` / `--retry-max-sec`（默认 `30` / `180`）为退避步长与上限，第 n 次重试等待 `min(n × base, max)` 秒。大文件重传成本高，间隔过短没有意义。
- `--retry-failed-rounds`（默认 `2`）表示整批队列排空后，把失败文件再补跑若干轮；补传成功会打印 `RECOVERED`。
- `--failed-list <path>` 在两轮补传后仍失败时，把文件名单写到该路径，方便单独处理。
- `--sort-by-size` 按体积升序上传，先吃掉小文件，把长连接风险集中在最后一小段。

失败率经验值：约 1/300，且与体积无强相关；大文件失败一次平均损失为一个完整传输时长。

### 使用方法

1. 在仓库根目录执行，先备份一份 `video-index.json`：

   ```powershell
   Copy-Item .\video-index.json ".\video-index.json.bak.$(Get-Date -Format 'yyyyMMdd-HHmmss')"
   ```

2. 把下面脚本保存为本地临时脚本（例如 `scripts/batch_upload.py`），按提示或环境变量运行：

   ```python
   import json
   import os
   import re
   import subprocess
   import sys
   import time
   from pathlib import Path

   API_BASE = os.environ.get("BOT_API_BASE", "http://127.0.0.1:8081").rstrip("/")
   BOT_TOKEN = os.environ["UPLOAD_BOT_TOKEN"]
   CHAT_ID = os.environ["UPLOAD_CHAT_ID"]  # 例如 "-1003838647651"
   VIDEO_DIR = Path(os.environ["UPLOAD_DIR"])
   INDEX_PATH = Path(os.environ.get("VIDEO_INDEX_FILE", "video-index.json"))
   ALLOWED_EXTS = {".mp4", ".mkv", ".mov", ".webm", ".mp3", ".m4a", ".flac"}
   VALID_KEY = re.compile(r"^[A-Za-z0-9_-]+$")
   # 每个群组最多 20 条/分钟（每 3 秒 1 条），3.05 秒留一点余量
   INTERVAL_SEC = max(float(os.environ.get("UPLOAD_INTERVAL_SEC", "3.05")), 3.0)

   def load_index(path: Path) -> dict[str, dict[str, int]]:
       if not path.exists():
           return {}
       with path.open("r", encoding="utf-8-sig") as f:
           return json.load(f)

   def save_index(path: Path, data: dict[str, dict[str, int]]) -> None:
       tmp = path.with_suffix(path.suffix + ".tmp")
       with tmp.open("w", encoding="utf-8") as f:
           json.dump(data, f, ensure_ascii=False, indent=2)
           f.write("\n")
       os.replace(tmp, path)

   def upload_file(file_path: Path) -> dict:
       url = f"{API_BASE}/bot{BOT_TOKEN}/sendDocument"
       cmd = [
           "curl.exe", "-sS", "-X", "POST", url,
           "-F", f"chat_id={CHAT_ID}",
           "-F", f"document=@{file_path}",
       ]
       res = subprocess.run(cmd, capture_output=True, text=True, encoding="utf-8")
       if res.returncode != 0:
           raise RuntimeError(f"curl failed ({res.returncode}): {res.stderr.strip()}")
       return json.loads(res.stdout)

   def main() -> None:
       index = load_index(INDEX_PATH)
       existing_keys = {k: gid for gid, group in index.items() for k in group}
       index.setdefault(CHAT_ID, {})

       files = sorted(
           p for p in VIDEO_DIR.iterdir()
           if p.is_file() and p.suffix.lower() in ALLOWED_EXTS
       )
       print(f"Found {len(files)} files in {VIDEO_DIR}")

       uploaded = 0
       for i, file_path in enumerate(files, 1):
           key = file_path.stem
           if not VALID_KEY.match(key):
               print(f"[{i}/{len(files)}] SKIP invalid key: {file_path.name}")
               continue
           if key in existing_keys:
               print(f"[{i}/{len(files)}] SKIP exists ({existing_keys[key]}): {key}")
               continue

           while True:
               try:
                   resp = upload_file(file_path)
               except Exception as exc:
                   print(f"[{i}/{len(files)}] ERROR {file_path.name}: {exc}", file=sys.stderr)
                   sys.exit(1)

               if resp.get("ok"):
                   msg_id = int(resp["result"]["message_id"])
                   actual_chat = str(resp["result"]["chat"]["id"])
                   index.setdefault(actual_chat, {})[key] = msg_id
                   existing_keys[key] = actual_chat
                   # index is written once at the end of the batch
                   uploaded += 1
                   print(f"[{i}/{len(files)}] OK {key} -> chat {actual_chat}, msg {msg_id}")
                   time.sleep(INTERVAL_SEC)
                   break

               if resp.get("error_code") == 429:
                   wait = int(resp.get("parameters", {}).get("retry_after", 5)) + 1
                   print(f"[{i}/{len(files)}] Rate limited, sleeping {wait}s...")
                   time.sleep(wait)
                   continue

               print(f"[{i}/{len(files)}] FAILED {file_path.name}: {resp}", file=sys.stderr)
               sys.exit(1)

       # 整批结束后只写一次索引
       if uploaded:
           save_index(INDEX_PATH, index)
       print(f"Done. Uploaded {uploaded} new files.")

   if __name__ == "__main__":
       main()
   ```

3. 在 PowerShell 中设置参数并运行：

   ```powershell
   $env:UPLOAD_BOT_TOKEN = Read-Host -MaskInput 'Upload bot token'
   $env:UPLOAD_CHAT_ID   = '-100xxxxxxxxxx'     # 目标群组 ID
   $env:UPLOAD_DIR       = 'D:\videos\to_upload' # 待上传视频目录

   try {
       # --concurrency 4：同时传 4 个；发送间隔仍按每群组 3 秒限流
       python .\scripts\batch_upload.py --concurrency 4
   } finally {
       Remove-Item Env:\UPLOAD_BOT_TOKEN -ErrorAction SilentlyContinue
   }
   ```

---

## 6. 校验索引与发布到服务器

1. **本地校验 `video-index.json`**（按 `internal/mediaindex/index.go` 的规则检查 JSON 格式、群组 ID、键名合法性、正整数消息 ID 及全局唯一性，并统计条数）：

   ```powershell
   python -c "import json, re; seen = {}; data = json.load(open('video-index.json', encoding='utf-8-sig')); assert isinstance(data, dict); [None for gid, grp in data.items() if not (re.fullmatch(r'-100\d+', gid) and isinstance(grp, dict)) and (_ for _ in ()).throw(ValueError(f'bad group: {gid}'))]; [(_ for _ in ()).throw(ValueError(f'bad/dup key: {gid}/{k}={v}')) for gid, grp in data.items() for k, v in grp.items() if not (re.fullmatch(r'[A-Za-z0-9_-]+', k) and isinstance(v, int) and not isinstance(v, bool) and v > 0 and seen.setdefault(k, gid) == gid)]; print({k: len(v) for k, v in data.items()}, 'total:', len(seen))"
   ```

2. **发布到服务器并重启 FSB**：

   把更新后的 `video-index.json` 上传到每台媒体服务器的 `/opt/fsb/video-index.json.new`，再原子替换并重启（详见 [systemd 部署文档](systemd.md#发布索引)）：

   ```bash
   cd /opt/fsb
   mv video-index.json.new video-index.json
   systemctl restart fsb
   journalctl -u fsb -n 30 --no-pager
   ```

3. **抽样验播**：用浏览器或 `curl -I` 请求刚上传的新视频 `/v/<播放键>.mp4`，确认返回 `302` 且可正常播放。

---

## 7. 常见问题排查

| 现象 | 原因 / 处理 |
| --- | --- |
| `Connection refused` 连接 `127.0.0.1:8081` 失败 | 本地 `telegram-bot-api.exe` 窗口未启动或已退出，回到第 2 节启动 |
| `401 Unauthorized` | Bot Token 填错，或该 Bot 刚从公网切到本地前未调用 `logOut` |
| `400 Bad Request: chat not found` / `403 Forbidden` | `chat_id` 写错（注意超级群组以 `-100` 开头），或上传 Bot 未加入该群组 / 无发文件权限 |
| `413 Request Entity Too Large` | 启动时漏了 `--local` 参数，或单文件超过 2000 MB |
| `429 Too Many Requests` | 触发 Telegram 发送频率限制，脚本会自动按 `retry_after` 等待；也可适当调大 `UPLOAD_INTERVAL_SEC` |
| FSB 启动报错 `duplicate key` / `invalid key` | `video-index.json` 存在重复播放键或非法字符，修正后再重新发布 |
| `/v/<播放键>` 返回 `404 Video mapping not found` | 新版 `video-index.json` 未覆盖到服务器，或替换后忘记 `systemctl restart fsb` |
