package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
	metadata "github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

type dataProcessLoadConfig struct {
	queryMatrix                        bool
	fileWaits                          bool
	commitWaits                        bool
	matchCommit                        bool
	createTimings                      bool
	warmup, duration, interval, sample time.Duration
	rounds, replicas                   int
	rows, hotFanout                    int
	routing                            string
}

const dataProcessOrdinaryFanout = 16
const dataProcessSeedAmount = "9007199254740993.10"

func readDataProcessLoadConfig(getenv func(string) string) (dataProcessLoadConfig, error) {
	cfg := dataProcessLoadConfig{warmup: time.Minute, duration: 10 * time.Minute, interval: 500 * time.Millisecond, sample: 10 * time.Second, rounds: 3, replicas: 2, rows: 128}
	// The lock-wait probe and its validation remain mandatory. Only opt-in
	// diagnostic runs ask the child to add server-side timing evidence.
	cfg.createTimings = getenv("ONTOLOGY_TEST_DATA_PROCESS_CREATE_TIMINGS") == "1"
	switch getenv("ONTOLOGY_TEST_DATA_PROCESS_COMMIT_WAITS") {
	case "1":
		cfg.commitWaits = true
	case "", "0":
	default:
		return cfg, fmt.Errorf("invalid current commit diagnostics switch")
	}
	switch getenv("ONTOLOGY_TEST_DATA_PROCESS_MATCH_COMMIT") {
	case "1":
		if !cfg.commitWaits {
			return cfg, fmt.Errorf("request matching requires the current commit probe")
		}
		cfg.matchCommit = true
	case "", "0":
	default:
		return cfg, fmt.Errorf("invalid commit matching switch")
	}
	switch getenv("ONTOLOGY_TEST_DATA_PROCESS_FILE_WAITS") {
	case "1":
		cfg.fileWaits = true
	case "", "0":
	default:
		return cfg, fmt.Errorf("invalid file wait diagnostics switch")
	}
	if raw := getenv("ONTOLOGY_TEST_DATA_PROCESS_REPLICAS"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || (value != 1 && value != 2 && value != 4) {
			return cfg, fmt.Errorf("invalid data process replica count")
		}
		cfg.replicas = value
	}
	switch routing := getenv("ONTOLOGY_TEST_DATA_PROCESS_ROUTING"); routing {
	case "", "paired":
		cfg.routing = "paired"
	case "rotating", "blocks", "least-active":
		cfg.routing = routing
	default:
		return cfg, fmt.Errorf("invalid data process routing")
	}
	switch getenv("ONTOLOGY_TEST_DATA_PROCESS_DATASET") {
	case "", "small":
	case "skewed":
		cfg.rows, cfg.hotFanout = 10000, 1024
	case "query-matrix":
		if cfg.routing != "paired" || cfg.fileWaits || cfg.createTimings || cfg.commitWaits {
			return cfg, fmt.Errorf("query matrix requires paired dispatch without write diagnostics")
		}
		cfg.queryMatrix = true
	default:
		return cfg, fmt.Errorf("invalid data process dataset")
	}
	for _, item := range []struct {
		name     string
		dst      *time.Duration
		min, max time.Duration
	}{
		{"WARMUP", &cfg.warmup, time.Second, 5 * time.Minute},
		{"DURATION", &cfg.duration, 10 * time.Second, time.Hour},
		{"INTERVAL", &cfg.interval, 250 * time.Millisecond, 10 * time.Second},
		{"SAMPLE", &cfg.sample, time.Second, time.Minute},
	} {
		if raw := getenv("ONTOLOGY_TEST_DATA_PROCESS_" + item.name); raw != "" {
			value, err := time.ParseDuration(raw)
			if err != nil || value < item.min || value > item.max {
				return cfg, fmt.Errorf("invalid data process %s", item.name)
			}
			*item.dst = value
		}
	}
	if raw := getenv("ONTOLOGY_TEST_DATA_PROCESS_ROUNDS"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 3 {
			return cfg, fmt.Errorf("invalid data process rounds")
		}
		cfg.rounds = value
	}
	if cfg.sample > cfg.duration/2 || cfg.duration/cfg.interval < 20 {
		return cfg, fmt.Errorf("data process window requires at least two samples and twenty arrivals")
	}
	span := 2
	if cfg.routing == "blocks" || cfg.routing == "least-active" {
		span = 4
	}
	if cfg.warmup/cfg.interval < time.Duration(span*(cfg.replicas-1)+1) {
		return cfg, fmt.Errorf("data process warmup must offer work to every replica")
	}
	return cfg, nil
}

// Change only the first process for a scenario. Rotate the offset after
// every 20 arrivals so the one-in-ten light tenant reaches every process.
// Follow-up requests retain the same explicit cross-process checks.
func (cfg dataProcessLoadConfig) firstReplica(index int) int {
	if cfg.routing == "blocks" || cfg.routing == "least-active" {
		return (index / 4) % cfg.replicas
	}
	if cfg.routing == "rotating" {
		return (index + index/20) % cfg.replicas
	}
	return (index / 2) % cfg.replicas
}

func TestDataProcessRouting(t *testing.T) {
	for _, count := range []int{1, 2, 4} {
		cfg, err := readDataProcessLoadConfig(func(key string) string {
			switch key {
			case "ONTOLOGY_TEST_DATA_PROCESS_ROUTING":
				return "rotating"
			case "ONTOLOGY_TEST_DATA_PROCESS_REPLICAS":
				return strconv.Itoa(count)
			}
			return ""
		})
		if err != nil {
			t.Fatal(err)
		}
		// The complete workload repeats after 100 arrivals, including the
		// relation fanout and tenant. Each fixed position must rotate fairly.
		for position := 0; position < 100; position++ {
			seen := map[int]bool{}
			for cycle := 0; cycle < count; cycle++ {
				index := position + cycle*100
				replica := cfg.firstReplica(index)
				if replica < 0 || replica >= count || seen[replica] {
					t.Fatalf("biased schedule at %d for %d processes", index, count)
				}
				if count == 4 && index > 0 && cfg.firstReplica(index-1) == replica {
					t.Fatalf("consecutive starts at %d", index)
				}
				seen[replica] = true
			}
		}
		cfg.routing = "blocks"
		for position := 0; position < 100; position++ {
			seen := map[int]bool{}
			for cycle := 0; cycle < count; cycle++ {
				index := position + cycle*100
				replica := cfg.firstReplica(index)
				if replica != (index/4)%count || seen[replica] {
					t.Fatalf("biased block schedule at %d for %d processes", index, count)
				}
				seen[replica] = true
			}
		}
		cfg.routing = "paired"
		for index := 0; index < 100; index++ {
			if cfg.firstReplica(index) != (index/2)%count {
				t.Fatal("baseline routing changed")
			}
		}
	}
}

func TestDataProcessLoadConfiguration(t *testing.T) {
	for _, seconds := range []int{12, 13} {
		cfg, err := readDataProcessLoadConfig(func(key string) string {
			return map[string]string{
				"ONTOLOGY_TEST_DATA_PROCESS_ROUTING":  "blocks",
				"ONTOLOGY_TEST_DATA_PROCESS_REPLICAS": "4",
				"ONTOLOGY_TEST_DATA_PROCESS_INTERVAL": "1s",
				"ONTOLOGY_TEST_DATA_PROCESS_WARMUP":   fmt.Sprintf("%ds", seconds),
			}[key]
		})
		if (err != nil) != (seconds < 13) || cfg.routing != "blocks" {
			t.Fatalf("unexpected block warmup validation at %ds: %v", seconds, err)
		}
	}
	small, err := readDataProcessLoadConfig(func(string) string { return "" })
	if err != nil || small.routing != "paired" || small.rows != 128 || small.hotFanout != 0 || small.replicas != 2 {
		t.Fatalf("invalid default fixture: %+v %v", small, err)
	}
	skewed, err := readDataProcessLoadConfig(func(name string) string {
		switch name {
		case "ONTOLOGY_TEST_DATA_PROCESS_DATASET":
			return "skewed"
		case "ONTOLOGY_TEST_DATA_PROCESS_REPLICAS":
			return "4"
		}
		return ""
	})
	if err != nil || skewed.rows != 10000 || skewed.hotFanout != 1024 || skewed.replicas != 4 {
		t.Fatalf("invalid skewed fixture: %+v %v", skewed, err)
	}
	if _, err := readDataProcessLoadConfig(func(name string) string {
		switch name {
		case "ONTOLOGY_TEST_DATA_PROCESS_REPLICAS":
			return "4"
		case "ONTOLOGY_TEST_DATA_PROCESS_WARMUP":
			return "2s"
		}
		return ""
	}); err == nil {
		t.Fatal("accepted a warmup too short to reach four replicas")
	}
	for key, value := range map[string]string{"DURATION": "1s", "INTERVAL": "1ms", "SAMPLE": "0s", "ROUNDS": "0", "WARMUP": "1h", "DATASET": "unknown", "REPLICAS": "3", "ROUTING": "unknown"} {
		if _, err := readDataProcessLoadConfig(func(name string) string {
			if name == "ONTOLOGY_TEST_DATA_PROCESS_"+key {
				return value
			}
			return ""
		}); err == nil {
			t.Fatal("invalid load configuration accepted", key)
		}
	}
	for _, raw := range []string{"tester@tcp(127.0.0.1:23319)/business", "tester@tcp(192.0.2.1:3306)/security_data_process_test"} {
		if checkDataProcessDSN(raw) == nil {
			t.Fatal("unsafe test database accepted")
		}
	}
	for _, pair := range [][2]string{
		{"tester@tcp(127.0.0.1:23319)/security_data_process_same", "other@tcp(127.0.0.1:23319)/security_data_process_same?parseTime=true"},
		{"tester@tcp(127.0.0.1:23319)/security_data_process_same", "tester@tcp(127.0.0.1:023319)/security_data_process_same"},
	} {
		if checkDataProcessStores(pair[0], pair[1]) == nil {
			t.Fatal("accepted one physical database for both services")
		}
	}
	if checkDataProcessStores("tester@tcp(127.0.0.1:23319)/security_data_process_metadata", "tester@tcp(127.0.0.1:23319)/security_data_process_data") != nil {
		t.Fatal("rejected separate local service stores")
	}
}

