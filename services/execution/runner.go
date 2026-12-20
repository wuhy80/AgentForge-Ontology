package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type Runner interface {
	Ready(context.Context) (string, error)
	Run(context.Context, *c.ScriptRuntime, map[string]json.RawMessage, string) (map[string]json.RawMessage, error)
}

// DataRunner stages a logical plan inside the same isolated runtime. It never
// commits data; the caller must validate output, capabilities and the plan.
type DataRunner interface {
	RunWithData(context.Context, *c.ScriptRuntime, map[string]json.RawMessage, string) (c.ScriptExecutionResult, error)
}

type RunError struct{ Status, Code, Message string }

func (e *RunError) Error() string { return e.Code + ": " + e.Message }

type DiagnosticRunError struct {
	*RunError
	Diagnostics []c.SourceDiagnostic
}

func (e *DiagnosticRunError) Unwrap() error { return e.RunError }

// DockerRunner never invokes host language runtimes, mounts host paths, forwards host
// environment variables or pulls a user-selected image. The configured image
// is resolved to its actual local image ID before each admitted invocation.
type DockerRunner struct {
	engine                                  *localDockerEngine
	Binary, Image, JavaScriptImage, GoImage string
	Isolation                               string
	mu                                      sync.Mutex
	pending                                 map[string]bool
	command                                 func(context.Context, string, ...string) *exec.Cmd
}

func (d *DockerRunner) exec(ctx context.Context, args ...string) *exec.Cmd {
	var cmd *exec.Cmd
	if d.engine != nil {
		args = append([]string{"--host", d.engine.host}, args...)
	}
	if d.command != nil {
		cmd = d.command(ctx, d.binary(), args...)
	} else {
		cmd = exec.CommandContext(ctx, d.binary(), args...)
	}
	cmd.WaitDelay = time.Second
	return cmd
}

func (d *DockerRunner) binary() string {
	if d.Binary != "" {
		return d.Binary
	}
	return "docker"
}
func (d *DockerRunner) imageFor(language string) string {
	switch language {
	case "python":
		if d.Image != "" {
			return d.Image
		}
		return "python:3.12-alpine"
	case "javascript":
		if d.JavaScriptImage != "" {
			return d.JavaScriptImage
		}
		return "node:22-alpine"
	case "go":
		if d.GoImage != "" {
			return d.GoImage
		}
		return "agentforge-go:1.26.10"
	}
	return ""
}

var imageIDPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func (d *DockerRunner) Ready(ctx context.Context) (string, error) {
	return d.ReadyRuntime(ctx, "python")
}

func (d *DockerRunner) ReadyRuntime(ctx context.Context, language string) (string, error) {
	image := d.imageFor(language)
	if image == "" {
		return "", errors.New("unsupported runtime")
	}
	if err := d.CheckIsolation(ctx); err != nil {
		return "", err
	}
	// Both checks are prerequisites, but inspecting the local image does not
	// depend on the container list. Join both before returning, including on
	// cancellation, so a failed image check never interrupts cleanup.
	recovery := make(chan error, 1)
	go func() { recovery <- d.recoverContainers(ctx) }()
	id, imageErr := d.inspectRuntimeImage(ctx, image)
	if err := <-recovery; err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return id, imageErr
}

func (d *DockerRunner) inspectRuntimeImage(ctx context.Context, image string) (string, error) {
	defer startJobStage(ctx, stageImage)()
	if d.engine != nil {
		return d.engine.imageID(ctx, image)
	}
	cmd := d.exec(ctx, "image", "inspect", "--format", "{{.Id}} {{.Os}}", image)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if cmd.Run() != nil {
		return "", errors.New("configured runtime image is unavailable")
	}
	parts := strings.Fields(out.String())
	if len(parts) != 2 || !imageIDPattern.MatchString(parts[0]) || parts[1] != "linux" {
		return "", errors.New("configured runtime image must be a Linux image")
	}
	return parts[0], nil
}

