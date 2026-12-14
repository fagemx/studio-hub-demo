<#
.SYNOPSIS
Layered verification runner for Studio Hub (Windows PowerShell 5.1).

.DESCRIPTION
Enforces fast feedback loops for both solo and multi-agent development:
  -Fast (default) : Tier 0/1 - tests ONLY git-affected Go packages, web/, or workers/ (<5s)
  -Package <path> : Tier 0   - tests a single explicit Go package (e.g. ./internal/bridge/...)
  -All            : Tier 1.5 - go vet, go build, full Windows go test -count=1, web build/typecheck
  -Race           : Tier 2   - Linux Docker CGO_ENABLED=1 go test -race ./...
  -Load           : Tier 3   - Go concurrent loadtest (40-order contention + 200 HTTP burst)
  -Standalone     : Tier 3   - isolated complete Docker + real browser release smoke
#>
param(
    [switch]$Fast,
    [string]$Package = "",
    [ValidateSet("", "web", "renderer", "deployment")]
    [string]$Component = "",
    [switch]$All,
    [switch]$Race,
    [switch]$Load,
    [switch]$Standalone
)

$ErrorActionPreference = "Stop"
$env:STUDIO_NO_SPEND = "1"
$env:GOPROXY = "off"
$env:GOSUMDB = "off"
$env:GOTOOLCHAIN = "local"
$env:STUDIO_RENDER_SMOKE = "0"
if (-not $Standalone -and -not $env:STUDIO_DATABASE_URL) {
    $env:STUDIO_DATABASE_URL = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub_test?sslmode=disable"
    $prevEAPDb = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    $dbExists = docker exec studio-hub-postgres psql -U studio -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = 'studio_hub_test'" 2>$null
    if ($LASTEXITCODE -eq 0 -and ($dbExists -as [string]).Trim() -ne "1") {
        docker exec studio-hub-postgres psql -U studio -d postgres -c "CREATE DATABASE studio_hub_test" 2>$null | Out-Null
    }
    $ErrorActionPreference = $prevEAPDb
}
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root

function Invoke-Step($label, [scriptblock]$action) {
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    Write-Host "==> $label" -ForegroundColor Cyan
    & $action
    if ($LASTEXITCODE -ne 0) {
        throw "FAILED ($label) with exit code $LASTEXITCODE"
    }
    $sw.Stop()
    Write-Host ("    OK ({0:N2}s)" -f $sw.Elapsed.TotalSeconds) -ForegroundColor Green
}

