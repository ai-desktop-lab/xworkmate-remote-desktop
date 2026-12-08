# XWorkmate Remote Desktop 轻量级浏览器 MCP 架构设计

## 0. 全平台核心栈定位

| 核心组件 | 平台支持 | 职责定位 |
| :--- | :--- | :--- |
| **`xworkmate-remote-desktop`** | **macOS / Windows / Linux（含 Docker）** | WebRTC H.264 画面流、Bearer/SSO 鉴权、统一 MCP 网关（`POST /api/v1/desktop/mcp`）与 `desktop_*` 像素兜底 |
| **`vercel-labs/agent-browser`（默认 Web 引擎）** | **macOS / Windows / Linux（含 Docker）** | 轻量级 Rust `agent-browser mcp`，通过 `--auto-connect` / `--cdp` 直连宿主现有 Chrome，并支持多引擎/云端扩展 |
| **`trycua/cua`（`cua-driver`）** | **macOS / Windows / Linux** | 原生 OS 桌面语义自动化（Accessibility/UIA/AT-SPI2）、系统弹窗与跨应用操作 |

---

## 1. 设计目标与选型结论

`xworkmate-remote-desktop` 需要一套**零独立浏览器内核开销、可直接交互宿主现有 Chrome（复用登录态）**、且跨平台支持良好的 Web 自动化底座，并与现有 `cua-driver`（OS 原生桌面语义控制）及 `desktop_*`（像素兜底）聚合到同一 `POST /api/v1/desktop/mcp` 网关。

采用 **单活可插拔 stdio MCP 后端 (`BrowserClient`)**，默认选用 **`vercel-labs/agent-browser`**（`agent-browser mcp` + `AGENT_BROWSER_AUTO_CONNECT=1` / `--cdp`），同时保留 `playwright-extension` 与 `chrome-devtools` 作为按需切换的可选后端：

| 后端 Profile (`--browser-backend`) | 启动命令 | 空载内存 | 核心适用场景 |
| :--- | :--- | :--- | :--- |
| **`agent-browser`（默认）** | `agent-browser mcp`（`AGENT_BROWSER_AUTO_CONNECT=1` 或 `AGENT_BROWSER_CDP`） | ~10–25 MB（Rust 原生，懒启动） | 跨平台直连现成 Chrome、精简 Accessibility `@e1` 快照省 Token，且支持 `AGENT_BROWSER_ENGINE` / `AGENT_BROWSER_PROVIDER` 扩展多引擎与云端浏览器 |
| `playwright-extension`（可选） | `playwright-mcp --extension` | ~80–150 MB | 宿主机 Chrome 不方便开调试端口，仅通过扩展接管当前标签页 |
| `chrome-devtools`（可选） | `chrome-devtools-mcp --browser-url=...` / `--autoConnect` | ~70–130 MB | 需要 Console / Network / Performance DevTools 深度排障 |

> **为什么不三者同时常驻**：同时挂载 3 个浏览器 MCP 子进程不仅多吃 ~160–310 MB 空载内存，还会造成 `chrome.debugger` 与 CDP 通道互斥，并向 LLM 暴露 60–90+ 个重复工具 Schema 浪费每轮 Prompt Token。通过 `--browser-mode=auto` 懒启动 + 单活切换是资源与 Token 的最优解。

---

## 2. 总体分层与统一 MCP 路由

```mermaid
flowchart TB
  Agent["AI Agent / MCP Client"] -->|"POST /api/v1/desktop/mcp (Bearer)"| MCP["handleMCP (mcp_handler.go)"]
  Agent -->|"GET/POST /api/v1/desktop/browser/*"| BREST["browser_handlers.go"]
  Agent -->|"GET/POST /api/v1/desktop/cua/*"| CREST["cua_handlers.go"]

  MCP -->|"1. Web / Chrome 工具"| BC["BrowserClient (server/desktop/browser_client.go)"]
  MCP -->|"2. OS 原生控件 / 弹窗"| CC["CuaClient (server/desktop/cua_client.go)"]
  MCP -->|"3. desktop_* 像素兜底"| AC["AgentController"]

  BC -->|"stdio JSON-RPC 2.0 (懒启动)"| AB["agent-browser mcp (默认) / playwright-extension / chrome-devtools"]
  AB -->|"--auto-connect / --cdp"| Chrome["宿主现有 Chrome (复用登录态)"]
  AB -.->|"可选扩展"| Engines["Lightpanda / Firefox / Obscura / Browserbase / AgentCore"]
```

### 路由优先级与冲突防重
- `tools/list`：按 `BrowserClient` → `CuaClient` → `desktop_*` 顺序聚合去重。
- `tools/call`：`isLegacyDesktopMCPTool` 优先匹配 `desktop_*`；随后若 `s.browserClient.HasTool(ctx, name)` 命中则路由至 `BrowserClient`；其余转发至 `CuaClient`。
- `/api/v1/desktop/info`：新增 `capabilities.browser_mcp` 字段（`available`、`mode`、`backend`、`auto_connect`、`cdp`、`multi_engine`、`mcp_jsonrpc`）。

---

## 3. 配置项（CLI Flag > 环境变量）

| CLI Flag | 环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--browser-mode` | `XRD_BROWSER_MODE` | `auto` | `auto`（探测二进制并在首次调用时懒启动）、`on`（启动强校验）、`off`（禁用） |
| `--browser-backend` | `XRD_BROWSER_BACKEND` | `agent-browser` | `agent-browser` | `playwright-extension` | `chrome-devtools` |
| `--browser-bin` | `XRD_BROWSER_BIN` | 自动探测 | 自定义可执行文件路径（`agent-browser` 额外探测 `~/.local/bin`） |
| `--browser-auto-connect` | `XRD_BROWSER_AUTO_CONNECT` | `true` | 未指定 CDP URL / Engine / Provider 时默认注入 `AGENT_BROWSER_AUTO_CONNECT=1`（或 `--autoConnect`） |
| `--browser-cdp-url` | `XRD_BROWSER_CDP_URL` | 空 | 显式 CDP 端口或 URL（如 `9222`、`http://127.0.0.1:9222`、`ws://...`） |
| `--browser-engine` | `XRD_BROWSER_ENGINE` | 空 | 仅 `agent-browser` 透传 `AGENT_BROWSER_ENGINE`（`chrome` / `lightpanda` / `firefox` / `obscura`） |
| `--browser-provider` | `XRD_BROWSER_PROVIDER` | 空 | 仅 `agent-browser` 透传 `AGENT_BROWSER_PROVIDER`（`browserbase` / `browserless` / `browseruse` / `kernel` / `agentcore`） |
| `--browser-tools` | `XRD_BROWSER_TOOLS` | 空 | 仅 `agent-browser` 透传 `mcp --tools <profile>`（如 `core`、`all`、`core,network`） |
| `--browser-timeout` | `XRD_BROWSER_TIMEOUT` | `30s` | 单次浏览器 MCP RPC 调用超时 |

---

## 4. 新增 REST 管理端点（需 Bearer 鉴权）

- `GET /api/v1/desktop/browser/status`（兼容 `/api/desktop/browser/status`）：返回当前 `backend`、`running`、`available`、`binary_path`、`args`、`tool_count` 与最近错误。
- `GET /api/v1/desktop/browser/tools`（兼容 `/api/desktop/browser/tools`）：列出当前浏览器后端暴露的 MCP 工具清单。
- `POST /api/v1/desktop/browser/call`（兼容 `/api/desktop/browser/call`）：直接透传调用单个浏览器 MCP 工具（`{"tool": "...", "arguments": {...}}`）。
