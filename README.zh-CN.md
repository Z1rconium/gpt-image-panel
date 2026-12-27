<div align="center">
  <br />
  <img src="frontend/static/favicon.svg" alt="GPT Image Panel logo" width="128" height="128" />

  <h1>GPT Image Panel</h1>

  <hr />

  <p>
    <strong>自托管的 GPT 兼容图像生成与编辑面板。</strong>
  </p>

  <p>
    <a href="./README.md">English</a> ·
    <a href="#简体中文">简体中文</a> ·
    <a href="./README.zh-TW.md">繁體中文</a>
  </p>

  <p>
    <img alt="CI passing" src="https://img.shields.io/badge/CI-passing-2cc653?logo=github&logoColor=white" />
    <img alt="Release v3.0.6" src="https://img.shields.io/badge/release-v3.0.6-0e8dcc" />
    <img alt="Go 1.24" src="https://img.shields.io/badge/Go-1.24-00ADD8?logo=go&logoColor=white" />
    <img alt="Node.js 24" src="https://img.shields.io/badge/Node.js-24-339933?logo=node.js&logoColor=white" />
    <img alt="SvelteKit 3" src="https://img.shields.io/badge/SvelteKit-3-FF3E00?logo=svelte&logoColor=white" />
    <img alt="License CC BY-NC 4.0" src="https://img.shields.io/badge/License-CC_BY--NC_4.0-6f42c1" />
    <img alt="Image GHCR" src="https://img.shields.io/badge/GHCR-gpt--image--linux-1f6f8b?logo=github&logoColor=white" />
  </p>
</div>

<a id="简体中文"></a>

## 概述

GPT Image Panel 是一个用于图像生成、编辑与图库管理的 Web 界面，数据保存在你自己的服务器上。它连接外部的 GPT 兼容图像 API，并把图片与元数据存入本地 SQLite。

本项目只是一个控制面板，不提供、不代理、不转售、也不修改任何上游模型服务。生成能力、计费、账号权限与内容策略均来自你配置的服务商。

## 功能

- **生成**：支持 `/v1/images/generations`、`/v1/responses` 以及 OpenAI 兼容的 `/v1/chat/completions`。**GPT Image 2.6**（`flare`/`sunburst`）支持复杂度控制、矢量 SVG、动画 GIF 与标注引导编辑；默认模型仍为 `gpt-image-2`。
- **编辑**：通过 `/v1/images/edits` 进行，内置蒙版编辑器（画笔/形状/套索、羽化、补洞）与标注编辑器。蒙版编辑结果会贴回未修改的原图区域，并带颜色漂移防护。
- **AI Assistant 与 Agent 模式**：提示词改写/检查/变体、参数推荐、任务诊断，以及由模型规划并通过任务队列执行的多轮 Agent 对话——支持批量、有依赖的后续轮次与 `@` 引用历史图片，历史保存在服务端且流式可续传。需要端点模型支持 function calling。
- **任务队列**：基于 SQLite，支持 SSE 进度、取消、重试、持久化历史与共享并发限制。可选流式预览（1–10 张），展示 token 用量与估算美元费用。
- **API 预设**：base URL/path/key、健康检查、SOCKS5 代理、webhook、环境变量引用式密钥，以及能力开关（`supports_mask`、`prompt_guard`）；预设可导出/导入并通过链接分享，密钥绝不包含在内。
- **参考素材包**：有序的图库收藏夹，可作为多图编辑的参考源，也可在 Agent 对话中用 `@别名` 引用。
- **图库**：游标分页、搜索筛选、收藏、收藏夹、灯箱、批量操作、ZIP 导入导出与缩略图；可选 Cloudflare R2 备份同步（本地 SQLite 与图片仍是唯一真实来源）。
- **安全**：访问密钥、IP/Host 白名单、可信代理头、CSRF 检查、CSP nonce，以及可选的 JSON/Prometheus 指标。

## 快速开始

### 一键部署 Prompt

将下面的 Prompt 交给 AI Agent（如 Claude Code、Codex CLI），即可在 Linux 服务器上自动完成 Docker 部署：

```text
请帮我在这台 Linux 服务器上用 Docker 部署 GPT Image Panel。

1. 检查 Docker Engine 与 Compose 插件是否已安装；缺失则先安装并启动。
2. 克隆仓库并进入目录：git clone https://github.com/Z1rconium/gpt-image-panel.git && cd gpt-image-panel
3. 准备存储目录：sudo mkdir -p images data/logs && sudo chown -R 1001:1001 images data
4. 从 .env.example 生成 .env 并设置强随机 ACCESS_KEY；妥善保管，切勿提交到 git。
5. 执行 docker-compose up -d --force-recreate，然后确认 http://127.0.0.1:9090/health 返回 200。
6. 部署完成后告诉我访问方式（Compose 只绑定回环地址——说明如何对外提供服务，例如反向代理），并提醒我首次登录后修改密钥。

任何一步失败时，先展示错误信息、说明原因并修复后再继续。
```