try {
    if (-not ($Fast -or $Package -or $Component -or $All -or $Race -or $Load -or $Standalone)) {
        $Fast = $true
    }

    if ($Package -ne "") {
        Invoke-Step "Tier 0: go vet $Package" { go vet $Package }
        Invoke-Step "Tier 0: go test $Package" { go test -count=1 -p 2 -parallel 8 -v $Package }
        return
    }

    if ($Component -eq "web") {
        Invoke-Step "Tier 1: web typecheck" { npm --prefix web run typecheck }
        Invoke-Step "Tier 1: web tests" { npm --prefix web test }
        return
    }
    if ($Component -eq "renderer") {
        $workerTestDir = "workers/studio_renderer"
        Invoke-Step "Tier 1: $Component unit tests" { python -X utf8 -m unittest discover -s $workerTestDir -p "test_*.py" }
        return
    }
    if ($Component -eq "deployment") {
        Invoke-Step "Standalone Compose configuration" { docker compose -f deploy/docker-compose.standalone.yml config --quiet }
        return
    }

    if ($Fast) {
        $changed = @()
        $prevEAP = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        $diffOut = git -c core.safecrlf=false diff --name-only HEAD 2>$null
        if ($diffOut) { $changed += $diffOut }
        $untracked = git -c core.safecrlf=false ls-files --others --exclude-standard 2>$null
        if ($untracked) { $changed += $untracked }
        $ErrorActionPreference = $prevEAP
        $changed = $changed | Where-Object { $_ -and ($_ -notmatch '^warning:') } | Sort-Object -Unique

        $goPkgs = @()
        $touchWeb = $false
        $touchRendererPy = $false
        $touchSharedGo = $false

        foreach ($f in $changed) {
            if ($f -match '^(go\.mod|go\.sum|pkg/|internal/db/|packs/)') { $touchSharedGo = $true }
            if ($f -match '\.go$' -or $f -match '\.sql$') {
                $dir = Split-Path -Parent $f
                if ([string]::IsNullOrEmpty($dir)) {
                    $goPkgs += "."
                } else {
                    $goPkgs += ("./" + ($dir -replace '\\', '/'))
                }
                if (Test-Path "internal/archcheck") {
                    $goPkgs += "./internal/archcheck"
                }
            }
            if ($f -eq 'AGENTS.md' -and (Test-Path "internal/archcheck")) {
                $goPkgs += "./internal/archcheck"
            }
            if ($f -match '^web/') { $touchWeb = $true }
            if ($f -match '^workers/studio_renderer/') {
                $touchRendererPy = $true
                if (Test-Path "internal/archcheck") {
                    $goPkgs += "./internal/archcheck"
                }
            }
        }

        if ($touchSharedGo) {
            Invoke-Step "Tier 1 (shared Go contract changed): go vet ./..." { go vet ./... }
            Invoke-Step "Tier 1 (cached Go tests): go test ./..." { go test -p 2 -parallel 8 ./... }
        } elseif ($goPkgs.Count -gt 0) {
            $uniquePkgs = @($goPkgs | Sort-Object -Unique)
            Invoke-Step ("Tier 0/1: go vet " + ($uniquePkgs -join ' ')) { go vet @uniquePkgs }
            Invoke-Step ("Tier 0/1: go test " + ($uniquePkgs -join ' ')) { go test -p 2 -parallel 8 @uniquePkgs }
        } else {
            Write-Host "==> No Go changes detected; skipping Go tests (0.0s)" -ForegroundColor DarkGray
        }

        if ($touchWeb -and (Test-Path "web/package.json")) {
            Invoke-Step "Tier 1: web typecheck" { npm --prefix web run typecheck }
            Invoke-Step "Tier 1: web tests" { npm --prefix web test }
        }

        if ($touchRendererPy -and (Test-Path "workers/studio_renderer/test_renderer.py")) {
            $py = "python"

            Invoke-Step "Tier 1: studio_renderer standalone tests" { & $py -X utf8 -m unittest discover -s workers/studio_renderer -p "test_*.py" }
        }
    }

    if ($All) {
        Invoke-Step "Tier 1.5: go vet ./..." { go vet ./... }
        Invoke-Step "Tier 1.5: go build ./..." { go build ./... }
        # Keep t.Parallel enabled while respecting the local 100-connection DB.
        # Each isolated fixture has its own pool; CPU-count defaults can open
        # hundreds of simultaneous connections on large developer machines.
        Invoke-Step "Tier 1.5: go test -count=1 ./..." { go test -count=1 -p 2 -parallel 8 ./... }
        if (Test-Path "web/package.json") {
            Invoke-Step "Tier 1.5: web typecheck" { npm --prefix web run typecheck }
            Invoke-Step "Tier 1.5: web test" { npm --prefix web test }
            Invoke-Step "Tier 1.5: web build" { npm --prefix web run build }
        }
        if (Test-Path "workers/studio_renderer/test_renderer.py") {
            $py = "python"

            Invoke-Step "Tier 1.5: studio_renderer standalone tests" { & $py -X utf8 -m unittest discover -s workers/studio_renderer -p "test_*.py" }
        }
    }

    if ($Race) {
        Invoke-Step "Tier 2: Linux Docker go test -race" { .\scripts\test-race.ps1 }
    }

    if ($Load) {
        Invoke-Step "Tier 3: Go concurrent loadtest" { go run ./cmd/loadtest -orders 40 -budget 270 -workers 8 }
        $priorSmoke = $env:STUDIO_RENDER_SMOKE
        try {
            $env:STUDIO_RENDER_SMOKE = "1"
            Invoke-Step "Tier 3: real standalone renderer smoke" { python -X utf8 -m unittest discover -s workers/studio_renderer -p "test_*.py" }
        } finally {
            $env:STUDIO_RENDER_SMOKE = $priorSmoke
        }
    }

    if ($Standalone) {
        Invoke-Step "Tier 3: complete Standalone Docker browser smoke" { .\scripts\test-standalone.ps1 }
    }
} finally {
    Pop-Location
}
