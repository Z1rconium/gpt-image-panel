<div align="center">
  <br />
  <img src="frontend/static/favicon.svg" alt="GPT Image Panel logo" width="128" height="128" />

  <h1>GPT Image Panel</h1>

  <hr />

  <p>
    <strong>自託管的 GPT 相容圖片生成與編輯面板。</strong>
  </p>

  <p>
    <a href="./README.md">English</a> ·
    <a href="./README.zh-CN.md">简体中文</a> ·
    <a href="#繁體中文">繁體中文</a>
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

<a id="繁體中文"></a>

## 概述

GPT Image Panel 是一個用於圖片生成、編輯與圖庫管理的 Web 介面，資料儲存在你自己的伺服器上。它連接外部的 GPT 相容圖片 API，並將圖片與中繼資料存入本機 SQLite。

本專案只是一個控制面板，不提供、不代理、不轉售、也不修改任何上游模型服務。生成能力、計費、帳號權限與內容政策均來自你設定的服務商。

## 功能

- **生成**：支援 `/v1/images/generations`、`/v1/responses` 以及 OpenAI 相容的 `/v1/chat/completions`。**GPT Image 2.6**（`flare`/`sunburst`）支援複雜度控制、向量 SVG、動畫 GIF 與標註引導編輯；預設模型仍為 `gpt-image-2`。
- **編輯**：透過 `/v1/images/edits` 進行，內建遮罩編輯器（畫筆/形狀/套索、羽化、補洞）與標註編輯器。遮罩編輯結果會貼回未修改的原圖區域，並具備色彩漂移防護。
- **AI Assistant 與 Agent 模式**：提示詞改寫/檢查/變體、參數建議、工作診斷，以及由模型規劃並透過工作佇列執行的多輪 Agent 對話——支援批次、有相依性的後續輪次與 `@` 引用歷史圖片，歷史儲存在伺服器端且串流可續傳。需要端點模型支援 function calling。
- **工作佇列**：基於 SQLite，支援 SSE 進度、取消、重試、持久化歷史與共用並行限制。選用串流預覽（1–10 張），顯示 token 用量與估算美元費用。
- **API 預設**：base URL/path/key、健康檢查、SOCKS5 Proxy、webhook、環境變數參照式密鑰，以及能力開關（`supports_mask`、`prompt_guard`）；預設可匯出/匯入並透過連結分享，密鑰絕不包含在內。
- **參考素材包**：有序的圖庫收藏夾，可作為多圖編輯的參考來源，也可在 Agent 對話中以 `@別名` 引用。
- **圖庫**：游標分頁、搜尋篩選、收藏、收藏夾、燈箱、批次操作、ZIP 匯入匯出與縮圖；選用 Cloudflare R2 備份同步（本機 SQLite 與圖片仍是唯一真實來源）。
- **安全**：存取密鑰、IP/Host 允許清單、可信任 Proxy Header、CSRF 檢查、CSP nonce，以及選用的 JSON/Prometheus 指標。

## 快速開始

### 一鍵部署 Prompt

將下面的 Prompt 交給 AI Agent（如 Claude Code、Codex CLI），即可在 Linux 伺服器上自動完成 Docker 部署：

```text
請幫我在這台 Linux 伺服器上用 Docker 部署 GPT Image Panel。

1. 檢查 Docker Engine 與 Compose 外掛是否已安裝；缺失則先安裝並啟動。
2. 複製儲存庫並進入目錄：git clone https://github.com/Z1rconium/gpt-image-panel.git && cd gpt-image-panel
3. 準備儲存目錄：sudo mkdir -p images data/logs && sudo chown -R 1001:1001 images data
4. 從 .env.example 產生 .env 並設定強隨機 ACCESS_KEY；妥善保管，切勿提交到 git。
5. 執行 docker-compose up -d --force-recreate，然後確認 http://127.0.0.1:9090/health 回傳 200。
6. 部署完成後告訴我存取方式（Compose 只綁定回環位址——說明如何對外提供服務，例如反向代理），並提醒我首次登入後修改密鑰。

任何一步失敗時，先展示錯誤訊息、說明原因並修復後再繼續。
```

### 準備儲存目錄

在 Linux 上使用 Docker 預設的 UID/GID 對應時，容器以 `1001:1001` 寫入掛載目錄。請在主機的專案目錄中執行：