func checkDataProcessStores(metadataDSN, dataDSN string) error {
	for _, dsn := range []string{metadataDSN, dataDSN} {
		if err := checkDataProcessDSN(dsn); err != nil {
			return err
		}
	}
	metadataConfig, _ := mysql.ParseDSN(metadataDSN)
	dataConfig, _ := mysql.ParseDSN(dataDSN)
	_, metadataPort, _ := net.SplitHostPort(metadataConfig.Addr)
	_, dataPort, _ := net.SplitHostPort(dataConfig.Addr)
	metadataPortNumber, _ := strconv.Atoi(metadataPort)
	dataPortNumber, _ := strconv.Atoi(dataPort)
	if metadataPortNumber == dataPortNumber && metadataConfig.DBName == dataConfig.DBName {
		return fmt.Errorf("Metadata and Data require separate physical test databases")
	}
	return nil
}

func checkDataProcessDSN(raw string) error {
	conf, err := mysql.ParseDSN(raw)
	if err != nil || conf.Net != "tcp" || !strings.HasPrefix(conf.DBName, "security_data_process_") {
		return fmt.Errorf("explicit security_data_process_ database required")
	}
	host, _, err := net.SplitHostPort(conf.Addr)
	if err != nil || host != "127.0.0.1" {
		return fmt.Errorf("data process test requires loopback database")
	}
	return nil
}

type dataProcessFixture struct {
	tenant                     string
	admin, reader              *publicSecurityHTTP
	model                      c.CurrentDefinition
	link                       c.CurrentDefinition
	rowIDs                     []string
	name, area, secret, amount string
	policy                     c.PermissionPolicy
	role                       c.Role
}

func dataProcessSeedName(index int) string {
	return fmt.Sprintf("seed-%05d", index)
}

func seedDataProcessFixture(t *testing.T, fixture *dataProcessFixture, gateway string, cfg dataProcessLoadConfig) {
	t.Helper()
	if cfg.hotFanout == 0 {
		for index := 0; index < cfg.rows; index++ {
			var row c.Instance
			fixture.admin.request("POST", gateway+"/data/schemas/"+fixture.model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: dataProcessSeedValues(fixture, index)}, nil, 201, &row)
			fixture.rowIDs = append(fixture.rowIDs, row.ID)
		}
		for target := 1; target <= dataProcessOrdinaryFanout; target++ {
			fixture.admin.request("POST", gateway+"/data/links/"+fixture.link.Definition.ID+"/instances", c.LinkWriteRequest{SourceID: fixture.rowIDs[0], TargetID: fixture.rowIDs[target]}, nil, 201, nil)
		}
		return
	}
	instances := gateway + "/data/schemas/" + fixture.model.Definition.ID + "/instances/bulk-create"
	for first := 0; first < cfg.rows; first += c.MaxBulkWriteItems {
		var items []c.BulkWriteItem
		for index := first; index < min(cfg.rows, first+c.MaxBulkWriteItems); index++ {
			items = append(items, c.BulkWriteItem{ClientKey: dataProcessSeedName(index), Values: dataProcessSeedValues(fixture, index)})
		}
		var receipt c.BulkWriteResult
		fixture.admin.request("POST", instances, c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: items}, nil, 200, &receipt)
		if !receipt.Atomic || !receipt.Committed || len(receipt.Results) != len(items) {
			t.Fatal("fixture object batch did not commit")
		}
		for offset, result := range receipt.Results {
			if result.ClientKey != items[offset].ClientKey || result.ID == "" || result.Outcome != "created" {
				t.Fatal("fixture object batch receipt mismatch")
			}
			fixture.rowIDs = append(fixture.rowIDs, result.ID)
		}
	}
	seedLinks := func(root, fanout int) {
		for first := 1; first <= fanout; first += c.MaxBulkWriteItems {
			var edges []c.TransactionLinkCreate
			for target := first; target <= min(fanout, first+c.MaxBulkWriteItems-1); target++ {
				edges = append(edges, c.TransactionLinkCreate{LinkID: fixture.link.Definition.ID, ClientKey: dataProcessSeedName(target),
					Source: c.TransactionEndpoint{ID: fixture.rowIDs[root]}, Target: c.TransactionEndpoint{ID: fixture.rowIDs[target]},
				})
			}
			var receipt c.WriteTransactionResult
			fixture.admin.request("POST", gateway+"/data/transactions", c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: edges}, nil, 200, &receipt)
			if !receipt.Committed || len(receipt.LinkResults) != len(edges) {
				t.Fatal("fixture relationship batch did not commit")
			}
			for offset, result := range receipt.LinkResults {
				if result.ClientKey != edges[offset].ClientKey || result.Instance.SourceID != edges[offset].Source.ID || result.Instance.TargetID != edges[offset].Target.ID {
					t.Fatal("fixture relationship batch receipt mismatch")
				}
			}
		}
	}
	seedLinks(0, dataProcessOrdinaryFanout)
	seedLinks(cfg.rows-2, cfg.hotFanout)
}

func dataProcessSeedValues(fixture *dataProcessFixture, index int) map[string]json.RawMessage {
	area := "public"
	if index%2 == 1 {
		area = "private"
	}
	return map[string]json.RawMessage{fixture.name: raw(dataProcessSeedName(index)), fixture.area: raw(area), fixture.secret: raw("合成隐藏值"), fixture.amount: raw(dataProcessSeedAmount)}
}

func checkDataProcessSeedPage(fixture *dataProcessFixture, result c.QueryResult, first, stride, count int, more bool) error {
	if len(result.Data) != count || result.HasMore != more || (result.NextCursor != "") != more {
		return fmt.Errorf("seed page cardinality or cursor")
	}
	for offset, row := range result.Data {
		index := first + offset*stride
		area := `"public"`
		if index%2 == 1 {
			area = `"private"`
		}
		if row.ID != fixture.rowIDs[index] || row.SchemaID != fixture.model.Definition.ID ||
			string(row.Values[fixture.name]) != strconv.Quote(dataProcessSeedName(index)) ||
			string(row.Values[fixture.area]) != area || string(row.Values[fixture.amount]) != strconv.Quote(dataProcessSeedAmount) ||
			len(row.Values) != 3 {
			return fmt.Errorf("seed page order, projection or authorization")
		}
	}
	return nil
}

func TestDataProcessSeedPageEvidence(t *testing.T) {
	fixture := &dataProcessFixture{name: "name", area: "area", amount: "amount", secret: "secret", rowIDs: []string{"first", "hidden", "second", "hidden-next", "third"}}
	fixture.model.Definition.ID = "schema"
	row := func(index int) c.Instance {
		values := dataProcessSeedValues(fixture, index)
		delete(values, fixture.secret)
		return c.Instance{ID: fixture.rowIDs[index], SchemaID: fixture.model.Definition.ID, Values: values}
	}
	first := c.QueryResult{Data: []c.Instance{row(0), row(2)}, HasMore: true, NextCursor: "cursor"}
	if err := checkDataProcessSeedPage(fixture, first, 0, 2, 2, true); err != nil {
		t.Fatal(err)
	}
	for name, invalid := range map[string]c.QueryResult{
		"repeated row": {Data: []c.Instance{row(2)}, HasMore: false},
		"hidden row":   {Data: []c.Instance{row(3)}, HasMore: false},
		"extra cursor": {Data: []c.Instance{row(4)}, HasMore: false, NextCursor: "cursor"},
	} {
		if err := checkDataProcessSeedPage(fixture, invalid, 4, 2, 1, false); err == nil {
			t.Fatalf("accepted invalid continuation: %s", name)
		}
	}
	last := c.QueryResult{Data: []c.Instance{row(4)}}
	if err := checkDataProcessSeedPage(fixture, last, 4, 2, 1, false); err != nil {
		t.Fatal(err)
	}
	last.Data[0].Values[fixture.secret] = raw("hidden")
	if err := checkDataProcessSeedPage(fixture, last, 4, 2, 1, false); err == nil {
		t.Fatal("accepted an unprojected field on the last page")
	}
}

type dataProcessLoadStats struct {
	router                                         *dataLoadRouter
	waits                                          dataProcessWaitSamples
	mu                                             sync.Mutex
	arrivals, finished, failed, limited, httpCalls int
	replica                                        []int
	scenarios                                      map[string][]time.Duration
	httpLatency                                    map[string][]time.Duration
	lag                                            []time.Duration
	firstError                                     string
	active                                         atomic.Int32
}

// Keep only explicitly whitelisted safe audit fields, never raw stderr, URLs,
// user identity, headers, bodies, statements or query results.
type dataProcessAuditTail struct {
	mu       sync.Mutex
	creates  dataProcessCreateWindow
	pending  []byte
	dropping bool
	events   []struct {
		Operation  string
		Status     int
		DurationMS int64
	}
}

