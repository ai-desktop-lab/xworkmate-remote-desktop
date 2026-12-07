# XWorkmate Remote Desktop 集成 Cua Driver 总体架构设计

## 1. 背景与目标

### 1.1 现状痛点

当前 `xworkmate-remote-desktop`（[server/desktop/agent.go](../server/desktop/agent.go) 与 [cmd/xworkmate-remote-desktop/agent_handlers.go](../cmd/xworkmate-remote-desktop/agent_handlers.go)）为 AI Agent 提供了基础桌面感知与操作能力，但主要依赖「截屏 -> 视觉识别估算 `(x, y)` 像素坐标 -> `xdotool` / AppleScript / 平台模拟键鼠 -> 再次截屏确认」的视觉循环：

- **带宽与 Token 开销高**：频繁回传高分辨率截图，缺少语义级局部过滤能力；
- **坐标脆弱、易抢焦点**：窗口位置或缩放变化容易导致像素偏移，且传统注入倾向抢占前台焦点；
- **往返次数多**：多步联动仍依赖 Agent 逐轮观察决策，缺乏面向控件句柄的批量观测与条件脚本执行能力；
- **MCP 协议形态不完整**：当前 `/api/v1/desktop/mcp/manifest` 仅返回静态 HTTP JSON 工具目录，并非可直接供客户端接入的 MCP JSON-RPC 2.0 传输端点。

### 1.2 集成目标

在 **100% 保持现有 WebRTC H.264 画面流、Bearer 鉴权模型与既有 `/api/v1/desktop/*` 像素级 API 向后兼容** 的前提下，引入 `cua-driver` 作为语义化与批量化自动化引擎，实现：

1. **窄范围无障碍树（Accessibility Tree）观测**：通过 `get_window_state` 支持 `query` 关键词过滤（典型约 2K 字符，替代约 42K 完整树）及 `since:"latest"` 增量 Diff。
2. **基于 `element_token` 与原生菜单的精准控制**：使用快照绑定的 `<snapshot_id>:N` 句柄执行 `click`、`type_text`、`set_value`、`invoke_menu` 等语义操作，尽量在后台非抢占窗口中执行，减少对像素坐标的依赖。
3. **`run_steps` 批量编排与 `run_script` 沙盒脚本**：将多步已知动作与带条件/循环/重试的复合逻辑压缩为单次工具调用，并在关键节点使用 `verify_state` 验收。
4. **真正的远程 MCP JSON-RPC 2.0 服务端**：新增 `POST /api/v1/desktop/mcp`（及 `/api/desktop/mcp`），使 Antigravity（AGY）、DeepSeek Harness（DSH）、Codex、Claude 等客户端可直接以标准 MCP 协议驱动远程桌面，同时人类可通过 WebRTC 实时观看与接管。

---

## 2. 总体分层架构

```mermaid
flowchart TB
  subgraph Clients["AI Agent 与人类客户端"]
    AGY["AI Agents (Antigravity / DSH / Codex / Claude)"]
    UI["人类 Web UI (WebRTC 观看与人工接管)"]
  end

  subgraph Edge["xworkmate-remote-desktop HTTP / Auth 入口层"]
    MCP["POST /api/v1/desktop/mcp (MCP JSON-RPC 2.0, Bearer)"]
    CUAREST["/api/v1/desktop/cua/* (语义 REST API, Bearer)"]
    LEGACYAPI["/api/v1/desktop/action & info (向后兼容增强, Bearer)"]
    WEBRTCAPI["WebRTC Signaling & Web UI (Bearer 或 xc_session)"]
  end

  subgraph Core["Go 服务核心层"]
    CUACLIENT["CuaClient (常驻 cua-driver mcp stdio 子进程监管)"]
    LEGACYCTRL["AgentController (xdotool / AppleScript / PowerShell 兜底)"]
    WEBRTC["WebRTC Service (H.264 视频流)"]
  end

  subgraph Runtime["宿主 OS 执行层"]
    CUADRIVER["cua-driver 运行时 (Linux 直连 AT-SPI / macOS CuaDriver.app / Windows Daemon)"]
    OS["宿主桌面显示会话 (X11 / Wayland / macOS / Windows)"]
  end

  AGY --> MCP
  AGY --> CUAREST
  AGY --> LEGACYAPI
  UI --> WEBRTCAPI

  MCP --> CUACLIENT
  MCP --> LEGACYCTRL
  CUAREST --> CUACLIENT
  LEGACYAPI -->|"语义字段或 backend=cua"| CUACLIENT
  LEGACYAPI -->|"纯坐标或降级模式"| LEGACYCTRL
  WEBRTCAPI --> WEBRTC

  CUACLIENT -->|"stdin/stdout JSON-RPC 2.0 (可选 --socket)"| CUADRIVER
  CUADRIVER --> OS
  LEGACYCTRL --> OS
  WEBRTC --> OS
```

