# 让所有 extras 插件通过统一市场安装和管理

Author(s): Golder maintainers
Last updated: 2026-12-25
Discussion at: this design discussion
Status: Draft

## Abstract / 摘要

我们把 `golder-extras` 中的所有可被 Golder 通过 MCP 使用的程序统一纳入插件市场。市场负责发现、版本选择、签名校验、下载、原子安装、配置 source、升级、停用和卸载；TUI、GUI 和 CLI 共用同一个宿主服务，不再为 DOCX 维护一套独立的 UI 生命周期。Lark 仍然是市场中的普通插件，但它的市场详情页在安装后进入专用的配置和授权向导，因为它需要官方 `lark-cli`、可选 `meegle`、应用凭据、服务选择和两个独立的 OAuth 状态。

这个设计保留现有的 `mcp.<id>` 配置、审批边界、状态目录、工具权限和 Lark 行为。**下载或安装永远不会执行插件；启用仍然是一次明确的、可审阅的代码执行授权。**

## Background / 背景与动机

### 现在的 DOCX 和 Lark 不是同一种 UI，但被错误地放进了同一个 first-party 特例

主仓库目前用 `PackageViews` 硬编码两个包：

```go
var firstPartyPackages = map[string]firstPartyPackage{
	"docx": {Binary: "golder-docx"},
	"lark": {Binary: "golder-lark"},
}
```

TUI 还根据 ID 分支：

```go
if p.ID == "docx" {
	// Install & enable DOCX / Update DOCX helper
}
```

GUI 则有独立的 `DocxExtensionSettings`、DOCX 安装进度和 DOCX 卡片；Lark 又有另一套 `LarkExtensionSettings`、应用凭据、官方 CLI 探测、授权状态和更新逻辑。结果是：新增一个 extras 插件不能复用完整链路，DOCX 作为普通 MCP 插件却被用户看到一个特殊产品卡，主仓库 release 还必须直接编译和打包两个 helper。

### extras 已经具备统一的 MCP 形态，差别主要是它们的业务初始化需求

`golder-extras` 中的 Telegram、NetEase、Bilibili、X、XHS、Feishu、Xueqiu 和 Weibo 都有 MCP 适配器。它们通常有两个进程边界：

```text
Golder extension manager
        │ MCP stdio adapter
        ▼
golder-<id> mcp  ── local socket ──  golder-<id> daemon
```

市场不需要理解每个 daemon 的业务细节。它只需要知道：如何启动 MCP adapter、插件声明了哪些工具、是否需要网络或持久状态，以及启用前需要向用户展示哪些能力。

Lark 和 DOCX 也可以使用同一模型：

```text
market catalog → verified package → disabled mcp source → reviewed enable
```

Lark 的额外步骤是配置字段和授权流程，不是另一种安装系统。

## Goals / 目标

本设计的目标是：

1. 任何 `golder-extras` 插件都能出现在同一个市场中。
2. TUI、GUI、CLI 使用同一个市场服务和同一套安装状态。
3. 安装、启用、更新、停用、卸载有一致的安全语义。
4. DOCX 使用通用市场 UI，不再有单独的 DOCX 产品卡和专用安装分支。
5. Lark 仍然在同一个市场中，但安装后可以打开专用配置、授权和诊断界面。
6. 保留已有 `mcp.lark`、`mcp.docx` 以及 extras 插件的 source ID、二进制名和状态目录。
7. 主仓库 release 不再编译和发布 extras helper；GUI 仍可按需下载并校验 helper。
8. 插件市场不会因为刷新列表、查看详情或下载文件而执行第三方代码。

## Non-goals / 非目标

本阶段不做以下事情：

- 不把插件业务 daemon、插件 TUI 或插件登录流程搬进 Golder。
- 不让市场自动登录 Telegram、Lark、X 或其他第三方服务。
- 不把任意远程 MCP URL 当作“市场插件”。远程 MCP 继续走现有的手工添加、OAuth 和 source 审批流程。
- 不让插件包携带 Go 代码并在 Golder 进程内动态加载。
- 不因为插件已下载就自动启用或自动批准工具。

