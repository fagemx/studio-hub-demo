<#
.SYNOPSIS
Graceful standalone deployment, pre-flight preview, health verification, and automatic rollback (Windows PowerShell 5.1).

.DESCRIPTION
Supports three actions against deploy/docker-compose.standalone.yml:
  -Action Preview  : Validates Compose config, rejects :latest tags, verifies required files/env,
                     and prints planned services, memory limits, and stop grace periods without
                     starting or stopping any containers.
  -Action Apply    : Records running image digests + git HEAD SHA to .cache/deploy-receipt.json,
                     runs an optional read-only pg_dump --schema-only check, applies compose up -d --build,
                     polls /healthz and /api/v1/admin/ops/health, and auto-rolls back + writes a sanitized
                     incident JSON for cmd/autofix after MaxConsecutiveFailures consecutive failures.
  -Action Rollback : Restores previously recorded images from .cache/deploy-receipt.json and restarts
                     the stack without rebuilding.
#>
param(
    [ValidateSet("Preview", "Apply", "Rollback")]
    [string]$Action = "Preview",
    [string]$ComposeFile = "deploy/docker-compose.standalone.yml",
    [string]$HealthBaseUrl = "http://127.0.0.1:8080",
    [string]$AdminToken = $env:STUDIO_ADMIN_TOKEN,
    [string]$ReceiptPath = ".cache/deploy-receipt.json",
    [string]$IncidentsDir = ".cache/incidents",
    [switch]$SkipDbCheck,
    [int]$MaxConsecutiveFailures = 3,
    [int]$StartupGraceSeconds = 30,
    [int]$ProbeIntervalSeconds = 3
)

$ErrorActionPreference = "Stop"

if ($MaxConsecutiveFailures -lt 1) {
    throw "MaxConsecutiveFailures must be >= 1."
}
if ($StartupGraceSeconds -lt 0) {
    throw "StartupGraceSeconds must be >= 0."
}
if ($ProbeIntervalSeconds -lt 1) {
    throw "ProbeIntervalSeconds must be >= 1."
}

$root = Split-Path -Parent $PSScriptRoot

function Resolve-RepoPath([string]$BaseDir, [string]$InputPath) {
    if ([System.IO.Path]::IsPathRooted($InputPath)) {
        return [System.IO.Path]::GetFullPath($InputPath)
    }
    return [System.IO.Path]::GetFullPath((Join-Path $BaseDir $InputPath))
}

function Write-Utf8NoBom([string]$Path, [string]$Content) {
    $parent = Split-Path -Parent $Path
    if ($parent -and -not (Test-Path $parent)) {
        New-Item -ItemType Directory -Path $parent -Force | Out-Null
    }
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::WriteAllText($Path, $Content, $utf8NoBom)
}

function Format-MemoryLimit($Value) {
    if ($null -eq $Value -or [string]::IsNullOrWhiteSpace([string]$Value)) {
        return "<unset>"
    }
    $raw = ([string]$Value).Trim()
    $bytes = [int64]0
    if ([int64]::TryParse($raw, [ref]$bytes)) {
        if ($bytes -ge 1048576 -and ($bytes % 1048576 -eq 0)) {
            return ("{0}m ({1} bytes)" -f ($bytes / 1048576), $bytes)
        }
        return ("{0} bytes" -f $bytes)
    }
    return $raw
}

function Get-KnownSecretValues([string]$ExplicitToken) {
    $secrets = New-Object System.Collections.Generic.List[string]
    $candidates = @(
        $ExplicitToken,
        $env:STUDIO_ADMIN_TOKEN,
        $env:STUDIO_WORKER_SECRET,
        $env:STUDIO_PG_PASSWORD,
        $env:STUDIO_REDIS_PASSWORD,
        $env:STUDIO_S3_SECRET_KEY,
        $env:STUDIO_S3_ACCESS_KEY,
        $env:STUDIO_DATABASE_URL,
        $env:OPENAI_API_KEY,
        $env:ANTHROPIC_API_KEY,
        $env:GEMINI_API_KEY,
        $env:GOOGLE_API_KEY,
        $env:KLING_API_KEY,
        $env:RUNWAY_API_KEY,
        $env:SEEDANCE_API_KEY,
        $env:VIDU_API_KEY
    )
    foreach ($c in $candidates) {
        if (-not [string]::IsNullOrWhiteSpace($c) -and $c.Length -ge 6) {
            if (-not $secrets.Contains($c)) {
                $secrets.Add($c)
            }
        }
    }
    return $secrets
}

