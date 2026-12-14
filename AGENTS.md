# Studio Hub — 多代理施工規範、分層驗證與紅線（`AGENTS.md`）

> **所有實作代理（Writer）與驗證代理（Verifier）開工前必讀本檔。**
> 目標：讓任何新加入的代理在 60 秒內明確知道「能動哪裡、不能動哪裡、小改跑什麼快驗、合併跑什麼閘門」，徹底杜絕「改一行等半小時測試」與多代理合併衝突。

---

## 1. 絕對不可違反紅線（Red Lines）

1. **倉庫邊界零污染**：
   - 僅能修改本庫，禁止讀寫其他私有專案。
2. **全程預設零花費（`STUDIO_NO_SPEND=1`）**：
   - 所有自動化測試與壓測必須在 `STUDIO_NO_SPEND=1` 下離線完成；嚴禁呼叫付費生片／生圖雲端 API。
3. **扣點憑證硬隔離（Spend Gate）**：
   - `bridge_mcp` 與一般 `api_key` Token **永遠不得**呼叫確認扣點端點（`POST /api/v1/orders/:id/approve-spend`、`POST /api/v1/billing/reservations`）。
   - 僅瀏覽器 `web_session`（HttpOnly Cookie + `X-CSRF-Token`）允許確認扣點；任何非 Web 請求必回 `403 spend_confirmation_web_only` 並寫入 `audit_events`，資料庫層由 `chk_bridge_mcp_never_spends` 雙重鎖死。
4. **PostgreSQL 交易與鎖序鐵律**：
   - 全局鎖序嚴格遵守：`job_steps` -> `orders` -> `redeem_codes` -> `wallets` -> `credit_reservations`（禁止反向取鎖）。
   - **禁止在 `Transaction(func(tx *gorm.DB))` 內使用外層 `s.db` 查表**（會造成高併發連線池自鎖！交易內一律使用 `tx` 或 `*Tx(tx, ...)` helper）。
   - 扣點預扣（`RESERVE`）與寫入 `job_steps` 必須在同一個 ACID Transaction 完成（零 Dual-Write）。
5. **本地沙盒安全（`studio-bridge`）**：
   - 本地讀寫必須通過 `filepath.Clean` + `filepath.EvalSymlinks` 驗證位於用戶顯式授權的白名單目錄內，嚴禁路徑穿越讀取 `~/.ssh`、`.env` 等敏感檔。
6. **版本控制紀律**：
   - 未經使用者明確指示禁止 `git push`；禁止提交 `.env`、`.cache/`、`bin/`、`web/node_modules/`、`web/dist/`。
   - 開發埠號固定隔離（一律綁 `127.0.0.1`）：Postgres `15432`、Redis `16379`、MinIO `19000`/`19001`、Go API `18080`、Web `15173`。

---

## 2. 多代理檔案所有權邊界（Ownership Zones）

多代理平行開發時，**每位代理只能修改自己被指派的專屬目錄**，禁止跨區偷改他人檔案或共用樞紐檔：

| 區域 | 目錄範圍 | 負責角色 | 禁止他人擅動原因 |
|---|---|---|---|
| **樞紐契約區（Hub）** | `go.mod`、`go.sum`、`internal/db/migrations/`、`pkg/workercontract/`、`internal/httpapi/router.go`、`packs/`、`docs/CONTRACTS_*.md` | **主控（Coordinator）獨佔** | 避免平行修改引發合併衝突；改完先提交 `main` 再派工 |
| **Go 核心後端區** | `internal/{auth,billing,catalog,asset,engine,pack,project,router,security,metrics,realtime,storage}/`、`cmd/{api,worker,migrate,loadtest}/` | Backend Writer | 每個 package 獨立可單測 |
| **本地 MCP 橋接區** | `internal/bridge/`、`cmd/studio-bridge/` | Bridge Writer | 編譯單一跨平台 `.exe`/binary，對接官方 `modelcontextprotocol/go-sdk` |
| **獨立內建渲染區** | `workers/studio_renderer/` | Renderer Writer | 純 Python + Pillow + FFmpeg 零外依賴算圖與合片工人 |
| **前端工作台區** | `web/` | Frontend Writer | React 18 + TS + Vite + Tailwind，依契約獨立建置與測試 |

---

## 3. 分層驗證閘門（Layered Gates — 嚴禁小改跑全套！）

所有代理一律使用 [scripts/check.ps1](scripts/check.ps1)，依改動層級選擇對應閘門：

| 閘門層級 | 執行指令 | 目標耗時 | 涵蓋範圍 | 誰要跑 / 何時跑 |
|---|---|---:|---|---|
| **Tier 0（單包極速）** | `.\scripts\check.ps1 -Package ./internal/<pkg>/...` | **< 2s** | 單一 Go 套件 `go vet` + `go test -count=1` | Writer 每寫完一個函式就跑 |
| **Tier 1（變更受影響）** | `.\scripts\check.ps1 -Fast`（預設） | **< 5s** | 依 `git diff` 自動偵測並只測改到的 Go package、`web/` 或 `workers/`（未動到的直接略過） | Writer 每次小改與交件前必跑 |
| **Tier 1.5（本機全量）** | `.\scripts\check.ps1 -All` | **< 10s** | 全庫 `go vet`、`go build`、Windows `go test -count=1`、`web` typecheck/test/build、Python renderer 單元測試 | 主控整併多個子代理後必跑 |
| **Tier 2（競態安全門）** | `.\scripts\check.ps1 -Race` | **~10–15s** | Linux Docker（`golang:1.26`、`CGO_ENABLED=1`）全套 `go test -race ./...` | 合併進 `main` 前由主控或 Verifier 跑一次 |
| **Tier 3（壓測與煙霧）** | `.\scripts\check.ps1 -Load` | **~5s** | 40 併發扣點競爭 ＋ 8 工人 `SKIP LOCKED` ＋ 200 併發 HTTP 快取認證 ＋ Goroutine 零洩漏檢查 | 改動帳本、鎖、佇列、認證或發版前跑 |

---

## 4. 測試撰寫鐵律（防止測試退化回 30 分鐘）

1. **測試必開平行化**：所有獨立整合測試開頭一律加 `t.Parallel()`。
2. **租戶與佇列完全隔離**：每個測試各自註冊隨機 Email / `workspace_id`、自建隨機 `worker_type` 與獨立 `security.NewRateLimiter(rdb, "test:"+uuid)` 命名空間；**嚴禁清空或鎖住共用資料表**。
3. **測試密碼使用 `bcrypt.MinCost`**：測試環境初始化 `auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost)`（加速 50 倍；正式程式永遠使用預設 `bcrypt.DefaultCost`）。
4. **契約優先，拒絕濫用真瀏覽器與大檔**：
   - 日常協議／MIME／上傳測試一律用幾十位元組的合法檔頭（PNG/MP4 `ftyp`），禁止在測試複製大型素材夾。
   - 禁止無意義 `time.Sleep()` 硬等，改用事件通知或短間隔條件輪詢。
   - 真算圖與真瀏覽器 Playwright 只保留在發布煙霧測試（Tier 3），不塞進日常 Tier 0/1。

---

## 5. 多代理派工與結案回報格式

1. **派工前**：主控先將契約更新於 `docs/CONTRACTS_*.md` 並先提交共用依賴（`go.mod` / `migrations`）。
2. **實作代理交件必附**：
   - 實際新增／修改檔案清單（確認未越界修改他區檔案）。
   - **實跑證明（標註 `RAN`）**：實際執行的分層指令、通過題數與耗時。
   - 未改動任何外部倉庫確認。
