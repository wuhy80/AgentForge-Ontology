package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

type migrationCheck func(*testing.T, map[string]c.CurrentDefinition, string)
type migrationFixture func(source, sourceGroup, target, originalGroup string,
	publish func(c.Definition) c.CurrentDefinition) (existing c.CurrentDefinition, check migrationCheck)

func enumMigrationFixture(source, sourceGroup, target, originalGroup string,
	publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
	create := func(category, group, name string, values ...c.EnumValue) c.CurrentDefinition {
		return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindEnum, Name: name,
			Enum: &c.Enum{Values: values}})
	}
	ok := c.EnumValue{Code: "ok", Label: "有效"}
	archived := c.EnumValue{Code: "archived", Label: "归档"}
	create(source, sourceGroup, "记录状态", ok, archived)
	create(source, sourceGroup, "校验结果", ok)
	existing := create(target, originalGroup, "记录状态", ok)
	return existing, func(t *testing.T, current map[string]c.CurrentDefinition, newGroup string) {
		added, updated := current["校验结果"].Definition, current["记录状态"].Definition
		if added.ID == "" || added.GroupID != newGroup || added.Enum == nil || !slices.Equal(added.Enum.Values, []c.EnumValue{ok}) ||
			updated.ID != existing.Definition.ID || updated.GroupID != originalGroup || updated.Enum == nil ||
			!slices.Equal(updated.Enum.Values, []c.EnumValue{ok, archived}) {
			t.Fatal("migration failed to preserve target identity, group or enumeration values")
		}
	}
}

func verifyOntologyMigrate(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta, data *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition, python string,
	expected int, fixture migrationFixture, options ...string) {
	verifyOntologyMigration(t, ctx, accounts, admin, meta, data, tenant, password, publish, python, expected, fixture, nil, false, options...)
}