function Redact-Secrets([string]$Text, $SecretValues) {
    if ([string]::IsNullOrEmpty($Text)) {
        return ""
    }
    $out = $Text
    foreach ($sec in $SecretValues) {
        if (-not [string]::IsNullOrEmpty($sec)) {
            $out = $out.Replace($sec, "[REDACTED]")
        }
    }
    $out = $out -replace '(?i)([a-z][a-z0-9+.-]*://)[^:\s/@]*:[^@\s]+@', '$1[REDACTED]@'
    $out = $out -replace '(?i)(Bearer\s+)[A-Za-z0-9._~+/=-]+', '$1[REDACTED]'
    $out = $out -replace '(?i)(["'']?(?:X-Admin-Token|Authorization|Cookie|Set-Cookie)["'']?\s*[:=]\s*["'']?)[^\r\n;"'']+', '$1[REDACTED]'
    $out = $out -replace '(?i)(X-Amz-(?:Signature|Credential|Security-Token)=)[^&\s"'']+', '$1[REDACTED]'
    $out = $out -replace '(?i)(["'']?(?:password|secret|token|api[_-]?key|access[_-]?key)["'']?\s*[:=]\s*["'']?)[^\s&"'',;}]+', '$1[REDACTED]'
    return $out
}

function Sanitize-Url([string]$Url) {
    if ([string]::IsNullOrWhiteSpace($Url)) {
        return ""
    }
    try {
        $uri = [System.Uri]$Url
        $builder = New-Object System.UriBuilder($uri)
        $builder.UserName = ""
        $builder.Password = ""
        $builder.Query = ""
        $builder.Fragment = ""
        return $builder.Uri.AbsoluteUri
    } catch {
        return ($Url -replace '\?.*$', '')
    }
}

function Get-GitHeadSha([string]$RepoRoot) {
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $sha = git -C $RepoRoot rev-parse HEAD 2>$null
        if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace(($sha -as [string]))) {
            return ($sha -as [string]).Trim()
        }
        return ""
    } finally {
        $ErrorActionPreference = $prevEAP
    }
}

function Assert-ComposeValidAndPinned([string]$ResolvedCompose) {
    if (-not (Test-Path $ResolvedCompose -PathType Leaf)) {
        throw "Compose file not found: $ResolvedCompose"
    }

    # Check raw Compose file for any :latest tags (including env-default fallbacks).
    $rawLines = Get-Content -Path $ResolvedCompose -Encoding UTF8
    for ($i = 0; $i -lt $rawLines.Count; $i++) {
        $trimmed = $rawLines[$i].Trim()
        if ([string]::IsNullOrEmpty($trimmed) -or $trimmed.StartsWith("#")) {
            continue
        }
        if ($trimmed -match '^image\s*:\s*(.+)$') {
            $imgVal = $Matches[1]
            $commentIdx = $imgVal.IndexOf(" #")
            if ($commentIdx -ge 0) {
                $imgVal = $imgVal.Substring(0, $commentIdx)
            }
            $imgVal = $imgVal.Trim().Trim('"', "'").ToLowerInvariant()
            if ($imgVal.EndsWith(":latest") -or $imgVal.Contains(":latest}")) {
                throw ("Unpinned :latest image tag detected in {0}:{1}: {2}" -f $ResolvedCompose, ($i + 1), $imgVal)
            }
        }
    }

    & docker compose -f $ResolvedCompose config --quiet
    if ($LASTEXITCODE -ne 0) {
        throw "docker compose config --quiet failed with exit code $LASTEXITCODE"
    }

    $renderedRaw = (& docker compose -f $ResolvedCompose config --format json | Out-String)
    if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace($renderedRaw)) {
        throw "docker compose config --format json failed with exit code $LASTEXITCODE"
    }

    $cfg = $renderedRaw | ConvertFrom-Json
    if ($null -eq $cfg -or $null -eq $cfg.services) {
        throw "Rendered Compose configuration contains no services."
    }

    foreach ($svcProp in $cfg.services.PSObject.Properties) {
        $svcName = $svcProp.Name
        $svc = $svcProp.Value
        if ($svc.PSObject.Properties["image"] -and -not [string]::IsNullOrWhiteSpace([string]$svc.image)) {
            $renderedImg = ([string]$svc.image).Trim().ToLowerInvariant()
            if ($renderedImg.EndsWith(":latest")) {
                throw ("Rendered service '{0}' uses forbidden :latest image tag: {1}" -f $svcName, $svc.image)
            }
        }
        $hasMem = $false
        if ($svc.PSObject.Properties["mem_limit"] -and -not [string]::IsNullOrWhiteSpace([string]$svc.mem_limit)) {
            $hasMem = $true
        } elseif ($svc.PSObject.Properties["deploy"] -and $null -ne $svc.deploy -and $svc.deploy.PSObject.Properties["resources"] -and $null -ne $svc.deploy.resources -and $svc.deploy.resources.PSObject.Properties["limits"] -and $null -ne $svc.deploy.resources.limits -and $svc.deploy.resources.limits.PSObject.Properties["memory"]) {
            $hasMem = $true
        }
        if (-not $hasMem) {
            throw ("Service '{0}' is missing an explicit memory limit (mem_limit)." -f $svcName)
        }
    }

    return $cfg
}

