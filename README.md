# 好看视频 · Go 重构版

本项目是原「好看视频」本地影视应用的 Go 重构实现，**不再使用 Electron**。桌面端在 macOS 上使用系统自带的 WKWebView 原生窗口，在 Windows 上使用自有原生窗口内嵌 WebView2，其他平台使用系统浏览器；后端 HTTP 服务、站源调度、媒体代理、兼容转码、手机观看和历史记录全部由 Go 实现。

## 运行要求

| 组件 | 用途 | 是否必需 |
| --- | --- | --- |
| Go 1.25+ | 构建（仓库内 `.tools/go` 为本地工具链） | 构建时需要 |
| Node.js 18+ | 运行 JS／ESM／drpy 站源 | 使用 JS 源时 |
| Python 3.11+ | 运行 Python 站源 | 使用 Python 源时 |
| FFmpeg／FFprobe | H.264／HEVC 兼容转码、时长探测 | 可选 |

Go 本体、阵地、历史、TVBox 配置解析、订阅、手机观看认证都不依赖 Python 或 Node。

> 安装包（macOS／Windows）已内置 Node.js 与 Python 运行时，Python 环境默认包含 `base`（站源基类）、`pyquery`、`requests`、`bs4`、`lxml`、`Crypto`、`certifi` 等常用模块。上表的外部运行要求仅针对源码运行。

## 快速开始

```sh
# 网页模式（浏览器打开 http://127.0.0.1:8765）
./start_web.sh

# 桌面模式（macOS 原生窗口，非 Electron）
./start_desktop.sh
```

或直接使用 Go：

```sh
.tools/go/bin/go run ./cmd/yingshi
.tools/go/bin/go run ./cmd/yingshi desktop
```

可选环境变量：

| 变量 | 用途 |
| --- | --- |
| `TVBOX_PORT` | 本机服务端口，默认 `8765`；`0` 表示随机端口 |
| `TVBOX_DATA_DIR` | 配置、数据库和缓存根目录 |
| `YINGSHI_RESOURCE_ROOT` | 前端与 `js_host.mjs` 所在目录 |
| `YINGSHI_PYTHON` | 运行 Python 站源使用的解释器 |
| `TVBOX_NODE_EXECUTABLE` | 运行 JS 站源使用的 Node.js |

数据默认位置：安装版为 `~/Library/Application Support/YingShi/`，源码运行为项目根目录或 `TVBOX_DATA_DIR`。

## 添加 JavaScript 站源

在「源管理 → 添加源」选择「JavaScript 站源」和「ESM Spider / CatPaw」，填写名称、唯一标识和本地脚本完整路径或 HTTP(S) 直链。只加载可信脚本，站源会以当前用户权限执行。

宿主自动识别 Spider 和导出 `{ meta, api }` 的 CatPaw 脚本。后者可通过 `fastify.post` 注册 `/init`、`/home`、`/category`、`/search`、`/detail` 和 `/play`，无需单独启动服务。同一线路返回多组名称和地址时，默认播放第一个 HTTP(S) 地址。

本地和远程 ESM 站源可以直接导入 `cheerio`、`@catpaw/pan` 和 `axios`，无需运行 npm 或修改脚本。宿主优先加载站源自己安装的依赖，缺少时使用随应用提供的版本。源码运行建议使用 Node.js 22，安装包已内置。

CatPaw 站源可通过 `fastify.get` 注册 `/proxy/...` 和 `/media/...` 播放路由。播放时代理只监听本机回环地址。需要指定站点地址或登录网盘时，在「扩展配置」中填写对应站源使用的 JSON 对象。例如，「指南」读取 `{"4kzn":{"url":"https://example.org"}}` 中的地址。只向可信站源提供账号信息，站源写入的临时会话数据随进程退出而清除。

## 浏览、播放与下载

