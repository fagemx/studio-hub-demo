$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    docker compose -f deploy/docker-compose.dev.yml up -d --wait
    if ($LASTEXITCODE -ne 0) {
        throw "docker compose up failed with exit code $LASTEXITCODE"
    }
    $exists = docker exec studio-hub-postgres psql -U studio -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = 'studio_hub_test'" 2>$null
    if ($exists.Trim() -ne "1") {
        docker exec studio-hub-postgres psql -U studio -d postgres -c "CREATE DATABASE studio_hub_test" | Out-Null
    }
    docker compose -f deploy/docker-compose.dev.yml ps
} finally {
    Pop-Location
}