function Test-Prerequisites([string]$RepoRoot, $ConfigObj) {
    $warnings = New-Object System.Collections.Generic.List[string]
    $errors = New-Object System.Collections.Generic.List[string]

    foreach ($svcProp in $ConfigObj.services.PSObject.Properties) {
        $svcName = $svcProp.Name
        $svc = $svcProp.Value
        if ($svc.PSObject.Properties["build"] -and $null -ne $svc.build) {
            $ctxDir = if ($svc.build.PSObject.Properties["context"] -and $svc.build.context) { [string]$svc.build.context } else { $RepoRoot }
            $dockerfile = if ($svc.build.PSObject.Properties["dockerfile"] -and $svc.build.dockerfile) { [string]$svc.build.dockerfile } else { "Dockerfile" }
            $dfPath = Resolve-RepoPath $ctxDir $dockerfile
            if (-not (Test-Path $dfPath -PathType Leaf)) {
                $errors.Add(("Service '{0}' Dockerfile missing: {1}" -f $svcName, $dfPath))
            }
        }
        if ($svc.PSObject.Properties["volumes"] -and $null -ne $svc.volumes) {
            foreach ($vol in $svc.volumes) {
                if ($vol.PSObject.Properties["type"] -and [string]$vol.type -eq "bind" -and $vol.PSObject.Properties["source"] -and $vol.source) {
                    if (-not (Test-Path ([string]$vol.source))) {
                        $errors.Add(("Service '{0}' bind mount source missing: {1}" -f $svcName, $vol.source))
                    }
                }
            }
        }
    }

    $envFile = Join-Path $RepoRoot ".env"
    if (-not (Test-Path $envFile -PathType Leaf)) {
        $warnings.Add("No .env file found at repo root; Compose will use environment variables and standalone defaults.")
    }

    $studioEnv = if ($env:STUDIO_ENV) { $env:STUDIO_ENV } else { "development" }
    if ($studioEnv -eq "production") {
        foreach ($requiredVar in @("STUDIO_PG_PASSWORD", "STUDIO_WORKER_SECRET", "STUDIO_ADMIN_TOKEN", "STUDIO_S3_ACCESS_KEY", "STUDIO_S3_SECRET_KEY")) {
            $val = [Environment]::GetEnvironmentVariable($requiredVar)
            if ([string]::IsNullOrWhiteSpace($val) -or $val -match 'change_me|replace_me|replace_with') {
                $errors.Add(("STUDIO_ENV=production requires a non-placeholder value for {0}." -f $requiredVar))
            }
        }
    }

    return [PSCustomObject]@{
        Warnings = $warnings
        Errors   = $errors
    }
}

function Show-PreviewPlan([string]$ResolvedCompose, $ConfigObj, $PrereqResult) {
    Write-Host "=== Studio Hub Standalone Deployment Preview ===" -ForegroundColor Cyan
    Write-Host ("Compose File : {0}" -f $ResolvedCompose)
    Write-Host ("Project Name : {0}" -f $ConfigObj.name)
    Write-Host ("Image Pinning: OK (zero :latest tags)")
    Write-Host ""
    Write-Host "Planned Services:" -ForegroundColor Cyan

    $rows = @()
    foreach ($svcProp in ($ConfigObj.services.PSObject.Properties | Sort-Object Name)) {
        $svc = $svcProp.Value
        $source = if ($svc.PSObject.Properties["image"] -and $svc.image) {
            [string]$svc.image
        } elseif ($svc.PSObject.Properties["build"] -and $svc.build) {
            "build:" + [string]$svc.build.dockerfile
        } else {
            "<unknown>"
        }
        $memRaw = $null
        if ($svc.PSObject.Properties["mem_limit"] -and $svc.mem_limit) {
            $memRaw = $svc.mem_limit
        } elseif ($svc.PSObject.Properties["deploy"] -and $svc.deploy.resources.limits.memory) {
            $memRaw = $svc.deploy.resources.limits.memory
        }
        $grace = if ($svc.PSObject.Properties["stop_grace_period"] -and $svc.stop_grace_period) {
            [string]$svc.stop_grace_period
        } else {
            "default (10s)"
        }
        $rows += [PSCustomObject]@{
            Service         = $svcProp.Name
            Source          = $source
            MemoryLimit     = (Format-MemoryLimit $memRaw)
            StopGracePeriod = $grace
        }
    }
    $rows | Format-Table -AutoSize | Out-String | Write-Host

    foreach ($w in $PrereqResult.Warnings) {
        Write-Warning $w
    }
    if ($PrereqResult.Errors.Count -gt 0) {
        foreach ($e in $PrereqResult.Errors) {
            Write-Host ("ERROR: {0}" -f $e) -ForegroundColor Red
        }
        throw ("Preview failed with {0} prerequisite error(s)." -f $PrereqResult.Errors.Count)
    }

    Write-Host "Preview OK: no containers were started or stopped." -ForegroundColor Green
}