## Design / Proposal / 设计

### 1. 市场中的插件是“受签名目录管理的 MCP 包”，而不是 UI 插件

市场的核心实体是 `PluginRecord`。它描述一个可安装的 MCP 包和宿主需要的固定边界；它不描述任意的界面代码。

```go
type PluginRecord struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Description     string            `json:"description"`
	Publisher       string            `json:"publisher"`
	Version         string            `json:"version"`
	MinHostVersion  string            `json:"min_host_version,omitempty"`
	Protocol        string            `json:"protocol"`
	Entry           EntryPoint        `json:"entry"`
	Capabilities    Capabilities      `json:"capabilities"`
	Source          SourceTemplate    `json:"source"`
	UIProfile       string            `json:"ui_profile,omitempty"`
	Artifacts       []PluginArtifact  `json:"artifacts"`
	DocsURL         string            `json:"docs_url,omitempty"`
}

type EntryPoint struct {
	Binary string   `json:"binary"`
	Args   []string `json:"args,omitempty"`
}

type PluginArtifact struct {
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}
```

`SourceTemplate` 只允许宿主已支持的固定字段：stdio transport、固定 entrypoint、allowed tools、network ceiling、state directory、setup variants、setup origins、executables 和 skills。市场记录不能注入 `GOLDER_*` 环境变量，也不能改变宿主的 sandbox、审批或权限实现。

插件包本身包含一个与目录相符的 manifest：

```text
package.tar.gz
├── manifest.json
├── bin/golder-<id>
├── README.md
└── skills/                 # 可选；只作为 instructions 加载
```

宿主同时验证目录记录、包内 manifest、文件路径、文件数、文件大小、二进制名和 SHA-256。目录是发布索引，包内 manifest 是包的自描述；两者不一致时安装失败。

### 2. `golder-extras` 发布一个签名市场索引，而不是要求 Golder猜测 GitHub release

extras 仓库发布一个固定入口，例如：

```text
https://github.com/getan/golder-extras/releases/latest/download/market.json
https://github.com/getan/golder-extras/releases/latest/download/market.json.sig
```

`market.json` 使用 Ed25519 签名。Golder 内嵌只读公钥；公钥变更需要 Golder 自身 release，不能由远程目录替换。

市场客户端的规则如下：

1. 只访问内置的市场入口和签名目录中允许的 artifact URL。
2. 先读取并验证签名，再展示条目或开始下载。
3. 下载后验证 HTTPS、大小上限和 SHA-256；不以文件名或 HTTP Content-Length 作为信任依据。
4. 支持 24 小时缓存和离线查看已验证目录。缓存过期时可以查看已安装插件，但不能把未经重新验证的条目标记为新版本。
5. 所有网络请求复用 Golder 的更新代理和超时策略，不读取插件环境中的代理设置。

GitHub release 仍然是 extras 的发布载体，但 GitHub API 不作为市场协议。这样可以避免 API 限流、可变 release 描述和多个资产之间的猜测逻辑。

### 3. 插件市场把安装、启用和卸载做成用户可理解的单次事务

市场服务为每个插件报告以下状态：

```text
available
  └─ installing-and-enabling
      ├─ installed        # 下载并校验完成，但用户尚未确认
      ├─ enabled
      │   ├─ ready / on demand
      │   ├─ waiting-for-daemon
      │   └─ failed
      └─ rolled-back
          └─ previous-version-restored

enabled
  └─ update-available

uninstalling
  └─ removed             # 包、source、skills、state 和托管凭据均已清理
```

这些状态不是一个布尔值的组合。UI 应区分：

- 包是否已安装；
- source 是否已配置；
- source 是否启用；
- 当前 source 是否经过与当前二进制完全匹配的批准；
- MCP 是否连接成功；
- 是否存在更新。

#### “安装并启用”是普通插件的唯一主按钮

