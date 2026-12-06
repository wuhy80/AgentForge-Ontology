package contracts

import (
	"encoding/json"
	"errors"
	"slices"
)

const ActionRecordInputName = "当前记录"
const MaxActionRecordBytes = 32 << 10

type ActionRecordRead struct {
	SchemaID        string   `json:"schemaId"`
	InstanceInputID string   `json:"instanceInputId"`
	FieldIDs        []string `json:"fieldIds"`
}

type ActionRecordReadRequest struct {
	Session              SessionCheck `json:"session"`
	ActionID             string       `json:"actionId"`
	DefinitionDigest     string       `json:"definitionDigest"`
	ImplementationDigest string       `json:"implementationDigest,omitempty"`
	InstanceID           string       `json:"instanceId"`
	TenantID             string       `json:"tenantId"`
	SubjectID            string       `json:"subjectId"`
}

type ActionRecordSnapshot struct {
	ETag          string                     `json:"etag"`
	Values        map[string]json.RawMessage `json:"values"`
	Authorization string                     `json:"authorization,omitempty"`
}

func ValidateActionRecordRead(d Definition) error {
	a := d.Action
	if d.Kind == KindFunction {
		a = d.Function
	}
	if a == nil || a.RecordRead == nil {
		return nil
	}
	read := a.RecordRead
	switch d.Kind {
	case KindAction:
		if !slices.Contains(a.TargetSchemaIDs, read.SchemaID) {
			return errors.New("读取模型须是 Action 已关联的模型")
		}
	case KindFunction:
		if a.FunctionID != "" {
			return errors.New("声明读取的 Function 须使用独立源码")
		}
	default:
		return errors.New("仅 Action 和 Function 支持记录读取")
	}
	if (a.Runtime == nil && a.FunctionID == "") || (a.Runtime != nil && a.FunctionID != "") || a.ArtifactRef != "" ||
		(a.SideEffects != "none" && a.SideEffects != "dataWrite") || read.SchemaID == "" || len(read.SchemaID) > 128 ||
		len(read.FieldIDs) == 0 || len(read.FieldIDs) > 16 {
		return errors.New("读取声明需要源码或绑定实现、托管模型及 1 至 16 个字段")
	}
	if a.SideEffects == "dataWrite" && (len(a.DataWrite) != 1 || a.DataWrite[0].SchemaID != read.SchemaID ||
		len(a.DataWrite[0].Operations) != 1 || a.DataWrite[0].Operations[0] != "update") {
		return errors.New("读取后写入只允许更新同一模型的当前记录")
	}
	seen := map[string]bool{}
	for _, id := range read.FieldIDs {
		if id == "" || len(id) > 128 || seen[id] {
			return errors.New("读取字段 ID 为空、过长或重复")
		}
		seen[id] = true
	}
	validAnchor := false
	for _, p := range a.Input {
		if p.Name == ActionRecordInputName {
			return errors.New("输入名称“当前记录”保留给读取上下文")
		}
		if p.ID == read.InstanceInputID && p.ID != "" && p.DataType == "uuid" && p.Required && !p.Nullable && len(p.Default) == 0 {
			validAnchor = true
		}
	}
	if !validAnchor {
		return errors.New("记录 ID 须来自显式提供的必填 UUID 参数")
	}
	return nil
}

// BoundRecordReadsEqual compares validated declarations. Parameter IDs belong
// to their own definition; the runner receives inputs by name.
func BoundRecordReadsEqual(action, function *Callable) bool {
	left, right := action.RecordRead, function.RecordRead
	if left == nil || right == nil {
		return left == right
	}
	if left.SchemaID != right.SchemaID || len(left.FieldIDs) != len(right.FieldIDs) {
		return false
	}
	for _, id := range left.FieldIDs {
		if !slices.Contains(right.FieldIDs, id) {
			return false
		}
	}
	anchorName := func(call *Callable) string {
		for _, p := range call.Input {
			if p.ID == call.RecordRead.InstanceInputID {
				return p.Name
			}
		}
		return ""
	}
	name := anchorName(action)
	return name != "" && name == anchorName(function)
}