function Save-DeployReceipt([string]$RepoRoot, [string]$ResolvedCompose, [string]$ResolvedReceipt, $ConfigObj) {
    $gitSha = Get-GitHeadSha $RepoRoot
    $servicesMap = [ordered]@{}

    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        foreach ($svcProp in ($ConfigObj.services.PSObject.Properties | Sort-Object Name)) {
            $svcName = $svcProp.Name
            $svc = $svcProp.Value
            $configuredImage = if ($svc.PSObject.Properties["image"] -and $svc.image) { [string]$svc.image } else { "" }

            $cidRaw = docker compose -f $ResolvedCompose ps -q $svcName 2>$null
            $cid = if ($LASTEXITCODE -eq 0 -and $cidRaw) { ($cidRaw -as [string]).Trim().Split("`n")[0].Trim() } else { "" }

            $imageId = ""
            $runningImage = ""
            $repoDigests = @()

            if (-not [string]::IsNullOrWhiteSpace($cid)) {
                $imgIdRaw = docker inspect $cid --format '{{.Image}}' 2>$null
                if ($LASTEXITCODE -eq 0 -and $imgIdRaw) { $imageId = ($imgIdRaw -as [string]).Trim() }

                $cfgImgRaw = docker inspect $cid --format '{{.Config.Image}}' 2>$null
                if ($LASTEXITCODE -eq 0 -and $cfgImgRaw) { $runningImage = ($cfgImgRaw -as [string]).Trim() }

                if (-not [string]::IsNullOrWhiteSpace($imageId)) {
                    $digestsRaw = docker image inspect $imageId --format '{{json .RepoDigests}}' 2>$null
                    if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace(($digestsRaw -as [string]))) {
                        try {
                            $parsedDigests = ($digestsRaw -as [string]) | ConvertFrom-Json
                            if ($null -ne $parsedDigests) {
                                $repoDigests = @($parsedDigests)
                            }
                        } catch {
                            $repoDigests = @()
                        }
                    }
                }
            }

            $servicesMap[$svcName] = [ordered]@{
                running          = (-not [string]::IsNullOrWhiteSpace($cid))
                container_id     = $cid
                configured_image = $configuredImage
                running_image    = $runningImage
                image_id         = $imageId
                repo_digests     = $repoDigests
            }
        }
    } finally {
        $ErrorActionPreference = $prevEAP
    }

    $receipt = [ordered]@{
        schema_version = 1
        recorded_at    = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
        project_name   = [string]$ConfigObj.name
        compose_file   = $ComposeFile
        git_head_sha   = $gitSha
        services       = $servicesMap
    }

    $json = $receipt | ConvertTo-Json -Depth 6
    Write-Utf8NoBom -Path $ResolvedReceipt -Content ($json + "`n")
    Write-Host ("Recorded pre-deploy receipt -> {0} (HEAD={1})" -f $ResolvedReceipt, $gitSha) -ForegroundColor Cyan
    return $receipt
}