普通插件不要求用户理解 `install`、`configure`、`approve`、`enable` 和
`connect` 的区别。市场详情页显示权限摘要后提供一个主按钮：

```text
安装并启用
```

这个按钮是一个用户发起的事务，不是后台自动行为。它按以下顺序执行：

1. 选择当前平台的 artifact；
2. 下载、验证签名目录声明的 SHA-256；
3. 检查 tar 包中的路径，拒绝绝对路径、`..`、symlink、device 和超出数量/大小限制的文件；
4. 解压到临时目录；
5. 验证 manifest 和二进制；
6. 在页面内展示即将授予的固定权限：网络、持久状态、依赖 executable、tool 和 setup origins；
7. 用户点击带有明确权限摘要的最终确认按钮；
8. 原子 rename 到：

```text
$GOLDER_HOME/extensions/packages/<id>/<version>/
├── package.json
├── bin/golder-<id>
└── skills/
```

确认之前不写 `config.toml`，不启动 MCP，不读取账号，不运行 setup。用户确认后，宿主在同一事务中创建 disabled source、计算 fingerprint、写入 approval 并启用 source；因此普通用户只看到一个动作，而安全边界仍然是明确的用户批准，而不是市场刷新或下载带来的隐式授权。

如果下载成功但用户取消确认，包可以保留为 `installed`，但 source 必须不存在或保持 disabled；用户下次只需继续“启用”而不必重新下载。也可以由 UI 提供“取消并清理下载”选项。

#### Configure 是事务内部步骤，不再是普通用户的独立概念

Configure 使用已安装包的绝对 entrypoint，创建或替换一个 disabled source。通用插件的配置完全来自已验证 manifest；用户不能在这个步骤把命令改成 shell、脚本或另一个路径。高级 CLI 仍可暴露 `configure` 作为排障入口，但 TUI/GUI 的默认路径不要求用户单独调用它。

写入后 source 只在当前事务的最终确认成功后保持 enabled；任何中途失败都恢复旧 source 和旧 approval。这个行为复用现有的 `ReplaceSourceConfig` / `PrepareMCPEdit` 语义。

#### Review 是一键动作中的可见确认页

启用前 UI 显示至少：

- 二进制路径和 SHA-256；
- 插件版本和 publisher；
- 命令、参数和工作目录；
- 是否联网；
- 是否使用持久 HOME；
- 依赖的其他 executable；
- setup origins；
- tool 列表、写操作列表和 aggregate tool；
- skills 只提供 instructions，不授予工具权限。

最终确认后，宿主使用当前 source fingerprint 调用已有的 `EnableReviewedMCP`。任何包内容、依赖路径、source 配置或能力声明变化都会要求重新审阅。市场不会在无人操作时自动启用更新，也不会把“刷新市场”解释为批准代码。

对于声明了 managed daemon 的 extras 插件，事务可以在启用后启动固定的 daemon entrypoint，并等待健康检查；如果 daemon 没有登录、需要 QR 或等待外部应用确认，状态显示为 `waiting-for-daemon`，而不是要求用户再手动执行 `up` 或 `connect`。

#### Update

更新按钮执行“更新并重新启用”事务，但不破坏当前正在使用的版本。市场服务：

1. 下载并校验新包；
2. 保留旧版本目录；
3. 以新二进制生成 disabled source；
4. 使旧 approval 失效；
5. 在统一确认页展示新版本权限变化；
6. 用户确认后切换 source 并启用新版本；
7. 新版本启动/健康检查失败时恢复旧 source、旧 approval 和旧版本。

如果新版本无法连接，旧版本仍可通过回滚操作恢复。正在被 source 使用的旧包不能被卸载或垃圾回收。

#### Uninstall 默认是“彻底卸载”，而不是只删二进制

Disable 仍然只撤销当前 source 的 enabled 状态，方便临时停用。

Uninstall 的主按钮是：

```text
彻底卸载
```

它默认执行以下清理：

