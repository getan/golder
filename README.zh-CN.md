# golder

> **点 Star 领 Command Code GOAT 体验 Key：** 给 [Golder 的 GitHub 仓库](https://github.com/getan/golder) 点 Star，然后把 Star 截图和你自己使用 Golder 工作的截图一起发到 [getanhkhappy@163.com](mailto:getanhkhappy@163.com)，并注明 GitHub 用户名和一句你用它做了什么或测试了什么。
>
> 审核通过后，我会回信赠送一个 Command Code GOAT 体验 Key。限 50 个审核通过名额；人工审核，不保证通过。Key 使用共享额度，仅用于体验 Golder；个人开发不易，无法保证重度使用的体验。与 Command Code 官方无关。

[English](README.md) | **简体中文** | [官网](https://golder-cli.pages.dev/) | [插件生态](https://github.com/getan/golder-extras)

[![CI](https://github.com/getan/golder/actions/workflows/ci.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/ci.yml)
[![Build](https://github.com/getan/golder/actions/workflows/build.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/build.yml)
[![Release](https://github.com/getan/golder/actions/workflows/release.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/release.yml)

Golder 是用 Go 编写的开源 AI 编码助手。下面只讲其他编码 agent 通常没有一起提供的东西：原生桌面工作台与原生 Android App、agent / shell / 浏览器同屏的终端工作区、当前会话内的 Swarm 协作，以及能直接接入的应用插件生态。常规的文件编辑、Shell、会话、Provider 切换、审批、OS 沙箱与凭据脱敏都在内建，完整清单见 `golder --help`。

- 官网（截图、演示、安装包）：<https://golder-cli.pages.dev/>
- 插件生态与额外应用：[`golder-extras`](https://github.com/getan/golder-extras)

## 四步上手：最常见的使用方式

macOS / Linux 最短路径。桌面 App、Windows、Homebrew、源码构建和完整依赖见[安装](#安装)。

### 1. 安装 Ghostty

Ghostty 是终端模拟器。从 Ghostty 官网下载安装：<https://ghostty.org/download/>。macOS 也可以用 Homebrew：

```bash
brew install --cask ghostty
```

Linux 用发行版软件包安装，或按官网下载页的说明安装。

### 2. 安装 golder

打开 Ghostty 终端，运行下面的安装命令：

```bash
curl -fsSL https://golder-cli.pages.dev/install.sh | sh
```

### 3. 配置模型 Key

任选一个 provider。

**OpenCode Go（默认网关）。** 只需要一个 Key：

```bash
# macOS（zsh）
echo 'export OPENCODE_API_KEY="<your-key>"' >> ~/.zshrc
source ~/.zshrc

# Linux（bash）
echo 'export OPENCODE_API_KEY="<your-key>"' >> ~/.bashrc
source ~/.bashrc
```

Linux 上如果使用 zsh，把 `~/.bashrc` 换成 `~/.zshrc`。不需要改配置文件。

**DashScope（通义千问）。** 用同样的 macOS / Linux 命令设置 Key，只换变量名：

```bash
# macOS（zsh）
echo 'export DASHSCOPE_API_KEY="<your-key>"' >> ~/.zshrc
source ~/.zshrc

# Linux（bash）
echo 'export DASHSCOPE_API_KEY="<your-key>"' >> ~/.bashrc
source ~/.bashrc
```

然后把 DashScope 设为默认 provider，写入 `~/.golder/config.toml`：

```toml
provider = "dashscope"
model = "qwen3.7-plus"
```

也可以在运行 `golder` 后用 `/provider dashscope` 切换、用 `/model qwen3.7-plus` 选模型；`/provider default dashscope` 会把它设为新会话的默认网关。

### 4. 进入项目并打开 workspace

```bash
cd ~/src/my-project
golder workspace
```

`Ctrl+b d` 脱离客户端；再次在项目目录运行 `golder workspace` 即可接回。每个命名会话都有自己的 daemon 和 pane。

## 扩展、应用与插件生态

<table>
  <tr>
    <td width="100%" valign="top">
      <img src="docs/assets/golder-workspace-masked.png" width="100%" alt="四个 golder-extras 应用并排运行在同一个 golder workspace：X 推荐流、网易云音乐、雪球和哔哩哔哩">
    </td>
  </tr>
  <tr>
    <td><sub><b>插件生态实景</b><br>X 推荐流、网易云音乐、雪球与哔哩哔哩作为普通 MCP 来源，并排跑在同一个 <code>golder workspace</code>。</sub></td>
  </tr>
</table>

**第一方 helper**（MCP stdio 可执行程序，随 Golder 校验并发布）：

| Helper | 能力 |
|---|---|
| [`golder-lark`](extension/plugins/lark/README.md) | 飞书/Lark 文档、聊天、表格、Base 与 Meegle 项目需求/任务，封装官方 `lark-cli` 与 `meegle` CLI。见 [Lark MCP 配置](docs/lark-mcp-setup.md)。 |
| [`golder-docx`](extension/plugins/docx/README.md) | 在当前工作区内读取、创建和编辑 `.docx` 文件，路径受限、输出原子化。 |

**第三方应用**都在 [`golder-extras`](https://github.com/getan/golder-extras)。每个程序首先是一个正常的终端应用（自带 daemon、TUI 和 MCP adapter），用 `<app> connect` 即可作为普通 MCP 来源注册进 Golder；来源信任和审批照常生效。`golder-extras` 里的程序不随 Golder 发布、不在第一方扩展列表里，也不会被 Golder 自动安装。

| 应用 | 是什么 |
|---|---|
| [`golder-bili`](https://github.com/getan/golder-extras/tree/main/bilibili) | 终端哔哩哔哩查看器：热门、搜索、终端内播放 |
| [`golder-netease`](https://github.com/getan/golder-extras/tree/main/netease) | 网易云音乐播放器：我喜欢的音乐、漫游、搜索、歌单与播放队列 |
| [`golder-telegram`](https://github.com/getan/golder-extras/tree/main/telegram) | Telegram 客户端：聊天、联系人、搜索、图片/语音/文件，发送需审批 |
| [`golder-weibo`](https://github.com/getan/golder-extras/tree/main/weibo) | 微博阅读器：首页推荐、热搜，游客会话或扫码登录 |
| [`golder-xueqiu`](https://github.com/getan/golder-extras/tree/main/xueqiu) | 雪球客户端：行情、信息流与扫码登录 |

更多扩展说明：[扩展指南](docs/extensions-usage.md) 与 [第一方扩展包](extension/plugins/README.md)。

## 产品展示

<table>
  <tr>
    <td width="33%" valign="top">
      <a href="https://golder-cli.pages.dev/?utm_source=github&utm_medium=readme#demo"><img src="docs/assets/browser-backend-preview.gif" width="100%" alt="golder workspace 真实会话：agent、后端 shell 和浏览器并排工作"></a>
    </td>
    <td width="33%" valign="top">
      <img src="docs/assets/golder-gui.png" width="100%" alt="Golder GUI：项目与会话导航、Agent 对话以及架构图预览">
    </td>
    <td width="33%" valign="top" align="center">
      <img src="docs/assets/golder-android.png" width="60%" alt="Golder Android 主会话：Android 构建结果、Install APK 操作和上下文占用">
    </td>
  </tr>
  <tr>
    <td><sub><b>TUI 工作区</b><br>agent、后端 shell 和浏览器在同一终端工作区。 <a href="https://golder-cli.pages.dev/?utm_source=github&utm_medium=readme#demo">观看完整录屏</a>。</sub></td>
    <td><sub><b>桌面 GUI</b><br>项目与会话导航、Agent 对话和应用内 SVG 预览。</sub></td>
    <td><sub><b>Android</b><br>GitHub Actions 构建结果、宿主 <b>Install APK</b> 操作和实时上下文占用。</sub></td>
  </tr>
</table>

## 与其他 agent 不同的地方

- **原生桌面工作台，不是终端套壳。** Golder GUI 把项目、会话、流式对话、diff 卡片、审批、文件与变更视图、浏览器界面和可选终端放进同一个应用，并支持在用户选定的桌面窗口上执行 **Computer Use**。详见 [GUI 使用说明](gui/README.md)。
- **原生 Android App。** Kotlin/Compose 通过 JNI 在 App 进程内运行共享 Go Agent：项目、文件与 Git、会话和审批都在手机上，并增加 Keystore 凭据、后台保活、结构化 Git、GitHub Actions APK 构建/下载、**Install APK** 操作和 `android_use` 应用控制。详见 [Android JNI](docs/android-jni.md) 与 [AndroidUse](docs/android-use.md)。
- **agent / shell / 浏览器同屏的终端工作区。** `golder workspace` 一个面板里跑 agent、shell 和浏览器，焦点即输入，支持预设（`debug-fullstack`、`data-analysis`、`review`）和 `snapshot` 把多 pane 上下文一次交给模型；`Ctrl+b d` 脱离后 daemon 继续运行，命名会话各有独立 daemon。在 [tuios](https://github.com/Gaurav-Gosain/tuios) / [herdr](https://github.com/herdrdev/herdr) 里也可以通过 `golder host-compat install` 上报状态到 rail/Inbox。
- **会话内 Swarm。** 在终端界面输入 `/swarm`，让当前 agent 拆分并派发独立工作。协调者与 worker 共享项目目录，紧凑状态条与独立视图展示进度和评审状态。
- **扩展与开箱即用的应用生态。** `/extensions` 统一管理声明式 CLI 工具、MCP 服务、旧 RPC 插件与 Skills，仍走同一审批门。第一方 helper 覆盖飞书/Lark + Meegle 与 Word 文档；第三方 [`golder-extras`](https://github.com/getan/golder-extras) 提供 Telegram、网易云音乐、哔哩哔哩、微博和雪球客户端。

## Swarm 协作

<video controls playsinline preload="metadata" poster="https://raw.githubusercontent.com/getan/golder/master/docs/assets/swarm-demo-poster.jpg" width="100%">
  <source src="https://raw.githubusercontent.com/getan/golder/master/docs/assets/swarm-demo.mp4" type="video/mp4">
  <source src="https://raw.githubusercontent.com/getan/golder/master/docs/assets/swarm-demo.webm" type="video/webm">
  你的浏览器不支持视频播放，请 <a href="https://raw.githubusercontent.com/getan/golder/master/docs/assets/swarm-demo.mp4">打开 Swarm 演示视频</a>。
</video>

<sub>短录屏：开启 `/swarm`、派发真实 `tester` worker、查看 worker 树并确认评审。<a href="https://golder-cli.pages.dev/#swarm">在站点观看</a> · <a href="docs/assets/swarm-demo.mp4">MP4</a>。</sub>

启动 `golder`，输入 `/swarm` 开启协作，然后直接让当前 agent 派发可独立完成的工作。再次输入 `/swarm` 或按 F7 打开 worker 树；按 Esc、Ctrl+C 或 F7 返回对话，不会中断任务。方向键选择 worker，`a`（通过）或 `x`（拒绝）需再次确认才会记录评审结果。

worker 通过私有控制通道继承当前会话的 Provider、模型、端点和有效凭据。多个 worker 共享项目目录，应明确划分文件范围并检查结果：并发写入**不保证无冲突**。任务评审不等于运行时工具审批；无人值守的 worker 遇到必须由人决定的操作会停止等待处理。Swarm 目前提供终端界面，关闭视图不会停止 worker；生命周期和安全边界详见 [Swarm 指南](docs/swarm.md)。

## 安装

### 桌面应用

从 [Releases](https://github.com/getan/golder/releases) 下载 **Golder GUI**：macOS Apple Silicon `.dmg`、Windows 安装程序或 Linux 软件包/压缩包。新的官方 GUI 版本不再提供 macOS Intel 构建；独立 CLI 仍支持 macOS Intel。GUI 与 CLI 分开安装。macOS GUI 使用 Developer ID 签名并经过 Apple 公证，首次打开时仍可能要求确认。详见 [GUI 发布说明](docs/gui-packaging.md)。

### CLI

```bash
curl -fsSL https://golder-cli.pages.dev/install.sh | sh
# 或
brew install getan/tap/golder
```

**macOS / Linux 推荐一键脚本**：无需 Node/Python，缺失时安装 ripgrep，Linux 上检查 bubblewrap。**Windows 不能运行这个脚本**：从 Releases 下载 CLI `.zip` 解压并把 `golder.exe` 放进 `PATH`，或直接用桌面版安装包（已内置 ripgrep）。镜像与 sha256 校验见 [install.sh](install.sh)。从源码构建需要 Go 1.27+：

```bash
git clone https://github.com/getan/golder.git && cd golder
go build ./cmd/golder
```

### 依赖

| 依赖 | 用途 | 说明 |
|---|---|---|
| ripgrep（`rg`） | `grep`、代码与文件搜索 | 软依赖；脚本在缺失时安装；Windows GUI 已内置 |
| bubblewrap（`bwrap`） | Linux 默认沙箱 | Linux 硬依赖，由脚本安装；macOS 使用内置 `sandbox-exec` |
| Git | 改动面板、diff 与项目状态 | 自行安装；Windows 首选 Git Bash |
| Chromium / Chrome | 浏览器工具与 browser pane | 可选；驱动已安装的浏览器，不会自动下载 |

桌面版里打开 **Settings → About → Dependencies** 可查看本机实际状态。

## 快速开始：golder workspace

```bash
golder workspace                         # 打开全局 default；没有运行则启动
golder workspace -s coding               # 打开另一套命名会话
golder workspace new trading -C ~/trade  # 严格新建，名字已存在就报错
golder workspace attach coding          # 只连接正在运行的会话，不创建
golder workspace list                    # 全局列表，与当前目录无关
golder workspace status coding
golder workspace stop coding            # 结束这套 daemon 和所有 pane，保留记录
golder workspace rm coding              # 删除已停止会话的记录和默认状态目录
golder workspace --shell                 # 启动时首个 pane 改为 shell
```

- `Ctrl+b c` 新开 shell pane；`Ctrl+b d` 只断开客户端，daemon 和 pane 继续运行，再次 `golder workspace` 会 attach 回同一个 daemon。`--headless` 只启动 daemon，不 attach 客户端。
- 名字选会话，目录只决定进程从哪里启动；每个命名会话的 daemon、配置、状态和日志都在 `$GOLDER_HOME/workspace/sessions/<name>/`。详见 [命名会话与兼容规则](docs/workspace-sessions.md)。
- macOS / Linux 上不必另装 `tuios` 或 `kitty-browse`；浏览器仍需本机 Chromium 和支持相应图形协议的终端。
- 已有 tuios / herdr / tmux / zellij / screen 时，直接在它的 pane/window 里跑单 agent 的 `golder`，不必再套 workspace（默认拒绝嵌套，除非显式 `--nested`）。

## 配置

| 用途 | 环境变量 |
|---|---|
| 默认网关（`opencode-go`） | `OPENCODE_API_KEY` |
| Zen 网关（`opencode-zen`） | `OPENCODE_ZEN_API_KEY` |
| 联网搜索（自动顺序 Tavily > Exa > DuckDuckGo） | `TAVILY_API_KEY` / `EXA_API_KEY` |
| 其他网关 | `<PROVIDER>_API_KEY`，如 `DEEPSEEK_API_KEY`、`XAI_API_KEY` |
| 各选中路由共用的代理地址 | `GOLDER_PROXY`（或 `/proxy`） |

全局配置在 `~/.golder/config.toml`（键名与 CLI flag 对应，示例见 [config.toml.example](config.toml.example)）：

```toml
provider = "opencode-go"
model = "deepseek-v4.1-flash"
thinking_level = "max"
```

- `/provider` 切换网关，`/provider default <名称>` 设为新会话默认，`/model` 选择模型与推理档位（按 provider+model 保存在 `[thinking_defaults]`）。也可指向任意 OpenAI 兼容端点或本地 Ollama。
- `/proxy` 独立选择 provider，并用 `browser on` 控制 Chromium pane；未选中的 provider 和浏览器路由直连。对 `webfetch` 和 `websearch`，`/proxy web on` 使用共用代理地址，`/proxy web off` 强制直连，`/proxy web env` 恢复 Go 默认环境变量路由（`HTTP_PROXY`、`HTTPS_PROXY`、`NO_PROXY`）。旧配置未设置 web 时默认为 `env`。网页工具与 provider 的修改在下次请求生效，浏览器修改在下次启动生效；选中的网页代理不可用时不会回退直连。
- 走默认网关时只有 `muse-spark-*` 和 `grok-*` 需要美国出口 IP，其他模型直连；Muse Contributor 模型还需在 OpenCode 工作台的 Go 页面打开“允许使用数据改进模型”开关。
- 环境变量优先于配置文件（`GOLDER_MODEL`、`GOLDER_PROVIDER`、`GOLDER_THINKING_LEVEL`、`GOLDER_PERMISSIONS`），CLI flag 优先级最高。目录被信任时，项目里的 `.golder/config.json` 可覆盖 `model` / `provider` / `thinkingLevel` / `hooks`。
- 审批、路径授权与沙箱：[沙箱文档](docs/sandboxing.md)、[权限说明](docs/permissions.md)。GUI 的 **Settings → Providers** 按 provider 分别保存 Base URL 和加密凭据引用。推荐终端：Ghostty（测试最充分）；SSH / 低带宽终端会自动减少动画并合并流式刷新。

## 使用

```bash
# 推荐：自带分屏终端工作区（agent / shell / 浏览器，Ctrl+b d 断开后继续跑）
golder workspace
# 已有终端复用器时：在它的 pane/window 里跑单 agent
golder

# 无头模式：只输出最终回答文本 / 逐行 JSON 事件
golder -p "读取 README 并总结这个仓库"
golder -p "列出所有 Go 文件" --output-format stream-json

# 会话
golder --continue             # 续跑本项目最近的会话
golder --resume <session-id>
golder -l                     # 列出全部项目的会话

golder session export <session-id> --format md --output talk.md
golder update
golder host-compat status     # 当前宿主与缺失项
```

`golder update` 的版本检查优先走站点接口、失败回退 GitHub API；下载与安装脚本共用“直连 → 公益镜像”回退链，并按 `checksums.txt` 校验。完整工具与斜杠命令列表见 `/help` 和 `golder --help`。

## 整体架构

![Golder 系统架构：原生 GUI、Android 应用、终端和 CLI 接入 Agent 运行时，连接模型、工具、会话与安全边界](docs/assets/golder-architecture-zh.svg)

1. **交互入口与运行时**：MyGo 原生 GUI、Android App、终端 TUI/REPL 和 CLI 共享 Agent 运行时。Android 通过 JNI（`mobilebridge`）接入；GUI 不是终端套壳；终端工作区有独立 daemon 和独立 agent 进程。
2. **Agent 能力**：组装上下文、调用模型、执行工具并继续对话；文件、Git、Shell、浏览器、Web、Android 构建/下载/安装与扩展工具，与会话、压缩和记忆共同构成工作流。
3. **权限与操作目标**：审批、路径授权和 OS 沙箱在调用到达文件、命令、浏览器、桌面窗口或 Android 安装包之前介入；Android 的 Keystore、前台服务和系统安装器是宿主能力，APK 由 GitHub Actions 产出。

详见 [GUI 使用说明](gui/README.md)、[沙箱文档](docs/sandboxing.md) 和 [Computer Use 状态](docs/computer-use.md)。

## 目录与环境变量

| 路径 / 变量 | 用途 |
|---|---|
| `~/.golder/config.toml` | 全局配置 |
| `~/.golder/proxy.toml` | `/proxy` 保存的代理地址和独立的 provider、web、browser 路由 |
| `~/.golder/grants.json` | 信任决定与路径读写授权 |
| `~/.golder/sessions` | 会话存储（JSONL） |
| `~/.golder/.credentials.yaml` | AES-256-GCM 加密的命名 API Key 与扩展凭据 |
| `~/.agents/skills` | 技能目录（每个技能注册为一条 `/命令`） |
| `GOLDER_HOME` | 覆盖 `~/.golder` 基础目录 |
| `GOLDER_SKILLS_DIR` | 覆盖技能发现目录（默认 `~/.agents/skills`） |
| `GOLDER_PROXY` | 为选中的路由提供共用代理地址，优先于 `/proxy` 保存的地址 |
| `GOLDER_SANDBOX` | `off` / `auto`（默认）/ `enforce` |
| `GOLDER_SANDBOX_READABLE` | 追加沙箱读白名单（冒号/逗号分隔的绝对路径） |
| `GOLDER_READABLE_ROOTS` | 读取类工具免询问目录，等同 `/boundary readable add` |
| `GOLDER_MIRROR` | 自更新 / 安装脚本的下载镜像前缀，或 `off` |
| `GOLDER_HOST_REPORT` | 宿主上报：`off`，或强制 `tuios` / `herdr` |
| `GOLDER_NO_ANIMATIONS` | 关闭装饰动画（SSH 下自动关闭） |

完整参数见 `golder --help`。

## 社区

- 遇到问题？[提交 Bug](https://github.com/getan/golder/issues/new?template=bug_report.yml)。
- 有功能建议？[提交 Feature Request](https://github.com/getan/golder/issues/new?template=feature_request.yml)。
- 想参与开发？先看[贡献指南](CONTRIBUTING.md)和 [good first issues](https://github.com/getan/golder/labels/good%20first%20issue)。
- 有问题或想分享用法？加入 [GitHub Discussions](https://github.com/getan/golder/discussions)。
- 想在中文社区交流 Golder？欢迎来到 [LINUX DO 社区](https://linux.do/)。

## 许可证

[MIT](LICENSE)