- 首页显示频道和精选影片。只有打开「观看历史」时才读取记录，可续播、单条删除或确认清空历史。清空不会删除视频文件或收藏。
- 全站搜索按结果返回的先后顺序显示影片，首批出来就能点开。可按站源筛选，慢站源返回时会在已有结果后面追加。换关键词时自动取消上一轮搜索。
- 浏览片库时按 `⌘K`、`Ctrl+K` 或 `/` 可快速定位搜索框。分类页最多在内存中保留最近 6 页，60 秒后过期。点击「刷新」可立即重新加载。
- 桌面版点「本地播放」直接选文件，也可在「链接播放」里打开本地文件、粘贴完整路径、`file:///` 地址或 HTTP(S) 视频网址。支持 TS、M2TS、MP4、MKV、MOV 等本地格式，由内置 VLC 直接读取。本地播放记录仅在桌面端展示。
- 点开影片后可选线路与集数，或直接播放第一集。每次打开应用默认「原始比例」，保留完整画面。当窗口比例不同，选择「铺满画面」可按比例居中裁剪。视频里已编码的黑边可能仍会保留。
- 剧集播完后自动播放当前线路的下一集，最后一集播完即停。设置跳过片尾后会提前切集，关闭跳过仍可自动连播。
- 播放时点击「画中画」可在置顶小窗中观看。VLC 小窗可拖动和调整大小，单击画面可暂停或继续。底部显示当前时间和总时长，点击或拖动进度条可跳转，拖动时预览时间，松手后生效。没有总时长的直播无法拖动。关闭小窗或点「返回主窗口」可回到原处，自动连播时沿用小窗。系统播放器和浏览器使用设备提供的画中画功能，进度条是否显示由系统决定。
- 在 macOS 上，点击主窗口左上角的红色关闭按钮会隐藏主窗口并停止普通播放，释放解码和缓冲内存。画中画和下载继续运行。点击 Dock 中的「好看视频」图标可恢复主窗口，右键点击该图标并选择「退出」可结束应用。
- 系统播放器上方和 VLC 控制栏均可选择 0.5× 至 3× 倍速。倍速保存在本机，切集时沿用。
- 在「系统设置」中可将视频缓冲调到 1–5 倍，默认 1 倍。音轨和声道可在「播放设置」中选择，具体选项取决于视频和播放器。
- 播放时选择另一条线路，如果能匹配当前集数和语言标记，可点「接着播放」沿用进度。HLS 点播分片持续返回 HTTP 404 并阻塞播放时，应用会尝试同一站源内的匹配线路。不同剪辑版本的时间点可能有偏差。
- 本机播放时点击「下载本集」，文件保存在用户目录下的 `Downloads/好看视频/`。遇到 HTTP 502 等临时错误时会自动重试。正常退出时会保存未完成任务，重新打开后可在「下载管理」点击「继续下载」。支持按字节续传的直链从已写入的位置继续，HLS 从未完成的分片继续。取消或放弃任务会删除临时文件。
- 下载管理支持「暂停」和「继续下载」，会根据近期进度估算速度和剩余时间。HLS 按每秒完成的分片数计算，直链按每秒完成的字节数计算。
- HLS 分片并发下载，完成后按播放顺序写入。至少 8 MiB 的直链在站源支持字节范围且提供文件版本标识时并发分块。每个任务默认 4 路，可在系统设置中调整为 1–16 路，所有任务合计最多 16 路。
- 下载支持 MP4 等直链、未加密 HLS 点播，以及通过播放清单提供标准 AES-128 密钥的 HLS 点播。TS 分片保存为 `.ts`，带初始化分片的 fMP4 保存为 `.mp4`。DRM、SAMPLE-AES、直播、独立音轨、DASH 和网页嵌入播放器暂不支持下载。只下载有权保存的内容。

## 测试

见 [并发搜索、首帧性能与回归记录](PLAYBACK_TESTS.md)。

## 构建安装包