// Only expired containers carrying our fixed marker are recovered across
// process restarts. Live containers belonging to other replicas are untouched.
func (d *DockerRunner) recoverContainers(ctx context.Context) error {
	defer startJobStage(ctx, stageRecovery)()
	containers, err := d.runtimeContainers(ctx)
	if err != nil {
		return errors.New("cannot confirm execution container cleanup")
	}
	d.mu.Lock()
	if d.pending == nil {
		d.pending = map[string]bool{}
	}
	now := time.Now().Unix()
	for name, deadline := range containers {
		if deadline < now {
			d.pending[name] = true
		}
	}
	names := make([]string, 0, len(d.pending))
	for name := range d.pending {
		names = append(names, name)
	}
	d.mu.Unlock()
	for _, name := range names {
		if err := d.cleanupName(ctx, name); err != nil {
			return err
		}
		d.mu.Lock()
		delete(d.pending, name)
		d.mu.Unlock()
	}
	return nil
}

func (d *DockerRunner) runtimeContainers(ctx context.Context) (map[string]int64, error) {
	if d.engine != nil {
		return d.engine.runtimeContainers(ctx)
	}
	cmd := d.exec(ctx, "ps", "--all", "--filter", "label=ontology.execution.runtime", "--format", `{{.Names}} {{.Label "ontology.execution.deadline"}}`)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if cmd.Run() != nil {
		return nil, errors.New("cannot confirm execution container cleanup")
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) > 256 {
		return nil, errors.New("execution container recovery budget exceeded")
	}
	containers := make(map[string]int64)
	for _, line := range lines {
		parts := strings.Fields(line)
		if len(parts) != 2 || !(strings.HasPrefix(parts[0], "ontology-python-") || strings.HasPrefix(parts[0], "ontology-javascript-") || strings.HasPrefix(parts[0], "ontology-go-")) {
			continue
		}
		deadline, err := strconv.ParseInt(parts[1], 10, 64)
		if err == nil {
			containers[parts[0]] = deadline
		}
	}
	return containers, nil
}

func (d *DockerRunner) cleanupPending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.pending) > 0
}

func (d *DockerRunner) cleanupName(ctx context.Context, name string) error {
	for attempt := 0; attempt < 3; attempt++ {
		// A stuck first CLI request must leave room to verify its outcome.
		// A killed CLI can still have completed the removal on the daemon.
		removeCtx := ctx
		var stop context.CancelFunc
		probeEngine := attempt == 0 && d.engine != nil && d.engine.allowCreate
		if probeEngine {
			removeCtx, stop = context.WithTimeout(ctx, 2*time.Second)
		}
		remove := d.exec(removeCtx, "rm", "--force", name)
		remove.Stdout = io.Discard
		remove.Stderr = io.Discard
		err := remove.Run()
		if stop != nil {
			stop()
		}
		if err == nil {
			return nil
		}
		if probeEngine && d.confirmAbsent(ctx, name) {
			return nil
		}
		// A normally completed --rm container may already be absent. A daemon
		// error is never treated as evidence that the container has stopped.
		inspect := d.exec(ctx, "ps", "--all", "--filter", "name=^/"+name+"$", "--format", "{{.Names}}")
		var out bytes.Buffer
		inspect.Stdout = &out
		inspect.Stderr = io.Discard
		if inspect.Run() == nil && strings.TrimSpace(out.String()) == "" {
			return nil
		}
		if ctx.Err() != nil {
			break
		}
		if attempt < 2 {
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return errors.New("cannot confirm execution container cleanup")
			}
		}
	}
	return errors.New("cannot confirm execution container cleanup")
}

func (d *DockerRunner) confirmAbsent(ctx context.Context, name string) bool {
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	absent, err := d.engine.absent(probe, name)
	return err == nil && absent
}

