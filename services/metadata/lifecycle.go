package metadata

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
)

var lifecycleID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// canonicalLifecycle normalizes a Schema lifecycle declaration and rejects
// declarations Data could not honor. Stage and transition IDs are assigned once
// and then stay stable so a bound transition never follows a renamed display
// text. External mapped schemas keep their stages in the source system, so they
// cannot declare a platform lifecycle in this slice.
func canonicalLifecycle(s *contracts.Schema) error {
	l := s.Lifecycle
	if l == nil {
		return nil
	}
	if s.StorageBinding != nil {
		return problem(422, "unsupported_capability", "外部映射模型暂不支持记录生命周期")
	}
	if len(l.Stages) == 0 || len(l.Stages) > contracts.MaxLifecycleStages {
		return problem(400, "invalid_lifecycle", "生命周期阶段数必须为1到20")
	}
	stageIDs := map[string]bool{}
	stageNames := map[string]bool{}
	for i := range l.Stages {
		stage := &l.Stages[i]
		if !lifecycleID.MatchString(stage.ID) || stageIDs[stage.ID] {
			return problem(400, "invalid_lifecycle", "阶段标识为空、格式不合法或重复")
		}
		stageIDs[stage.ID] = true
		if (stage.ComputeOnCreate || stage.ComputeOnUpdate || stage.ComputeOnLinkCreate || stage.ComputeOnLinkDelete) && stage.ComputeFunctionID == "" {
			return problem(422, "invalid_lifecycle_function", "记录或关系变更时执行计算需要绑定函数")
		}
		if stage.ComputeOnCreate && stage.ID != l.InitialStageID {
			return problem(422, "invalid_lifecycle_function", "创建记录时执行计算只能配置在初始阶段")
		}
		if stage.ComputeFunctionID != "" {
			stage.ComputeFunctionID = strings.ToLower(stage.ComputeFunctionID)
			if !lifecycleID.MatchString(stage.ComputeFunctionID) {
				return problem(422, "invalid_lifecycle_function", "阶段计算函数须使用有效 UUID")
			}
		}
		if len(stage.ComputeInputs) > contracts.MaxLifecycleComputeInputs ||
			(len(stage.ComputeInputs) > 0 && stage.ComputeFunctionID == "") {
			return problem(422, "invalid_lifecycle_inputs", "阶段计算输入需要绑定函数，且最多支持 8 项")
		}
		for parameter, field := range stage.ComputeInputs {
			if parameter == "" || field == "" || len(parameter) > 128 || len(field) > 128 {
				return problem(422, "invalid_lifecycle_inputs", "阶段计算输入需要稳定参数和字段 ID")
			}
		}
		if len(stage.NotifyAccountIDs) > contracts.MaxLifecycleStageRecipients {
			return problem(400, "invalid_lifecycle", "每个阶段最多配置 20 个通知账号")
		}
		seen := map[string]bool{}
		for j, id := range stage.NotifyAccountIDs {
			id = strings.ToLower(id)
			if !lifecycleID.MatchString(id) || seen[id] {
				return problem(400, "invalid_lifecycle", "阶段通知账号标识无效或重复")
			}
			seen[id] = true
			stage.NotifyAccountIDs[j] = id
		}
		slices.Sort(stage.NotifyAccountIDs)
		name, key, err := lifecycleName(stage.Name)
		if err != nil {
			return err
		}
		if stageNames[key] {
			return problem(400, "invalid_lifecycle", "阶段名称重复")
		}
		stage.Name, stageNames[key] = name, true
	}
	if !stageIDs[l.InitialStageID] {
		return problem(400, "invalid_lifecycle", "初始阶段必须是已声明的阶段")
	}
	if len(l.Transitions) > contracts.MaxLifecycleTransitions {
		return problem(400, "invalid_lifecycle", "流转数不能超过40")
	}
	transitionIDs := map[string]bool{}
	transitionNames := map[string]bool{}
	for i := range l.Transitions {
		transition := &l.Transitions[i]
		if !lifecycleID.MatchString(transition.ID) || transitionIDs[transition.ID] {
			return problem(400, "invalid_lifecycle", "流转标识为空、格式不合法或重复")
		}
		transitionIDs[transition.ID] = true
		name, key, err := lifecycleName(transition.Name)
		if err != nil {
			return err
		}
		if transitionNames[key] {
			return problem(400, "invalid_lifecycle", "流转名称重复")
		}
		transition.Name, transitionNames[key] = name, true
		if !stageIDs[transition.From] || !stageIDs[transition.To] || transition.From == transition.To {
			return problem(400, "invalid_lifecycle", "流转必须连接两个不同的已声明阶段")
		}
	}
	for _, stage := range l.Stages {
		if stage.Routing != nil {
			if stage.ID == l.InitialStageID || stage.Approval != nil || stage.ComputeFunctionID != "" || len(stage.NotifyAccountIDs) > 0 {
				return problem(422, "invalid_lifecycle_routing", "条件分支阶段不能作为初始阶段或配置审批、计算、通知")
			}
			if _, err := contracts.LifecycleRoutingFields(s, stage.Routing, false); err != nil {
				return problem(422, "invalid_lifecycle_routing", "分支条件须引用现有标量字段，并满足条件预算与类型")
			}
			used := map[string]bool{}
			ids := []string{stage.Routing.DefaultTransitionID}
			for _, branch := range stage.Routing.Branches {
				ids = append(ids, branch.TransitionID)
			}
			for _, id := range ids {
				if used[id] || !slices.ContainsFunc(l.Transitions, func(move contracts.LifecycleTransition) bool { return move.ID == id && move.From == stage.ID }) {
					return problem(422, "invalid_lifecycle_routing", "条件和默认分支须使用不重复的本阶段流转")
				}
				used[id] = true
			}
		}
		if stage.Approval == nil {
			continue
		}
		approval := stage.Approval
		if !approval.ValidReminderPlan() {
			return problem(422, "invalid_approval_reminder", "自动催办须设置5分钟至7天的等待/间隔，以及1至20次上限")
		}
		approval.Assignee = strings.ToLower(approval.Assignee)
		approval.AssigneeRoleID = strings.ToLower(approval.AssigneeRoleID)
		approval.AssigneeUserGroupID = strings.ToLower(approval.AssigneeUserGroupID)
		selectors := 0
		for _, id := range []string{approval.Assignee, approval.AssigneeRoleID, approval.AssigneeUserGroupID} {
			if id != "" {
				selectors++
				if !lifecycleID.MatchString(id) {
					return problem(422, "invalid_lifecycle_approval", "审批选择器须使用有效UUID")
				}
			}
		}
		if selectors != 1 || (approval.Mode != "" && approval.Mode != "any" && approval.Mode != "all") || stage.ID == l.InitialStageID ||
			approval.ApproveTransitionID == approval.ReturnTransitionID {
			return problem(422, "invalid_lifecycle_approval", "审批阶段需要一个账号、角色或用户组选择器和合法办理模式，且不能作为初始阶段")
		}
		for _, id := range []string{approval.ApproveTransitionID, approval.ReturnTransitionID} {
			if !slices.ContainsFunc(l.Transitions, func(move contracts.LifecycleTransition) bool { return move.ID == id && move.From == stage.ID }) {
				return problem(422, "invalid_lifecycle_approval", "通过和退回流转须从当前审批阶段出发")
			}
		}
	}
	depths := map[string]int{}
	visiting := map[string]bool{}
	var visit func(string) (int, error)
	visit = func(id string) (int, error) {
		index := slices.IndexFunc(l.Stages, func(stage contracts.LifecycleStage) bool { return stage.ID == id })
		if index < 0 || l.Stages[index].Routing == nil {
			return 0, nil
		}
		if visiting[id] {
			return 0, problem(422, "invalid_lifecycle_routing", "连续自动分支不能循环或超过8层")
		}
		if depth, ok := depths[id]; ok {
			return depth, nil
		}
		visiting[id] = true
		defer delete(visiting, id)
		routing := l.Stages[index].Routing
		ids := []string{routing.DefaultTransitionID}
		for _, b := range routing.Branches {
			ids = append(ids, b.TransitionID)
		}
		depth := 1
		for _, move := range l.Transitions {
			if slices.Contains(ids, move.ID) {
				n, err := visit(move.To)
				if err != nil {
					return 0, err
				}
				depth = max(depth, n+1)
			}
		}
		if depth > contracts.MaxLifecycleRouteHops {
			return 0, problem(422, "invalid_lifecycle_routing", "连续自动分支不能循环或超过8层")
		}
		depths[id] = depth
		return depth, nil
	}
	for _, stage := range l.Stages {
		if _, err := visit(stage.ID); err != nil {
			return err
		}
	}

	return nil
}