function Invoke-SafeDbSchemaCheck([string]$ResolvedCompose, $ConfigObj) {
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $pgCidRaw = docker compose -f $ResolvedCompose ps -q postgres 2>$null
        $pgCid = if ($LASTEXITCODE -eq 0 -and $pgCidRaw) { ($pgCidRaw -as [string]).Trim() } else { "" }
        if ([string]::IsNullOrWhiteSpace($pgCid)) {
            Write-Host "Skipping read-only DB schema check: postgres container is not currently running." -ForegroundColor DarkGray
            return
        }

        $pgState = docker inspect $pgCid --format '{{.State.Running}}' 2>$null
        if ($LASTEXITCODE -ne 0 -or ($pgState -as [string]).Trim() -ne "true") {
            Write-Host "Skipping read-only DB schema check: postgres container is not in running state." -ForegroundColor DarkGray
            return
        }
    } finally {
        $ErrorActionPreference = $prevEAP
    }

    $pgUser = "studio"
    $pgDb = "studio_hub"
    if ($ConfigObj.services.PSObject.Properties["postgres"] -and $ConfigObj.services.postgres.PSObject.Properties["environment"]) {
        $pgEnv = $ConfigObj.services.postgres.environment
        if ($pgEnv.PSObject.Properties["POSTGRES_USER"] -and $pgEnv.POSTGRES_USER) {
            $pgUser = [string]$pgEnv.POSTGRES_USER
        }
        if ($pgEnv.PSObject.Properties["POSTGRES_DB"] -and $pgEnv.POSTGRES_DB) {
            $pgDb = [string]$pgEnv.POSTGRES_DB
        }
    }

    Write-Host ("Running read-only schema/ledger metadata check via pg_dump --schema-only (db={0})..." -f $pgDb) -ForegroundColor Cyan
    $schemaOut = (& docker compose -f $ResolvedCompose exec -T postgres pg_dump --schema-only --no-owner --no-privileges -U $pgUser -d $pgDb | Out-String)
    if ($LASTEXITCODE -ne 0) {
        throw "Read-only pg_dump --schema-only check failed with exit code $LASTEXITCODE"
    }

    $tableMatches = [regex]::Matches($schemaOut, '(?m)^CREATE TABLE\s+')
    $hasLedger = ($schemaOut -match 'CREATE TABLE\s+\S*wallets\b') -and ($schemaOut -match 'CREATE TABLE\s+\S*credit_reservations\b')
    Write-Host ("DB schema metadata check OK (tables={0}, ledger_tables_present={1})." -f $tableMatches.Count, $hasLedger) -ForegroundColor Green
}

function Invoke-HealthProbe([string]$BaseUrl, [string]$Token, $SecretValues) {
    $trimmedBase = $BaseUrl.TrimEnd("/")
    $healthzUrl = "$trimmedBase/healthz"
    $opsUrl = "$trimmedBase/api/v1/admin/ops/health"
    $capturedReqId = ""

    # 1. Probe /healthz
    try {
        $resp = Invoke-WebRequest -Uri $healthzUrl -UseBasicParsing -TimeoutSec 5 -Method Get
        if ($resp.Headers["X-Request-ID"]) {
            $capturedReqId = [string]$resp.Headers["X-Request-ID"]
        }
        if ($resp.StatusCode -ne 200) {
            return [PSCustomObject]@{
                Healthy    = $false
                FailedUrl  = $healthzUrl
                RequestId  = $capturedReqId
                Detail     = ("/healthz returned HTTP {0}" -f $resp.StatusCode)
            }
        }
        $body = $resp.Content | ConvertFrom-Json
        if ($null -eq $body -or [string]$body.status -ne "ok") {
            return [PSCustomObject]@{
                Healthy    = $false
                FailedUrl  = $healthzUrl
                RequestId  = $capturedReqId
                Detail     = ("/healthz reported non-ok status: {0}" -f ([string]$body.status))
            }
        }
    } catch {
        $msg = Redact-Secrets $_.Exception.Message $SecretValues
        return [PSCustomObject]@{
            Healthy    = $false
            FailedUrl  = $healthzUrl
            RequestId  = $capturedReqId
            Detail     = ("/healthz probe error: {0}" -f $msg)
        }
    }

    # 2. Probe /api/v1/admin/ops/health (passing X-Admin-Token if configured)
    $headers = @{}
    $hasToken = -not [string]::IsNullOrWhiteSpace($Token)
    if ($hasToken) {
        $headers["X-Admin-Token"] = $Token
    }

    try {
        $opsResp = Invoke-WebRequest -Uri $opsUrl -Headers $headers -UseBasicParsing -TimeoutSec 5 -Method Get
        if ($opsResp.Headers["X-Request-ID"]) {
            $capturedReqId = [string]$opsResp.Headers["X-Request-ID"]
        }
        if ($opsResp.StatusCode -ne 200) {
            return [PSCustomObject]@{
                Healthy    = $false
                FailedUrl  = $opsUrl
                RequestId  = $capturedReqId
                Detail     = ("/api/v1/admin/ops/health returned HTTP {0}" -f $opsResp.StatusCode)
            }
        }
        $opsBody = $opsResp.Content | ConvertFrom-Json
        if ($null -ne $opsBody) {
            if ([string]$opsBody.status -eq "critical") {
                return [PSCustomObject]@{
                    Healthy    = $false
                    FailedUrl  = $opsUrl
                    RequestId  = $capturedReqId
                    Detail     = "/api/v1/admin/ops/health reported status=critical"
                }
            }
            if ($opsBody.PSObject.Properties["ledger_conservation"] -and $null -ne $opsBody.ledger_conservation -and $opsBody.ledger_conservation.PSObject.Properties["healthy"] -and $opsBody.ledger_conservation.healthy -eq $false) {
                return [PSCustomObject]@{
                    Healthy    = $false
                    FailedUrl  = $opsUrl
                    RequestId  = $capturedReqId
                    Detail     = "/api/v1/admin/ops/health reported ledger_conservation.healthy=false"
                }
            }
        }
    } catch {
        $statusCode = 0
        if ($_.Exception -and $_.Exception.Response) {
            try { $statusCode = [int]$_.Exception.Response.StatusCode } catch { $statusCode = 0 }
        }
        # When no AdminToken was provided, HTTP 401 confirms the endpoint is mounted and auth-gated.
        if (-not $hasToken -and $statusCode -eq 401) {
            return [PSCustomObject]@{
                Healthy    = $true
                FailedUrl  = ""
                RequestId  = $capturedReqId
                Detail     = "healthz=ok; ops/health reachable (401 without AdminToken)"
            }
        }
        $msg = Redact-Secrets $_.Exception.Message $SecretValues
        return [PSCustomObject]@{
            Healthy    = $false
            FailedUrl  = $opsUrl
            RequestId  = $capturedReqId
            Detail     = ("/api/v1/admin/ops/health probe error (HTTP {0}): {1}" -f $statusCode, $msg)
        }
    }

    return [PSCustomObject]@{
        Healthy    = $true
        FailedUrl  = ""
        RequestId  = $capturedReqId
        Detail     = "healthz=ok; ops/health=ok"
    }
}

