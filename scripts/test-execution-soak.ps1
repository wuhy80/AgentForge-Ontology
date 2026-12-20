param(
    [ValidateRange(1,600)][int]$WarmupSeconds=60,
    [ValidateRange(10,3600)][int]$DurationSeconds=1800,
    [ValidateRange(100,10000)][int]$IntervalMilliseconds=1000,
    [ValidateRange(1,60)][int]$SampleSeconds=10,
    [ValidateRange(1,5)][int]$Rounds=3,
    [ValidateRange(1,60)][int]$MaxAgeSeconds=15,
    [ValidateSet(1,2,4,6,8)][int]$Workers=2,
    [ValidateRange(1,4)][int]$Submissions=1,
    [ValidateSet('compute','managed-create')][string]$Workload='compute'
)
$ErrorActionPreference='Stop'
if (3*$SampleSeconds -ge $DurationSeconds) { throw 'Sampling interval must allow at least three observations per window.' }
foreach($required in @('ONTOLOGY_TEST_METADATA_DSN','ONTOLOGY_TEST_DATA_DSN','ONTOLOGY_TEST_EXECUTION_DSN','ONTOLOGY_TEST_OPA_URL')) {
    if (-not [Environment]::GetEnvironmentVariable($required,'Process')) { throw "Explicit isolated test environment missing: $required" }
}
$taskRoot=Split-Path -Parent $PSScriptRoot
$taskCache=Join-Path $taskRoot '.cache'
New-Item -ItemType Directory -Force -Path $taskCache | Out-Null
$taskBinary=Join-Path $taskCache 'execution-soak-server.exe'
if ($env:OS -ne 'Windows_NT') { $taskBinary=Join-Path $taskCache 'execution-soak-server' }
$taskNames=@('GOWORK','GOMAXPROCS','EXECUTION_TEST_DOCKER','ONTOLOGY_TEST_EXECUTION_BINARY','ONTOLOGY_TEST_WORKER_SOAK','ONTOLOGY_TEST_SOAK_WARMUP','ONTOLOGY_TEST_SOAK_DURATION','ONTOLOGY_TEST_SOAK_INTERVAL','ONTOLOGY_TEST_SOAK_SAMPLE','ONTOLOGY_TEST_SOAK_ROUNDS','ONTOLOGY_TEST_SOAK_MAX_AGE','ONTOLOGY_TEST_SOAK_WORKLOAD','ONTOLOGY_TEST_SOAK_WORKERS','ONTOLOGY_TEST_SOAK_SUBMISSIONS')
$taskPrior=@{}
foreach($taskName in $taskNames){$taskPrior[$taskName]=[Environment]::GetEnvironmentVariable($taskName,'Process')}
$taskEventProcess=$null
$taskCapacityLock=New-Object System.Threading.Mutex($false, 'AgentForgeOntologyCapacityTest')
$taskHasLock=$false
try {
    try { $taskHasLock=$taskCapacityLock.WaitOne(0) }
    catch [System.Threading.AbandonedMutexException] { $taskHasLock=$true }
    if (-not $taskHasLock) { throw 'Another capacity test is running; wait for its complete result before starting this test.' }
    $env:GOWORK='off'
    $env:GOMAXPROCS='2'
    # The surrounding real-service suite also verifies Go write plans. Catch a
    # stale trusted runner before spending the long soak window on this machine.
    $taskGoImage=$env:ONTOLOGY_GO_IMAGE
    if (-not $taskGoImage) { $taskGoImage='agentforge-go:1.26.10' }
    $taskImageHashOutput=& docker run --rm --pull=never --network none --read-only --user 65534:65534 --entrypoint sha256sum $taskGoImage /opt/ontology/runner.go
    if ($LASTEXITCODE -ne 0) { throw 'The configured trusted Go test image is unavailable; prepare it explicitly before running the suite.' }
    $taskImageHash=($taskImageHashOutput -split '\s+')[0].ToLowerInvariant()
    $taskSourcePath=Join-Path $taskRoot 'deploy/execution/go/runner.go'
    $taskExpectedHashes=@((Get-FileHash -LiteralPath $taskSourcePath -Algorithm SHA256).Hash.ToLowerInvariant())
    # Git may check the same Go source out with CRLF on Windows. Recognize
    # only the LF/CRLF byte variants; all other source content stays exact.
    $taskSourceText=[System.Text.Encoding]::UTF8.GetString([System.IO.File]::ReadAllBytes($taskSourcePath)).Replace("`r`n", "`n")
    $taskHasher=[System.Security.Cryptography.SHA256]::Create()
    try {
        foreach($taskText in @($taskSourceText, $taskSourceText.Replace("`n", "`r`n"))) {
            $taskHash=$taskHasher.ComputeHash([System.Text.Encoding]::UTF8.GetBytes($taskText))
            $taskExpectedHashes+=([System.BitConverter]::ToString($taskHash)).Replace('-', '').ToLowerInvariant()
        }
    } finally { $taskHasher.Dispose() }
    if ($taskImageHash -notin $taskExpectedHashes) { throw 'The configured trusted Go image does not match the checked-out runner source. Rebuild it explicitly or select a matching ONTOLOGY_GO_IMAGE.' }
    & go -C (Join-Path $taskRoot 'services/execution') build -o $taskBinary ./cmd/server
    if ($LASTEXITCODE -ne 0) { throw 'Execution test binary build failed.' }
    $env:EXECUTION_TEST_DOCKER='1'
    $env:ONTOLOGY_TEST_EXECUTION_BINARY=$taskBinary
    $env:ONTOLOGY_TEST_WORKER_SOAK='1'
    $env:ONTOLOGY_TEST_SOAK_WARMUP="$($WarmupSeconds)s"
    $env:ONTOLOGY_TEST_SOAK_DURATION="$($DurationSeconds)s"
    $env:ONTOLOGY_TEST_SOAK_INTERVAL="$($IntervalMilliseconds)ms"
    $env:ONTOLOGY_TEST_SOAK_SAMPLE="$($SampleSeconds)s"
    $env:ONTOLOGY_TEST_SOAK_ROUNDS="$Rounds"
    $env:ONTOLOGY_TEST_SOAK_MAX_AGE="$($MaxAgeSeconds)s"
    $env:ONTOLOGY_TEST_SOAK_WORKERS=[string]$Workers
    $env:ONTOLOGY_TEST_SOAK_SUBMISSIONS=[string]$Submissions
    $env:ONTOLOGY_TEST_SOAK_WORKLOAD=$Workload.ToLowerInvariant()
    $taskEventPath=Join-Path $taskCache ("execution-soak-events-"+(Get-Date -Format 'yyyyMMddHHmmss')+'.log')
    $taskEventErrors=$taskEventPath+'.stderr'
    $taskEventStart=@{
        FilePath=(Get-Command docker -CommandType Application | Select-Object -First 1).Source
        ArgumentList=@('events','--filter','label=ontology.execution.runtime','--format','{{.TimeNano}}|{{.Action}}|{{.Actor.ID}}')
        RedirectStandardOutput=$taskEventPath
        RedirectStandardError=$taskEventErrors
        PassThru=$true
    }
    if ($env:OS -eq 'Windows_NT') { $taskEventStart.WindowStyle='Hidden' }
    $taskEventProcess=Start-Process @taskEventStart
    Write-Output "Execution runtime event evidence: $taskEventPath"
    $taskTimeout=($WarmupSeconds+$DurationSeconds+120)*$Rounds+600
    & go -C (Join-Path $taskRoot 'tests/integration') test -count=1 -timeout "$($taskTimeout)s" -run '^TestCallableExecutionSessionsAndOPAEndToEnd$/^SplitExecutionProcesses$/^SteadyWorkerSoak$' -v .
    if ($LASTEXITCODE -ne 0) { throw 'Execution soak validation failed; inspect measured output.' }
    & go -C (Join-Path $taskRoot 'tests/integration') vet ./...
    if ($LASTEXITCODE -ne 0) { throw 'Integration module vet failed.' }
} finally {
    try {
        if ($null -ne $taskEventProcess -and -not $taskEventProcess.HasExited) {
            Stop-Process -Id $taskEventProcess.Id
            if (-not $taskEventProcess.WaitForExit(10000)) { throw 'Owned Docker event collector did not exit.' }
        }
    } finally {
        if ($null -ne $taskEventProcess) { $taskEventProcess.Dispose() }
        foreach($taskName in $taskNames){[Environment]::SetEnvironmentVariable($taskName,$taskPrior[$taskName],'Process')}
        if ($taskHasLock) { $taskCapacityLock.ReleaseMutex() }
        $taskCapacityLock.Dispose()
    }
}
