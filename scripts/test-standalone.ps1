<#
.SYNOPSIS
Release-only complete Standalone smoke. Invoke through check.ps1 -Standalone.
.DESCRIPTION
Prerequisites: prebuilt studio-hub-smoke Compose images, Playwright npm package,
local Chrome, Python and FFmpeg/ffprobe.
Provision dependencies separately. This gate never pulls/builds/downloads.
#>
$ErrorActionPreference = "Stop"
if ($env:STUDIO_NO_SPEND -ne "1") { throw "STUDIO_NO_SPEND=1 is required." }
$root = Split-Path -Parent $PSScriptRoot
$runID = [Guid]::NewGuid().ToString("N").Substring(0, 12)
$project = "studio-hub-smoke-$runID"
$artifacts = Join-Path $root ".cache/standalone-smoke/$runID"
$fixtures = Join-Path $artifacts "fixtures"
$composeArgs = @("compose", "-p", $project, "--env-file", (Join-Path $root ".env.standalone.example"), "-f", (Join-Path $root "deploy/docker-compose.standalone.yml"), "-f", (Join-Path $root "deploy/docker-compose.smoke.yml"))
$started = $false
$failure = $null
$deploymentFacts = $null
$previousEnv = @{}
$timer = [Diagnostics.Stopwatch]::StartNew()

function Require-Exit($label) {
    if ($LASTEXITCODE -ne 0) { throw "$label failed with exit code $LASTEXITCODE" }
}
function Invoke-DockerCapture([string[]]$DockerArgs) {
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        return (& docker @DockerArgs 2>&1 | Out-String)
    } finally {
        $ErrorActionPreference = $prevEAP
    }
}
function Free-LoopbackPort($port) {
    if ($port -lt 1024 -or $port -gt 65535) { throw "Invalid smoke port." }
    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, $port)
    try { $listener.Start() } finally { $listener.Stop() }
}
function Port-OrDefault($value, $fallback) {
    if ($value) { return [int]$value }
    return $fallback
}

