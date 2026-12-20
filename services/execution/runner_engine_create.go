package execution

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
)

var containerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// The caller has checked isolation. Finish creation before attaching stdin.
// An ambiguous response must go through named cleanup, never a second create.
func (d *DockerRunner) createRuntimeContainer(ctx context.Context, language, imageID, name string, deadline int64) error {
	if language == "" || runtimeContainerName(name) != language || !imageIDPattern.MatchString(imageID) ||
		deadline <= 0 || ValidateIsolationMode(d.Isolation) != nil {
		return errLocalDocker
	}
	if d.engine == nil || !d.engine.allowCreate {
		args := runtimeContainerArgs(language, imageID, name, deadline)
		if d.Isolation != "trusted" {
			args = append([]string{"create", "--runtime=runsc"}, args[1:]...)
		}
		cmd := d.exec(ctx, args...)
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		return cmd.Run()
	}

	p := profileFor(language)
	memory := p.memoryMiB << 20
	host := map[string]any{
		"Devices":     []struct{}{},
		"NetworkMode": "none", "ReadonlyRootfs": true, "AutoRemove": true,
		"CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"},
		"PidsLimit": p.pids, "Memory": memory, "MemorySwap": memory, "NanoCpus": 1_000_000_000,
		"Tmpfs": map[string]string{"/tmp": p.tmpfs}, "LogConfig": map[string]string{"Type": "none"},
	}
	if d.Isolation != "trusted" {
		host["Runtime"] = "runsc"
	}
	// Cmd contains only the fixed wrapper. Source and inputs are delivered
	// separately over attached stdin after a confirmed successful create.
	body, err := json.Marshal(map[string]any{
		"Image": imageID, "User": "65534:65534", "Cmd": p.command,
		"OpenStdin": true, "StdinOnce": true,
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true,
		"Labels": map[string]string{
			"ontology.execution.runtime":  language,
			"ontology.execution.deadline": strconv.FormatInt(deadline, 10),
		},
		"HostConfig": host,
	})
	if err != nil {
		return errLocalDocker
	}
	var result struct {
		ID       string `json:"Id"`
		Warnings []string
	}
	path := "containers/create?name=" + url.QueryEscape(name)
	if d.engine.request(ctx, http.MethodPost, path, body, http.StatusCreated, &result) != nil ||
		!containerIDPattern.MatchString(result.ID) || len(result.Warnings) != 0 {
		return errLocalDocker
	}
	return nil
}