func (a *dataProcessAuditTail) Write(raw []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	length := len(raw)
	for len(raw) > 0 {
		line, rest, complete := bytes.Cut(raw, []byte{'\n'})
		if len(a.pending)+len(line) > 16<<10 {
			a.pending = nil
			a.dropping = true
		}
		if !a.dropping {
			a.pending = append(a.pending, line...)
		}
		if !complete {
			break
		}
		if !a.dropping {
			a.recordLine(a.pending)
		}
		a.pending = nil
		a.dropping = false
		raw = rest
	}
	return length, nil
}

// Called under mu after a complete bounded log line has arrived. A child
// process's stderr writes may contain fragments or multiple audit records.
func (a *dataProcessAuditTail) recordLine(line []byte) {
	if bytes.HasPrefix(line, []byte("data.create_timing ")) {
		if window := &a.creates; !window.origin.IsZero() {
			sample, ok := parseDataProcessCreate(line)
			if !ok {
				window.invalid++
				return
			}
			window.count++
			window.maxEventSQL = max(window.maxEventSQL, sample.us[createEventSQLIndex])
			window.maxCommitCall = max(window.maxCommitCall, sample.us[createCommitCallIndex])
			if sample.us[0] > window.peak.us[0] {
				window.peak = sample
			}
			if sample.us[0] >= int64(c.MaxDataQueueWaitMS)*1000 {
				sample.at = time.Since(window.origin)
				if len(window.samples) == 32 {
					copy(window.samples, window.samples[1:])
					window.samples = window.samples[:31]
					window.dropped++
				}
				window.samples = append(window.samples, sample)
			}
		}
		return
	}
	if offset := bytes.IndexByte(line, '{'); offset >= 0 {
		var event platform.AuditEvent
		if json.Unmarshal(bytes.TrimSpace(line[offset:]), &event) == nil && event.Event == "security.request" && event.Service == "data" {
			a.events = append(a.events, struct {
				Operation  string
				Status     int
				DurationMS int64
			}{event.Operation, event.Status, event.DurationMS})
			if len(a.events) > 32 {
				a.events = a.events[len(a.events)-32:]
			}
		}
	}
}

// Fixed numeric fields only. The service emits them in this order. Do not
// retain the original bytes, unrecognized fields, or strings from the child.
var dataProcessCreateKeys = [...]string{
	"total_us", "queue_us", "slot_us", "session_us", "metadata_us", "authorize_us",
	"tx_begin_us", "gate_sql_us", "gate_metadata_us", "claim_us", "receipt_read_us",
	"lookup_us", "build_us", "insert_us", "history_us", "mentions_us", "event_us",
	"receipt_save_us", "reauthorize_us", "enum_recheck_us", "commit_tail_us", "rollback_tail_us", "event_sql_us", "commit_call_us",
}

const (
	createEventIndex      = 16
	createCommitTailIndex = 20
	createEventSQLIndex   = 22
	createCommitCallIndex = 23
)

type dataProcessCreateSample struct {
	at               time.Duration
	status, attempts int
	replayed         bool
	us               [len(dataProcessCreateKeys)]int64
}

func parseDataProcessCreate(line []byte) (dataProcessCreateSample, bool) {
	var sample dataProcessCreateSample
	fields := strings.Fields(string(line))
	if len(fields) != 4+len(dataProcessCreateKeys) || fields[0] != "data.create_timing" {
		return sample, false
	}
	read := func(token, key string) (int64, bool) {
		value, ok := strings.CutPrefix(token, key+"=")
		n, err := strconv.ParseUint(value, 10, 63)
		return int64(n), ok && err == nil
	}
	status, ok := read(fields[1], "status")
	if !ok || status < 100 || status > 599 || (fields[2] != "replayed=true" && fields[2] != "replayed=false") {
		return sample, false
	}
	attempts, ok := read(fields[3], "attempts")
	if !ok || attempts > 3 {
		return sample, false
	}
	sample.status, sample.attempts, sample.replayed = int(status), int(attempts), fields[2] == "replayed=true"
	for i, name := range dataProcessCreateKeys {
		value, ok := read(fields[4+i], name)
		if !ok {
			return sample, false
		}
		sample.us[i] = value
	}
	total, queue, slot := sample.us[0], sample.us[1], sample.us[2]
	// Whole microseconds are truncated independently.
	if queue > total || slot > total-queue || total-queue-slot > 1 {
		return sample, false
	}
	for _, elapsed := range sample.us[3:] {
		if elapsed > slot {
			return sample, false
		}
	}
	if sample.us[createEventSQLIndex] > sample.us[createEventIndex] ||
		sample.us[createCommitCallIndex] > sample.us[createCommitTailIndex] {
		return sample, false
	}
	return sample, true
}

type dataProcessCreateWindow struct {
	origin                     time.Time
	round                      int
	phase                      string
	samples                    []dataProcessCreateSample
	dropped                    int
	count, invalid             int
	peak                       dataProcessCreateSample
	maxEventSQL, maxCommitCall int64
}

// Drain before the verdict. Keep the window open for delayed pipe writes
// until the next phase or process cleanup. Never log while holding mu.
func (a *dataProcessAuditTail) takeCreateWindow(closeWindow bool) dataProcessCreateWindow {
	a.mu.Lock()
	defer a.mu.Unlock()
	window := a.creates
	a.creates = dataProcessCreateWindow{origin: window.origin, round: window.round, phase: window.phase}
	if closeWindow {
		a.creates = dataProcessCreateWindow{}
	}
	return window
}

func (a *dataProcessAuditTail) startCreateWindow(start time.Time, round int, phase string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.creates = dataProcessCreateWindow{origin: start, round: round, phase: phase}
}

func (window dataProcessCreateWindow) report(t *testing.T, replica int) {
	t.Helper()
	if window.count > 0 || window.invalid > 0 {
		t.Logf("data_process_create_summary round=%d phase=%s replica=%d count=%d invalid=%d slow=%d peak_us=%d max_event_sql_us=%d max_commit_call_us=%d", window.round, window.phase, replica, window.count, window.invalid, len(window.samples)+window.dropped, window.peak.us[0], window.maxEventSQL, window.maxCommitCall)
		if window.invalid != 0 {
			t.Error("invalid managed create timing records")
		}
	}
	if window.dropped != 0 {
		t.Logf("data_process_slow_create_overflow round=%d phase=%s replica=%d dropped=%d", window.round, window.phase, replica, window.dropped)
	}
	for _, s := range window.samples {
		var fields strings.Builder
		for i, key := range dataProcessCreateKeys {
			fmt.Fprintf(&fields, " %s=%d", key, s.us[i])
		}
		t.Logf("data_process_slow_create round=%d phase=%s replica=%d observed_ms=%d status=%d replayed=%t attempts=%d%s",
			window.round, window.phase, replica, s.at.Milliseconds(), s.status, s.replayed, s.attempts, fields.String())
	}
}

func TestDataProcessCreateTimingOptIn(t *testing.T) {
	for _, raw := range []string{"", "0", "true", "1"} {
		cfg, err := readDataProcessLoadConfig(func(key string) string {
			switch key {
			case "ONTOLOGY_TEST_DATA_PROCESS_CREATE_TIMINGS":
				return raw
			case "ONTOLOGY_DATA_CREATE_TIMINGS":
				return "1"
			}
			return ""
		})
		if err != nil || cfg.createTimings != (raw == "1") {
			t.Fatal("child timing diagnostics require explicit test configuration")
		}
	}
}

func TestDataProcessCreateTimingEvidence(t *testing.T) {
	const line = "data.create_timing status=201 replayed=false attempts=1 total_us=250000 queue_us=1000 slot_us=249000 session_us=3" +
		" metadata_us=4 authorize_us=5 tx_begin_us=6 gate_sql_us=7 gate_metadata_us=8 claim_us=9 receipt_read_us=10" +
		" lookup_us=11 build_us=12 insert_us=13 history_us=14 mentions_us=15 event_us=16 receipt_save_us=17" +
		" reauthorize_us=18 enum_recheck_us=19 commit_tail_us=20 rollback_tail_us=0 event_sql_us=14 commit_call_us=18"
	for _, bad := range []string{
		"prefix " + line, line + " tenant=private", strings.TrimSuffix(line, " commit_call_us=18"),
		strings.Replace(line, "event_sql_us=14", "event_sql_us=17", 1),
		strings.Replace(line, "commit_call_us=18", "commit_call_us=21", 1),
		strings.Replace(line, "slot_us=249000", "slot_us=249001", 1),
		strings.Replace(line, "status=201", "status=900", 1),
		strings.Replace(line, "replayed=false", "replayed=private", 1),
		strings.Replace(line, "attempts=1", "attempts=4", 1),
		strings.Replace(line, "gate_metadata_us", "gate_sql_us", 1),
		strings.Replace(line, "history_us", "unknown", 1),
		strings.Replace(line, "insert_us=13", "insert_us=-1", 1),
		strings.Replace(line, "claim_us=9", "claim_us=9223372036854775808", 1),
		strings.Replace(line, "event_us=16", "event_us=249001", 1),
	} {
		if _, ok := parseDataProcessCreate([]byte(bad)); ok {
			t.Fatal("unexpected sample from malformed input")
		}
	}
	a := &dataProcessAuditTail{}
	write := func(chunk string) {
		t.Helper()
		if n, err := a.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatal("failed to consume timing evidence")
		}
	}
	write(line + "\n")
	if len(a.takeCreateWindow(true).samples) != 0 {
		t.Fatal("collected timings outside the configured window")
	}
	a.startCreateWindow(time.Now(), 2, "measured")
	write(strings.Replace(line, "250000 queue_us=1000", "249999 queue_us=999", 1) + "\n")
	write(line[:23])
	write(line[23:] + "\n" + strings.Repeat("x", 17<<10))
	failure := strings.Replace(line, "status=201", "status=503", 1)
	write(line + "\n" + failure + "\n" + line + " private=secret\n")
	window := a.takeCreateWindow(false)
	if window.count != 3 || window.invalid != 1 || window.peak.us[0] != 250000 || window.round != 2 || window.phase != "measured" || window.dropped != 0 || len(window.samples) != 2 ||
		window.samples[0].status != 201 || window.samples[1].status != 503 || window.samples[0].attempts != 1 ||
		window.samples[0].us[0] != 250000 || window.samples[0].us[7] != 7 || window.samples[0].us[20] != 20 || window.maxEventSQL != 14 || window.maxCommitCall != 18 {
		t.Fatal("fragmented slow success or failed create evidence was lost")
	}
	// Delayed stderr and an early-failure cleanup must not duplicate samples.
	write(failure + "\n")
	late := a.takeCreateWindow(true)
	if len(late.samples) != 1 || late.samples[0].status != 503 || late.round != 2 || len(a.takeCreateWindow(true).samples) != 0 {
		t.Fatal("late samples were lost, duplicated or mislabeled")
	}
	a.startCreateWindow(time.Now(), 3, "warmup")
	write(strings.Repeat(line+"\n", 34) + failure + "\n")
	window = a.takeCreateWindow(true)
	if len(window.samples) != 32 || window.dropped != 3 || window.samples[31].status != 503 ||
		window.round != 3 || window.phase != "warmup" || len(a.pending) != 0 || a.dropping {
		t.Fatal("slow create tail did not keep only the last 32 samples")
	}
}