1. 停止该插件的 MCP adapter；
2. 停止由 Golder 为该插件启动且仍由 Golder 拥有的 managed daemon；
3. 删除该插件的 source、approval、fingerprint 和配置片段；
4. 删除所有该插件的 managed package 版本、临时文件和安装的 skills；
5. 删除 `$GOLDER_HOME/extensions/mcp-<id>/home` 等 source-scoped state；
6. 删除由市场为该插件创建并标记 owner 的本地 credential；
7. 清除该插件在市场缓存中的本地状态。

卸载不会删除用户手动创建、被多个 source 引用的 credential，也不会假装撤销第三方云端授权。插件可以在 manifest 中声明安全的 `revoke` 能力；Lark 等插件在用户明确勾选“同时撤销云端授权”后执行它。若服务端不提供可靠撤销，UI 必须显示“本地已清理，云端授权需在服务商页面撤销”，不能把远端 token 留存描述成已删除。

市场安装的插件状态必须位于 `$GOLDER_HOME` 管理的目录中，不能把一键卸载依赖于扫描用户任意 home 路径。用户自己在 `$PATH` 安装的同名二进制不属于市场资产，卸载不会误删它。

### 4. TUI、GUI 和 CLI 共用 `PluginMarket`，不再各自实现下载和安装

在 `internal/extensions` 增加宿主服务：

```go
type PluginMarket interface {
	Refresh(context.Context) (MarketSnapshot, error)
	List() []PluginView
	InstallAndEnable(context.Context, PluginID, InstallOptions, ProgressFunc) error
	Disable(context.Context, PluginID) error
	UpdateAndEnable(context.Context, PluginID, ProgressFunc) error
	Uninstall(context.Context, PluginID, UninstallOptions, ProgressFunc) error
}
```

实际实现可以先作为 `Manager` 的一个 service，而不是另起一个进程。它和 source manager 共享：

- 配置文件锁；
- `$GOLDER_HOME` 路径校验；
- `ManagedPackage` 校验；
- source fingerprint 和 approval；
- process cleanup、state lock 和日志脱敏；
- GUI/TUI 的 proxy 和进度回调。

GUI `appsession.Controller` 只做线程安全和 UI 事件适配；TUI `/extensions`、`/market` 和 CLI `golder extensions` 都调用相同 service。UI 不直接下载、解压或编辑 TOML。

#### TUI 和 GUI 显示同一个一键向导，而不是两套生命周期

两端的市场条目都使用同一组动作：

```text
未安装       [安装并启用]
安装中       [取消]
已安装未启用 [启用]
已启用       [停用] [更新并重新启用] [彻底卸载]
失败         [重试] [查看错误]
```

`安装并启用` 的进度统一显示为“检查目录 → 下载 → 校验 → 安装 → 准备权限摘要 → 启用 → 连接/等待 daemon”。TUI 用消息和进度卡呈现，GUI 用进度条和状态卡呈现，但状态来自同一个 `MarketOperation`，不会各自推导状态。

如果插件需要用户输入，主按钮进入同一个向导而不是退回命令行：普通插件通常没有输入；Lark 在同一向导中收集 native CLI、App ID、App Secret、服务选择和 Project host。点击最终的“安装并启用”前，页面一次性展示权限摘要。OAuth/扫码是授权协议要求的人类步骤，向导可以暂时显示 `waiting-for-authorization`，完成后继续同一操作，不要求用户手工执行 `golder mcp setup`。

失败处理也一致：市场服务恢复旧 source/approval，删除本次新建且未被其他 source 引用的临时资产，并将错误归类为下载、校验、配置、授权、daemon 或连接失败。已有可用插件不会因为一次更新失败而被停用。

推荐的 CLI 表面是：

```text
golder extensions market [--refresh]
golder extensions install <id> [--version <version>]   # 下载并进入安装确认
golder extensions install <id> --yes                   # 安装并启用
golder extensions disable <id>
golder extensions update <id> --yes                   # 更新并重新启用
golder extensions uninstall <id> --yes                # 彻底卸载本地资产
```