### 准备存储目录

在 Linux 上使用 Docker 默认的 UID/GID 映射时，容器以 `1001:1001` 写入挂载目录。请在宿主机的项目目录中执行：

```bash
sudo mkdir -p images data/logs
sudo chown -R 1001:1001 images data
```

### Docker Compose

```bash
cp .env.example .env
# 修改 .env：设置 ACCESS_KEY 与上游 API 凭据
docker-compose up -d --force-recreate
```

打开 `http://127.0.0.1:9090`。Compose 使用明文 HTTP，本地使用时需关闭 Secure cookie：

```bash
ACCESS_COOKIE_SECURE=false ACCESS_KEY_COOKIE_NAME=gpt_image_access docker-compose up -d --force-recreate
```

通过 HTTPS 提供服务时请保持 `ACCESS_COOKIE_SECURE=true`。若本地测试想跳过访问校验，可留空 `ACCESS_KEY` 并设置 `ALLOW_UNAUTHENTICATED=true`。

> **单工作区信任模型**：`ACCESS_KEY` 只解锁一个共享工作区，不会创建独立用户账号，也不会隔离对话、图库、设置或费用。请勿把密钥分享给不可信的人，也不要把实例公开给多用户使用。`ALLOW_UNAUTHENTICATED=true` 仅适用于可信的本机回环测试环境。

### Docker

```bash
docker build -t gpt-image-panel .
docker run -d --name gpt-image-panel \
  -p 127.0.0.1:9090:9090 \
  -e ACCESS_KEY=change-me \
  -e ACCESS_COOKIE_SECURE=false \
  -e ACCESS_KEY_COOKIE_NAME=gpt_image_access \
  -v $(pwd)/images:/app/images \
  -v $(pwd)/data:/app/data \
  gpt-image-panel
```

多阶段镜像会编译前端构建产物与启用 CGO（libvips 与 SQLite FTS5）的 Go 二进制。运行时基于 Alpine（musl），只带服务实际会用到的加载器：`vips-heif`（HEIC/HEIF/AVIF）、`vips-magick` 加 ImageMagick 的编解码模块（BMP/ICO）以及 librsvg（SVG）。所有阶段都在构建机上执行：目标架构与本机不同时，Go 阶段改用 Zig 交叉工具链（`zig cc -target <arch>-linux-musl`），配合 `apk --arch` 安装的目标架构 libvips 头文件与库做交叉编译；运行时根文件系统同样由原生 `apk --arch` 加 `fc-cache --sysroot` 组装（最终阶段只剩 FROM + COPY），因此在 amd64 主机上构建 arm64（或反过来在 arm64 上构建 amd64）全程没有任何构建步骤走 QEMU 模拟。`--local` 会按本机架构构建；原生节点（`REMOTE_ENDPOINT=ssh://… deploy/buildx-builder.sh`）已不再是提速的必需项。若 Docker Hub 或 Alpine CDN 访问缓慢，可替换基础镜像与镜像源：

```bash
docker build \
  --build-arg GO_BASE_IMAGE=docker.m.daocloud.io/library/golang:1.24-alpine \
  --build-arg RUNTIME_BASE_IMAGE=docker.m.daocloud.io/library/alpine:3.23 \
  --build-arg NODE_BASE_IMAGE=docker.m.daocloud.io/library/node:24-alpine \
  --build-arg APK_MIRROR=mirrors.tuna.tsinghua.edu.cn \
  --build-arg ZIG_MIRROR=https://pkg.machengine.org/zig \
  -t gpt-image-panel .
```

### 反向代理（Caddy）

```caddyfile
panel.example.com {
    reverse_proxy 127.0.0.1:9090
}
```

使用 HTTPS 时需设置匹配的来源与 Host 白名单：

```dotenv
PUBLIC_ORIGIN=https://panel.example.com
ALLOWED_HOSTS=panel.example.com
ACCESS_COOKIE_SECURE=true
```

自动 HTTPS 要求域名解析到本机且 `80`/`443` 端口可达；若前面有 CDN 代理，其边缘证书需覆盖完整域名。Caddy 若运行在容器内，`127.0.0.1` 指向的是该容器，应改用应用服务名。

### 常见问题

