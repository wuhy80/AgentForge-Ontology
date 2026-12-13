param([ValidateRange(1024,65535)][int]$Port=23320)
$ErrorActionPreference='Stop'
if (-not $env:ONTOLOGY_TEST_OPA_URL) { throw 'Set ONTOLOGY_TEST_OPA_URL to an isolated local OPA service.' }
$taskRoot=Split-Path -Parent $PSScriptRoot
$taskVariables=@('GOWORK','GOMAXPROCS','ONTOLOGY_TEST_DOCKER_BACKUP_RESTORE','ONTOLOGY_TEST_BACKUP_PORT')
$taskPrevious=@{}
foreach($taskVariable in $taskVariables){$taskPrevious[$taskVariable]=[Environment]::GetEnvironmentVariable($taskVariable,'Process')}
try {
    $env:GOWORK='off'
    $env:GOMAXPROCS='2'
    $env:ONTOLOGY_TEST_DOCKER_BACKUP_RESTORE='1'
    $env:ONTOLOGY_TEST_BACKUP_PORT="$Port"
    # Only newly-created, labelled test containers/databases are operated on.
    # The test refuses an occupied port and a nonempty restore target.
    & go -C (Join-Path $taskRoot 'tests/integration') test -count=1 -timeout 10m -run '^TestDockerBackupRestore(Configuration|SessionsPlansAndReceipts)$' -v .
    if ($LASTEXITCODE -ne 0) { throw 'Docker backup/restore verification failed. Preserve its ignored evidence and owned containers for review.' }
    & go -C (Join-Path $taskRoot 'tests/integration') vet ./...
    if ($LASTEXITCODE -ne 0) { throw 'Integration module vet failed.' }
} finally {
    foreach($taskVariable in $taskVariables){[Environment]::SetEnvironmentVariable($taskVariable,$taskPrevious[$taskVariable],'Process')}
}