现有 `golder mcp ...`、`golder plugin ...` 和 `/mcp` 继续可用，作为 source 级别的低级排障入口；普通用户不需要使用它们。市场命令是对 managed package 的高级入口，不强迫手工添加的第三方 source 进入市场。

### 5. DOCX 使用通用市场详情页，不再有独立的 DOCX UI 类型

DOCX 在市场里只是：

```json
{
  "id": "docx",
  "name": "DOCX",
  "ui_profile": "generic",
  "entry": {"binary": "golder-docx", "args": ["serve"]},
  "source": {
    "transport": "stdio",
    "allowed_tools": ["docx_read", "docx_create", "docx_edit", "docx_render"],
    "network": false
  }
}
```

通用卡片只需要显示：描述、版本、安装状态、权限摘要、工具数量、安装/配置/启用/更新/停用/卸载按钮。DOCX 不再有 `DocxExtensionSettings`、`docx-install`、`docx-update` 这些 UI 分支。

这不是删除 DOCX 的能力，而是把能力放进可复用的通用生命周期。现有 `mcp.docx` 配置和 `golder-docx` 二进制名保持不变。

### 6. Lark 也由市场管理，但 `ui_profile=lark` 只改变后续操作界面

Lark 的市场条目与 DOCX 一样拥有安装、配置、review、启用、更新和卸载状态。它不再绕过市场，也不再使用一套独立的“first-party package list”。

市场详情页在同一个“安装并启用”向导中显示 Lark 专用步骤：

```text
检查目录 → 下载并安装
配置 Lark → 检查 lark-cli / meegle
凭据和服务选择 → 显示完整权限摘要
用户确认 → 启用 source
需要登录 → 向导内 Authorize Lark / Authorize Project
完成 → ready / waiting-for-daemon / waiting-for-authorization
```

这些动作调用现有的 typed host API：

- `LarkSourceConfig` 继续由宿主构造 source；
- App Secret 继续进入命名 credential，不进入 TOML 或插件包；
- `lark-cli` 和 `meegle` 继续使用绝对 native executable；
- Lark 和 Project 继续拥有独立 OAuth 状态；
- `ProbeLarkAuthorization`、并发 state lock、setup event sanitizer 和 policy approval 原样保留；
- Lark 的写工具继续走 operator/policy approval。

Lark 专用 UI 只负责收集和展示这些字段，不负责安装器、checksum、package root 或 source fingerprint。这样 Lark 是“市场中的特殊配置插件”，而不是“市场之外的特殊插件”；用户仍然从同一个市场卡片完成安装、启用、更新和彻底卸载。

### 7. extras 包 manifest 需要覆盖现有 daemon/MCP adapter 形态

市场第一批支持两种 entrypoint：

#### MCP adapter 包

例如 Telegram：

```toml
[plugin]
id = "telegram"
version = "0.3.0"
protocol = "mcp/stdio"

[entry]
binary = "golder-telegram"
args = ["mcp"]

[source]
transport = "stdio"
network = false
state_dir = true
call_timeout = "30s"
```

MCP adapter 可以连接已经启动的本地 daemon；市场不自动登录，也不自动启动业务 daemon。source 的失败状态应明确提示“需要先运行 `golder-telegram up`”，而不是把插件标成未安装。

#### 直接 MCP helper 包

例如 DOCX 和 Lark：

```toml
[entry]
binary = "golder-docx"
args = ["serve"]
```

它们由 Golder 直接按 MCP stdio source 启动。

未来若某个 extras 程序需要 Golder 承担 daemon 启动，可以在 manifest 中声明一个受限的 daemon action；该 action 必须是固定 argv，且仍然属于显式用户操作，不能通过目录刷新自动执行。

## Rationale / 理由与取舍

### 我们选择“统一生命周期 + 特殊 UI profile”，而不是把 Lark 留在独立系统里

Lark 的 OAuth、凭据和并发状态确实特殊，但下载、checksum、package directory、source replacement 和 approval 并不特殊。如果保留独立安装器，新增任何需要凭据或 setup 的插件都会复制 Lark 的架构，市场永远只能管理“简单插件”。