| 现象 | 原因与处理 |
| --- | --- |
| `mkdir images/thumbs: permission denied` | 容器无法写入挂载的宿主机目录。先[准备存储目录](#准备存储目录)，再重新启动容器。 |
| `400 Bad Request: Host is not allowed` | `Host` 头与 `ALLOWED_HOSTS` / `PUBLIC_ORIGIN` 不匹配。修正拼写后执行 `docker-compose up -d --force-recreate`。 |
| 明文 HTTP 下登录循环 | `ACCESS_COOKIE_SECURE=true` 会阻止 HTTP 存储 cookie。直接 HTTP 测试时设为 `false` 并覆盖 cookie 名。 |
| 保存预设失败 | 使用绑定相同用途与来源的密钥引用，或在合适场景下启用明文密钥。 |

## 配置

全部环境变量与默认值见 **[CONFIGURATION.md](CONFIGURATION.md)**；`.env.example` 列出了常用项。

配置按三层解析：**环境变量**（进程启动时读取一次）、**Overall Config**（通过 `/api/settings/overall-config` 持久化到 SQLite 的覆盖值，可热加载的键立即生效）、**Web 设置**（API 预设、提示词优化器、AI Assistant、R2、NodeImage——一经保存，对应的环境变量不再生效）。Compose 只转发 `docker-compose.yml` 中列出的变量。

| 变量 | 用途 |
| --- | --- |
| `ACCESS_KEY` / `ALLOW_UNAUTHENTICATED` / `TURNSTILE_*` | 访问校验（除非允许未认证，否则必填）；可选 Cloudflare Turnstile。 |
| `DEFAULT_API_URL` / `DEFAULT_API_KEY` / `DEFAULT_API_PATH` | 默认上游预设。建议用 `${OPENAI_API_KEY}` 这类环境变量引用。 |
| `PUBLIC_ORIGIN` / `ALLOWED_HOSTS` | 反向代理 Host/CSRF 加固，必须与实际域名一致。 |
| `MAX_ACTIVE_GENERATE_JOBS` / `MAX_QUEUED_GENERATE_JOBS` | 并发图像单元上限与队列容量（超出返回 `429`）。 |
| `IMAGES_DIR` / `DATA_DIR` / `DATABASE_FILE` / `LOG_LEVEL` | 存储路径与日志。 |
| `AI_ASSISTANT_*` / `PROMPT_OPTIMIZER_*` | Assistant 与优化器端点；Assistant 默认开启。 |
| `R2_*` / `NODEIMAGE_API_KEY` | 可选图库备份与 NodeImage 上传。 |
| `SECRET_REGISTRY_JSON` | 声明 `${ENV_VAR}` 引用及其用途、来源绑定。 |
| `ENABLE_METRICS` | 启用 JSON/Prometheus 指标。 |

开启 `ENABLE_METRICS=true` 后，`/api/metrics` 会暴露 SQLite 协调与图像单元租约诊断（`lease_lost` 应保持为 0）。

## 使用

1. 打开面板，用 `ACCESS_KEY` 解锁。顶部按钮可在英文与简体中文间切换。
2. 在**设置**中创建或选择 API 预设（base URL、路径、模型、响应格式、API 密钥或环境变量引用）。按需配置 SOCKS5 代理、webhook、提示词优化器、AI Assistant、R2 备份或 NodeImage 上传，保存后运行健康检查。
3. 输入提示词生成图片，或上传/选择源图进行编辑。
4. 使用**图库**复用、筛选、收藏、批量操作、导入导出与 R2 同步。

**预设**：`/?apiUrl=https://api.example.com&apiModel=gpt-image-2` 会提示用该 URL 与模型创建预设——确认前不会保存任何内容，参数会从地址栏移除（`?model=` 是图库筛选参数，故此处用 `apiModel`）。**导出**下载不含密钥的版本化 JSON 包，**分享链接**复制 `?preset=` 链接，**导入**会先预览文件、剪贴板 JSON 或分享链接再应用。

**Agent 模式**：在设置 → AI Assistant 中启用并选择支持 function calling 的模型，然后在顶部切换到 **Agent**。用 `@round-1-image-1` 引用之前的图片，可附加图库图片，按 Ctrl/Cmd+Enter 发送；Stop 取消正在进行的回复。**作为新分支发送**与**重新生成**会创建历史轮次的同级分支，**对话路径**可在刷新后恢复任意路径——切换路径不会中止任务，只有执行路径上的祖先会进入模型历史。联网搜索默认关闭，需端点支持 `/v1/responses`；不兼容的配置会阻止提交而不是静默重试。联网搜索与图片生成/编辑互斥：启用搜索后本轮禁用图片工具，显式同时请求两者会收到 HTTP 422。设置中三个模型输入框右侧的下拉列出当前接口的模型：首次打开才加载，中转上线新模型后点刷新即可看到；列表外的 ID 仍可手填并原样保存。编辑器的**本轮模型**只对下一条消息及其工具轮次生效：发送后自动恢复为跟随设置，切换会话、分支或更换助手连接时也会清除；模型列表不可用时会给出提示，并按设置中的模型继续发送。

### GPT Image 2.6

`gpt-image-2.6-flare` 适合快速迭代，`gpt-image-2.6-sunburst` 适合精细构图与精确编辑。两者均支持 `auto/low/medium/high/xhigh/max` 质量档位，**复杂度**独立于质量控制规划。

- **标注编辑**：在浏览器中绘制或上传透明 PNG 图层。标注作为 `markup` 单独发送，绝不与原图合并。标注与蒙版互斥。
- **SVG**：单个矢量结果，预览与下载保留矢量原件，图库使用栅格缩略图。**GIF**：2–64 帧，每帧 20–2000 ms（默认 9 帧 × 200 ms）。两者均为生成专用：不支持参考图、蒙版、标注或流式预览。
- 内置 2.6 费率：文本输入 $5/M、图像输入 $8/M、图像输出 $30/M tokens，可用 `IMAGE_COST_RATES_JSON` 覆盖。

Docker 镜像已包含 libvips/librsvg 运行时；本地开发需安装对应开发包（如 `apt-get install libvips-dev`），SVG 栅格化在沙箱子进程中运行。

### 蒙版编辑与贴回

编辑流程内置蒙版编辑器（画笔/橡皮擦/形状/套索、羽化、磁吸吸附），也可导入 PNG 蒙版；保存的蒙版写入 `MASKS_DIR`，重试时在确认源图匹配后恢复。默认（`MASK_PASTE_BACK_DEFAULT=true`）只有蒙版内的像素来自模型，其余部分还原为未修改的原图；颜色漂移防护会跳过模型改动蒙版外像素的情况。可在单次编辑中关闭，或在预设中设 `supports_mask=false` 以适配拒绝蒙版上传的上游。

### 支持的上游路径

| 路径 | 说明 |
| --- | --- |
| `/v1/images/generations` | 标准生成；从 `data[]` 读取图像数据。 |
| `/v1/responses` | 从 `image_generation_call` 输出项读取 base64 图片。 |
| `/v1/chat/completions` | 从消息或 SSE 分块中提取图片 URL/base64。 |
| `/v1/images/edits` | 以 multipart 发送源图与支持的编辑参数。 |

`/v1/responses` 与 `/v1/chat/completions` 会禁用尺寸/质量/格式/压缩/数量/背景控制，因为这些路径的参数约定不同。

### 自定义异步供应商

接受任务后异步完成的网关可以用声明式 JSON 映射替代 OpenAI 路径：在设置中选择**自定义异步供应商**并粘贴映射。流程为提交 → 轮询至终态 → 读取图片；路径仅支持 `$.a.b[0]` 与 `[*]`。v2 映射新增任务 ID 轮询（`poll.task_id_path` + `poll.url_template`）与 `"mode": "sync"`（提交响应已含图片时使用）。状态/结果/取消 URL 必须同源并通过 SSRF 检查，图片下载不携带凭据。中断的单元会从持久化的任务 ID 继续轮询而非重提，失败的单元保留脱敏记录在**任务历史 → 诊断**中。

### 流式预览与费用

流式预览对 Images 生成/编辑与 `/v1/responses` 可选开启（1–10 张、1–3 帧中间图），每张图片是独立的队列单元。若上游拒绝 `stream`/`partial_images`，任务会以明确错误失败，而不是静默地改用非流式重试——后者可能导致重复计费。中间帧仅存于服务端内存，重启后即消失。**估算费用不是账单**——它仅根据上游实际返回的 `usage` 计算；缺少用量或模型价格时，界面会说明原因而不是显示 `$0.00`。

### 图库与通知

- 桌面端可拖拽框选或使用 Ctrl/⌘/Shift；触屏上横向滑动可切换卡片。灯箱支持双指/双击缩放，长按可下载/收藏/编辑。
- ZIP 导出包含收藏夹名称、素材包别名与成员顺序；导入会恢复并处理名称冲突（单次导入上限 10,000 张图片）。
- **工作区偏好 → 任务完成时通知**默认关闭；页面在后台时，每个图像任务或 Agent 轮次通知一次。需要在页面关闭后仍能送达的场景请使用 Webhook。
- 排队中的任务会冻结非密钥的服务商设置；修改预设的 API 来源会中止排队任务，而不是把更新后的凭据发往旧来源。

## 开发

### 项目结构

```text
backend-go/
  cmd/gpt-image-panel/  # 单一二进制：serve、migrate、healthcheck
  internal/             # api、config、core、integrations、runtime、schemas、services、store
backend/tests/          # 黑盒 HTTP 契约测试（pytest）
contracts/              # 冻结的 v2 契约快照
frontend/               # SvelteKit 应用（src/lib、src/routes、tests）
deploy/                 # nginx.conf、多架构发布脚本
Dockerfile  docker-compose.yml  .env.example
```

### 架构

- **后端**：Go 单一二进制（`backend-go/cmd/gpt-image-panel`），负责 HTTP/SSE、SQLite 迁移、后台调度、libvips 图像处理与静态资源服务。
- **前端**：SvelteKit 静态应用；生产环境由后端提供 `frontend/build/`。
- **存储**：图片在 `images/`（缩略图在 `images/thumbs/`），SQLite 在 `data/app.sqlite3`，日志在 `data/logs/`。
- **协同机制**：任务、租约、SSE 槽位与调度器归属均使用 SQLite 租约。
- **技术栈**：Go 1.24、go-sqlite3（`sqlite_fts5`）、libvips、librsvg、AWS SDK v2 · SvelteKit 3、TypeScript、Tailwind CSS 4 · Playwright、pytest（黑盒契约测试）。浏览器基线：Chrome 111+、Safari 16.4+、Firefox 128+。

### 本地开发

```bash
cd backend-go
go test -tags sqlite_fts5 ./...
cd ..
npm --prefix frontend install
ALLOW_UNAUTHENTICATED=true npm run backend:dev
```

另开一个终端：

```bash
npm run frontend:dev
```

打开 `http://localhost:5173`；Vite 会把 `/api` 与 `/health` 代理到 `127.0.0.1:9090` 的 Go 后端。生产模式冒烟测试：

```bash
npm run frontend:build
cd backend-go && CGO_ENABLED=1 go build -tags sqlite_fts5 -o bin/gpt-image-panel ./cmd/gpt-image-panel && cd ..
ALLOW_UNAUTHENTICATED=true ./backend-go/bin/gpt-image-panel serve
```

### 测试

```bash
cd backend-go && go vet -tags "sqlite_fts5 testhooks" ./... && go test -race -tags "sqlite_fts5 testhooks" ./... && cd ..
npm run frontend:check
npm --prefix frontend run test:unit
python -m pip install -r backend/requirements-contract.txt
npm run test:contract
npm run test:e2e
```

Go 测试、`frontend:check`、`test:unit` 与黑盒 HTTP 契约套件（基于编译后的 `gpt-image-panel-testhooks`）均可运行。打包与 Worker 检查针对生产构建，需先执行 `npm run frontend:build`（`check:bundle`、`check:worker-build`）。可选性能测试为 `npm run test:e2e:perf`。若缺少 Playwright 浏览器，执行 `npm --prefix frontend exec playwright install chromium`。

### 贡献者约定

- 浏览器请求一律经 `/api/*` 同源访问；职责边界：路由在 `api/routers/`，DTO 与校验在 `schemas/`，持久化在 `store/`，上游与云存储客户端在 `integrations/`，业务编排在 `services/`，前端镜像类型在 `frontend/src/lib/api/types/`。
- 除非有意做破坏性变更，否则保持公共契约稳定：路径、方法、状态码、cookie、SSE 事件名、响应结构与队列生命周期（`contracts/` 保留冻结的 v2 快照）。
- 保持校验集中：图片字节校验、安全路径、SSRF 相关 URL 处理与密钥脱敏。
- 新增环境变量时，需同步更新 `backend-go/internal/config/`、`CONFIGURATION.md`、`.env.example`，以及可在 Compose 配置时更新 `docker-compose.yml`。
- 切勿提交运行时产物：`images/`、`data/`、`backend-go/bin/`、`frontend/build/`、`.svelte-kit/`、Playwright 报告、数据库或日志。

## 路线图

Python 至 Go 的后端迁移已完成：自 **`v3.0.0-beta.1`** 起，生产运行时为单一 Go 二进制。当前 SQLite schema 为 44 版；回退前请备份 `./data`，新版 schema 与 `v2.0.1` 不兼容。各版本详情见[更新日志](CHANGELOG.md)。

## 许可证

本项目采用 [CC BY-NC 4.0](./LICENSE)（Creative Commons Attribution-NonCommercial 4.0 International）许可。