func TestDataProcessAuditEvidence(t *testing.T) {
	audit := &dataProcessAuditTail{}
	line := `{"event":"security.request","service":"data","operation":"instance.create","status":429,"durationMs":17}` + "\n"
	for _, chunk := range []string{"prefix ", line[:21], line[21:] + line, strings.Repeat("x", 20<<10), "\n" + line} {
		if n, err := audit.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatal("audit collector did not consume a process write")
		}
	}
	if len(audit.events) != 3 || len(audit.pending) != 0 || audit.dropping {
		t.Fatal("fragmented or combined process evidence was lost")
	}
	for _, event := range audit.events {
		if event.Operation != "instance.create" || event.Status != 429 || event.DurationMS != 17 {
			t.Fatal("audit evidence did not retain its allowed diagnostic fields")
		}
	}
	for range 40 {
		_, _ = audit.Write([]byte(line))
	}
	if len(audit.events) != 32 {
		t.Fatal("audit evidence grew beyond its fixed bound")
	}
}
func (a *dataProcessAuditTail) Report(t *testing.T, replica int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	start := 0
	if len(a.events) > 12 {
		start = len(a.events) - 12
	}
	for _, event := range a.events[start:] {
		t.Logf("data_process_failure_audit replica=%d operation=%s status=%d duration_ms=%d", replica, event.Operation, event.Status, event.DurationMS)
	}
}

func (s *dataProcessLoadStats) recordHTTP(label string, elapsed time.Duration, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpCalls++
	s.httpLatency[label] = append(s.httpLatency[label], elapsed)
	if status == 429 {
		s.limited++
	}
}

func dataProcessQuantile(values []time.Duration, percent int) int64 {
	if len(values) == 0 {
		return 0
	}
	ordered := slices.Clone(values)
	slices.Sort(ordered)
	index := (len(ordered)*percent+99)/100 - 1
	return ordered[index].Milliseconds()
}

// Installed on supported hosts. A missing reader is never reported as zero CPU.
var readDataProcessCPU func(int) (time.Duration, error)

type dataProcessDatabaseMetrics struct {
	files                                             dataFileSnapshot
	lockWaits, lockWaitMS, examined, preparedExamined int64
	threads, running, waiting                         int64
	bytesRead, bytesWritten                           int64
	commitIO                                          dataProcessCommitCounters
	commits                                           dataProcessCommits
}

// Only fixed status names are included. Unsupported variables are absent
// from SHOW GLOBAL STATUS, independently of the other counters.
var dataProcessGlobalStatus = "SHOW GLOBAL STATUS WHERE Variable_name IN ('Innodb_row_lock_waits','Innodb_row_lock_time','Innodb_row_lock_current_waits','Threads_connected','Threads_running','Innodb_data_read','Innodb_data_written','" +
	strings.Join(dataProcessCommitNames[:], "','") + "')"

func readDataProcessGlobalStatus(ctx context.Context, db *sql.DB) (dataProcessDatabaseMetrics, error) {
	var result dataProcessDatabaseMetrics
	rows, err := db.QueryContext(ctx, dataProcessGlobalStatus)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	var haveRead, haveWritten, haveLockWaits, haveLockTime bool
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			return result, err
		}
		if result.commitIO.record(name, value) {
			continue
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return result, err
		}
		switch name {
		case "Innodb_row_lock_waits":
			result.lockWaits, haveLockWaits = n, true
		case "Innodb_row_lock_time":
			result.lockWaitMS, haveLockTime = n, true
		case "Innodb_row_lock_current_waits":
			result.waiting = n
		case "Threads_connected":
			result.threads = n
		case "Threads_running":
			result.running = n
		case "Innodb_data_read":
			result.bytesRead, haveRead = n, true
		case "Innodb_data_written":
			result.bytesWritten, haveWritten = n, true
		}
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	if !haveLockWaits || !haveLockTime || result.lockWaits < 0 || result.lockWaitMS < 0 {
		return result, fmt.Errorf("missing or invalid InnoDB row lock counters")
	}
	if !haveRead || !haveWritten || result.bytesRead < 0 || result.bytesWritten < 0 {
		return result, fmt.Errorf("missing or invalid InnoDB byte counters")
	}
	return result, nil
}