`ui_profile=lark` 把差异放在正确的边界：业务配置和授权可以专用，包生命周期必须统一。

### 我们不选择把所有插件都编译进 Golder

这会让主仓库 release 重新承担 extras 的依赖、平台矩阵和发布节奏，正好抵消拆分仓库的收益；同时每次 Golder 安全更新都会强制重新发布不相关的社交和娱乐插件。市场下载已签名的独立 artifact，更符合 `golder-extras` 的独立版本模型。

### 我们不选择直接使用 GitHub release API

API 只能告诉宿主“有哪些文件”，不能表达 host 兼容性、工具权限、网络上限、setup origins 和 UI profile。把这些字段放在签名目录中，宿主才能在下载前进行能力展示和策略检查；版本和 artifact 也不会依赖可变的 release 文案。

### 我们不选择后台静默启用，但接受用户发起的一键安装并启用

安装第三方二进制和允许它接触网络、持久登录态、workspace 或用户凭据是两个不同的决定。后台静默启用会把“刷新市场”或“下载更新”解释成“我批准了代码执行”，与现有 source approval 模型冲突。我们保留这个边界，但把权限摘要和最终批准放进用户主动点击的“安装并启用”事务；普通用户不需要理解内部的 `configure`、`approve` 和 `enable` 阶段。

### 我们不选择让插件携带 UI 代码

远程 UI 会扩大攻击面，也会导致 TUI 和 GUI 行为不一致。市场只消费声明性 manifest；Lark 的专用体验由宿主内置 `lark` profile 提供，其他插件使用通用 UI。

## Compatibility / 兼容性

### 现有 source 配置继续有效

以下身份不改变：

```text
mcp.lark
mcp.docx
mcp.telegram
mcp.netease
mcp.x
...
```

二进制名、tool model name、source-scoped state 路径和命名 credential 名称也不改变。市场只负责生成同样的 source 定义。

### 现有安装包可以被市场识别

`ManagedPackage` 增加 `manifest_sha256`、`artifact_sha256` 和 `publisher` 字段，但旧的 `package.json` 仍可读取。升级 Golder 后：

1. 先扫描现有 `extensions/packages/<id>/<version>`；
2. 能验证二进制和旧 package metadata 的，标为 `installed`；
3. 已配置 source 通过 executable path 继续关联到原包；
4. 只有用户发起 update 时才要求新市场 manifest；
5. 无法验证的旧包显示 `installed · needs review`，不自动删除；用户点击“彻底卸载”时仍可清除其可识别的本地 managed 目录。

### 主仓库不再捆绑 helper，但 GUI 仍能提供安装体验

迁移后的主仓库 release 删除 `golder-lark` 和 `golder-docx` helper archive。GUI release workflow 改为从同一份签名市场索引获取匹配 artifact，或者在用户点击安装时下载。开发版和离线环境可以接受用户提供的已下载 artifact，但不能把未校验的文件当成 managed package。

过渡期至少保留一个版本的兼容读取逻辑，避免旧 GUI 已安装 helper 在主程序升级后突然变成不可用 source。

### Lark 的版本匹配从“主版本携带 helper”变成“市场兼容矩阵”

当前主程序通过 `larkversion.Version` 和 `docxversion.Version` 直接编译期绑定 helper。迁移后主程序只依赖市场声明的 `min_host_version`、`max_host_version`（如需要）和 plugin protocol version。Lark 的 `requireMatchingLarkHelper` 改为检查：

```text
installed package is signed and verified
package version is compatible with this host
active source points to that package
source fingerprint matches approval
```

这样插件可以独立发布，主仓库不需要重新编译才能看到新 helper；宿主仍然可以拒绝不兼容的插件版本。

## Security / 安全边界

市场复用现有 extension manager 的安全原则，并增加包分发层的检查：