```bash
sudo mkdir -p images data/logs
sudo chown -R 1001:1001 images data
```

### Docker Compose

```bash
cp .env.example .env
# 編輯 .env：設定 ACCESS_KEY 與上游 API 憑證
docker-compose up -d --force-recreate
```

開啟 `http://127.0.0.1:9090`。Compose 使用明文 HTTP，本機使用時需停用 Secure cookie：

```bash
ACCESS_COOKIE_SECURE=false ACCESS_KEY_COOKIE_NAME=gpt_image_access docker-compose up -d --force-recreate
```

透過 HTTPS 提供服務時請保持 `ACCESS_COOKIE_SECURE=true`。若本機測試想略過存取驗證，可留空 `ACCESS_KEY` 並設定 `ALLOW_UNAUTHENTICATED=true`。

> **單工作區信任模型**：`ACCESS_KEY` 只解鎖一個共用工作區，不會建立獨立使用者帳號，也不會隔離對話、圖庫、設定或費用。請勿將密鑰分享給不可信的人，也不要把執行個體公開給多使用者使用。`ALLOW_UNAUTHENTICATED=true` 僅適用於可信的本機回環測試環境。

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

多階段映像會編譯前端建置產物與啟用 CGO（libvips 與 SQLite FTS5）的 Go 執行檔。執行階段基於 Alpine（musl），只帶服務實際會用到的載入器：`vips-heif`（HEIC/HEIF/AVIF）、`vips-magick` 加 ImageMagick 的編解碼模組（BMP/ICO）以及 librsvg（SVG）。所有階段都在建置機上執行：目標架構與本機不同時，Go 階段改用 Zig 交叉工具鏈（`zig cc -target <arch>-linux-musl`），配合 `apk --arch` 安裝的目標架構 libvips 標頭與函式庫做交叉編譯；執行階段根檔案系統同樣由原生 `apk --arch` 加 `fc-cache --sysroot` 組裝（最終階段只剩 FROM + COPY），因此在 amd64 主機上建置 arm64（或反過來在 arm64 上建置 amd64）全程沒有任何建置步驟走 QEMU 模擬。`--local` 會依本機架構建置；原生節點（`REMOTE_ENDPOINT=ssh://… deploy/buildx-builder.sh`）已不再是提速的必需項。若 Docker Hub 或 Alpine CDN 存取緩慢，可替換基礎映像與鏡像來源：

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

使用 HTTPS 時需設定相符的來源與 Host 允許清單：

```dotenv
PUBLIC_ORIGIN=https://panel.example.com
ALLOWED_HOSTS=panel.example.com
ACCESS_COOKIE_SECURE=true
```

自動 HTTPS 要求網域名稱可解析到本機且 `80`/`443` 連接埠可達；若前方有 CDN 代理，其邊緣憑證需涵蓋完整網域。Caddy 若執行在容器內，`127.0.0.1` 指向的是該容器，應改用應用程式服務名稱。

### 常見問題