### 架构职责划分

- **HTTP / Auth 入口层**：复用 `apiAuthMiddleware`，强制所有 Agent / Cua / MCP 接口校验 `Authorization: Bearer <token>`，拒绝仅携带 `xc_session` Cookie 的调用。
- **Go 服务核心层**：
  - `CuaClient` 负责管理 `cua-driver` 子进程生命周期、并发请求路由、超时与优雅降级；
  - `AgentController` 保留既有像素点击、截屏、键鼠注入、窗口与剪贴板接口，并在 `cua-driver` 不可用或调用纯像素动作时继续提供服务。
- **人类观察与人工接管通道**：WebRTC H.264 媒体流与 `/api/v1/session` 完全不受影响，人类可在浏览器端实时观察 `cua-driver` 的操作过程（含 Agent 合成光标叠加反馈）。

---

## 3. Go 与 Cua Driver 桥接传输选型

本架构选择由 Go 服务端监管一个 **常驻 `cua-driver mcp` stdio JSON-RPC 2.0 子进程**（并支持通过 `--cua-socket` 显式对接外部 `cua-driver serve` 实例），主要基于以下考量：

1. **保持会话与快照状态连续性**：`element_token`（如 `s0000002a:11`）、`since:"latest"` 增量 Diff、光标状态与轨迹录制均绑定在持久 MCP 传输生命周期内；若每次 HTTP 请求临时拉起 `cua-driver call`，会导致上下文丢失与冷启动延迟。
2. **零新增 Go 第三方依赖**：利用 Go 标准库 `os/exec`、`bufio`、`encoding/json` 即可实现行分隔（line-delimited）JSON-RPC 2.0 的 `initialize` / `notifications/initialized` 握手、并发安全的 `id -> response channel` 映射、`context.Context` 超时控制以及异常退出后的自动拉起。
3. **跨平台行为与环境变量一致**：
   - 在 **Linux** 上，`cua-driver mcp` 直接运行直连驱动，Go 进程启动子进程时透传解析后的 `DISPLAY`（来自 `ResolveDesktopDisplay(cfg.Display)`）及 `AT-SPI` 环境变量；
   - 在 **macOS** 上，自动代理至已签名的 `CuaDriver.app` daemon（保留独立 TCC 归属）或显式 `--socket`；
   - 在 **Windows** 上，对接 Session 1+ 本地运行时或命名管道。
4. **优雅降级（Graceful Degradation）**：默认 `--cua-mode=auto` 下，若宿主机未安装 `cua-driver` 二进制或驱动未就绪，`xworkmate-remote-desktop` 仍正常启动并提供 WebRTC 与传统 `/api/v1/desktop/*` 接口，仅对 `/cua/*` 端点返回结构化 `503 cua_unavailable`。

---

## 4. 配置项设计

拟在 [cmd/xworkmate-remote-desktop/main.go](../cmd/xworkmate-remote-desktop/main.go) 的 `Config` 与 `parseFlagsAndEnv` 中扩展以下 CLI 参数与环境变量（遵循“CLI Flag 优先于环境变量”原则）：