func lifecycleFunctions(d contracts.Definition) []string {
	var ids []string
	if d.Schema != nil && d.Schema.Lifecycle != nil {
		for _, stage := range d.Schema.Lifecycle.Stages {
			if stage.ComputeFunctionID != "" {
				ids = append(ids, stage.ComputeFunctionID)
			}
		}
	}
	return ids
}

func preservePublishedApprovals(old, next *contracts.SchemaLifecycle) error {
	if old == nil {
		return nil
	}
	for _, stage := range old.Stages {
		if next != nil {
			for _, candidate := range next.Stages {
				if candidate.ID == stage.ID && !contracts.EqualLifecycleRouting(stage.Routing, candidate.Routing) {
					return problem(422, "migration_required", "已发布阶段的自动分支需要显式迁移")
				}
			}
		}
		if stage.Routing != nil {
			if next == nil || !slices.ContainsFunc(next.Stages, func(candidate contracts.LifecycleStage) bool { return candidate.ID == stage.ID }) {
				return problem(422, "migration_required", "已发布自动分支不能直接移除")
			}
			ids := []string{stage.Routing.DefaultTransitionID}
			for _, b := range stage.Routing.Branches {
				ids = append(ids, b.TransitionID)
			}
			for _, move := range old.Transitions {
				if slices.Contains(ids, move.ID) && !slices.ContainsFunc(next.Transitions, func(n contracts.LifecycleTransition) bool {
					return n.ID == move.ID && n.From == move.From && n.To == move.To
				}) {
					return problem(422, "migration_required", "已发布自动分支的流转端点需要显式迁移")
				}
			}
		}
		if stage.Approval == nil {
			continue
		}
		if next == nil || !slices.ContainsFunc(next.Stages, func(candidate contracts.LifecycleStage) bool {
			return candidate.ID == stage.ID && candidate.Approval != nil && candidate.Approval.SameRouting(*stage.Approval)
		}) {
			return problem(422, "migration_required", "已发布审批阶段的办理账号与审批流转需要显式迁移")
		}
		for _, move := range old.Transitions {
			if move.ID != stage.Approval.ApproveTransitionID && move.ID != stage.Approval.ReturnTransitionID {
				continue
			}
			if !slices.ContainsFunc(next.Transitions, func(candidate contracts.LifecycleTransition) bool {
				return candidate.ID == move.ID && candidate.From == move.From && candidate.To == move.To
			}) {
				return problem(422, "migration_required", "已发布审批流转的端点需要显式迁移")
			}
		}
	}
	return nil
}