Push-Location $root
try {
    $webPort = Port-OrDefault $env:STUDIO_SMOKE_WEB_PORT 8080
    $minioPort = Port-OrDefault $env:STUDIO_SMOKE_MINIO_PORT 19002
    $consolePort = Port-OrDefault $env:STUDIO_SMOKE_MINIO_CONSOLE_PORT 19003
    if (@(@($webPort, $minioPort, $consolePort) | Sort-Object -Unique).Count -ne 3) { throw "Smoke ports must be distinct." }
    foreach ($port in @($webPort, $minioPort, $consolePort)) { Free-LoopbackPort $port }
    New-Item -ItemType Directory -Path $artifacts -Force | Out-Null
    $minioImage = if ($env:STUDIO_MINIO_IMAGE) { $env:STUDIO_MINIO_IMAGE } else { "minio/minio@sha256:14cea493d9a34af32f524e538b8346cf79f3321eff8e708c1e2960462bd8936e" }
    foreach ($img in @("postgres:16-alpine", "redis:7-alpine", $minioImage, "studio-hub-smoke-api", "studio-hub-smoke-router-worker", "studio-hub-smoke-web", "studio-hub-smoke-studio-renderer")) {
        docker image inspect $img --format '{{.Id}}' | Out-Null
        Require-Exit "Local prerequisite image $img"
    }
    if (-not (Test-Path "web/node_modules/playwright/package.json")) { throw "Provision npm dependencies before running Standalone smoke." }
    $baseURL = "http://127.0.0.1:$webPort"
    $s3Origin = "http://127.0.0.1:$minioPort"
    $values = @{
        STUDIO_ENV = "development"; STUDIO_NO_SPEND = "1";
        STUDIO_WEB_PORT = "$webPort"; STUDIO_MINIO_PORT = "$minioPort"; STUDIO_MINIO_CONSOLE_PORT = "$consolePort";
        STUDIO_PUBLIC_WEB_URL = $baseURL; STUDIO_ALLOWED_ORIGINS = $baseURL; STUDIO_COOKIE_SECURE = "false";
        STUDIO_PG_USER = "studio"; STUDIO_PG_DB = "studio_hub"; STUDIO_PG_PASSWORD = [Guid]::NewGuid().ToString("N");
        STUDIO_S3_ENDPOINT = "http://minio:9000"; STUDIO_S3_PUBLIC_ENDPOINT = $s3Origin; STUDIO_S3_REGION = "us-east-1";
        STUDIO_S3_ACCESS_KEY = "smoke" + [Guid]::NewGuid().ToString("N"); STUDIO_S3_SECRET_KEY = [Guid]::NewGuid().ToString("N") + [Guid]::NewGuid().ToString("N");
        STUDIO_S3_BUCKET = "smoke-$runID"; STUDIO_S3_USE_SSL = "false";
        STUDIO_WORKER_SECRET = [Guid]::NewGuid().ToString("N"); STUDIO_ADMIN_TOKEN = [Guid]::NewGuid().ToString("N");
        STUDIO_SMOKE_BASE_URL = $baseURL; STUDIO_SMOKE_S3_ORIGIN = $s3Origin;
        STUDIO_SMOKE_ARTIFACT_DIR = $artifacts; STUDIO_SMOKE_FIXTURE_DIR = $fixtures
    }
    foreach ($entry in $values.GetEnumerator()) {
        $previousEnv[$entry.Key] = [Environment]::GetEnvironmentVariable($entry.Key, "Process")
        [Environment]::SetEnvironmentVariable($entry.Key, $entry.Value, "Process")
    }
    Write-Host "Standalone project: $project; Web: $baseURL; public S3: $s3Origin"
    & docker @composeArgs config --quiet
    Require-Exit "Smoke Compose configuration"
    python -X utf8 scripts/standalone-media.py fixtures $fixtures
    Require-Exit "Small local media fixtures"
    $started = $true
    $startupOutput = Invoke-DockerCapture ($composeArgs + @("up", "-d", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "150"))
    $startupExit = $LASTEXITCODE
    $startupOutput | Set-Content (Join-Path $artifacts "startup.log") -Encoding UTF8
    $global:LASTEXITCODE = $startupExit
    Require-Exit "Isolated Standalone startup (see startup.log)"
    $networkID = docker network ls --filter "label=com.docker.compose.project=$project" --filter "label=com.docker.compose.network=default" --format '{{.ID}}'
    Require-Exit "Smoke network lookup"
    if (-not $networkID -or (docker network inspect $networkID --format '{{.Internal}}') -ne "true") { throw "Smoke network must be internal (no external egress)." }
    foreach ($service in @("api", "router-worker", "studio-renderer")) {
        $containerID = & docker @composeArgs ps -q $service
        $containerEnv = docker inspect $containerID --format '{{range .Config.Env}}{{println .}}{{end}}'
        Require-Exit "Verify $service no-spend configuration"
        if ($containerEnv -notcontains "STUDIO_NO_SPEND=1") { throw "$service is missing no-spend mode." }
        $serviceNetworks = docker inspect $containerID --format '{{json .NetworkSettings.Networks}}' | ConvertFrom-Json
        if (@($serviceNetworks.PSObject.Properties).Count -ne 1 -or $null -eq $serviceNetworks."${project}_default") { throw "$service must only join the internal compute network." }
    }
    $health = Invoke-RestMethod "$baseURL/healthz" -TimeoutSec 10
    if ($health.status -ne "ok" -or $health.no_spend -ne $true) { throw "Nginx/API health or no-spend assertion failed." }
    $opsUnauthStatus = 0
    try {
        $null = Invoke-WebRequest "$baseURL/api/v1/admin/ops/health" -UseBasicParsing -TimeoutSec 10
    } catch {
        if ($_.Exception.Response) { $opsUnauthStatus = [int]$_.Exception.Response.StatusCode }
    }
    if ($opsUnauthStatus -ne 401) { throw "Expected 401 on unauthenticated /api/v1/admin/ops/health, got $opsUnauthStatus." }
    $opsHealthResp = Invoke-WebRequest "$baseURL/api/v1/admin/ops/health" -Headers @{ "X-Admin-Token" = $env:STUDIO_ADMIN_TOKEN } -UseBasicParsing -TimeoutSec 10
    if ($opsHealthResp.StatusCode -ne 200 -or $opsHealthResp.Headers["Cache-Control"] -notmatch "no-store") { throw "Admin Ops health status or Cache-Control assertion failed." }
    $opsHealth = $opsHealthResp.Content | ConvertFrom-Json
    if ($opsHealth.status -ne "healthy" -or $opsHealth.ledger_conservation.healthy -ne $true) { throw "Admin Ops health expected healthy ledger conservation." }
    $opsRec = Invoke-RestMethod -Method Post "$baseURL/api/v1/admin/ops/reconcile" -Headers @{ "X-Admin-Token" = $env:STUDIO_ADMIN_TOKEN } -ContentType "application/json" -Body "{}" -TimeoutSec 15
    if ($opsRec.ok -ne $true -or $opsRec.health.status -ne "healthy") { throw "Admin Ops manual reconcile sweep assertion failed." }
    $expectedMigrations = @(Get-ChildItem -Path (Join-Path $root "internal/db/migrations") -Filter "*.sql").Count
    $migrationCount = & docker @composeArgs exec -T postgres psql -U studio -d studio_hub -tAc "SELECT count(*) FROM schema_migrations"
    Require-Exit "Fresh database migrations"
    if ([int]$migrationCount -ne $expectedMigrations) { throw "Expected $expectedMigrations migrations on a fresh Standalone database, got $migrationCount." }
    & docker @composeArgs ps --format json | Set-Content (Join-Path $artifacts "containers.json") -Encoding UTF8
    Require-Exit "Capture isolated container status"
    npm --prefix web run test:standalone
    Require-Exit "Real browser Standalone smoke"
    $metrics = Invoke-WebRequest "$baseURL/metrics" -Headers @{ "X-Admin-Token" = $env:STUDIO_ADMIN_TOKEN } -UseBasicParsing -TimeoutSec 10
    if ($metrics.Content -notmatch '(?m)^studio_hub_sse_connections_active 0\s*$') { throw "Browser logout/cleanup left an active SSE subscription." }
    if ($metrics.Content -notmatch '(?m)^studio_billing_invariant_healthy 1\s*$') { throw "Expected studio_billing_invariant_healthy 1 in /metrics." }
    $remainingWork = & docker @composeArgs exec -T postgres psql -U studio -d studio_hub -tAc "SELECT (SELECT count(*) FROM project_jobs WHERE status IN ('QUEUED','RUNNING')) + (SELECT count(*) FROM provider_invocations) + (SELECT count(*) FROM credit_reservations) + (SELECT count(*) FROM ledger_entries)"
    Require-Exit "Verify no pending work or provider/billing activity"
    if ([int]$remainingWork -ne 0) { throw "Smoke left active work or unexpected provider/billing activity." }
    python -X utf8 scripts/standalone-media.py verify $artifacts
    Require-Exit "Rendered media pixels/audio/timing"
    $deploymentFacts = @{ project = $project; no_spend = $true; internal_network = $true; fresh_migrations = [int]$migrationCount; ops_health = $opsHealth.status; ops_reconcile_ok = $opsRec.ok; active_sse_after_logout = 0; pending_work_provider_reservations_ledger = [int]$remainingWork; artifacts = $artifacts; result = "PASS" }
} catch {
    $failure = $_
    Write-Host "Standalone failed; evidence directory: $artifacts"
} finally {
    try {
        if ($started) {
            # Evidence failures must never skip resource cleanup.
            try {
                $serviceLogs = Invoke-DockerCapture ($composeArgs + @("logs", "--no-color", "--tail", "120"))
                Require-Exit "Capture smoke service logs"
                foreach ($key in @("STUDIO_PG_PASSWORD", "STUDIO_S3_ACCESS_KEY", "STUDIO_S3_SECRET_KEY", "STUDIO_WORKER_SECRET", "STUDIO_ADMIN_TOKEN")) {
                    if ($values[$key]) { $serviceLogs = $serviceLogs.Replace($values[$key], "[REDACTED]") }
                }
                $serviceLogs = $serviceLogs -replace '(?i)(X-Amz-(?:Signature|Credential|Security-Token)=)[^&\s"]+', '$1[REDACTED]'
                $serviceLogs = $serviceLogs -replace '(?i)(Bearer\s+)[A-Za-z0-9._-]+', '$1[REDACTED]'
                $serviceLogs | Set-Content (Join-Path $artifacts "services.log") -Encoding UTF8
            } catch {
                if ($null -eq $failure) { $failure = $_ }
                else { Write-Warning "Smoke log capture failed; preserving original error." }
            } finally {
                # Only the random project created above is ever removed. Capture
                # output in memory so a full disk cannot prevent Docker running.
                try {
                    $cleanupOutput = Invoke-DockerCapture ($composeArgs + @("down", "--volumes", "--remove-orphans", "--timeout", "15"))
                    $cleanupExit = $LASTEXITCODE
                    $cleanupOutput | Set-Content (Join-Path $artifacts "cleanup.log") -Encoding UTF8
                    if ($cleanupExit -ne 0) { throw "Smoke project cleanup failed: $project (exit $cleanupExit)." }
                } catch {
                    if ($null -eq $failure) { $failure = $_ }
                    else { Write-Warning "Smoke cleanup/evidence failed: $project; preserving original error." }
                }
            }
        }
    } finally {
        try {
            foreach ($entry in $previousEnv.GetEnumerator()) { [Environment]::SetEnvironmentVariable($entry.Key, $entry.Value, "Process") }
        } finally { Pop-Location }
    }
}
if ($null -ne $failure) { throw $failure }
$deploymentFacts.cleanup_completed = $true
$deploymentFacts.elapsed_seconds = [Math]::Round($timer.Elapsed.TotalSeconds, 2)
$deploymentFacts | ConvertTo-Json | Set-Content (Join-Path $artifacts "deployment-verification.json") -Encoding UTF8
Write-Host ("Standalone PASS ({0:N2}s); evidence: {1}" -f $timer.Elapsed.TotalSeconds, $artifacts)
$global:LASTEXITCODE = 0