| CLI Flag | 环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--cua-mode` | `XRD_CUA_MODE` | `auto` | `auto`（自动探测，缺失则降级）、`on`（强制启用，缺失则启动失败）、`off`（禁用） |
| `--cua-bin` | `XRD_CUA_BIN` | 自动探测 | `cua-driver` 可执行文件路径（默认检索 `PATH` 与 `~/.local/bin/cua-driver`） |
| `--cua-socket` | `XRD_CUA_SOCKET` | 空 | 可选外部 `cua-driver serve` socket/pipe 路径（透传为 `mcp --socket <path>`） |
| `--cua-permission-mode` | `XRD_CUA_PERMISSION_MODE` | `standard` | 权限模式声明：`standard`、`bounded` 或 `unrestricted`（默认不跳过安全校验） |
| `--cua-capability-manifest` | `XRD_CUA_CAPABILITY_MANIFEST` | 空 | 可选能力上限清单文件路径（`bounded` 模式必填） |
| `--cua-approve-capability-manifest` | `XRD_CUA_APPROVE_CAPABILITY_MANIFEST` | `false` | 受信任启动器对上述 capability manifest 的显式批准标记 |
| `--cua-allow-script` | `XRD_CUA_ALLOW_SCRIPT` | `true` | 是否允许通过 REST `/cua/script` 与远程 MCP 调用 `run_script` |
| `--cua-timeout` | `XRD_CUA_TIMEOUT` | `30s` | 单次工具调用默认超时时间（`run_script` 可放宽上限至 `120s`） |

---

## 5. 代码模块规划

### 5.1 拟新增文件

| 文件路径 | 核心职责 |
| :--- | :--- |
| `server/desktop/cua_types.go` | 定义 `SemanticDriver` 接口、`CuaConfig`、`CuaStatus`、语义观测/批量/脚本/校验/动作扩展结构体，便于单元测试 Mock 与解耦 |
| `server/desktop/cua_client.go` | 实现 `CuaClient`：二进制探测、子进程启动与 `initialize` 握手、JSON-RPC 2.0 并发收发、崩溃自动重启、优雅关闭与高频语义方法封装 |
| `cmd/xworkmate-remote-desktop/cua_handlers.go` | 实现 `/api/v1/desktop/cua/*`（及 `/api/desktop/cua/*`）全套语义 REST HTTP Handler、参数校验与统一错误封套 |
| `cmd/xworkmate-remote-desktop/mcp_handler.go` | 实现标准远程 `POST /api/v1/desktop/mcp` JSON-RPC 2.0 处理器（`initialize`、`tools/list`、`tools/call`、`ping`），汇总 `cua-driver` 与兼容 `desktop_*` 工具 |
| `server/desktop/cua_client_test.go` | 基于 Go `TestHelperProcess` 模拟 stdio JSON-RPC 进程，覆盖握手、并发调用、超时取消、重启恢复、降级关闭等测试 |
| `cmd/xworkmate-remote-desktop/cua_handlers_test.go` | 覆盖 Bearer 鉴权（Cookie-only 返回 `401`）、所有 `/cua/*` 端点、`/desktop/mcp` JSON-RPC、`503` 降级与 OpenAPI/Manifest 一致性测试 |

### 5.2 既有文件扩展点

| 既有文件 | 扩展内容 |
| :--- | :--- |
| `cmd/xworkmate-remote-desktop/main.go` | 新增 `cua-*` Flag/Env 解析；在 `Server` 中初始化与持有 `cuaClient`；注册 `/api/desktop/cua/*`、`/api/v1/desktop/cua/*`、`/api/desktop/mcp`、`/api/v1/desktop/mcp` 路由（均经 `apiAuthMiddleware`）；在优雅停机阶段关闭 `cuaClient` |
| `cmd/xworkmate-remote-desktop/agent_handlers.go` | `handleDesktopInfo` 补充 `capabilities.cua_driver` 探测信息；`handleDesktopAction` 识别语义扩展字段与 `backend` 路由，支持透明转发至 `CuaClient` |
| `server/desktop/agent.go` | 扩展 `AgentCapabilities`、`AgentAction`（新增可选语义字段）及 `GenerateMCPManifest`，补充远程 MCP 与 `cua` 语义端点说明 |
| `server/desktop/openapi.go` | 更新 `GenerateOpenAPI()`，补充 `/api/v1/desktop/mcp`、`/api/v1/desktop/cua/*` 与扩展后的 `AgentAction` Schema |

---

## 6. 接口与协议设计

所有新增接口均同时注册 `/api/...` 与 `/api/v1/...` 双前缀，并受 `s.apiAuthMiddleware` 保护（**仅接受 `Authorization: Bearer <token>`，拒绝仅携带 Cookie 的请求**）。

### 6.1 语义化 REST API（`/api/v1/desktop/cua/*`）

| Endpoint | Method | 映射能力与请求/响应语义 |
| :--- | :--- | :--- |
| `/api/v1/desktop/cua/status` | `GET` | 返回驱动可用性、`mode`、二进制路径、版本、权限检查结果（`check_permissions`）、已注册工具数量与当前健康状态 |
| `/api/v1/desktop/cua/tools` | `GET` | 动态代理 `cua-driver` `tools/list`，返回完整可用工具名称与 `inputSchema` |
| `/api/v1/desktop/cua/observe` | `POST` | 封装 `get_window_state`（支持 `pid`、`window_id`、`query`、`max_elements`、`max_depth`、`since:"latest"`、`include_accessibility_tree`）或 `get_desktop_state` |
| `/api/v1/desktop/cua/steps` | `POST` | 封装 `run_steps`（接收 `steps[]`、`session` 与 `observe` 选项），遇错即停并在单次响应返回状态增量 |
| `/api/v1/desktop/cua/script` | `POST` | 封装 `run_script`（沙盒 JavaScript 自动化，受 `--cua-allow-script` 开关与超时上限约束） |
| `/api/v1/desktop/cua/verify` | `POST` | 封装 `verify_state`，用于检查点后置条件校验 |
| `/api/v1/desktop/cua/call` | `POST` | 通用工具直通端点（`{"tool":"...","arguments":{...}}`），直接覆盖 `list_apps`、`list_windows`、`launch_app`、`invoke_menu`、`set_value`、`browser_*`、`start_session` / `end_session` 等全部工具 |

- **不可用响应约定**：当 `--cua-mode=off` 或 `auto` 模式下未检测到 `cua-driver` 时，上述 `/cua/*` 端点统一返回 HTTP `503` 及结构化 JSON：`{"error":"cua_unavailable","message":"..."}`。

### 6.2 远程 MCP JSON-RPC 2.0 端点（`POST /api/v1/desktop/mcp`）

- 暴露标准 Streamable HTTP MCP JSON-RPC 2.0 接口，核心方法包括：
  - `initialize`：返回协议版本、`serverInfo` 与 `capabilities.tools`；
  - `ping`：轻量探活；
  - `tools/list`：聚合暴露 `cua-driver` 全量语义工具与兼容层 `desktop_screenshot`、`desktop_info`、`desktop_action`、`desktop_batch_actions`、`desktop_clipboard`、`desktop_list_windows`、`desktop_focus_window`；
  - `tools/call`：根据工具名自动路由至 `CuaClient` 或 `AgentController` 执行，并返回标准 MCP `content` / `isError` 结果。
- 若 `--cua-allow-script=false`，在 `tools/list` 中屏蔽并在 `tools/call` 中显式拒绝 `run_script`。
- 同步更新 `GET /api/v1/desktop/mcp/manifest` 与 `GET /api/v1/openapi.json`，标注 `POST /api/v1/desktop/mcp` 接入路径与各 `/cua/*` 契约。

### 6.3 既有接口向后兼容增强

1. **`GET /api/v1/desktop/info`**：
   - 在 `AgentCapabilities` 中新增 `cua_driver` 子对象：
     - `available` (`bool`)、`mode` (`string`)、`version` (`string`, optional)
     - `accessibility_tree` (`bool`)、`element_tokens` (`bool`)、`batch_steps` (`bool`)、`script_sandbox` (`bool`)、`mcp_jsonrpc` (`bool`)
   - 外部 Agent 启动时可先探测 `/info`，自动识别是否切换至语义控制链路。
2. **`POST /api/v1/desktop/action`**：
   - 在 `AgentAction` 中新增可选字段：`element_token`、`pid`、`window_id`、`menu_path`、`delivery_mode`、`session`、`backend`（`auto` | `cua` | `legacy`）。
   - **路由规则**：
     - 当指定 `backend:"cua"` 或携带语义字段（如 `element_token`、`menu_path`）时，优先路由至 `CuaClient` 执行；
     - 仅传入 `(x, y)` 等既有像素字段且未指定 `backend:"cua"` 时，保持走原有 `AgentController` 路径，确保老版本客户端零回归。

---

## 7. 安全与权限边界

1. **认证严格隔离**：
   - 所有 `/api/v1/desktop/*`、`/api/v1/desktop/cua/*` 与 `/api/v1/desktop/mcp` 均必须挂载 `apiAuthMiddleware`，强制校验 `Authorization: Bearer <token>`；浏览器 SSO Cookie（`xc_session`）仅可用于 Web UI 与 WebRTC 会话路由，不可用于 Agent 控制平面。
2. **`session` 与权限解耦**：
   - 透传给 `cua-driver` 的 `session` 参数仅作为生命周期与增量快照标识，绝不视作调用者身份或授权凭据。
3. **最小权限运行时**：
   - `CuaClient` 默认以 `standard` 权限模式运行，严禁隐式注入 `--dangerously-bypass-approvals`；如需收敛工具/资源访问边界，通过 `--cua-permission-mode=bounded` 配合 `--cua-capability-manifest` 与 `--cua-approve-capability-manifest` 显式声明。
4. **脚本与输入防护**：
   - 提供 `--cua-allow-script` 独立开关控制 `run_script` 开放状态；
   - HTTP 请求体维持读取上限保护（`io.LimitReader`），每次 MCP/REST 调用均绑定 `context.WithTimeout` 防止工具调用无限期挂起。

---

## 8. 跨平台运行时与环境约束

| 目标平台 | 运行时与窗口环境依赖 | 权限与无障碍前置要求 |
| :--- | :--- | :--- |
| **Linux (X11 / Xvfb)** | `cua-driver mcp` 直连宿主会话；Go 进程需向子进程正确注入 `DISPLAY` | 宿主机（尤其 Xvfb 无头容器环境）需安装并启动 `at-spi2-core`（D-Bus AT-SPI2 总线），并在桌面会话中设置 `ACCESSIBILITY_ENABLED=1` 与 `GTK_MODULES=gail:atk-bridge`，否则部分应用无障碍树将退化为空 |
| **macOS (darwin)** | `cua-driver mcp` 默认通过签名 `CuaDriver.app` daemon 代理，也可通过 `--cua-socket` 对接显式守护进程 | 需提前授予 `CuaDriver.app` **辅助功能（Accessibility）** 与 **屏幕与系统音频录制（Screen Recording）** TCC 权限（`cua-driver doctor` / `cua-driver test --json` 可核验） |
| **Windows** | `cua-driver mcp` 对接用户交互桌面（Session 1+）或 `--cua-socket` 命名管道 | 需确保服务运行在对应交互桌面会话内，以访问 UI Automation（UIA）控件树与屏幕采集 |

---

## 9. 分阶段实施路线与验证策略

### Phase 1：本机宿主机语义底座、API 与远程 MCP（首期交付）

1. **核心基础设施**：新增 `server/desktop/cua_types.go` 与 `server/desktop/cua_client.go`，完成常驻 `cua-driver mcp` 子进程管理、握手、并发路由、超时取消与 `auto/on/off` 降级逻辑。
2. **HTTP / MCP 接入**：新增 `cua_handlers.go` 与 `mcp_handler.go`，扩展 `main.go` 配置项与路由，完成 `/api/v1/desktop/cua/*` 与 `POST /api/v1/desktop/mcp`。
3. **向后兼容增强**：更新 `agent.go`、`agent_handlers.go` 与 `openapi.go`，打通 `/desktop/info` 能力探测与 `/desktop/action` 语义路由。
4. **测试与文档**：
   - **零外部依赖单元测试**：`cua_client_test.go`（Go `TestHelperProcess` 模拟 stdio MCP 进程）与 `cua_handlers_test.go`（鉴权、协议、降级 `503`、Schema 校验），确保标准 `go test ./...` 在任意 CI 环境稳定通过；
   - **可选实机集成测试**：通过环境变量门控（如 `XRD_TEST_LIVE_CUA=1`）验证真实 `cua-driver` 的 `list_windows` -> `get_window_state` -> `run_steps` 闭环；
   - 更新仓库 `README.md`，补充配置参数表、REST / 远程 MCP 接入示例及 Linux AT-SPI2 部署说明。

### Phase 2：跨 Peer 网关转发与 Web UI 状态可视化（后续演进）

1. **ControlGateway 跨端语义控制**：在 [server/desktop/control_gateway.go](../server/desktop/control_gateway.go) 中扩展 `cua.call` / `cua.result` WebSocket 控制帧，使通过 WebSocket 注册到中心网关的远端 macOS / Windows Peer 也能对外暴露统一的 Cua 语义控制能力。
2. **Web UI 状态指示**：在 `cmd/xworkmate-remote-desktop/web/index.html` 状态栏展示宿主端 `Cua Driver` 就绪状态与最近一次语义操作提示，便于人类值守与观测。
