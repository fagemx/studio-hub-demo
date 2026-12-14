$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    # The test gate is offline. Provision this image separately using
    # deploy/Dockerfile.test; never pull base images or download modules here.
    docker image inspect studio-hub-race-test --format '{{.Id}}' | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "Local studio-hub-race-test image is required; provision the test dependency cache before running the offline gate."
    }
    $prevEAPDb = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    $dbExists = docker exec studio-hub-postgres psql -U studio -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = 'studio_hub_test'" 2>$null
    if ($LASTEXITCODE -eq 0 -and ($dbExists -as [string]).Trim() -ne "1") {
        docker exec studio-hub-postgres psql -U studio -d postgres -c "CREATE DATABASE studio_hub_test" 2>$null | Out-Null
    }
    $ErrorActionPreference = $prevEAPDb
    $dbUrl = "postgres://studio:studio_dev_password@host.docker.internal:15432/studio_hub_test?sslmode=disable"
    $redisAddr = "host.docker.internal:16379"
    $s3Endpoint = "http://host.docker.internal:19000"
    docker run --rm --pull=never `
        --add-host=host.docker.internal:host-gateway `
        --mount "type=bind,source=$root,target=/src,readonly" `
        -w /src `
        -v studio_hub_gocache:/root/.cache/go-build `
        -e STUDIO_NO_SPEND=1 `
        -e GOPROXY=off `
        -e GOSUMDB=off `
        -e GOTOOLCHAIN=local `
        -e STUDIO_DATABASE_URL="$dbUrl" `
        -e STUDIO_REDIS_ADDR="$redisAddr" `
        -e STUDIO_S3_ENDPOINT="$s3Endpoint" `
        studio-hub-race-test go test -race -count=1 -p 2 -parallel 8 -v ./...
    if ($LASTEXITCODE -ne 0) {
        throw "race tests failed with exit code $LASTEXITCODE"
    }
} finally {
    Pop-Location
}
