param([switch]$Integration, [switch]$SourceIntegration, [switch]$ExecutionIntegration)
$ErrorActionPreference='Stop'
$repoRoot=Split-Path -Parent $PSScriptRoot
$names=@('GOCACHE','GOWORK','POSTGRES_STORAGE_TEST_DSN','DATA_POSTGRES_MIGRATION_TEST_DSN','DATA_POSTGRES_SOURCE_REGISTRY_TEST_DSN','DATA_TEST_CSV_WORKER','DATA_TEST_SNAPSHOT_WORKER','DATA_POSTGRES_SAVED_TEST_DSN','DATA_POSTGRES_MANAGED_TEST_DSN','DATA_POSTGRES_READ_TEST_DSN','DATA_POSTGRES_WRITE_TEST_DSN','DATA_POSTGRES_RELATION_TEST_DSN','DATA_POSTGRES_READY_TEST_DSN','EXECUTION_POSTGRES_TEST_DSN','METADATA_POSTGRES_TEST_DSN','METADATA_POSTGRES_RUNTIME_TEST_DSN','ONTOLOGY_TEST_METADATA_POSTGRES_DSN','ONTOLOGY_TEST_METADATA_BINARY','ONTOLOGY_TEST_DATA_BINARY','ONTOLOGY_TEST_DATA_POSTGRES_DSN','IDENTITY_POSTGRES_TEST_DSN','IDENTITY_BROWSER_MYSQL_TEST_DSN','IDENTITY_THROTTLE_TEST_DSN','IDENTITY_QUOTA_TEST_DSN','IDENTITY_POSTGRES_QUOTA_TEST_DSN','IDENTITY_POSTGRES_THROTTLE_TEST_DSN','ONTOLOGY_TEST_EXECUTION_POSTGRES_DSN','ONTOLOGY_TEST_ALLPG_METADATA_DSN','ONTOLOGY_TEST_ALLPG_DATA_DSN','ONTOLOGY_TEST_ALLPG_EXECUTION_DSN','MYSQL_TEST_DSN','MYSQL_SOURCE_TEST_DSN','POSTGRES_SOURCE_TEST_DSN','SOURCE_TLS_TEST_PORT','SOURCE_TLS_TEST_CA','SOURCE_TLS_TEST_PASSWORD','ONTOLOGY_TEST_CROSS_LINK_PG_DSN','METADATA_TEST_DSN','IDENTITY_TEST_DSN','IDENTITY_TEST_OPA_URL','ONTOLOGY_TEST_METADATA_DSN','ONTOLOGY_TEST_DATA_DSN','ONTOLOGY_TEST_OPA_URL','STORAGE_RELOCATION_TEST_DSN','EXECUTION_TEST_DSN','EXECUTION_TEST_DOCKER','ONTOLOGY_TEST_EXECUTION_DSN')
$prior=@{}
foreach($name in $names){$prior[$name]=[Environment]::GetEnvironmentVariable($name,'Process')}
try {
    & python (Join-Path $repoRoot 'scripts/build-help.py') --check
    if($LASTEXITCODE -ne 0){throw 'Help catalogue check failed'}
    if($SourceIntegration -or $ExecutionIntegration){$Integration=$true}
    $env:GOCACHE=Join-Path $repoRoot '.cache/go-build'
    $env:GOWORK='off'
    # Only the isolated container suite prepares the source TLS fixture.
    $env:SOURCE_TLS_TEST_PORT=$null
    $env:SOURCE_TLS_TEST_CA=$null
    $env:SOURCE_TLS_TEST_PASSWORD=$null
    # PostgreSQL control-store tests require their own disposable database.
    $env:POSTGRES_STORAGE_TEST_DSN=$null
    $env:DATA_POSTGRES_MIGRATION_TEST_DSN=$null
    $env:DATA_POSTGRES_SOURCE_REGISTRY_TEST_DSN=$null
    $env:DATA_TEST_CSV_WORKER=$null
    $env:DATA_TEST_SNAPSHOT_WORKER=$null
    $env:DATA_POSTGRES_SAVED_TEST_DSN=$null
    $env:DATA_POSTGRES_MANAGED_TEST_DSN=$null
    $env:DATA_POSTGRES_READ_TEST_DSN=$null
    $env:DATA_POSTGRES_WRITE_TEST_DSN=$null
    $env:DATA_POSTGRES_RELATION_TEST_DSN=$null
    $env:DATA_POSTGRES_READY_TEST_DSN=$null
    $env:EXECUTION_POSTGRES_TEST_DSN=$null
    $env:METADATA_POSTGRES_TEST_DSN=$null
    $env:METADATA_POSTGRES_RUNTIME_TEST_DSN=$null
    $env:ONTOLOGY_TEST_METADATA_POSTGRES_DSN=$null
    $env:ONTOLOGY_TEST_METADATA_BINARY=$null
    $env:ONTOLOGY_TEST_DATA_BINARY=$null
    $env:ONTOLOGY_TEST_DATA_POSTGRES_DSN=$null
    $env:IDENTITY_POSTGRES_TEST_DSN=$null
    $env:IDENTITY_BROWSER_MYSQL_TEST_DSN=$null
    $env:IDENTITY_THROTTLE_TEST_DSN=$null
    $env:IDENTITY_QUOTA_TEST_DSN=$null
    $env:IDENTITY_POSTGRES_QUOTA_TEST_DSN=$null
    $env:IDENTITY_POSTGRES_THROTTLE_TEST_DSN=$null
    $env:ONTOLOGY_TEST_EXECUTION_POSTGRES_DSN=$null
    $env:ONTOLOGY_TEST_ALLPG_METADATA_DSN=$null
    $env:ONTOLOGY_TEST_ALLPG_DATA_DSN=$null
    $env:ONTOLOGY_TEST_ALLPG_EXECUTION_DSN=$null
    if($Integration){
        $env:MYSQL_SOURCE_TEST_DSN=$null
        $file=Join-Path $repoRoot '.cache/dev/secrets.json'
        if(-not(Test-Path -LiteralPath $file)){throw 'Run scripts/start-dev.ps1 -DependenciesOnly first.'}
        $secrets=Get-Content -LiteralPath $file -Raw -Encoding UTF8|ConvertFrom-Json
        $env:ONTOLOGY_TEST_METADATA_DSN="ontology:$($secrets.MySQLPassword)@tcp(127.0.0.1:23306)/ontology_metadata?charset=utf8mb4&parseTime=true&loc=UTC"
        $env:ONTOLOGY_TEST_DATA_DSN="ontology:$($secrets.MySQLPassword)@tcp(127.0.0.1:23307)/ontology_data?charset=utf8mb4&parseTime=true&loc=UTC"
        $env:ONTOLOGY_TEST_OPA_URL='http://127.0.0.1:28181'
        $env:EXECUTION_TEST_DSN="ontology:$($secrets.MySQLPassword)@tcp(127.0.0.1:23308)/ontology_execution?charset=utf8mb4&parseTime=true&loc=UTC"
        $env:ONTOLOGY_TEST_EXECUTION_DSN=$env:EXECUTION_TEST_DSN
        $env:EXECUTION_TEST_DOCKER=if($ExecutionIntegration){'1'}else{$null}
        $env:METADATA_TEST_DSN=$env:ONTOLOGY_TEST_METADATA_DSN
        $env:IDENTITY_TEST_DSN=$env:ONTOLOGY_TEST_METADATA_DSN
        $env:IDENTITY_TEST_OPA_URL=$env:ONTOLOGY_TEST_OPA_URL
        $env:STORAGE_RELOCATION_TEST_DSN=$env:ONTOLOGY_TEST_DATA_DSN
        $env:POSTGRES_SOURCE_TEST_DSN=$null
        $env:ONTOLOGY_TEST_CROSS_LINK_PG_DSN=$null
        if($SourceIntegration){
            if(-not $secrets.SourcePostgresPassword){throw 'Run scripts/start-dev.ps1 -DependenciesOnly -SourceDatabases first.'}
            $sourcePassword=[Uri]::EscapeDataString($secrets.SourcePostgresPassword)
            $env:POSTGRES_SOURCE_TEST_DSN="postgres://ontology:$sourcePassword@127.0.0.1:25432/ontology_sources?sslmode=disable"
            $env:ONTOLOGY_TEST_CROSS_LINK_PG_DSN=$env:POSTGRES_SOURCE_TEST_DSN
        }
    } else {
        foreach($name in $names|Where-Object{$_ -notin @('GOCACHE','GOWORK')}){[Environment]::SetEnvironmentVariable($name,$null,'Process')}
    }
    foreach($module in @('contracts','libs/storage','libs/platform','services/metadata','services/data','services/execution','services/mcp','tests/integration','tools/storage_relocation')){
        if($Integration){$env:MYSQL_TEST_DSN=if($module -eq 'services/data'){$env:ONTOLOGY_TEST_DATA_DSN}else{$env:ONTOLOGY_TEST_METADATA_DSN}}
        Push-Location(Join-Path $repoRoot $module)
        try {
            & go test -count=1 ./...
            if($LASTEXITCODE -ne 0){throw "$module tests failed"}
            & go vet ./...
            if($LASTEXITCODE -ne 0){throw "$module vet failed"}
        } finally {Pop-Location}
    }
    & go vet (Join-Path $repoRoot 'deploy/execution/go/runner.go')
    if($LASTEXITCODE -ne 0){throw 'Go runtime launcher vet failed'}
} finally {foreach($name in $names){[Environment]::SetEnvironmentVariable($name,$prior[$name],'Process')}}
