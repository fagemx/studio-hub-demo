# Studio Hub

A short-video workspace built with Go, PostgreSQL and React. Teams can compare takes, re-cut a video and share a credit balance. The local renderer uses Pillow and FFmpeg.

一支短片可能試了三個開場，最後只換掉第二個鏡頭。Studio Hub 把每次產生的素材和製作參數留在原鏡頭下，剪輯時可以選回舊版，和其他鏡頭重新合成。團隊共用一個點數帳戶，送出算圖任務時先預留點數，完成才結算，失敗則退回。

[在瀏覽器試算預扣與退款](https://fagemx.github.io/cases/studio-hub/#ledger) · [看任務改派後怎麼處理遲交的成品](https://fagemx.github.io/cases/studio-hub/#lease)

## 100 點可以接幾筆訂單？

[併發測試](https://github.com/fagemx/studio-hub-demo/blob/5bf1b1a74592c868f092a2e1bca895f2b4b4e6a2/internal/billing/service_test.go#L70-L159) 建立 50 筆不同訂單，用 50 個 goroutine 同時向同一個帳戶各預留 7 點。測試會核對成功與拒絕的筆數，再[從帳本重算餘額](https://github.com/fagemx/studio-hub-demo/blob/5bf1b1a74592c868f092a2e1bca895f2b4b4e6a2/internal/billing/service_test.go#L128-L159)。

| 初始點數 | 預留成功 | 餘額不足 | 已預留 | 可用餘額 |
| ---: | ---: | ---: | ---: | ---: |
| 100 | 14 筆 | 36 筆 | 98 點 | 2 點 |

這組測試直接呼叫 Go 服務，連接 PostgreSQL，驗證多人爭用餘額時的帳務結果。沒有經過 HTTP，也沒有量測算圖速度或每秒吞吐量。

## 確認扣點後斷線，再按一次會怎樣？

如果伺服器已經預留點數，用原報價和相同的請求識別碼重送，就能取回原來的算圖任務。即使報價剛過期，也不用再扣一次點數。

另一個分頁若沿用同一個識別碼，卻送出舊報價，過去也會收到成功回覆。現在 API 會回報衝突（HTTP 409）。[看修正前後的差別與併發測試](https://github.com/fagemx/studio-hub-demo/pull/1)

如果斷線期間算圖失敗、點數已退回，重送原請求時，工作台會顯示「這筆任務已退款」。[只有新任務入列時](https://github.com/fagemx/studio-hub-demo/pull/2)，伺服器才會發出 `order.paid_queued` 事件並喚醒工作者。

## 三個設計決定

- **同一個帳戶依序扣點。** [帳務服務](https://github.com/fagemx/studio-hub-demo/blob/5bf1b1a74592c868f092a2e1bca895f2b4b4e6a2/internal/billing/service.go#L304-L368) 先鎖定訂單與錢包，再核對餘額和請求識別碼。共用同一個錢包的訂單需要等鎖，換來的是每筆都依最新餘額判斷。重送相同請求會取回原結果。
- **預留點數和建立任務一起提交。** [任務服務](https://github.com/fagemx/studio-hub-demo/blob/80984fa81014cf6fe1032dbcc27efa9cf5c79e66/internal/engine/service.go#L514-L662) 把兩個步驟放在同一筆 PostgreSQL 交易裡。[失敗測試](https://github.com/fagemx/studio-hub-demo/blob/5bf1b1a74592c868f092a2e1bca895f2b4b4e6a2/internal/engine/reservation_approval_test.go#L144-L196) 刻意讓任務寫入失敗，確認點數沒有被占用，重試後只建立一筆任務。
- **逾時的工作者不能蓋掉新結果。** 工作者用 `FOR UPDATE SKIP LOCKED` 領取任務，每次領取都會取得新的租約版本。舊工作者即使稍後回報，也無法用過期版本結案。見[租約測試](https://github.com/fagemx/studio-hub-demo/blob/5bf1b1a74592c868f092a2e1bca895f2b4b4e6a2/internal/engine/hardening_test.go#L51-L84)。

## 重現帳務與任務測試

需要 Go 1.26、PowerShell 和 Docker Compose v2。在專案根目錄執行。第一次下載 Go 模組和容器映像需要網路，測試本身只用本機資料庫。請先確認 `STUDIO_DATABASE_URL` 沒有指向日常使用的資料庫，測試會建表並寫入資料。

```powershell
go mod download
.\scripts\dev-up.ps1
.\scripts\check.ps1 -Package ./internal/billing
.\scripts\check.ps1 -Package ./internal/engine
.\scripts\check.ps1 -Package ./internal/httpapi
```

開發腳本會啟動 PostgreSQL 16、Redis 和 MinIO，並建立 `studio_hub_test`。帳務測試輸出可搜尋 `TestReserveCredits_50GoroutinesZeroOverspend`。

已有獨立的 PostgreSQL 16 測試庫也可以略過 Docker。先把 `STUDIO_DATABASE_URL` 設為該測試庫的連線字串，再執行以下命令。

```powershell
if (-not $env:STUDIO_DATABASE_URL) { throw "Set STUDIO_DATABASE_URL to a disposable test database." }
$env:STUDIO_NO_SPEND = "1"
go test -count=1 -v ./internal/billing -run '^TestReserveCredits_50GoroutinesZeroOverspend$'
```

## 在本機試用工作台

[獨立部署設定](deploy/docker-compose.standalone.yml) 包含網頁、API、背景工作者、儲存服務和[內建渲染器](workers/studio_renderer/)。開發環境與獨立部署預設都使用 MinIO 的 19000 和 19001 埠，請分開啟動。

1. 參照 [.env.standalone.example](.env.standalone.example) 建立本機 `.env`，保留已有設定並換掉範例密碼與金鑰。維持 `STUDIO_NO_SPEND=1`。
2. 執行 `docker compose -f deploy/docker-compose.standalone.yml --env-file .env up -d --build`。
3. 開啟 [本機工作台](http://127.0.0.1:8080)，從[短片範本](packs/)開始。操作驗證見[瀏覽器測試](docs/STANDALONE_BROWSER_SMOKE.md)。

[本機 MCP 橋接](internal/bridge/)可讓代理準備素材和製作文件。需要扣點的操作由使用者在網頁確認。範例設定供本機開發使用，請勿直接對外部署。
