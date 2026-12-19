package execution

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

// One accumulator per lease. Image and recovery update distinct array
// elements, and readiness joins both before reporting. The lease monitor
// never writes timings. No task data is retained or logged.
type jobTimingKey struct{}

type jobStage int

const (
	stageAccess jobStage = iota
	stageReady
	stageRecovery
	stageImage
	stageRunner
	stageCreate
	stageStart
	stagePythonAck
	stageCleanup
	stagePrepare
	stageData
	stageFinish
)

var jobStageNames = [...]string{
	stageAccess: "access", stageReady: "ready", stageRecovery: "recovery", stageImage: "image",
	stageRunner: "runner", stageCreate: "create", stageStart: "start", stagePythonAck: "python_ack",
	stageCleanup: "cleanup", stagePrepare: "prepare", stageData: "data", stageFinish: "finish",
}

type jobTimings struct {
	started          time.Time
	saved, succeeded bool
	stages           [len(jobStageNames)]struct {
		elapsed time.Duration
		count   int
	}
}

func startJobStage(ctx context.Context, stage jobStage) func() {
	m, _ := ctx.Value(jobTimingKey{}).(*jobTimings)
	if m == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		m.stages[stage].elapsed += time.Since(start)
		m.stages[stage].count++
	}
}

func noteJobSave(ctx context.Context, saved bool, err error, status string) {
	if m, _ := ctx.Value(jobTimingKey{}).(*jobTimings); m != nil {
		m.saved = saved && err == nil
		m.succeeded = m.saved && status == "succeeded"
	}
}

func (m *jobTimings) report(logger *log.Logger, resume bool, attempt int) {
	var line strings.Builder
	fmt.Fprintf(&line, "execution job_timing resume=%t attempt=%d saved=%t succeeded=%t total_us=%d",
		resume, attempt, m.saved, m.succeeded, time.Since(m.started).Microseconds())
	for i, stage := range m.stages {
		if stage.count != 0 {
			fmt.Fprintf(&line, " %s_us=%d %s_n=%d", jobStageNames[i], stage.elapsed.Microseconds(), jobStageNames[i], stage.count)
		}
	}
	logger.Print(line.String())
}