1. 市场索引使用内置 Ed25519 公钥签名。
2. 每个 artifact 使用签名索引中的 SHA-256 和大小上限。
3. 下载、解压和安装都在临时目录，最终目录使用原子 rename。
4. 拒绝绝对路径、`..`、symlink、hardlink、特殊文件和超过资源预算的归档。
5. 用户最终确认前不执行二进制、不执行 setup、不启动 daemon；确认后只允许执行 manifest 中固定且经过权限摘要展示的 entrypoint。
6. source command 必须指向受校验的 package bin；用户配置不能把 managed source 改到任意路径而保留原 approval。
7. Lark 的 app secret 只通过命名 credential 引用传给 helper；catalog、manifest、日志和 UI 不接触 secret 明文。
8. skills 参与 source fingerprint，但只能提供 instructions，不能改变工具权限。
9. 更新不删除仍被 active source 使用的旧包，避免升级失败导致正在工作的插件消失；成功切换后由垃圾回收清理无人引用的旧版本。
10. 彻底卸载只清理 market-owned 路径和 market-owned credential，不扫描或删除用户任意路径。
11. 市场错误只影响市场操作，不影响已有 source 的读取、禁用和手工管理。

## Implementation / Transition / 实现与过渡

### Phase 0：先定义跨仓库契约，不改变用户界面

在 `golder-extras` 增加：

- `market/schema/market.schema.json`；
- 每个插件的 `manifest.toml`；
- CI 生成 `market.json`、签名和平台 artifact；
- 归档安全检查和 manifest/目录一致性测试；
- Lark、DOCX 及现有八个程序的第一版记录。

在 `golder` 增加只读 parser 和 fixture 测试，先不接网络。测试内容包括签名校验、host/platform 选择和未知字段兼容策略。

### Phase 1：实现通用 package manager，并兼容当前 first-party API

在 `internal/extensions` 增加：

- `market_catalog.go`：签名索引、缓存、版本选择；
- `market_download.go`：下载、hash、归档边界和原子安装；
- `market_manifest.go`：包内 manifest 校验；
- `market_install.go`：install/configure/update/remove；
- `market_views.go`：统一状态投影；
- `market_test.go`：全流程 fixture 测试。

先让 `PackageViews()` 由市场记录驱动，但保留旧返回类型；GUI/TUI 暂时可以继续显示旧页面，以便先验证一键事务、失败回滚和彻底清理。

### Phase 2：先迁移 DOCX，验证 generic UI

1. 把 DOCX helper 源码和独立版本迁到 `golder-extras`。
2. extras release 发布 DOCX artifact 和市场记录。
3. 主仓库的 DOCX release/install 代码改成调用通用 market service。
4. TUI 删除 `docx-install`、`docx-update` 和 DOCX 专用 package detail 分支。
5. GUI 删除 `DocxExtensionSettings` 和独立 DOCX 卡片，改为 generic market detail。
6. 保留旧 `mcp.docx` source 和已安装包兼容测试。

这一阶段只涉及无凭据、无 setup 的 helper，最适合验证安装、审批、升级和 rollback。

### Phase 3：迁移 extras 现有 MCP adapter

为 Telegram、NetEase、Bilibili、X、XHS、Feishu、Xueqiu、Weibo 生成同样的 market record。每个需要 daemon 的程序增加 managed-daemon 声明：Golder 在用户确认“安装并启用”后以固定 argv 启动它，复用已有 socket/锁；如果登录需要 QR 或外部确认，市场向导承接等待状态，而不是要求用户运行 `up` 或 `connect`。

通用 UI 显示：

- MCP adapter command；
- network/state capabilities；
- tools 和 destructive tools；
- daemon 状态、登录/授权进度和连接错误；
- 一键安装并启用、停用、更新并重新启用、彻底卸载。

插件自己的 TUI 仍通过独立二进制使用，Golder 不复制它们的业务 UI。

### Phase 4：迁移 Lark，并接入专用 UI profile