function Invoke-RollbackFromReceipt([string]$RepoRoot, [string]$ResolvedCompose, [string]$ResolvedReceipt) {
    if (-not (Test-Path $ResolvedReceipt -PathType Leaf)) {
        throw "Rollback receipt not found: $ResolvedReceipt"
    }

    $receiptRaw = Get-Content -Path $ResolvedReceipt -Raw -Encoding UTF8
    $receipt = $receiptRaw | ConvertFrom-Json
    if ($null -eq $receipt -or $null -eq $receipt.services) {
        throw "Invalid rollback receipt format: $ResolvedReceipt"
    }

    $rollbackTag = "rb-" + (Get-Date).ToUniversalTime().ToString("yyyyMMddHHmmss")
    $overrideLines = New-Object System.Collections.Generic.List[string]
    $overrideLines.Add("services:")
    $restorableCount = 0

    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        foreach ($svcProp in ($receipt.services.PSObject.Properties | Sort-Object Name)) {
            $svcName = $svcProp.Name
            $svcRec = $svcProp.Value
            $imgId = if ($svcRec.PSObject.Properties["image_id"] -and $svcRec.image_id) { [string]$svcRec.image_id } else { "" }
            $prevRef = if ($svcRec.PSObject.Properties["running_image"] -and $svcRec.running_image) { [string]$svcRec.running_image } else { "" }

            $targetImg = ""
            if (-not [string]::IsNullOrWhiteSpace($imgId)) {
                docker image inspect $imgId --format '{{.Id}}' 2>$null | Out-Null
                if ($LASTEXITCODE -eq 0) {
                    $pinnedTag = ("studio-hub-rollback-{0}:{1}" -f $svcName, $rollbackTag)
                    docker tag $imgId $pinnedTag 2>$null | Out-Null
                    if ($LASTEXITCODE -eq 0) {
                        $targetImg = $pinnedTag
                    }
                }
            }
            if ([string]::IsNullOrWhiteSpace($targetImg) -and -not [string]::IsNullOrWhiteSpace($prevRef) -and -not $prevRef.ToLowerInvariant().EndsWith(":latest")) {
                docker image inspect $prevRef --format '{{.Id}}' 2>$null | Out-Null
                if ($LASTEXITCODE -eq 0) {
                    $targetImg = $prevRef
                }
            }

            if (-not [string]::IsNullOrWhiteSpace($targetImg)) {
                $restorableCount++
                $overrideLines.Add(("  {0}:" -f $svcName))
                $overrideLines.Add(("    image: {0}" -f $targetImg))
                $overrideLines.Add("    pull_policy: never")
            }
        }
    } finally {
        $ErrorActionPreference = $prevEAP
    }

    if ($restorableCount -eq 0) {
        Write-Warning "No previously running local images recorded in receipt; stopping failed deployment cleanly without deleting volumes."
        & docker compose -f $ResolvedCompose stop
        if ($LASTEXITCODE -ne 0) {
            throw "docker compose stop during rollback failed with exit code $LASTEXITCODE"
        }
        Write-Host "Rollback complete: stopped failed standalone services (volumes preserved)." -ForegroundColor Yellow
        return
    }

    $overridePath = Resolve-RepoPath $RepoRoot ".cache/deploy-rollback-override.yml"
    try {
        Write-Utf8NoBom -Path $overridePath -Content (($overrideLines -join "`n") + "`n")
        & docker compose -f $ResolvedCompose -f $overridePath config --quiet
        if ($LASTEXITCODE -ne 0) {
            throw "Rollback compose override validation failed with exit code $LASTEXITCODE"
        }
        Write-Host ("Rolling back {0} service(s) to recorded previous images (recorded_at={1}, HEAD={2})..." -f $restorableCount, $receipt.recorded_at, $receipt.git_head_sha) -ForegroundColor Yellow
        & docker compose -f $ResolvedCompose -f $overridePath up -d --no-build --remove-orphans
        if ($LASTEXITCODE -ne 0) {
            throw "docker compose rollback up failed with exit code $LASTEXITCODE"
        }
        Write-Host "Rollback complete: previous recorded service images restored." -ForegroundColor Green
    } finally {
        if (Test-Path $overridePath) {
            Remove-Item -Path $overridePath -Force -ErrorAction SilentlyContinue
        }
    }
}