| 現象 | 原因與處理 |
| --- | --- |
| `mkdir images/thumbs: permission denied` | 容器無法寫入掛載的主機目錄。先[準備儲存目錄](#準備儲存目錄)，再重新啟動容器。 |
| `400 Bad Request: Host is not allowed` | `Host` 標頭與 `ALLOWED_HOSTS` / `PUBLIC_ORIGIN` 不符。修正後執行 `docker-compose up -d --force-recreate`。 |
| 明文 HTTP 下登入循環 | `ACCESS_COOKIE_SECURE=true` 會在 HTTP 下阻擋 cookie。直接 HTTP 測試時設為 `false` 並覆寫 cookie 名稱。 |
| 儲存預設失敗 | 使用綁定相同用途與來源的密鑰參照，或在合適情境下啟用明文密鑰。 |

## 設定

全部環境變數與預設值見 **[CONFIGURATION.md](CONFIGURATION.md)**；`.env.example` 列出了常用項。

設定分三層解析：**環境變數**（程序啟動時讀取一次）、**Overall Config**（透過 `/api/settings/overall-config` 持久化到 SQLite 的覆寫值，可熱載入的鍵立即生效）、**Web 設定**（API 預設、提示詞優化器、AI Assistant、R2、NodeImage——一經儲存，對應的環境變數不再生效）。Compose 只轉發 `docker-compose.yml` 中列出的變數。

| 變數 | 用途 |
| --- | --- |
| `ACCESS_KEY` / `ALLOW_UNAUTHENTICATED` / `TURNSTILE_*` | 存取驗證（除非允許未驗證，否則必填）；選用 Cloudflare Turnstile。 |
| `DEFAULT_API_URL` / `DEFAULT_API_KEY` / `DEFAULT_API_PATH` | 預設上游預設。建議用 `${OPENAI_API_KEY}` 這類環境變數參照。 |
| `PUBLIC_ORIGIN` / `ALLOWED_HOSTS` | 反向代理 Host/CSRF 強化，必須與實際網域一致。 |
| `MAX_ACTIVE_GENERATE_JOBS` / `MAX_QUEUED_GENERATE_JOBS` | 並行圖片單元上限與佇列容量（超出回傳 `429`）。 |
| `IMAGES_DIR` / `DATA_DIR` / `DATABASE_FILE` / `LOG_LEVEL` | 儲存路徑與日誌。 |
| `AI_ASSISTANT_*` / `PROMPT_OPTIMIZER_*` | Assistant 與優化器端點；Assistant 預設開啟。 |
| `R2_*` / `NODEIMAGE_API_KEY` | 選用圖庫備份與 NodeImage 上傳。 |
| `SECRET_REGISTRY_JSON` | 宣告 `${ENV_VAR}` 參照及其用途、來源綁定。 |
| `ENABLE_METRICS` | 啟用 JSON/Prometheus 指標。 |

開啟 `ENABLE_METRICS=true` 後，`/api/metrics` 會公開 SQLite 協調與圖片單元租約診斷（`lease_lost` 應保持為 0）。

## 使用

1. 開啟面板，以 `ACCESS_KEY` 解鎖。頂部按鈕可在英文與簡體中文間切換。
2. 在**設定**中建立或選擇 API 預設（base URL、路徑、模型、回應格式、API 金鑰或環境變數參照）。視需要設定 SOCKS5 Proxy、webhook、提示詞優化器、AI Assistant、R2 備份或 NodeImage 上傳，儲存後執行健康檢查。
3. 輸入提示詞生成圖片，或上傳/選擇來源圖進行編輯。
4. 使用**圖庫**複用、篩選、收藏、批次操作、匯入匯出與 R2 同步。

**預設**：`/?apiUrl=https://api.example.com&apiModel=gpt-image-2` 會以該 URL 與模型建立預設——確認前不會儲存任何內容，參數會從網址列移除（`?model=` 是圖庫篩選參數，故此處用 `apiModel`）。**匯出**下載不含密鑰的版本化 JSON 套件，**分享連結**複製 `?preset=` 連結，**匯入**會先預覽檔案、剪貼簿 JSON 或分享連結再套用。

**Agent 模式**：在設定 → AI Assistant 中啟用並選擇支援 function calling 的模型，然後在頂部切換到 **Agent**。以 `@round-1-image-1` 引用先前的圖片，可附加圖庫圖片，按 Ctrl/Cmd+Enter 送出；Stop 取消進行中的回覆。**以新分支送出**與**重新生成**會建立歷史輪次的同级分支，**對話路徑**可在重新載入後恢復任意路徑——切換路徑不會中止工作，只有執行路徑上的祖先會進入模型歷史。聯網搜尋預設關閉，需端點支援 `/v1/responses`；不相容的設定會阻止送出而非靜默重試。聯網搜尋與圖片生成/編輯互斥：啟用搜尋後本輪停用圖片工具，明確同時要求兩者會收到 HTTP 422。設定中三個模型輸入框右側的下拉列出目前端點的模型：第一次開啟才載入，中轉上線新模型後按重新整理即可看到；清單外的 ID 仍可手動輸入並原樣儲存。編輯器的**本輪模型**只對下一則訊息及其工具輪次生效：送出後自動回復為跟隨設定，切換對話、分支或更換助手連線時也會清除；模型清單不可用時會提示，並依設定中的模型繼續送出。

### GPT Image 2.6

`gpt-image-2.6-flare` 適合快速迭代，`gpt-image-2.6-sunburst` 適合精細構圖與精確編輯。兩者均支援 `auto/low/medium/high/xhigh/max` 品質檔位，**複雜度**獨立於品質控制規劃。

- **標註編輯**：在瀏覽器中繪製或上傳透明 PNG 圖層。標註以 `markup` 單獨送出，絕不與原圖合併。標註與遮罩互斥。
- **SVG**：單一向量結果，預覽與下載保留向量原件，圖庫使用點陣縮圖。**GIF**：2–64 影格，每格 20–2000 ms（預設 9 格 × 200 ms）。兩者皆為生成專用：不支援參考圖、遮罩、標註或串流預覽。
- 內建 2.6 費率：文字輸入 $5/M、圖片輸入 $8/M、圖片輸出 $30/M tokens，可以 `IMAGE_COST_RATES_JSON` 覆寫。

Docker 映像已內含 libvips/librsvg 執行期；本機開發需安裝對應開發套件（如 `apt-get install libvips-dev`），SVG 點陣化在沙箱子程序中執行。

### 遮罩編輯與貼回

編輯流程內建遮罩編輯器（畫筆/橡皮擦/形狀/套索、羽化、磁吸附附），也可匯入 PNG 遮罩；儲存的遮罩寫入 `MASKS_DIR`，重試時在確認來源圖相符後恢復。預設（`MASK_PASTE_BACK_DEFAULT=true`）只有遮罩內的像素來自模型，其餘部分還原為未修改的原圖；色彩漂移防護會跳過模型更動遮罩外像素的情況。可在單次編輯中關閉，或在預設中設 `supports_mask=false` 以適配拒絕遮罩上傳的上游。

### 支援的上游路徑

| 路徑 | 說明 |
| --- | --- |
| `/v1/images/generations` | 標準生成；從 `data[]` 讀取圖片資料。 |
| `/v1/responses` | 從 `image_generation_call` 輸出項讀取 base64 圖片。 |
| `/v1/chat/completions` | 從訊息或 SSE 分塊中擷取圖片 URL/base64。 |
| `/v1/images/edits` | 以 multipart 送出來源圖與支援的編輯參數。 |

`/v1/responses` 與 `/v1/chat/completions` 會停用尺寸/品質/格式/壓縮/數量/背景控制，因為這些路徑的參數約定不同。

### 自訂非同步供應商

接受工作後非同步完成的閘道可以用宣告式 JSON 對映替代 OpenAI 路徑：在設定中選擇**自訂非同步供應商**並貼上對映。流程為送出 → 輪詢至終態 → 讀取圖片；路徑僅支援 `$.a.b[0]` 與 `[*]`。v2 對映新增工作 ID 輪詢（`poll.task_id_path` + `poll.url_template`）與 `"mode": "sync"`（送出回應已含圖片時使用）。狀態/結果/取消 URL 必須同源並通過 SSRF 檢查，圖片下載不攜帶憑證。中斷的單元會從持久化的工作 ID 繼續輪詢而非重送，失敗的單元保留脫敏記錄於**工作歷史 → 診斷**中。

### 串流預覽與費用

串流預覽對 Images 生成/編輯與 `/v1/responses` 選用開啟（1–10 張、1–3 影格中間圖），每張圖片是獨立的佇列單元。若上游拒絕 `stream`/`partial_images`，工作會以明確錯誤失敗，而不是靜默地改用非串流重試——後者可能導致重複計費。中間幀僅存於伺服器記憶體，重啟後即消失。**估算費用不是帳單**——它僅根據上游實際回傳的 `usage` 計算；缺少用量或模型價格時，介面會說明原因而不是顯示 `$0.00`。

### 圖庫與通知

- 桌面端可拖曳框選或使用 Ctrl/⌘/Shift；觸控螢幕上橫向滑動可切換卡片。燈箱支援雙指/雙擊縮放，長按可下載/收藏/編輯。
- ZIP 匯出包含收藏夾名稱、素材包別名與成員順序；匯入會恢復並處理名稱衝突（單次匯入上限 10,000 張圖片）。
- **工作區偏好 → 工作完成時通知**預設關閉；頁面在背景時，每個圖片工作或 Agent 輪次通知一次。需要在頁面關閉後仍能送達的情境請使用 Webhook。
- 佇列中的工作會凍結非密鑰的供應商設定；變更預設的 API 來源會中止佇列工作，而不是把更新後的憑證送往舊來源。

## 開發

### 專案結構

```text
backend-go/
  cmd/gpt-image-panel/  # 單一執行檔：serve、migrate、healthcheck
  internal/             # api、config、core、integrations、runtime、schemas、services、store
backend/tests/          # 黑盒 HTTP 契約測試（pytest）
contracts/              # 凍結的 v2 契約快照
frontend/               # SvelteKit 應用（src/lib、src/routes、tests）
deploy/                 # nginx.conf、多架構發布指令碼
Dockerfile  docker-compose.yml  .env.example
```

### 架構

- **後端**：Go 單一執行檔（`backend-go/cmd/gpt-image-panel`），負責 HTTP/SSE、SQLite 遷移、背景排程、libvips 圖片處理與靜態資源服務。
- **前端**：SvelteKit 靜態應用；生產環境由後端提供 `frontend/build/`。
- **儲存**：圖片在 `images/`（縮圖在 `images/thumbs/`），SQLite 在 `data/app.sqlite3`，日誌在 `data/logs/`。
- **協同機制**：工作、租約、SSE 槽位與排程器歸屬均使用 SQLite 租約。
- **技術棧**：Go 1.24、go-sqlite3（`sqlite_fts5`）、libvips、librsvg、AWS SDK v2 · SvelteKit 3、TypeScript、Tailwind CSS 4 · Playwright、pytest（黑盒契約測試）。瀏覽器基準：Chrome 111+、Safari 16.4+、Firefox 128+。

### 本機開發

```bash
cd backend-go
go test -tags sqlite_fts5 ./...
cd ..
npm --prefix frontend install
ALLOW_UNAUTHENTICATED=true npm run backend:dev
```

另開一個終端：

```bash
npm run frontend:dev
```

開啟 `http://localhost:5173`；Vite 會將 `/api` 與 `/health` 代理到 `127.0.0.1:9090` 的 Go 後端。生產模式冒煙測試：

```bash
npm run frontend:build
cd backend-go && CGO_ENABLED=1 go build -tags sqlite_fts5 -o bin/gpt-image-panel ./cmd/gpt-image-panel && cd ..
ALLOW_UNAUTHENTICATED=true ./backend-go/bin/gpt-image-panel serve
```

### 測試

```bash
cd backend-go && go vet -tags "sqlite_fts5 testhooks" ./... && go test -race -tags "sqlite_fts5 testhooks" ./... && cd ..
npm run frontend:check
npm --prefix frontend run test:unit
python -m pip install -r backend/requirements-contract.txt
npm run test:contract
npm run test:e2e
```

Go 測試、`frontend:check`、`test:unit` 與黑盒 HTTP 契約套件（基於編譯後的 `gpt-image-panel-testhooks`）皆可執行。打包與 Worker 檢查針對生產建置，需先執行 `npm run frontend:build`（`check:bundle`、`check:worker-build`）。選用效能測試為 `npm run test:e2e:perf`。若缺少 Playwright 瀏覽器，執行 `npm --prefix frontend exec playwright install chromium`。

### 貢獻者約定

- 瀏覽器請求一律經 `/api/*` 同源存取；職責邊界：路由在 `api/routers/`，DTO 與驗證在 `schemas/`，持久化在 `store/`，上游與雲端儲存用戶端在 `integrations/`，業務編排在 `services/`，前端鏡像類型在 `frontend/src/lib/api/types/`。
- 除非有意進行破壞性變更，否則保持公共契約穩定：路徑、方法、狀態碼、cookie、SSE 事件名稱、回應結構與佇列生命週期（`contracts/` 保留凍結的 v2 快照）。
- 保持驗證集中：圖片位元組驗證、安全路徑、SSRF 相關 URL 處理與密鑰脫敏。
- 新增環境變數時，需同步更新 `backend-go/internal/config/`、`CONFIGURATION.md`、`.env.example`，以及可在 Compose 設定時更新 `docker-compose.yml`。
- 切勿提交執行期產物：`images/`、`data/`、`backend-go/bin/`、`frontend/build/`、`.svelte-kit/`、Playwright 報告、資料庫或日誌。

## 路線圖

Python 至 Go 的後端遷移已完成：自 **`v3.0.0-beta.1`** 起，生產執行期為單一 Go 執行檔。目前 SQLite schema 為 44 版；回退前請備份 `./data`，新版 schema 與 `v2.0.1` 不相容。各版本詳情見[更新日誌](CHANGELOG.md)。

## 授權條款

本專案採用 [CC BY-NC 4.0](./LICENSE)（Creative Commons Attribution-NonCommercial 4.0 International）授權。