func readDataProcessMetrics(ctx context.Context, db *sql.DB) (dataProcessDatabaseMetrics, error) {
	result, err := readDataProcessGlobalStatus(ctx, db)
	if err != nil {
		return result, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(SUM_ROWS_EXAMINED),0),
 COALESCE(SUM(CASE WHEN EVENT_NAME='statement/com/Execute' THEN SUM_ROWS_EXAMINED ELSE 0 END),0),
 MAX(CASE WHEN EVENT_NAME='statement/sql/commit' THEN COUNT_STAR END),
 MAX(CASE WHEN EVENT_NAME='statement/sql/commit' THEN SUM_TIMER_WAIT END),
 MAX(CASE WHEN EVENT_NAME='statement/sql/commit' THEN MAX_TIMER_WAIT END)
 FROM performance_schema.events_statements_summary_global_by_event_name
 WHERE EVENT_NAME LIKE 'statement/sql/%' OR EVENT_NAME='statement/com/Execute'`).Scan(&result.examined, &result.preparedExamined, &result.commits.count, &result.commits.totalPS, &result.commits.maxPS); err != nil {
		return result, err
	}
	return result, nil
}

// CPU snapshots span scheduling through drain, excluding fixture setup,
// warmup (for measured rounds) and the separate restart check.
func dataProcessCPUSnapshot(t *testing.T, pids []int) []time.Duration {
	t.Helper()
	if readDataProcessCPU == nil {
		return nil
	}
	snapshot := make([]time.Duration, len(pids))
	for i, pid := range pids {
		value, err := readDataProcessCPU(pid)
		if err != nil {
			t.Errorf("Data replica %d CPU unavailable: %v", i, err)
			return nil
		}
		snapshot[i] = value
	}
	return snapshot
}

func dataProcessResources(t *testing.T, before, after dataProcessDatabaseMetrics, first, last []time.Duration, elapsed time.Duration) string {
	t.Helper()
	if after.bytesRead < before.bytesRead || after.bytesWritten < before.bytesWritten || len(first) != len(last) || elapsed <= 0 {
		t.Error("invalid resource interval or InnoDB counter reset")
		return "resources=unavailable"
	}
	ioStats := fmt.Sprintf("elapsed_ms=%d innodb_read_bytes=%d innodb_written_bytes=%d", elapsed.Milliseconds(), after.bytesRead-before.bytesRead, after.bytesWritten-before.bytesWritten)
	if len(first) == 0 {
		return ioStats + " data_cpu=unavailable"
	}
	var total time.Duration
	cpuMS := make([]int64, len(first))
	for i := range first {
		delta := last[i] - first[i]
		if delta < 0 {
			t.Error("Data CPU counter reset")
			return ioStats + " data_cpu=unavailable"
		}
		total += delta
		cpuMS[i] = delta.Milliseconds()
	}
	return fmt.Sprintf("%s data_replica_cpu_ms=%v data_avg_cores=%.4f", ioStats, cpuMS, float64(total)/float64(elapsed))
}

func TestDataProcessResourceEvidence(t *testing.T) {
	t.Run("commit_io", checkDataProcessCommitIO)
	before := dataProcessDatabaseMetrics{bytesRead: 100, bytesWritten: 400}
	after := dataProcessDatabaseMetrics{bytesRead: 100, bytesWritten: 650}
	got := dataProcessResources(t, before, after, []time.Duration{time.Second, 2 * time.Second}, []time.Duration{1500 * time.Millisecond, 3500 * time.Millisecond}, 4*time.Second)
	if got != "elapsed_ms=4000 innodb_read_bytes=0 innodb_written_bytes=250 data_replica_cpu_ms=[500 1500] data_avg_cores=0.5000" {
		t.Fatal(got)
	}
	if !strings.HasSuffix(dataProcessResources(t, before, after, nil, nil, time.Second), "data_cpu=unavailable") {
		t.Fatal("unmeasured CPU reported as zero")
	}
	if readDataProcessCPU != nil {
		values := dataProcessCPUSnapshot(t, []int{os.Getpid()})
		if len(values) != 1 || values[0] < 0 || values[0] > time.Hour {
			t.Fatalf("unexpected CPU time: %v", values)
		}
	}
}

func verifyDataProcessPreparedMetrics(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("open connection to verify prepared scan metrics")
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "CREATE TEMPORARY TABLE data_process_metric_probe (n INT NOT NULL)"); err != nil {
		t.Fatal("create isolated scan metric probe")
	}
	defer conn.ExecContext(ctx, "DROP TEMPORARY TABLE data_process_metric_probe")
	if _, err := conn.ExecContext(ctx, "INSERT INTO data_process_metric_probe VALUES (1),(2),(3)"); err != nil {
		t.Fatal("seed isolated scan metric probe")
	}
	stmt, err := conn.PrepareContext(ctx, "SELECT n FROM data_process_metric_probe WHERE n=?")
	if err != nil {
		t.Fatal("prepare isolated scan metric probe")
	}
	defer stmt.Close()
	before, err := readDataProcessMetrics(ctx, db)
	var match int
	if err != nil || stmt.QueryRowContext(ctx, 2).Scan(&match) != nil || match != 2 {
		t.Fatal("run prepared statement scan metric probe")
	}
	after, err := readDataProcessMetrics(ctx, db)
	if err != nil || after.preparedExamined-before.preparedExamined < 3 {
		t.Fatal("database metrics omitted the three rows scanned by the prepared statement")
	}
}

// This fixture runs one, two or four real Data cmd/server processes. Internal Metadata RPC
// stays loopback HTTP because that executable has no custom TLS test trust
// option; public session and business requests cross the actual TLS gateway.
func TestIndependentDataProcessesMixedLoad(t *testing.T) {
	if os.Getenv("ONTOLOGY_TEST_DATA_PROCESS_LOAD") != "1" {
		t.Skip("set ONTOLOGY_TEST_DATA_PROCESS_LOAD=1 for explicit independent-process mixed load")
	}
	cfg, err := readDataProcessLoadConfig(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	mdsn, ddsn, binary, opa := os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_BINARY"), os.Getenv("ONTOLOGY_TEST_OPA_URL")
	if binary == "" || opa == "" {
		t.Fatal("explicit Data binary and OPA required")
	}
	if err := checkDataProcessStores(mdsn, ddsn); err != nil {
		t.Fatal(err)
	}
	var sources *processQuerySources
	if cfg.queryMatrix {
		sources = newProcessQuerySources(t, ddsn, os.Getenv("ONTOLOGY_TEST_CROSS_LINK_PG_DSN"))
	}
	setupBudget := 5 * time.Minute
	if cfg.hotFanout != 0 {
		setupBudget += 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(cfg.rounds)*(cfg.warmup+cfg.duration)+setupBudget)
	defer cancel()
	open := func(dsn string) *storage.Engine {
		engine, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn, MaxOpen: 6, MaxIdle: 2})
		if err != nil {
			t.Fatal("open independent test database")
		}
		t.Cleanup(func() { _ = engine.Close() })
		return engine
	}
	me, de := open(mdsn), open(ddsn)
	if cfg.commitWaits {
		if err := checkDataCommitProbe(ctx, de.DB()); err != nil {
			t.Fatal("current commit diagnostics require enabled statement, stage and file instruments on the isolated server")
		}
		t.Log("data_process_commit_probe enabled=true interval_ms=100 max_samples=8")
	}
	if storage.Migrate(ctx, me.DB(), "metadata", append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)) != nil || storage.Migrate(ctx, de.DB(), "data", data.Migrations) != nil {
		t.Fatal("explicit independent fixture migration")
	}
	verifyDataProcessPreparedMetrics(t, ctx, de.DB())
	var seedFiles dataFileSnapshot
	var seedAt time.Time
	if cfg.fileWaits {
		seedFiles, err = readDataFileSnapshot(ctx, de.DB())
		if err != nil {
			t.Fatal("read file wait counters before fixture setup")
		}
		seedAt = time.Now()
	}
	snapshot := func(ctx context.Context, db *sql.DB) (dataProcessDatabaseMetrics, error) {
		m, err := readDataProcessMetrics(ctx, db)
		if err == nil && cfg.fileWaits {
			m.files, err = readDataFileSnapshot(ctx, db)
		}
		return m, err
	}
	accounts := identity.NewStore(me.DB(), &platform.OPAAuthorizer{URL: opa}, publicSecurityOrigin)
	if !cfg.queryMatrix {
		t.Logf("data_process_routing strategy=%s", cfg.routing)
		t.Logf("data_process_dataset replicas=%d rows_per_tenant=%d edges_per_tenant=%d ordinary_fanout=%d hot_fanout=%d", cfg.replicas, cfg.rows, dataProcessOrdinaryFanout+cfg.hotFanout, dataProcessOrdinaryFanout, cfg.hotFanout)
	}
	fixtures := []*dataProcessFixture{{tenant: "data-process-hot-" + c.NewID()}, {tenant: "data-process-light-" + c.NewID()}}
	const password = "IndependentDataFixture!2026"
	for _, f := range fixtures {
		if accounts.Bootstrap(ctx, f.tenant, "admin", password) != nil {
			t.Fatal("bootstrap independent test tenant")
		}
	}
	t.Cleanup(func() {
		for _, f := range fixtures {
			cleanupOntologyTenant(t, me, de, f.tenant)
			for _, table := range []string{"af_identity_user_group_members", "af_identity_user_groups", "af_identity_sessions", "af_identity_audit", "af_identity_users", "af_identity_roles", "af_identity_tenants"} {
				if _, err := me.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", f.tenant); err != nil {
					t.Error("clean independent identity")
				}
			}
		}
	})
	metaMux := http.NewServeMux()
	protected := platform.ProtectSessionRoutes(serviceToken, true, accounts, metaMux)
	internalMetadata := httptest.NewServer(protected)
	defer internalMetadata.Close()
	metaMux.Handle("/metadata/auth/", accounts.NewHandler())
	metaMux.Handle("/metadata/admin/", accounts.NewHandler())
	metaMux.Handle("POST /internal/identity/session", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var input c.SessionCheck
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			w.WriteHeader(400)
			return
		}
		result, err := accounts.CheckSession(r.Context(), input)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	}))
	metaMux.Handle("POST /internal/authorization/decision", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var input c.AuthorizationCheck
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			w.WriteHeader(400)
			return
		}
		result, err := accounts.Authorize(r.Context(), input.Principal, input.Request)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	}))
	targets := make([]*url.URL, cfg.replicas)
	stops := make([]func(), cfg.replicas)
	pids := make([]int, cfg.replicas)
	audits := make([]dataProcessAuditTail, cfg.replicas)
	var timingCount, expectedTimings int
	reportCreates := func(closeWindow bool) {
		if cfg.createTimings {
			for i := range audits {
				window := audits[i].takeCreateWindow(closeWindow)
				timingCount += window.count
				window.report(t, i)
			}
		}
	}
	// Register before the child stop callbacks. On early Fatal, cmd.Wait
	// will have drained stderr by the time this final report runs.
	t.Cleanup(func() { reportCreates(true) })
	start := func(index int) {
		listenAddress := "127.0.0.1:0"
		if targets[index] != nil {
			listenAddress = targets[index].Host
		}
		listener, err := net.Listen("tcp4", listenAddress)
		if err != nil {
			t.Fatal(err)
		}
		addr := listener.Addr().String()
		_ = listener.Close()
		processCtx, stop := context.WithCancel(ctx)
		cmd := exec.CommandContext(processCtx, binary)
		for _, value := range os.Environ() {
			key, _, _ := strings.Cut(value, "=")
			if !strings.HasPrefix(value, "ONTOLOGY_") && !strings.HasPrefix(value, "GOMAXPROCS=") && !strings.EqualFold(key, "ONTOLOGY_DATA_CREATE_TIMINGS") {
				cmd.Env = append(cmd.Env, value)
			}
		}
		if cfg.createTimings {
			cmd.Env = append(cmd.Env, "ONTOLOGY_DATA_CREATE_TIMINGS=1")
		}
		if sources != nil {
			cmd.Env = append(cmd.Env, sources.env...)
		}
		cmd.Env = append(cmd.Env, "GOMAXPROCS=2", "ONTOLOGY_MYSQL_DSN="+ddsn, "ONTOLOGY_LISTEN="+addr, "ONTOLOGY_METADATA_URL="+internalMetadata.URL, "ONTOLOGY_SERVICE_TOKEN="+serviceToken, "ONTOLOGY_CURSOR_SECRET="+cursorSecret, "ONTOLOGY_TRUSTED_PROXY_CIDRS=127.0.0.1/32")
		cmd.Stdout, cmd.Stderr = io.Discard, &audits[index]
		if cmd.Start() != nil {
			stop()
			t.Fatal("start actual Data cmd/server process")
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		var once sync.Once
		stops[index] = func() { once.Do(func() { stop(); <-done }) }
		t.Cleanup(stops[index])
		targets[index], _ = url.Parse("http://" + addr)
		client := &http.Client{Timeout: time.Second}
		ready := false
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
			response, err := client.Get(targets[index].String() + "/readyz")
			if err == nil {
				_ = response.Body.Close()
				if response.StatusCode == 200 {
					ready = true
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !ready {
			t.Fatal("actual Data process readiness failed")
		}
		pids[index] = cmd.Process.Pid
		t.Logf("data_process replica=%d pid=%d GOMAXPROCS=2", index, cmd.Process.Pid)
	}
	for index := range cfg.replicas {
		start(index)
	}
	metaMux.Handle("/", metadata.NewHandler(metadata.Config{Engine: me, Authorizer: accounts, SessionChecker: accounts, CallablePolicyReferences: accounts, DataURL: targets[0].String(), ServiceToken: serviceToken}))
	proxies := make([]*httputil.ReverseProxy, cfg.replicas)
	for index := range proxies {
		target := targets[index]
		proxies[index] = &httputil.ReverseProxy{Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			req.Out.Host = req.In.Host
			req.Out.Header.Set("X-Forwarded-Proto", "https")
		}, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(502)
		}}
	}
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/metadata/") {
			protected.ServeHTTP(w, r)
			return
		}
		index, parseErr := strconv.Atoi(r.Header.Get("X-Fixture-Replica"))
		if r.Header.Get("X-Fixture-Replica") == "" {
			index, parseErr = 0, nil
		}
		r.Header.Del("X-Fixture-Replica")
		if parseErr != nil || index < 0 || index >= len(proxies) {
			w.WriteHeader(400)
			return
		}
		proxies[index].ServeHTTP(w, r)
	}))
	defer gateway.Close()
	client := gateway.Client()
	client.Timeout = 20 * time.Second
	setupStarted := time.Now()
	login := func(tenant, name string) *publicSecurityHTTP {
		browser := &publicSecurityHTTP{t: t, client: client}
		var session c.Session
		headers := browser.request("POST", gateway.URL+"/metadata/auth/login", c.LoginRequest{Tenant: tenant, Username: name, Password: password}, nil, 200, &session)
		response := http.Response{Header: headers}
		browser.cookies, browser.csrf = response.Cookies(), session.CSRFToken
		return browser
	}
	for _, f := range fixtures {
		f.admin = login(f.tenant, "admin")
		var category, group c.Organization
		f.admin.request("POST", gateway.URL+"/metadata/categories", map[string]string{"name": "独立进程验收"}, nil, 201, &category)
		f.admin.request("POST", gateway.URL+"/metadata/groups", map[string]string{"name": "合成资料", "categoryId": category.ID}, nil, 201, &group)
		publish := func(d c.Definition) c.CurrentDefinition {
			d.CategoryID, d.GroupID = category.ID, group.ID
			var draft, current c.CurrentDefinition
			header := f.admin.request("POST", gateway.URL+"/metadata/definitions", d, nil, 201, &draft)
			path := gateway.URL + "/metadata/definitions/" + draft.Definition.ID
			f.admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
			f.admin.request("GET", path, nil, nil, 200, &current)
			return current
		}
		if cfg.queryMatrix {
			cases := sources.cases(t, ctx, de.DB(), f, gateway.URL, publish)
			cases = append(cases, calculationProcessCases(t, f.admin, gateway.URL, publish)...)
			runProcessQueryMatrix(t, ctx, de.DB(), cfg, cases, f.admin, login(fixtures[1].tenant, "admin"), gateway.URL, pids)
			verifyProcessQueryRecovery(t, f.admin, gateway.URL, stops, start, cases)
			return
		}
		f.name, f.area, f.secret, f.amount = c.NewID(), c.NewID(), c.NewID(), c.NewID()
		f.model = publish(c.Definition{Kind: c.KindSchema, Name: "进程负载资料", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: f.name, Name: "名称", DataType: "string", Required: true}, {ID: f.area, Name: "范围", DataType: "string", Required: true}, {ID: f.secret, Name: "私有值", DataType: "text", Nullable: true}, {ID: f.amount, Name: "数额", DataType: "decimal", Precision: 22, Scale: 2, Required: true}}}})
		f.link = publish(c.Definition{Kind: c.KindLink, Name: "资料互引", Link: &c.Link{SourceSchemaID: f.model.Definition.ID, TargetSchemaID: f.model.Definition.ID, ForwardName: "引用", ReverseName: "被引用", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
		seedDataProcessFixture(t, f, gateway.URL, cfg)
		f.admin.request("POST", gateway.URL+"/metadata/admin/roles", c.RoleInput{Name: "受限读取"}, nil, 201, &f.role)
		f.admin.request("POST", gateway.URL+"/metadata/admin/users", c.UserInput{Username: "reader", DisplayName: "受限负载用户", Password: password, Enabled: true, RoleIDs: []string{f.role.ID}}, nil, 201, nil)
		var policy c.PolicyRecord
		f.admin.request("GET", gateway.URL+"/metadata/admin/policy", nil, nil, 200, &policy)
		f.policy = policy.Current
		for _, operation := range []string{"instance.query", "instance.read"} {
			f.policy.Rules = append(f.policy.Rules, c.PermissionRule{ID: c.NewID(), RoleID: f.role.ID, Operation: operation, ResourceID: f.model.Definition.ID, Effect: "allow", ReadFields: []string{f.name, f.area, f.amount}, RowFilter: &c.Expression{Op: "eq", Field: f.area, Value: raw("public")}})
		}
		f.policy.Rules = append(f.policy.Rules, c.PermissionRule{ID: c.NewID(), RoleID: f.role.ID, Operation: "link.query", ResourceID: f.link.Definition.ID, Effect: "allow"})
		header := f.admin.request("PUT", gateway.URL+"/metadata/admin/policy", f.policy, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		f.admin.request("POST", gateway.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
		f.reader = login(f.tenant, "reader")
	}
	t.Logf("data_process_fixture_seconds=%.1f", time.Since(setupStarted).Seconds())
	query := func(f *dataProcessFixture) c.QuerySpec {
		return c.QuerySpec{From: c.Source{SchemaID: f.model.Definition.ID}, Select: []string{f.name, f.area, f.amount}, Where: &c.Expression{Op: "ne", Field: f.area, Value: raw("temporary")}, OrderBy: []c.Order{{Field: f.name, Direction: "asc"}}, Page: c.Page{Limit: 16}}
	}
	// Functional boundaries precede all timed windows.
	for replica := range cfg.replicas {
		headers := map[string]string{"X-Fixture-Replica": strconv.Itoa(replica)}
		var page c.QueryResult
		fixtures[0].reader.request("POST", gateway.URL+"/data/query", query(fixtures[0]), headers, 200, &page)
		if len(page.Data) != 16 || page.NextCursor == "" {
			t.Fatal("reader pagination precondition")
		}
		for _, row := range page.Data {
			if string(row.Values[fixtures[0].area]) != `"public"` || row.Values[fixtures[0].secret] != nil {
				t.Fatal("restricted page disclosed hidden content")
			}
		}
		fixtures[1].admin.request("POST", gateway.URL+"/data/query", query(fixtures[0]), headers, 404, nil)
		bad := query(fixtures[0])
		bad.Select = []string{fixtures[0].secret}
		fixtures[0].reader.request("POST", gateway.URL+"/data/query", bad, headers, 403, nil)
		bad = query(fixtures[0])
		bad.Page.Limit = 101
		fixtures[0].admin.request("POST", gateway.URL+"/data/query", bad, headers, 422, nil)
	}
	verifyDataProcessWaitEvidence(t, ctx, de.DB(), fixtures[0])
	// Save an authentic cursor, change its authorization evidence, reject it on
	// the other process, then restore and obtain a fresh session.
	var firstPage c.QueryResult
	fixtures[0].reader.request("POST", gateway.URL+"/data/query", query(fixtures[0]), nil, 200, &firstPage)
	alternateReplica := map[string]string{"X-Fixture-Replica": strconv.Itoa(cfg.replicas - 1)}
	var latest c.PolicyRecord
	f := fixtures[0]
	f.admin.request("GET", gateway.URL+"/metadata/admin/policy", nil, nil, 200, &latest)
	changed := f.policy
	changed.Rules = append(slices.Clone(f.policy.Rules), c.PermissionRule{ID: c.NewID(), RoleID: f.role.ID, Operation: "instance.query", ResourceID: f.model.Definition.ID, Effect: "deny"})
	header := f.admin.request("PUT", gateway.URL+"/metadata/admin/policy", changed, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 200, nil)
	f.admin.request("POST", gateway.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
	stale := query(f)
	stale.Page.Cursor = firstPage.NextCursor
	f.reader.request("POST", gateway.URL+"/data/query", stale, alternateReplica, 403, nil)
	f.admin.request("GET", gateway.URL+"/metadata/admin/policy", nil, nil, 200, &latest)
	header = f.admin.request("PUT", gateway.URL+"/metadata/admin/policy", f.policy, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 200, nil)
	f.admin.request("POST", gateway.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
	f.reader = login(f.tenant, "reader")
	f.reader.request("POST", gateway.URL+"/data/query", stale, alternateReplica, 422, nil)
	t.Logf("data_process_probes replicas=%d public TLS Cookie/CSRF, tenant/row/column, budget and policy-bound cursor passed", cfg.replicas)
	seedAmount, _ := new(big.Rat).SetString(dataProcessSeedAmount)
	expectedSum := strconv.Quote(seedAmount.Mul(seedAmount, big.NewRat(int64(cfg.rows), 1)).FloatString(2))
	expectedCount := strconv.Quote(strconv.Itoa(cfg.rows))
	scenarioKinds := []string{"query", "restricted", "aggregate", "relation", "crud"}
	reportKinds := slices.Clone(scenarioKinds)
	httpLabels := []string{"create", "replay", "patch", "stale-patch", "delete", "deleted-read", "query", "query-next", "restricted", "restricted-next", "aggregate", "relation"}
	if cfg.hotFanout != 0 {
		reportKinds = append(reportKinds, "relation-hot")
		httpLabels = append(httpLabels, "relation-hot")
	}
	if cfg.matchCommit {
		enableDataCommitMatching(t, ctx, de.DB())
	}
	send := func(stats *dataProcessLoadStats, browser *publicSecurityHTTP, replica int, label, method, path string, body any, extra map[string]string, want int, out any) error {
		var payload io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				return fmt.Errorf("encode request")
			}
			payload = bytes.NewReader(raw)
		}
		req := browser.newRequest(method, gateway.URL+path, payload, map[string]string{"X-Fixture-Replica": strconv.Itoa(replica)}).WithContext(ctx)
		for key, value := range extra {
			req.Header.Set(key, value)
		}
		var probeKey string
		if cfg.matchCommit && (label == "create" || label == "replay") {
			input, ok := body.(c.WriteRequest)
			if !ok || input.IdempotencyKey == "" {
				return fmt.Errorf("missing synthetic request key for commit matching")
			}
			probeKey = input.IdempotencyKey
		}
		began := time.Now()
		stopProbe := stats.waits.watch(ctx, de.DB(), replica, label, began, probeKey)
		defer stopProbe()
		response, err := client.Do(req)
		if err != nil {
			stats.recordHTTP(label, time.Since(began), 0)
			return fmt.Errorf("transport failed")
		}
		defer response.Body.Close()
		encoded, err := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
		stats.recordHTTP(label, time.Since(began), response.StatusCode)
		if err != nil || len(encoded) > 2<<20 {
			return fmt.Errorf("response budget")
		}
		if response.StatusCode != want {
			var failure c.Error
			_ = json.Unmarshal(encoded, &failure)
			return fmt.Errorf("%s replica=%d status=%d want=%d code=%s duration_ms=%d", label, replica, response.StatusCode, want, failure.Code, time.Since(began).Milliseconds())
		}
		if !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
			return fmt.Errorf("cache policy")
		}
		if out != nil && json.Unmarshal(encoded, out) != nil {
			return fmt.Errorf("response format")
		}
		return nil
	}
	run := func(stats *dataProcessLoadStats, index int, scheduled time.Time) error {
		tenant := 0
		if index%10 == 9 {
			tenant = 1
		}
		f := fixtures[tenant]
		route := dataLoadRoute{first: -1}
		call := func(browser *publicSecurityHTTP, preferred int, label, method, path string, body any, extra map[string]string, want int, out any) error {
			actual := preferred
			if stats.router != nil {
				var release func()
				actual, release = stats.router.reserve(&route, preferred)
				defer release()
			}
			return send(stats, browser, actual, label, method, path, body, extra, want, out)
		}
		replica := cfg.firstReplica(index)
		nextReplica := (replica + 1) % cfg.replicas
		kind := scenarioKinds[(index+index/10)%len(scenarioKinds)]
		if kind == "relation" && cfg.hotFanout != 0 && (index/10)%2 == 1 {
			kind = "relation-hot"
		}
		began := scheduled
		stats.active.Add(1)
		defer stats.active.Add(-1)
		defer func() {
			stats.mu.Lock()
			first := replica
			if route.first >= 0 {
				first = route.first
			}
			stats.replica[first]++
			stats.scenarios[kind] = append(stats.scenarios[kind], time.Since(began))
			stats.mu.Unlock()
		}()
		path := "/data/query"
		spec := query(f)
		var result c.QueryResult
		switch kind {
		case "query", "restricted":
			browser := f.admin
			stride := 1
			if kind == "restricted" {
				browser = f.reader
				stride = 2
			}
			if err := call(browser, replica, kind, "POST", path, spec, nil, 200, &result); err != nil {
				return err
			}
			if err := checkDataProcessSeedPage(f, result, 0, stride, spec.Page.Limit, true); err != nil {
				return err
			}
			spec.Page.Cursor = result.NextCursor
			var next c.QueryResult
			if err := call(browser, nextReplica, kind+"-next", "POST", path, spec, nil, 200, &next); err != nil {
				return err
			}
			if err := checkDataProcessSeedPage(f, next, stride*spec.Page.Limit, stride, spec.Page.Limit, true); err != nil {
				return err
			}
			if next.NextCursor == spec.Page.Cursor {
				return fmt.Errorf("cross-process cursor did not advance")
			}
		case "aggregate":
			spec.Select = nil
			spec.OrderBy = nil
			spec.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mCount", Op: "count"}, {ID: "mSum", Op: "sum", Field: f.amount}}}
			if err := call(f.admin, replica, kind, "POST", path, spec, nil, 200, &result); err != nil {
				return err
			}
			if len(result.AggregateRows) != 1 || string(result.AggregateRows[0].Values["mCount"]) != expectedCount || string(result.AggregateRows[0].Values["mSum"]) != expectedSum {
				return fmt.Errorf("aggregate exact value")
			}
		case "relation", "relation-hot":
			root, fanout := 0, dataProcessOrdinaryFanout
			spec.Page.Limit = 20
			if kind == "relation-hot" {
				root, fanout = cfg.rows-2, cfg.hotFanout
				spec.Page.Limit = 100
			}
			spec.Via = &c.LinkTraversal{LinkID: f.link.Definition.ID, Direction: "out", InstanceID: f.rowIDs[root]}
			pageReplica := replica
			for offset := 0; offset < fanout/2; {
				result = c.QueryResult{}
				if err := call(f.reader, pageReplica, kind, "POST", path, spec, nil, 200, &result); err != nil {
					return err
				}
				count := min(spec.Page.Limit, fanout/2-offset)
				more := offset+count < fanout/2
				if err := checkDataProcessSeedPage(f, result, 2*(offset+1), 2, count, more); err != nil {
					return err
				}
				if more && result.NextCursor == spec.Page.Cursor {
					return fmt.Errorf("relation cursor did not advance")
				}
				offset += count
				spec.Page.Cursor = result.NextCursor
				pageReplica = (pageReplica + 1) % cfg.replicas
			}
		case "crud":
			base := "/data/schemas/" + f.model.Definition.ID + "/instances"
			key := c.NewID()
			var row c.Instance
			input := c.WriteRequest{IdempotencyKey: key, Values: map[string]json.RawMessage{f.name: raw("temporary-" + key), f.area: raw("temporary"), f.amount: raw("9007199254740993.10")}}
			if err := call(f.admin, replica, "create", "POST", base, input, nil, 201, &row); err != nil {
				return err
			}
			var replay c.Instance
			if err := call(f.admin, nextReplica, "replay", "POST", base, input, nil, 200, &replay); err != nil {
				return err
			}
			if replay.ID != row.ID || replay.ETag != row.ETag {
				return fmt.Errorf("create replay identity")
			}
			var patched c.Instance
			patch := c.WriteRequest{Values: map[string]json.RawMessage{f.name: raw("updated-" + key)}}
			if err := call(f.admin, nextReplica, "patch", "PATCH", base+"/"+row.ID, patch, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 200, &patched); err != nil {
				return err
			}
			if patched.ID != row.ID || patched.ETag == row.ETag {
				return fmt.Errorf("patch concurrency token")
			}
			if err := call(f.admin, replica, "stale-patch", "PATCH", base+"/"+row.ID, c.WriteRequest{Values: patch.Values}, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 412, nil); err != nil {
				return err
			}
			if err := call(f.admin, replica, "delete", "DELETE", base+"/"+row.ID, nil, map[string]string{"If-Match": strconv.Quote(patched.ETag)}, 204, nil); err != nil {
				return err
			}
			if err := call(f.admin, nextReplica, "deleted-read", "GET", base+"/"+row.ID, nil, nil, 404, nil); err != nil {
				return err
			}
		}
		return nil
	}
	for round := 1; round <= cfg.rounds; round++ {
		stats := func() *dataProcessLoadStats {
			return &dataProcessLoadStats{replica: make([]int, cfg.replicas), scenarios: map[string][]time.Duration{}, httpLatency: map[string][]time.Duration{}}
		}
		for _, phase := range []struct {
			name     string
			duration time.Duration
		}{{"warmup", cfg.warmup}, {"measured", cfg.duration}} {
			reportCreates(true)
			current := stats()
			if cfg.routing == "least-active" {
				current.router = newDataLoadRouter(cfg.replicas)
			}
			before, err := snapshot(ctx, de.DB())
			if err != nil {
				t.Fatal("isolated server-wide database metrics unavailable")
			}
			commitIO := dataProcessCommitWindow{start: before.commitIO, previous: before.commitIO}
			commits := dataCommitSeries{last: before.commits, complete: before.commits.available()}
			previousFiles := before.files
			if cfg.fileWaits && round == 1 && phase.name == "warmup" {
				reportDataFiles(t, 0, "setup", "fixture", 0, time.Since(seedAt), seedFiles, before.files)
			}
			var previousAt time.Duration
			sampleDatabase := func(at time.Duration, current dataProcessDatabaseMetrics, window string) {
				if cfg.createTimings {
					commits.report(t, round, phase.name, previousAt, at, current.commits)
				}
				if cfg.fileWaits {
					reportDataFiles(t, round, phase.name, window, previousAt, at, previousFiles, current.files)
					previousFiles = current.files
				}
				previousAt = at
			}
			cpuBefore := dataProcessCPUSnapshot(t, pids)
			start := time.Now()
			current.waits.origin = start
			current.waits.commitWaits = cfg.commitWaits
			if cfg.createTimings {
				for i := range audits {
					audits[i].startCreateWindow(start, round, phase.name)
				}
			}
			schedule := dataArrivalSchedule{duration: phase.duration, interval: cfg.interval}
			missed := 0
			stopProbe := startDataScheduleProbe(ctx, start, phase.duration)
			sampleCtx, stopSamples := context.WithCancel(ctx)
			sampleDone := make(chan dataSampleRun, 1)
			go func() {
				// Stop scheduling new samples on drain. An already started read
				// uses the outer context so we can join it and check its result.
				sampleDone <- sampleDataProcessWindow(sampleCtx, start, phase.duration, cfg.sample, func() (dataProcessDatabaseMetrics, error) {
					metrics, err := snapshot(ctx, de.DB())
					if err != nil {
						current.mu.Lock()
						if current.firstError == "" {
							current.firstError = "isolated database sample unavailable"
						}
						current.mu.Unlock()
					}
					return metrics, err
				}, func(span dataSampleSpan, metrics dataProcessDatabaseMetrics) {
					current.mu.Lock()
					arrivals, finished, calls, failures, limited, skipped := current.arrivals, current.finished, current.httpCalls, current.failed, current.limited, missed
					active := current.active.Load()
					current.mu.Unlock()
					t.Logf("data_process_sample round=%d phase=%s elapsed_s=%.1f arrivals=%d completed=%d http=%d errors=%d limited=%d active=%d missed=%d db_connections=%d db_running=%d db_current_waits=%d read_us=%d", round, phase.name, span.end.Seconds(), arrivals, finished, calls, failures, limited, active, skipped, metrics.threads, metrics.running, metrics.waiting, (span.end - span.start).Microseconds())
					commitIO.report(t, round, phase.name, "sample", span.end, metrics.commitIO)
					sampleDatabase(span.end, metrics, "sample")
				})
			}()
			var requests sync.WaitGroup
			slots := make(chan struct{}, 4)
			var aborted string
		sendLoop:
			for {
				select {
				case <-ctx.Done():
					aborted = "data process load deadline"
					break sendLoop
				case <-time.After(time.Until(start.Add(schedule.next()))):
				}
				now := time.Since(start)
				index, offset, due := schedule.due(now)
				if !due {
					if now >= phase.duration {
						break
					}
					continue
				}
				select {
				case slots <- struct{}{}:
				default:
					aborted = "fixed arrival exceeded four bounded client scenarios"
					break sendLoop
				}
				current.mu.Lock()
				current.arrivals++
				missed = len(schedule.skipped)
				current.lag = append(current.lag, now-offset)
				current.mu.Unlock()
				requests.Add(1)
				go func(number int, scheduled time.Time) {
					defer requests.Done()
					defer func() { <-slots }()
					failure := run(current, number, scheduled)
					current.mu.Lock()
					defer current.mu.Unlock()
					current.finished++
					if failure != nil {
						current.failed++
						if current.firstError == "" {
							current.firstError = failure.Error()
						}
					}
				}(index, start.Add(offset))
				current.mu.Lock()
				failed := current.firstError
				current.mu.Unlock()
				if failed != "" {
					break
				}
			}
			stopSamples()
			draining := time.Now()
			requests.Wait()
			drain := time.Since(draining)
			elapsed := time.Since(start)
			cpuAfter := dataProcessCPUSnapshot(t, pids)
			schedule.probe = stopProbe()
			samples := <-sampleDone
			current.waits.report(t, round, phase.name)
			if aborted != "" {
				t.Fatal(aborted)
			}
			if samples.err != nil {
				t.Fatal("isolated database sample unavailable")
			}
			missed = len(schedule.skipped)
			schedule.report(t, round, phase.name, samples, current.arrivals, cfg.sample, current.firstError == "")
			if current.router != nil {
				current.router.report(t, round, phase.name, current.httpCalls)
			}
			if cfg.createTimings && current.firstError == "" {
				expectedTimings += len(current.httpLatency["create"]) + len(current.httpLatency["replay"])
				// Stderr and HTTP use different pipes. Allow pending log writes
				// to arrive after the timed phase, before changing its label.
				for until := time.Now().Add(time.Second); time.Now().Before(until); {
					n := timingCount
					for i := range audits {
						audits[i].mu.Lock()
						n += audits[i].creates.count
						audits[i].mu.Unlock()
					}
					if n >= expectedTimings {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			reportCreates(false)
			// Reuse the final database snapshot for the original resource checks.
			// Without timing diagnostics warmup only needs SHOW GLOBAL STATUS. Keep the extra read outside
			// the timed window and do not add an acceptance gate for diagnostics.
			readFinal := snapshot
			if phase.name == "warmup" && current.firstError == "" && !cfg.createTimings && !cfg.fileWaits {
				readFinal = readDataProcessGlobalStatus
			}
			after, finalErr := readFinal(ctx, de.DB())
			window := "drained"
			if current.firstError != "" {
				window = "partial"
			}
			if finalErr != nil {
				after = dataProcessDatabaseMetrics{}
			}
			commitIO.report(t, round, phase.name, window, elapsed, after.commitIO)
			sampleDatabase(max(previousAt, elapsed), after, window)
			if cfg.fileWaits && finalErr != nil {
				t.Error("file wait diagnostics missing final database snapshot")
			}
			if cfg.createTimings && current.firstError == "" && timingCount != expectedTimings {
				t.Fatalf("managed create timing count=%d want=%d", timingCount, expectedTimings)
			}
			if current.firstError != "" {
				for index := range audits {
					audits[index].Report(t, index)
				}
				if finalErr == nil {
					t.Logf("data_process_partial_resources round=%d phase=%s %s", round, phase.name, dataProcessResources(t, before, after, cpuBefore, cpuAfter, elapsed))
					t.Logf("data_process_failure_database connections=%d running=%d current_waits=%d lock_waits_delta=%d lock_wait_ms_delta=%d", after.threads, after.running, after.waiting, after.lockWaits-before.lockWaits, after.lockWaitMS-before.lockWaitMS)
				}
				t.Fatalf("data process round=%d phase=%s failed=%d %s", round, phase.name, current.failed, current.firstError)
			}
			actual := float64(current.arrivals) / phase.duration.Seconds()
			target := float64(time.Second) / float64(cfg.interval)
			if actual < target*.95 || current.failed != 0 || current.limited != 0 || current.arrivals != current.finished || slices.Contains(current.replica, 0) {
				t.Fatal("data process load did not meet actual arrival or correctness gates")
			}
			if phase.name == "measured" {
				if finalErr != nil {
					t.Fatal("isolated database final metrics unavailable")
				}
				t.Logf("data_process_resources round=%d %s", round, dataProcessResources(t, before, after, cpuBefore, cpuAfter, elapsed))
				t.Logf("data_process_database round=%d whole_isolated_server=true rows_examined_delta=%d prepared_rows_examined_delta=%d row_lock_waits_delta=%d row_lock_wait_ms_delta=%d", round, after.examined-before.examined, after.preparedExamined-before.preparedExamined, after.lockWaits-before.lockWaits, after.lockWaitMS-before.lockWaitMS)
				for _, kind := range reportKinds {
					values := current.scenarios[kind]
					if len(values) == 0 {
						t.Fatalf("data process measurement omitted scenario %s", kind)
					}
					t.Logf("data_process_result round=%d scenario=%s n=%d P95_ms=%d P99_ms=%d", round, kind, len(values), dataProcessQuantile(values, 95), dataProcessQuantile(values, 99))
				}
				for _, label := range httpLabels {
					values := current.httpLatency[label]
					t.Logf("data_process_http round=%d kind=%s n=%d P95_ms=%d P99_ms=%d", round, label, len(values), dataProcessQuantile(values, 95), dataProcessQuantile(values, 99))
				}
				t.Logf("data_process_round_complete round=%d duration_s=%.1f arrivals=%d missed=%d actual_scenarios_per_s=%.3f http=%d replica_scenarios=%v lag_P99_ms=%d drain_ms=%d errors=%d limited=%d", round, phase.duration.Seconds(), current.arrivals, missed, actual, current.httpCalls, current.replica, dataProcessQuantile(current.lag, 99), drain.Milliseconds(), current.failed, current.limited)
			}
		}
	}
	reportCreates(true)
	// Keep intentional queue rejection outside every measured load window.
	if cfg.routing == "least-active" && cfg.replicas > 1 {
		var session c.Session
		fixtures[0].admin.request("GET", gateway.URL+"/metadata/auth/session", nil, nil, 200, &session)
		for busy := range cfg.replicas {
			verifyDataRoutingWait(t, ctx, de.DB(), fixtures[0], session.User.ID, cfg.replicas, busy, query(fixtures[0]), send)
		}
	}
	verifyProcessQueryRecovery(t, fixtures[0].admin, gateway.URL, stops, start, []processQueryCase{{
		name: "ordinary", spec: query(fixtures[0]), check: func(page c.QueryResult) error {
			if len(page.Data) != 16 {
				return fmt.Errorf("expected 16 rows")
			}
			return nil
		},
	}})
}