function Write-SanitizedIncident([string]$ResolvedIncidentsDir, [string]$BaseSha, [string]$FailedUrl, [string]$RequestId, [string]$Summary, [string]$StackText, $SecretValues) {
    $utcNow = (Get-Date).ToUniversalTime()
    $suffix = [Guid]::NewGuid().ToString("N").Substring(0, 8)
    $incidentId = ("deploy-rollback-{0}-{1}" -f $utcNow.ToString("yyyyMMddTHHmmssZ"), $suffix)
    $safeReqId = if (-not [string]::IsNullOrWhiteSpace($RequestId)) { Redact-Secrets $RequestId $SecretValues } else { "req-$suffix" }
    $safeUrl = Sanitize-Url $FailedUrl
    $safeSummary = Redact-Secrets $Summary $SecretValues
    $safeStack = Redact-Secrets $StackText $SecretValues

    $payload = [ordered]@{
        incident_id = $incidentId
        request_id  = $safeReqId
        panic_type  = "deploy_health_check_failed"
        stack       = $safeStack
        base_sha    = $BaseSha
        failed_url  = $safeUrl
        summary     = $safeSummary
        created_at  = $utcNow.ToString("yyyy-MM-ddTHH:mm:ssZ")
    }

    $outPath = Join-Path $ResolvedIncidentsDir ("{0}.json" -f $incidentId)
    $json = $payload | ConvertTo-Json -Depth 4
    Write-Utf8NoBom -Path $outPath -Content ($json + "`n")
    return $outPath
}