func (d *DockerRunner) cleanup(jobCtx context.Context, name string, attached bool) error {
	defer startJobStage(jobCtx, stageCleanup)()
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	// The CLI --rm path normally completes before attached start returns.
	// Only an authoritative empty list confirms absence. On any ambiguity
	// use the original bounded remove-and-confirm protocol.
	if attached && d.engine != nil && d.confirmAbsent(ctx, name) {
		return nil
	}
	if err := d.cleanupName(ctx, name); err != nil {
		d.mu.Lock()
		if d.pending == nil {
			d.pending = map[string]bool{}
		}
		d.pending[name] = true
		d.mu.Unlock()
		return err
	}
	return nil
}

const pythonWrapper = "import json, sys, contextlib, os\n" + pythonDataSDK + `try:
    sys.stdout.buffer.write(bytes([6]))
    sys.stdout.buffer.flush()
    payload = json.load(sys.stdin)
    namespace = {"__name__": "ontology_function"}
    with open(os.devnull, "w") as quiet:
        with contextlib.redirect_stdout(quiet), contextlib.redirect_stderr(quiet):
            exec(compile(payload["source"], "<function>", "exec"), namespace, namespace)
            handler = namespace.get(payload["entrypoint"])
            if not callable(handler):
                raise ValueError("missing entrypoint")
            if payload.get("operation") == "execute_data":
                context, finish = __ontology_data_context()
                result = handler(payload["input"], context)
            else:
                result = handler(payload["input"])
    if not isinstance(result, dict):
        raise ValueError("output must be an object")
    if payload.get("operation") == "execute_data":
        result = finish(result)
    encoded = json.dumps(result, ensure_ascii=False, allow_nan=False, separators=(",", ":"))
    if len(encoded.encode("utf-8")) > 262144:
        raise ValueError("output budget")
    sys.stdout.write(encoded)
    sys.stdout.flush()
except BaseException as failure:
    try:
        diagnostic = {"code": "python_error", "line": 0}
        if isinstance(failure, SyntaxError) and failure.filename == "<function>":
            diagnostic.update(code="syntax_error", line=failure.lineno or 0,
                              column=failure.offset or 0, endLine=failure.end_lineno or 0,
                              endColumn=failure.end_offset or 0)
        else:
            frame = failure.__traceback__
            while frame is not None:
                if frame.tb_frame.f_code.co_filename == "<function>":
                    diagnostic["line"] = frame.tb_lineno
                frame = frame.tb_next
        sys.stderr.write(json.dumps(diagnostic, separators=(",", ":")))
        sys.stderr.flush()
    except BaseException:
        pass
    sys.exit(10)
`

// Treat subprocess diagnostics as untrusted data. Messages are selected here,
// never copied from Python exceptions; coordinates must fit this exact source.
func sourceFailure(source string, raw []byte) error {
	return runtimeSourceFailure("python", source, raw)
}

func runtimeSourceFailure(language, source string, raw []byte) error {
	label := runtimeLabel(language)
	fallback := &RunError{"failed", "runtime_error", label + "执行失败，请核对代码、入口与参数"}
	fallback.Code = map[string]string{"python": "python_error", "javascript": "javascript_error", "go": "go_error"}[language]
	var diagnostic c.SourceDiagnostic
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&diagnostic) != nil || decoder.Decode(new(any)) != io.EOF {
		return fallback
	}
	switch diagnostic.Code {
	case "syntax_error":
		diagnostic.Message = label + "语法错误，请检查此处的语句与符号"
	case "python_error":
		if language != "python" {
			return fallback
		}
		diagnostic.Message = "Python在此处执行失败，请核对参数、类型与计算逻辑"
	case "javascript_error":
		if language != "javascript" {
			return fallback
		}
		diagnostic.Message = "JavaScript在此处执行失败，请核对参数、类型与计算逻辑"
	case "go_compile_error":
		if language != "go" {
			return fallback
		}
		diagnostic.Message = "Go编译失败，请核对此处的类型、引用与声明"
	case "go_error":
		if language != "go" {
			return fallback
		}
		diagnostic.Message = "Go在此处执行失败，请核对参数、类型与计算逻辑"
	case "go_source_rejected":
		if language != "go" {
			return fallback
		}
		diagnostic.Message = "Go源码仅支持package main、标准库导入及普通入口，不能声明main、init或平台保留标识"
	default:
		return fallback
	}
	lines := strings.Split(source, "\n")
	if diagnostic.Line < 1 || diagnostic.Line > len(lines) {
		return fallback
	}
	columnFits := func(line, column int) bool {
		return line >= 1 && line <= len(lines) && column > 0 && column <= utf8.RuneCountInString(strings.TrimSuffix(lines[line-1], "\r"))+1
	}
	if !columnFits(diagnostic.Line, diagnostic.Column) {
		diagnostic.Column = 0
	}
	if diagnostic.EndLine < diagnostic.Line || !columnFits(diagnostic.EndLine, diagnostic.EndColumn) || diagnostic.EndLine == diagnostic.Line && diagnostic.EndColumn < diagnostic.Column {
		diagnostic.EndLine, diagnostic.EndColumn = 0, 0
	}
	return &DiagnosticRunError{RunError: &RunError{"failed", diagnostic.Code, diagnostic.Message}, Diagnostics: []c.SourceDiagnostic{diagnostic}}
}