func validateLifecycleFunction(target contracts.Definition) error {
	return validateLifecycleStageFunction(target, nil, nil)
}

func validateLifecycleStageFunction(target contracts.Definition, fields []contracts.Property, inputs map[string]string) error {
	fn := target.Function
	if target.Kind != contracts.KindFunction || fn == nil || fn.SideEffects != "none" ||
		fn.RecordRead != nil || len(fn.DataWrite) != 0 || len(fn.Input) != len(inputs) || fn.ArtifactRef != "" ||
		fn.FunctionID != "" || contracts.ValidateScriptRuntime(fn.Runtime) != nil {
		return problem(422, "invalid_lifecycle_function", "阶段计算须引用同租户已生效的纯计算函数，且每个输入均须绑定记录字段")
	}
	for _, parameter := range fn.Input {
		field := slices.IndexFunc(fields, func(field contracts.Property) bool {
			return field.ID == inputs[parameter.ID]
		})
		if field < 0 || !contracts.LifecycleParameterMatches(fields[field], parameter) {
			return problem(422, "invalid_lifecycle_inputs", "阶段计算字段与函数参数的类型或可空性不兼容")
		}
	}

	return nil
}

func validateLifecycleFunctionReferences(ctx context.Context, tx *metadataTx, d contracts.Definition) error {
	if d.Schema == nil || d.Schema.Lifecycle == nil {
		return nil
	}
	for _, stage := range d.Schema.Lifecycle.Stages {
		id := stage.ComputeFunctionID
		if id == "" {
			continue
		}
		var raw sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND status='active'", d.TenantID, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return validateLifecycleFunction(contracts.Definition{})
		}
		if err != nil {
			return err
		}
		target, err := parseDefinition(raw)
		if err != nil {
			return err
		}
		if err := validateLifecycleStageFunction(target, d.Schema.Properties, stage.ComputeInputs); err != nil {
			return err
		}
	}
	return nil
}

func lifecycleName(name string) (string, string, error) {
	normalized, key, err := normalizeName(name)
	if err != nil {
		return "", "", err
	}
	if utf8.RuneCountInString(normalized) > contracts.MaxLifecycleNameRunes {
		return "", "", problem(400, "invalid_lifecycle", "阶段和流转名称不能超过64个字符")
	}
	return normalized, key, nil
}
