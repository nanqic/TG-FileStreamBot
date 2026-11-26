# Windows 本地 Telegram Bot API

本地 Bot API 用来把文件上传到 Telegram 群组。项目根目录下的 `telegram-bot-api/` 存放 Windows 程序、依赖 DLL、会话状态和临时文件。这个目录已被 Git 和 Docker 构建忽略，重新克隆仓库后需要单独准备。

## 重新克隆后获取程序

- **已有可用的 Windows 程序**。把 `telegram-bot-api.exe` 和它随附的 DLL 一起复制到新克隆项目根目录下的 `telegram-bot-api/`。同一台机器仅移动现有目录时，可以一起保留其中的 Bot API 会话数据。
- **全新安装**。上游 GitHub Releases 页面未提供官方 Windows 可执行文件。按官方 Windows 指南安装带 C++ 工具的 Visual Studio、CMake 和 Git，再下载并编译源码。 [官方 Windows 构建指南](https://tdlib.github.io/telegram-bot-api/build.html?os=Windows) · [上游 Releases](https://github.com/tdlib/telegram-bot-api/releases)

下面是 Windows x64 的构建命令。在 `TG-FileStreamBot` 仓库根目录打开 PowerShell 7 运行。源码构建目录放在仓库之外。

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

## 启动本地服务

启动需要在 [Telegram API 开发平台](https://my.telegram.org/apps) 获取的 `api_id` 和 `api_hash`。上传请求另需 BotFather 签发的 Bot Token。上传 Bot 需要有目标群组的发文件权限。 [上游运行说明](https://github.com/tdlib/telegram-bot-api#usage)

在仓库根目录打开 PowerShell 7，运行以下命令。端口 `8081` 只监听本机，临时文件也放在 Git 忽略的目录里。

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

启动后保持窗口打开，按 `Ctrl+C` 可停止。若该上传 Bot 正从 Telegram 公网 Bot API 切换到本地实例，按上游说明先向原公网接口调用一次 `logOut`，再切换上传工具的 API 基地址。 [切换到本地 Bot API](https://github.com/tdlib/telegram-bot-api#moving-a-bot-to-a-local-server)

## 验证与上传

另开一个 PowerShell 7 窗口，用 `getMe` 验证本地服务和上传 Bot。

```powershell
$botToken = Read-Host -MaskInput 'Upload bot token'
$botApi = "http://127.0.0.1:8081/bot$botToken"
(Invoke-RestMethod -Method Post -Uri "$botApi/getMe").ok
```

返回 `True` 后，把现有上传工具的 API 基地址设为 `http://127.0.0.1:8081`。本地模式支持通过 `sendDocument` 上传最多 2000 MB 的单个文件。上传成功后，在 `video-index.json` 中找到 `result.chat.id` 对应的群组，在该组下添加播放键，值填 `result.message_id`。索引发布和 FSB 重启见 [部署文档](systemd.md)。 [本地 Bot API 能力](https://core.telegram.org/bots/api#using-a-local-bot-api-server) · [sendDocument](https://core.telegram.org/bots/api#senddocument)