func verifyOntologyMigration(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta, data *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition, python string,
	expected int, fixture migrationFixture, faults *familyReceiptTransport, prepare bool, options ...string) {
	group := func(category, name string) string {
		var g c.Organization
		admin.request("POST", meta.URL+"/metadata/groups", map[string]string{"name": name, "categoryId": category}, nil, 201, &g)
		return g.ID
	}
	directory := func(name string) (string, string) {
		var category c.Organization
		admin.request("POST", meta.URL+"/metadata/categories", map[string]string{"name": name}, nil, 201, &category)
		return category.ID, group(category.ID, "原有分组")
	}
	source, sourceGroup := directory(path.Base(t.Name()) + "迁移来源")
	target, originalGroup := directory(path.Base(t.Name()) + "迁移目标")
	newGroup := group(target, "新增分组")
	existing, check := fixture(source, sourceGroup, target, originalGroup, publish)

	gateway := startPythonCLIGateway(t, accounts, meta, data)
	folder := t.TempDir()
	certificate := savePythonCLICertificate(t, folder, gateway)
	path := filepath.Join(folder, "source.nt")
	common := []string{"--url", gateway.URL, "--tenant", tenant, "--username", "admin"}
	if output, err := runPythonCLI(ctx, python, "tools.ontology_export", certificate, password,
		append(common, "--category", source, "--iri-base", "https://example.test/migration/", "--output", path)...); err != nil {
		t.Fatalf("export migration source: %s", output)
	}
	run := func(extra ...string) (string, error) {
		args := append(common, path, "--category", target, "--group", newGroup)
		return runPythonCLI(ctx, python, "tools.ontology_migrate", certificate, password, append(args, extra...)...)
	}
	var plannedLinks map[string][]c.LinkProperty
	preview := func() string {
		t.Helper()
		output, err := run(options...)
		var result struct {
			SHA256 string
			Steps  []struct {
				Name, Kind string
				Link       struct{ Properties []c.LinkProperty }
			}
		}
		if err != nil || json.Unmarshal([]byte(output), &result) != nil || len(result.SHA256) != 64 {
			t.Fatalf("migration preview failed: %s", output)
		}
		plannedLinks = map[string][]c.LinkProperty{}
		for _, step := range result.Steps {
			if step.Kind == "link" {
				plannedLinks[step.Name] = step.Link.Properties
			}
		}
		return result.SHA256
	}
	list := func(category, view string) map[string]c.CurrentDefinition {
		t.Helper()
		var page struct{ Data []c.CurrentDefinition }
		admin.request("GET", meta.URL+"/metadata/definitions?categoryId="+category+"&view="+view, nil, nil, 200, &page)
		byName := make(map[string]c.CurrentDefinition)
		for _, item := range page.Data {
			byName[item.Definition.Name] = item
		}
		return byName
	}
	initial := list(target, "current")
	if len(options) > 0 {
		if _, err := run(); err == nil {
			t.Fatal("migration preview accepted missing explicit options")
		}
	}
	stale := preview()
	preserved := publish(c.Definition{CategoryID: target, GroupID: originalGroup, Kind: c.KindEnum, Name: "目标独有",
		Enum: &c.Enum{Values: []c.EnumValue{{Code: "ok", Label: "有效"}}}})
	receipt := filepath.Join(folder, "migration.jsonl")
	apply := func(digest string) (string, error) {
		return run(append(options, "--apply", digest, "--receipt", receipt)...)
	}
	if output, err := apply(stale); err == nil || !strings.Contains(output, "摘要") {
		t.Fatalf("expected stale migration digest rejection: %s", output)
	}
	before := list(target, "current")
	if len(before) != len(initial)+1 || before[existing.Definition.Name].ETag != existing.ETag || len(list(target, "draft")) != 0 {
		t.Fatal("preview or stale migration changed the destination")
	}
	for key, row := range initial {
		if before[key].ETag != row.ETag {
			t.Fatal("stale migration changed an existing definition")
		}
	}
	digest := preview()
	if faults != nil {
		faults.losePrepare.Store(prepare)
		defer faults.losePrepare.Store(false)
		faults.loseActivate.Store(!prepare)
		defer faults.loseActivate.Store(false)
	}
	output, err := apply(digest)
	interrupted := faults != nil
	if interrupted {
		if err == nil || faults.loseActivate.Load() || faults.losePrepare.Load() {
			t.Fatal("expected lost family acknowledgement")
		}
	} else {
		var result struct{ Completed int }
		if err != nil || json.Unmarshal([]byte(output), &result) != nil || result.Completed != expected {
			t.Fatalf("expected %d completed migration steps: %s", expected, output)
		}
	}
	output, err = runPythonCLI(ctx, python, "tools.ontology_receipt", certificate, "", receipt)
	var progress struct {
		SHA256    string
		Completed int
		Complete  bool
		Pending   struct{ Stage, PublicationID, PlanETag string }
	}
	if err != nil || json.Unmarshal([]byte(output), &progress) != nil || progress.Complete == interrupted ||
		progress.SHA256 != digest || (!interrupted && progress.Completed != expected) ||
		(interrupted && (progress.Completed != expected-1 || progress.Pending.Stage != "family_publication")) {
		t.Fatal("migration receipt did not match the approved plan and execution state")
	}
	// Simulate losing the response to the final publish. Keep the complete receipt untouched.
	events, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	recoverStep := func(file string, args ...string) (string, error) {
		return runPythonCLI(ctx, python, "tools.ontology_recover", certificate, password,
			append(append(common, file, "--category", target), args...)...)
	}
	type recovery struct {
		State, SHA256, PublicationID, PublicationStatus, PlanETag string
		Index                                                     int
	}
	verifyState := func(file, state, status string, args ...string) recovery {
		t.Helper()
		original, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		out, e := recoverStep(file, args...)
		if after, err := os.ReadFile(file); err != nil || !bytes.Equal(after, original) {
			t.Fatal("recovery modified the supplied migration receipt")
		}
		var got recovery
		if e != nil || json.Unmarshal([]byte(out), &got) != nil || got.State != state ||
			got.Index != expected || got.SHA256 != digest || (status != "" &&
			(got.PublicationStatus != status || got.PublicationID == "" || len(got.PlanETag) != 64)) {
			t.Fatalf("online recovery did not identify expected state %s / %s", state, status)
		}
		return got
	}
	truncate := func(stage string) string {
		t.Helper()
		last := bytes.LastIndex(events, []byte(`"stage":"`+stage+`"`))
		if last < 0 || bytes.IndexByte(events[last:], '\n') < 0 {
			t.Fatalf("missing %s event", stage)
		}
		pending := filepath.Join(folder, stage+".jsonl")
		if err := os.WriteFile(pending, events[:last+bytes.IndexByte(events[last:], '\n')+1], 0600); err != nil {
			t.Fatal(err)
		}
		return pending
	}
	withoutID := truncate("publishing")
	if interrupted {
		state, status := "activation_pending", "activation_pending"
		if prepare {
			state, status = "prepare_pending", "prepare_failed"
		}
		pending := verifyState(receipt, state, status)
		if pending.PublicationID != progress.Pending.PublicationID || pending.PlanETag != progress.Pending.PlanETag {
			t.Fatal("online recovery changed publication identity")
		}
		located := verifyState(withoutID, state, status)
		if located != pending {
			t.Fatal("lost response lookup did not resolve the original family operation")
		}
		resumeFile := receipt
		if !prepare {
			resumeFile = withoutID
		}
		if out, e := recoverStep(resumeFile, "--resume-family", strings.Repeat("0", 64)); e == nil || !strings.Contains(out, "摘要") {
			t.Fatal("expected mismatched resume digest rejection")
		}
		var op c.SchemaFamilyPublication
		admin.request("GET", meta.URL+"/metadata/schema-family-publications/"+pending.PublicationID, nil, nil, 200, &op)
		if op.Status != status || op.PlanETag != pending.PlanETag {
			t.Fatal("read-only check or wrong digest resumed the operation")
		}
		resumed := verifyState(resumeFile, "active_match", "succeeded", "--resume-family", pending.PlanETag)
		if resumed.PublicationID != pending.PublicationID || resumed.PlanETag != pending.PlanETag {
			t.Fatal("resume did not complete the original family operation")
		}
	} else if bytes.LastIndex(events, []byte(`"stage":"family_publication"`)) > bytes.LastIndex(events, []byte(`"stage":"publishing"`)) {
		located := verifyState(withoutID, "active_match", "succeeded")
		if located != verifyState(truncate("family_publication"), "active_match", "succeeded") {
			t.Fatal("completed family lookup did not match the recorded publication")
		}
	} else {
		verifyState(withoutID, "active_match", "")
	}
	if after, e := os.ReadFile(receipt); e != nil || !bytes.Equal(after, events) {
		t.Fatal("recovery modified the original migration receipt")
	}
	output, err = run()
	var remaining struct {
		Steps []json.RawMessage
	}
	if err != nil || json.Unmarshal([]byte(output), &remaining) != nil || remaining.Steps == nil || len(remaining.Steps) != 0 {
		t.Fatal("expected no remaining changes after successful migration")
	}
	current := list(target, "current")
	if len(current) != len(list(source, "current"))+1 || current["目标独有"].ETag != preserved.ETag || len(list(target, "draft")) != 0 {
		t.Fatal("migration changed unrelated definitions or left drafts")
	}
	for name, properties := range plannedLinks {
		link := current[name].Definition.Link
		if link == nil || !slices.Equal(link.Properties, properties) {
			t.Fatal("published Link properties differ from the approved preview")
		}
	}
	check(t, current, newGroup)
}