type cappedBuffer struct {
	bytes.Buffer
	limit    int
	overflow bool
	cancel   context.CancelFunc
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.Len()
	if len(p) > remaining {
		if remaining > 0 {
			_, _ = b.Buffer.Write(p[:remaining])
		}
		b.overflow = true
		b.cancel()
		return 0, errors.New("runner output budget exceeded")
	}
	return b.Buffer.Write(p)
}

func (d *DockerRunner) Run(ctx context.Context, runtime *c.ScriptRuntime, input map[string]json.RawMessage, imageID string) (map[string]json.RawMessage, error) {
	return d.run(ctx, runtime, input, imageID, "run")
}

func (d *DockerRunner) RunWithData(ctx context.Context, runtime *c.ScriptRuntime, input map[string]json.RawMessage, imageID string) (c.ScriptExecutionResult, error) {
	out, err := d.run(ctx, runtime, input, imageID, "execute_data")
	if err != nil {
		return c.ScriptExecutionResult{}, err
	}
	raw, err := json.Marshal(out)
	var result c.ScriptExecutionResult
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err != nil || decoder.Decode(&result) != nil || decoder.Decode(new(any)) != io.EOF || result.Output == nil || result.Operations == nil || len(result.Operations)+len(result.Links)+len(result.LinkDeletes) > 100 {
		return c.ScriptExecutionResult{}, &RunError{"failed", "invalid_output", "运行器必须返回合法输出与完整写入计划"}
	}
	for _, value := range result.Output {
		var scalar any
		if json.Unmarshal(value, &scalar) != nil {
			return c.ScriptExecutionResult{}, &RunError{"failed", "invalid_output", "入口输出必须使用标量值"}
		}
		switch scalar.(type) {
		case nil, string, bool, float64:
		default:
			return c.ScriptExecutionResult{}, &RunError{"failed", "invalid_output", "入口输出必须使用标量值"}
		}
	}
	return result, nil
}

func (d *DockerRunner) run(ctx context.Context, runtime *c.ScriptRuntime, input map[string]json.RawMessage, imageID, operation string) (map[string]json.RawMessage, error) {
	if c.ValidateScriptRuntime(runtime) != nil || d.imageFor(runtime.Language) == "" || !imageIDPattern.MatchString(imageID) {
		return nil, &RunError{"failed", "unsupported_runtime", "未配置可运行的源码实现"}
	}
	payload, err := json.Marshal(map[string]any{"source": runtime.Source, "entrypoint": runtime.Entrypoint, "input": input, "operation": operation})
	if err != nil || len(payload) > (MaxPayloadBytes+(128<<10)) {
		return nil, &RunError{"failed", "input_budget", "运行输入超过预算"}
	}
	return d.runContainer(ctx, runtime, payload, imageID, true)
}

