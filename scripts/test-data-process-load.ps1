param(
    [string]$Binary,
    [string]$Warmup = '1m',
    [string]$Duration = '10m',
    [string]$Interval = '500ms',
    [string]$Sample = '10s',
    [ValidateRange(1, 3)][int]$Rounds = 3,
    [ValidateSet('small','skewed','query-matrix')][string]$Dataset = 'small',
    [ValidateSet(1,2,4)][int]$Replicas = 2,
    [ValidateSet('paired','rotating','blocks','least-active')][string]$Routing = 'paired',
    [switch]$CreateTimings,
    [switch]$FileWaits,
    [switch]$CommitWaits,
    [switch]$MatchCommit
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
$OutputEncoding = [Console]::OutputEncoding
$repositoryRoot = [System.IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..'))
if (-not $env:ONTOLOGY_TEST_METADATA_DSN -or -not $env:ONTOLOGY_TEST_DATA_DSN -or -not $env:ONTOLOGY_TEST_OPA_URL) {
    throw '请显式配置隔离的 Metadata/Data 测试库和 OPA；测试还会校验环回地址及 security_data_process_ 库名前缀。'
}
if (-not $Binary) { $Binary = Join-Path $repositoryRoot '.cache/data-process-server.exe' }
$Binary = [System.IO.Path]::GetFullPath($Binary)
$binaryDirectory = Split-Path -Parent $Binary
$taskNames = @('GOMAXPROCS','GOWORK','ONTOLOGY_TEST_DATA_BINARY','ONTOLOGY_TEST_DATA_PROCESS_LOAD','ONTOLOGY_TEST_DATA_PROCESS_WARMUP','ONTOLOGY_TEST_DATA_PROCESS_DURATION','ONTOLOGY_TEST_DATA_PROCESS_INTERVAL','ONTOLOGY_TEST_DATA_PROCESS_SAMPLE','ONTOLOGY_TEST_DATA_PROCESS_ROUNDS','ONTOLOGY_TEST_DATA_PROCESS_DATASET','ONTOLOGY_TEST_DATA_PROCESS_REPLICAS','ONTOLOGY_TEST_DATA_PROCESS_ROUTING','ONTOLOGY_TEST_DATA_PROCESS_CREATE_TIMINGS','ONTOLOGY_TEST_DATA_PROCESS_FILE_WAITS')
$taskNames += 'ONTOLOGY_TEST_DATA_PROCESS_COMMIT_WAITS'
$taskNames += 'ONTOLOGY_TEST_DATA_PROCESS_MATCH_COMMIT'
$taskPrior = @{}
foreach ($taskName in $taskNames) { $taskPrior[$taskName] = [Environment]::GetEnvironmentVariable($taskName, 'Process') }
$taskCapacityLock = New-Object System.Threading.Mutex($false, 'AgentForgeOntologyCapacityTest')
$taskHasLock = $false
try {
    try { $taskHasLock = $taskCapacityLock.WaitOne(0) }
    catch [System.Threading.AbandonedMutexException] { $taskHasLock = $true }
    if (-not $taskHasLock) { throw '另一项容量验证正在运行，请等待其完整结束后重试。' }
    New-Item -ItemType Directory -Path $binaryDirectory -Force | Out-Null
    $env:GOMAXPROCS = '2'
    $env:GOWORK = 'off'
    & go -C (Join-Path $repositoryRoot 'services/data') build -p=2 -o $Binary ./cmd/server
    if ($LASTEXITCODE -ne 0) { throw 'Data 独立进程构建失败。' }
    $env:ONTOLOGY_TEST_DATA_BINARY = $Binary
    $env:ONTOLOGY_TEST_DATA_PROCESS_LOAD = '1'
    $env:ONTOLOGY_TEST_DATA_PROCESS_WARMUP = $Warmup
    $env:ONTOLOGY_TEST_DATA_PROCESS_DURATION = $Duration
    $env:ONTOLOGY_TEST_DATA_PROCESS_INTERVAL = $Interval
    $env:ONTOLOGY_TEST_DATA_PROCESS_SAMPLE = $Sample
    $env:ONTOLOGY_TEST_DATA_PROCESS_ROUNDS = [string]$Rounds
    $env:ONTOLOGY_TEST_DATA_PROCESS_DATASET = $Dataset.ToLowerInvariant()
    $env:ONTOLOGY_TEST_DATA_PROCESS_REPLICAS = [string]$Replicas
    $env:ONTOLOGY_TEST_DATA_PROCESS_ROUTING = $Routing.ToLowerInvariant()
    $env:ONTOLOGY_TEST_DATA_PROCESS_CREATE_TIMINGS = [string][int]$CreateTimings.IsPresent
    $env:ONTOLOGY_TEST_DATA_PROCESS_FILE_WAITS = [string][int]$FileWaits.IsPresent
    $env:ONTOLOGY_TEST_DATA_PROCESS_COMMIT_WAITS = [string][int]$CommitWaits.IsPresent
    $env:ONTOLOGY_TEST_DATA_PROCESS_MATCH_COMMIT = [string][int]$MatchCommit.IsPresent
    $binaryHash = (Get-FileHash -Algorithm SHA256 -LiteralPath $Binary).Hash.ToLowerInvariant()
    Write-Output "Data binary SHA256=$binaryHash; only explicit local test databases are accepted."
    & go -C (Join-Path $repositoryRoot 'tests/integration') test -count=1 -timeout=4h -run '^Test(DataProcessSchedule(Probe.*)?|DataProcessRouting|DataProcessLeastActive|DataProcessFileWaits|DataProcessQueryMatrix|DataProcessCommitMatch|DataProcessCommitProbe|DataProcessCommitMetrics|DataProcessCreateTimingOptIn|DataProcessCreateTimingEvidence|DataProcessLoadConfiguration|DataProcessAuditEvidence|DataProcessResourceEvidence|DataProcessSeedPageEvidence|IndependentDataProcessesMixedLoad)$' -v .
    if ($LASTEXITCODE -ne 0) { throw 'Data 独立进程验收失败；保留输出，不能以部分窗口计为通过。' }
    & go -C (Join-Path $repositoryRoot 'tests/integration') vet ./...
    if ($LASTEXITCODE -ne 0) { throw '集成模块静态检查失败。' }
} finally {
    foreach ($taskName in $taskNames) { [Environment]::SetEnvironmentVariable($taskName, $taskPrior[$taskName], 'Process') }
    if ($taskHasLock) { $taskCapacityLock.ReleaseMutex() }
    $taskCapacityLock.Dispose()
}