干净环境需要 Go 1.25+、带 pip 的 Python 3、curl 和 shasum。打包前用 `installer/prepare-runtime.sh` 下载并校验目标架构的 Node.js、Python 和 VLC，同时安装对应的 Python 依赖。已有对应运行时和依赖缓存时，可以直接执行打包脚本。

JS 依赖随仓库提供，普通构建可直接复制。需要重新生成时，在项目根目录执行 `npm ci --prefix installer/js --ignore-scripts` 和 `npm run --prefix installer/js build`。生成脚本校验 [CatPawOpen 固定版本](https://github.com/woleigedouer/CatPawOpen/tree/4dc2381be551fd44065856237484433856e68b95) 的 `dist/index.js`，从其模块注册表提取所需依赖并保留上游许可声明，输出到 `js_runtime/vendor/catpaw.cjs`。应用运行时不会下载模块或启动 CatPawOpen 服务。

### macOS 苹果芯片与 Intel

```sh
# Apple 芯片
./installer/prepare-runtime.sh macos-arm64
./build_macos.sh arm64

# Intel
./installer/prepare-runtime.sh macos-x64
./build_macos.sh x64
```

安装镜像为 `dist/好看视频-<版本>-macos-arm64.dmg` 或 `dist/好看视频-<版本>-macos-x64.dmg`，附 SHA-256 校验文件。应用采用 ad-hoc 签名。

### Windows x64

可在安装了 NSIS 和 unzip 的 macOS 或 Linux 上交叉构建。

```sh
./installer/prepare-runtime.sh windows-x64
./build_windows.sh
```

安装包为 `dist/好看视频-<版本>-Windows-x64-Setup.exe`，附 SHA-256 校验文件。

### GitHub Release

把包含 [发布工作流](.github/workflows/release.yml) 的提交推送到 GitHub，再为该提交创建并推送形如 `v1.0.8` 的版本 tag。

```sh
git tag -a v1.0.8 -m 'Release v1.0.8'
git push origin v1.0.8
```

tag 决定安装包文件名、安装程序版本、macOS 应用版本和应用设置中显示的版本。Actions 构建 Windows x64、macOS arm64 和 macOS x64，校验 DMG，并在 Windows runner 上静默安装 EXE、检查内置运行时。所有任务通过后，三个安装包、各自的 SHA-256 文件和一份 [version.json](https://github.com/zyzyzy523/yingshi/releases/latest/download/version.json) 会上传到同名 GitHub Release。Linux 通过浏览器运行，当前发布矩阵覆盖原生桌面版本。

如果构建失败后修复了工作流，可以在 GitHub 的「Actions → Build release installers → Run workflow」中选择 `main`，填入已有标签（如 `v1.0.16`）。工作流会使用该标签的源码重建三个平台的安装包，保留原标签。成功后会更新同名 Release 的附件。

若 Apple 芯片运行器无法分配，而 Windows 和 Intel Mac 已构建成功，可先用同一标签的源码在本机制作并验证 Apple 芯片版 DMG，将它及 SHA-256 文件以 `YingShi-<版本>-macos-arm64.dmg` 和对应 `.sha256` 名称上传到该标签的草稿 Release。然后运行「Recover release installers」，填写标签和原构建任务的运行 ID。恢复流程会重新安装测试 Windows 产物、核对原构建提交与标签、校验三个安装包，生成 `version.json` 后公开 Release。

### 同步应用更新

桌面版启动时和点击「系统设置 → 检查更新」时会读取 [原更新地址](https://boxtest.s3.bitiful.net/dist/version.json)，按本机平台比较版本号。发现新版后，用户可以点击「更新到最新版」。应用会核对安装包的大小和 SHA-256，校验通过后打开安装包并退出。

Windows 下载安装包时会读取当前系统代理设置。连接失败后会自动重试一次，仍无法连接时可点「复制下载链接」，在浏览器中手动下载。提示中的域名是连接失败的位置，可能是 GitHub 跳转后的下载服务器。

发布后，从 GitHub Release 下载 `version.json`，可填写顶层 `notes` 作为更新说明，再上传到原更新地址。工作流不会自动改动自己的服务器。文件中 `platforms` 下的 `macos-arm64`、`macos-x64` 和 `windows-x64` 分别包含版本号、该版本安装包的固定下载地址、字节数和安装包本身的 SHA-256。若改用自有镜像，只替换对应的 `url`，并确保镜像文件与原包完全一致。

### 播放架构

Windows 版本的播放架构：

- 桌面窗口由 Go 直接创建（Win32 + WebView2），不再拉起 Edge 浏览器窗口；界面引擎为系统 WebView2 运行时（Windows 10／11 通常已自带）。
- **优先使用内置 libVLC 播放器**：安装包内捆绑 VLC 运行库，视频画面按比例内嵌在应用窗口的原生视频层中播放（空格暂停、左右键跳转 10 秒、F／回车全屏、Esc 退出全屏）。
- VLC 不可用或启动失败时，回退到 WebView2 内置解码：**Media Foundation** 解码 + **D3D11** 渲染，**不捆绑 FFmpeg**。
- 「好看视频（D3D11 兼容渲染）」快捷方式使用 `--software-render`：WebView2 回退路径使用 D3D11 WARP 软件光栅化，libVLC 路径使用软件解码（`--avcodec-hw=none`）。
- 站源所需的 Node.js 与 Python 运行时已内置，无需用户安装。

macOS 版本的播放架构：

- 在线和本地视频均优先使用内置 libVLC。在线播放失败时尝试系统 WKWebView 播放。
- 系统播放器支持 HEVC 媒体源扩展时，使用 HLS.js 渐进式处理分片并交给系统解码。其他 HLS 线路使用系统原生 HLS。

安装包可在 macOS 上交叉构建，但 Windows 专用行为（WebView2 窗口、内嵌 libVLC、全屏切换）需要在 Windows 上实机验证。

DMG 未做 Apple 公证。首次打开如提示「无法验证开发者」，请在 Finder 中右键应用选择「打开」，或执行：

```sh
xattr -cr "/Applications/好看视频.app"
```

## 源码结构

| 路径 | 职责 |
| --- | --- |
| `cmd/yingshi/` | 程序入口：HTTP 服务、桌面模式、`drpy-http` 桥接子命令 |
| `internal/apppaths/` | 资源目录与用户数据目录 |
| `internal/appconfig/` | 站源配置、脚本缓存、订阅状态 |
| `internal/tvbox/` | TVBox 订阅文档、XML／type-4 接口、本机代理解码 |
| `internal/source/` | Python／JS／JSON API 站源实例与进程管理 |
| `internal/playback/` | 媒体登记、解析接口、播放地址解析 |
| `internal/media/` | DASH 清单与封面地址处理 |
| `internal/history/` | SQLite 历史、收藏、搜索记录、片头片尾 |
| `internal/lan/` | 手机观看监听、密码、扫码配对、会话 |
| `internal/transcode/` | FFmpeg 兼容转码与 HLS 点播窗口 |
| `internal/server/` | HTTP 路由、静态资源、搜索流、媒体代理 |
| `internal/desktop/` | macOS WKWebView 原生窗口（cgo） |
| `internal/drpy/` | drpy 同步 HTTP 桥接 |
| `web/` | 桌面与移动端界面、播放适配和下载管理 |
| `js_host.mjs`、`js_runtime/` | ESM／CatPaw／drpy 站源宿主和请求适配 |

## 与 Python 版本的兼容性

- 配置格式、`web_sources.json`、`source_subscription.json`、`network_settings.json` 与 SQLite 数据库结构保持一致。
- 历史记录、收藏和播放设置的标识哈希与 Python 实现完全一致（见 `internal/history/history_test.go`）。
- Python 站源和 JS 站源仍通过外部解释器运行，这与其他语言实现无法内嵌解释器无关；其余功能不依赖 Python。
- 原 Python／Electron 工程保留在 `../yingshi` 作为备份。