func (d *DockerRunner) runContainer(ctx context.Context, runtime *c.ScriptRuntime, payload []byte, imageID string, first bool) (map[string]json.RawMessage, error) {
	if d.cleanupPending() {
		return nil, &RunError{"failed", "cleanup_unconfirmed", "此前计算容器仍待回收，暂时停止接收新计算"}
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &RunError{"timed_out", "execution_timeout", runtimeLabel(runtime.Language) + "计算超过执行时限"}
		}
		return nil, &RunError{"canceled", "execution_canceled", "请求已取消，计算未启动"}
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	name := "ontology-" + runtime.Language + "-" + c.NewID()
	// No command string or shell is involved. All container security options
	// are fixed by the service, never by a callable definition or HTTP input.
	deadline := time.Now().Add(time.Duration(runtime.TimeoutSeconds)*time.Second + 90*time.Second).Unix()
	if d.CheckIsolation(ctx) != nil {
		return nil, &RunError{"failed", "isolation_unavailable", "安全执行环境尚未就绪，请联系平台管理员"}
	}
	// Complete creation separately before starting user code. Browser
	// cancellation cannot race a successful create response and its cleanup.
	createCtx, stopCreate := context.WithTimeout(context.Background(), 5*time.Second)
	endCreate := startJobStage(ctx, stageCreate)
	createErr := d.createRuntimeContainer(createCtx, runtime.Language, imageID, name, deadline)
	endCreate()
	stopCreate()
	if createErr != nil {
		if d.cleanup(ctx, name, false) != nil {
			return nil, &RunError{"failed", "cleanup_unconfirmed", "计算容器清理尚未确认，运行器已停止接收新计算"}
		}
		return nil, &RunError{"failed", "runtime_unavailable", "无法创建计算容器"}
	}
	endStart := startJobStage(ctx, stageStart)
	cmd := d.exec(runCtx, "start", "--attach", "--interactive", name)
	cmd.WaitDelay = 2 * time.Second
	stdout := &cappedBuffer{limit: MaxPayloadBytes, cancel: cancel}
	stderr := &cappedBuffer{limit: 16 << 10, cancel: cancel}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	var err error
	if runtime.Language == "python" {
		// Reserve enough of the original deadline to replace a stalled
		// container. Never retry once any user payload could have been sent.
		var wait time.Duration
		if deadline, ok := ctx.Deadline(); first && ok && time.Until(deadline) >= 4*time.Second {
			wait = 2 * time.Second
		}
		err = startPython(runCtx, cancel, cmd, payload, wait)
	} else {
		cmd.Stdin = bytes.NewReader(payload)
		err = cmd.Run()
	}
	endStart()
	// Killing the Docker client alone does not kill a container. Always remove
	// our unique container with an independent bounded cleanup context.
	if d.cleanup(ctx, name, err == nil) != nil {
		return nil, &RunError{"failed", "cleanup_unconfirmed", "计算容器清理尚未确认，运行器已停止接收新计算"}
	}
	if stdout.overflow || stderr.overflow {
		return nil, &RunError{"failed", "output_budget", runtimeLabel(runtime.Language) + "输出超过运行预算"}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, &RunError{"timed_out", "execution_timeout", runtimeLabel(runtime.Language) + "计算超过执行时限"}
	}
	if ctx.Err() != nil {
		return nil, &RunError{"canceled", "execution_canceled", "请求已取消，计算已停止"}
	}
	if errors.Is(err, errPythonStalled) {
		if deadline, ok := ctx.Deadline(); first && ok && time.Until(deadline) >= time.Second {
			log.Print("execution Python startup stalled before input; replacing cleaned container once")
			return d.runContainer(ctx, runtime, payload, imageID, false)
		}
	}
	if errors.Is(err, errPythonStalled) || errors.Is(err, errPythonStartup) {
		return nil, &RunError{"failed", "runtime_unavailable", "Python 容器未能确认启动"}
	}
	if err != nil {
		return nil, runtimeSourceFailure(runtime.Language, runtime.Source, stderr.Bytes())
	}
	var out map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	if decoder.Decode(&out) != nil || out == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, &RunError{"failed", "invalid_output", "入口须返回单个JSON对象"}
	}
	return out, nil
}
