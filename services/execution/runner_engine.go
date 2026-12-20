package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// State queries and optionally isolated creation use a local Engine endpoint.
// Isolation checks, attached start and forced removal stay on the pinned CLI.
type localDockerEngine struct {
	allowCreate bool
	host        string
	client      *http.Client
}

// UseLocalEngine is configured once before the runner is shared.
func (d *DockerRunner) UseLocalEngine(host string) error {
	return d.ConfigureLocalEngine(host, "")
}

// ConfigureLocalEngine requires separate consent for creating containers via
// the Engine API. A host alone only enables read-only queries.
func (d *DockerRunner) ConfigureLocalEngine(host, create string) error {
	if create != "" && create != "0" && create != "1" || create == "1" && host == "" {
		return errors.New("ONTOLOGY_EXECUTION_LOCAL_DOCKER_CREATE 仅支持 0 或 1，开启时必须配置本机端点")
	}
	if host == "" {
		d.engine = nil
		return nil
	}
	dial, err := localDockerDialer(host)
	if err != nil {
		return err
	}
	d.engine = &localDockerEngine{
		allowCreate: create == "1",
		host:        host,
		client: &http.Client{
			Transport: &http.Transport{
				DialContext:            func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
				DisableCompression:     true,
				MaxIdleConnsPerHost:    8,
				IdleConnTimeout:        30 * time.Second,
				MaxResponseHeaderBytes: 64 << 10,
			},
			Timeout:       5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	return nil
}

var errLocalDocker = errors.New("local Docker Engine status unavailable")

func (e *localDockerEngine) get(ctx context.Context, path string, out any) error {
	return e.request(ctx, http.MethodGet, path, nil, http.StatusOK, out)
}

func (e *localDockerEngine) request(ctx context.Context, method, path string, payload []byte, status int, out any) error {
	const limit = 2 << 20
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost/v1.44/"+path, bytes.NewReader(payload))
	if err != nil || ctx.Err() != nil {
		return errLocalDocker
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return errLocalDocker
	}
	defer resp.Body.Close()
	if resp.StatusCode != status || resp.ContentLength > limit {
		return errLocalDocker
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit || json.Unmarshal(body, out) != nil || ctx.Err() != nil {
		return errLocalDocker
	}
	return nil
}

var engineImageName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:@-]*(/[a-zA-Z0-9_][a-zA-Z0-9_.:@-]*)*$`)

func (e *localDockerEngine) imageID(ctx context.Context, image string) (string, error) {
	if len(image) > 512 || !engineImageName.MatchString(image) {
		return "", errLocalDocker
	}
	var result struct {
		ID string `json:"Id"`
		OS string `json:"Os"`
	}
	if e.get(ctx, "images/"+image+"/json", &result) != nil || result.OS != "linux" || !imageIDPattern.MatchString(result.ID) {
		return "", errLocalDocker
	}
	return result.ID, nil
}

type engineContainer struct {
	Names  []string
	Labels map[string]string
}

func (e *localDockerEngine) containers(ctx context.Context, filter, value string) ([]engineContainer, error) {
	filters, _ := json.Marshal(map[string][]string{filter: {value}})
	var rows []engineContainer
	if err := e.get(ctx, "containers/json?all=1&filters="+url.QueryEscape(string(filters)), &rows); err != nil || rows == nil || len(rows) > 256 {
		return nil, errLocalDocker
	}
	return rows, nil
}

func runtimeContainerName(name string) string {
	for _, language := range []string{"python", "javascript", "go"} {
		if id, ok := strings.CutPrefix(name, "ontology-"+language+"-"); ok && uuidPattern.MatchString(id) {
			return language
		}
	}
	return ""
}

func (e *localDockerEngine) runtimeContainers(ctx context.Context) (map[string]int64, error) {
	rows, err := e.containers(ctx, "label", "ontology.execution.runtime")
	if err != nil {
		return nil, err
	}
	result := make(map[string]int64, len(rows))
	for _, row := range rows {
		if len(row.Names) == 0 {
			return nil, errLocalDocker
		}
		// Docker can include network aliases. Only the primary name is
		// eligible for recovery; never remove a container by an alias.
		name := strings.TrimPrefix(row.Names[0], "/")
		language := runtimeContainerName(name)
		if language == "" || language != row.Labels["ontology.execution.runtime"] {
			continue
		}
		deadline, err := strconv.ParseInt(row.Labels["ontology.execution.deadline"], 10, 64)
		if err != nil || deadline <= 0 {
			return nil, errLocalDocker
		}
		result[name] = deadline
	}
	return result, nil
}

func (e *localDockerEngine) absent(ctx context.Context, name string) (bool, error) {
	if runtimeContainerName(name) == "" {
		return false, errLocalDocker
	}
	rows, err := e.containers(ctx, "name", "^/"+name+"$")
	return err == nil && len(rows) == 0, err
}