1. 将 `extension/plugins/lark` 变为 extras 中的独立 plugin package。
2. 让主仓库不再 import Lark package version 或 plugin source code。
3. 将现有 Lark typed API 接到 market package ID `lark`。
4. 将现有 GUI/TUI Lark 向导改成 generic market detail 内的配置/授权步骤，并让最终提交走 `InstallAndEnable` 事务。
5. 保留 Lark 的 official CLI 探测、credential、domains、Project host、authorization probe、concurrency lock 和 policy approval 测试。
6. 让普通 market list 同时显示 Lark；只有详情页使用 Lark 专用组件。

### Phase 5：清理主仓库 release

完成市场切换后：

- 删除主仓库 GoReleaser 的 `golder-lark` 和 `golder-docx` build/archive；
- 删除主仓库 release workflow 读取插件源码版本的步骤；
- GUI workflow 改为获取签名 market artifact，或者让 GUI 安装流程在运行时获取；
- 主仓库不再包含 `extension/plugins/lark` 和 `extension/plugins/docx`；
- README、GUI packaging、Lark/DOCX 文档改为链接 `golder-extras` 和市场说明；
- 保留 source compatibility 和迁移测试至少一个主版本周期。

## Testing / 验证矩阵

### 市场服务

- 无签名/错误签名目录拒绝；
- artifact hash、大小和平台选择错误拒绝；
- tar path traversal、symlink、special file 和超预算拒绝；
- 安装不启动进程、不写 config；
- 安装中断不留下半包；
- 用户点击一次“安装并启用”可以完成 generic plugin 的下载、配置、审批和启用；
- 启用失败恢复旧 source/approval，不留下半配置；
- update 失败保留旧 active package；
- 彻底卸载停止 market-owned daemon 并删除 package/source/skills/state/owned credentials；
- 彻底卸载不删除用户手工安装的同名二进制或共享 credential；
- 并发 install/update 与 source mutation 由文件锁串行化。

### 通用插件

- DOCX 从市场安装、配置、review、enable、disable、update、rollback、remove；
- 一个 extras adapter 从市场安装后能生成正确 `mcp.<id>` source；
- daemon 未启动时显示连接失败而不是未安装；
- tool list、network、state_dir 和 destructive tool review 信息与 manifest 一致。

### Lark

- Lark 在普通市场列表中出现；
- Lark 从同一市场按钮进入专用配置，但不要求用户离开 Golder 执行 setup/connect；
- App Secret 仍然只保存为 named credential；
- Lark / Project 授权状态仍然独立；
- stale helper、错误 CLI、缺少 Project CLI、missing scopes 和并发 state lock 行为不变；
- Lark 版本更新要求重新 review，但不丢 source-scoped login state。
- Lark 彻底卸载清除本地登录态和市场创建的 credential，并明确提示无法自动撤销的云端授权。

### UI

- TUI 和 GUI 通过同一 fake market service 测试状态转换；
- DOCX 不再出现专用卡片，但 generic card 可以完成原有操作；
- Lark generic market row + special detail workflow 都可以从 TUI 和 GUI 完成；
- CLI JSON 输出与 UI 的状态字段一致；
- offline catalog/cache 状态有明确提示。

## Open Questions / 待讨论问题

这些问题不阻塞第一版设计，但实现前需要定案：

1. 市场索引是否只接受 `getan/golder-extras`，还是允许用户配置第二个签名 market mirror？第一版建议只支持官方索引。
2. extras 现有 daemon 程序是否都在第一版市场中出现，还是先只迁移 MCP adapter 形态的 DOCX/Lark？建议 catalog 一次支持全部，但 Phase 2 先落 DOCX。
3. GUI 是否在安装时下载 helper，还是继续在 release 构建时把 helper 放入 GUI bundle？建议开发版和离线场景支持 bundle fallback，正式版优先市场下载，以降低主 release 耦合。
4. managed daemon 的健康检查协议是否统一为本地 socket/pid 探测，还是允许每个插件提供受限 status action？第一版建议优先 socket/pid，插件自定义 status 只作为后续扩展。