Push-Location $root
try {
    $resolvedCompose = Resolve-RepoPath $root $ComposeFile
    $resolvedReceipt = Resolve-RepoPath $root $ReceiptPath
    $resolvedIncidents = Resolve-RepoPath $root $IncidentsDir
    $knownSecrets = Get-KnownSecretValues $AdminToken

    switch ($Action) {
        "Preview" {
            $cfg = Assert-ComposeValidAndPinned $resolvedCompose
            $prereq = Test-Prerequisites $root $cfg
            Show-PreviewPlan -ResolvedCompose $resolvedCompose -ConfigObj $cfg -PrereqResult $prereq
        }

        "Rollback" {
            $null = Assert-ComposeValidAndPinned $resolvedCompose
            Invoke-RollbackFromReceipt -RepoRoot $root -ResolvedCompose $resolvedCompose -ResolvedReceipt $resolvedReceipt
        }

        "Apply" {
            $cfg = Assert-ComposeValidAndPinned $resolvedCompose
            $prereq = Test-Prerequisites $root $cfg
            foreach ($w in $prereq.Warnings) { Write-Warning $w }
            if ($prereq.Errors.Count -gt 0) {
                foreach ($e in $prereq.Errors) { Write-Host ("ERROR: {0}" -f $e) -ForegroundColor Red }
                throw ("Pre-deploy checks failed with {0} error(s)." -f $prereq.Errors.Count)
            }

            $receipt = Save-DeployReceipt -RepoRoot $root -ResolvedCompose $resolvedCompose -ResolvedReceipt $resolvedReceipt -ConfigObj $cfg

            if (-not $SkipDbCheck) {
                Invoke-SafeDbSchemaCheck -ResolvedCompose $resolvedCompose -ConfigObj $cfg
            }

            Write-Host ("Applying standalone compose stack: {0}" -f $resolvedCompose) -ForegroundColor Cyan
            & docker compose -f $resolvedCompose up -d --build
            if ($LASTEXITCODE -ne 0) {
                throw "docker compose up -d --build failed with exit code $LASTEXITCODE"
            }

            if ([string]::IsNullOrWhiteSpace($AdminToken)) {
                Write-Warning "AdminToken is not configured; /api/v1/admin/ops/health will only be verified for reachability (HTTP 200/401)."
            }

            $consecutiveFailures = 0
            $failureLog = New-Object System.Collections.Generic.List[string]
            $lastFailedUrl = "$($HealthBaseUrl.TrimEnd('/'))/healthz"
            $lastRequestId = ""
            $graceDeadline = (Get-Date).AddSeconds($StartupGraceSeconds)
            $healthy = $false
            $probe = 0

            while ($true) {
                $probe++
                $res = Invoke-HealthProbe -BaseUrl $HealthBaseUrl -Token $AdminToken -SecretValues $knownSecrets
                if ($res.Healthy) {
                    Write-Host ("Health check PASS (probe {0}): {1}" -f $probe, $res.Detail) -ForegroundColor Green
                    $consecutiveFailures = 0
                    $healthy = $true
                    break
                }

                $lastFailedUrl = $res.FailedUrl
                if (-not [string]::IsNullOrWhiteSpace($res.RequestId)) {
                    $lastRequestId = $res.RequestId
                }

                $now = Get-Date
                if ($now -lt $graceDeadline) {
                    $remaining = [int][Math]::Ceiling(($graceDeadline - $now).TotalSeconds)
                    $line = ("probe={0} startup_grace_remaining={1}s url={2} detail={3}" -f $probe, $remaining, (Sanitize-Url $res.FailedUrl), $res.Detail)
                    Write-Host $line -ForegroundColor DarkYellow
                } else {
                    $consecutiveFailures++
                    $line = ("probe={0} consecutive_failures={1}/{2} url={3} detail={4}" -f $probe, $consecutiveFailures, $MaxConsecutiveFailures, (Sanitize-Url $res.FailedUrl), $res.Detail)
                    $failureLog.Add($line)
                    Write-Warning $line

                    if ($consecutiveFailures -ge $MaxConsecutiveFailures) {
                        break
                    }
                }
                Start-Sleep -Seconds $ProbeIntervalSeconds
            }

            if (-not $healthy) {
                Write-Host ("Health checks failed {0} consecutive time(s); triggering automatic rollback..." -f $consecutiveFailures) -ForegroundColor Red
                $rollbackNote = "rollback_succeeded"
                try {
                    Invoke-RollbackFromReceipt -RepoRoot $root -ResolvedCompose $resolvedCompose -ResolvedReceipt $resolvedReceipt
                } catch {
                    $rollbackNote = "rollback_error: " + (Redact-Secrets $_.Exception.Message $knownSecrets)
                    Write-Warning $rollbackNote
                }

                $stackText = ($failureLog -join "`n") + "`nrollback=" + $rollbackNote
                $incidentPath = Write-SanitizedIncident `
                    -ResolvedIncidentsDir $resolvedIncidents `
                    -BaseSha ([string]$receipt.git_head_sha) `
                    -FailedUrl $lastFailedUrl `
                    -RequestId $lastRequestId `
                    -Summary ("Standalone deploy health probe failed {0} consecutive times and triggered rollback" -f $consecutiveFailures) `
                    -StackText $stackText `
                    -SecretValues $knownSecrets

                Write-Host ("Sanitized incident written -> {0}" -f $incidentPath) -ForegroundColor Yellow
                throw ("Deployment health verification failed ({0} consecutive failures); rolled back and recorded incident at {1}" -f $consecutiveFailures, $incidentPath)
            }

            Write-Host "Standalone deployment Apply succeeded and passed health verification." -ForegroundColor Green
        }
    }
} finally {
    Pop-Location
}
