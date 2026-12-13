package contracts

import "time"

// Record lifecycle definitions travel with the current Schema definition. Stage
// and transition IDs are stable; names are display text only. Data keeps the
// per-record stage and its history so a publication never rewrites history.
const (
	MaxLifecycleStages          = 20
	MaxLifecycleStageRecipients = 20
	MaxLifecycleTransitions     = 40
	MaxLifecycleNameRunes       = 64
	MaxLifecycleNoteRunes       = 500
	MaxLifecycleHistory         = 50
	MaxLifecycleComputeInputs   = 8
)

// LifecycleParameterMatches limits stage inputs to directly stored scalar fields.
func LifecycleParameterMatches(field, parameter Property) bool {
	return field.ID != "" && parameter.ID != "" && field.FileKind == "" && field.Calculation == nil &&
		field.DataType != "longtext" && field.DataType == parameter.DataType &&
		field.Precision == parameter.Precision && field.Scale == parameter.Scale &&
		field.EnumID == "" && parameter.EnumID == "" && (!field.Nullable || parameter.Nullable)
}

// SchemaLifecycle declares the ordered stages of one managed record and the
// transitions allowed between them. A transition is selected by stable ID, so
// renaming stages or transitions never changes a bound request.
type SchemaLifecycle struct {
	InitialStageID string                `json:"initialStageId"`
	Stages         []LifecycleStage      `json:"stages"`
	Transitions    []LifecycleTransition `json:"transitions,omitempty"`
}

// LifecycleApproval routes the assignee's decision through declared transitions.
type LifecycleApproval struct {
	ReminderAfterMinutes int    `json:"reminderAfterMinutes,omitempty"`
	ReminderEveryMinutes int    `json:"reminderEveryMinutes,omitempty"`
	ReminderLimit        int    `json:"reminderLimit,omitempty"`
	Assignee             string `json:"assignee,omitempty"`
	AssigneeRoleID       string `json:"assigneeRoleId,omitempty"`
	AssigneeUserGroupID  string `json:"assigneeUserGroupId,omitempty"`
	Mode                 string `json:"mode,omitempty"`
	ApproveTransitionID  string `json:"approveTransitionId"`
	ReturnTransitionID   string `json:"returnTransitionId"`
}

// SameRouting deliberately excludes the reminder plan, which is frozen for
// each new task and may be changed for later rounds without invalidating votes.
func (a LifecycleApproval) SameRouting(b LifecycleApproval) bool {
	a.ReminderAfterMinutes, a.ReminderEveryMinutes, a.ReminderLimit = 0, 0, 0
	b.ReminderAfterMinutes, b.ReminderEveryMinutes, b.ReminderLimit = 0, 0, 0
	return a == b
}

func (a LifecycleApproval) ValidReminderPlan() bool {
	if a.ReminderLimit == 0 {
		return a.ReminderAfterMinutes == 0 && a.ReminderEveryMinutes == 0
	}
	return a.ReminderLimit >= 1 && a.ReminderLimit <= 20 && a.ReminderAfterMinutes >= 5 && a.ReminderAfterMinutes <= 10080 &&
		((a.ReminderLimit == 1 && a.ReminderEveryMinutes == 0) || (a.ReminderEveryMinutes >= 5 && a.ReminderEveryMinutes <= 10080))
}

const MaxApprovalCandidates = 20

type ApprovalCandidateRequest struct {
	TenantID      string `json:"tenantId"`
	RoleID        string `json:"roleId,omitempty"`
	UserGroupID   string `json:"userGroupId,omitempty"`
	ExcludeUserID string `json:"excludeUserId,omitempty"`
}

type ApprovalCandidates struct {
	UserIDs []string `json:"userIds"`
	State   string   `json:"state"`
}

// LifecycleStage is one named stage, ordered for display.
type LifecycleStage struct {
	Routing             *LifecycleRouting  `json:"routing,omitempty"`
	Approval            *LifecycleApproval `json:"approval,omitempty"`
	ComputeOnCreate     bool               `json:"computeOnCreate,omitempty"`
	ComputeOnLinkCreate bool               `json:"computeOnLinkCreate,omitempty"`
	ComputeOnLinkDelete bool               `json:"computeOnLinkDelete,omitempty"`
	ComputeOnUpdate     bool               `json:"computeOnUpdate,omitempty"`
	ComputeInputs       map[string]string  `json:"computeInputs,omitempty"`
	ComputeFunctionID   string             `json:"computeFunctionId,omitempty"`
	NotifyAccountIDs    []string           `json:"notifyAccountIds,omitempty"`
	ID                  string             `json:"id"`
	Name                string             `json:"name"`
}

const (
	LifecycleTransitioned = "record.lifecycle.transitioned"
	LifecycleCreated      = "record.lifecycle.created"
	LifecycleUpdated      = "record.lifecycle.updated"
	LifecycleLinkCreated  = "record.lifecycle.link_created"
	LifecycleLinkDeleted  = "record.lifecycle.link_deleted"
)

// ComputesOn checks the event against this stage's current computation settings.
// Transition deliveries can omit their event type.
func (stage LifecycleStage) ComputesOn(eventType string) bool {
	switch eventType {
	case "", LifecycleTransitioned:
		return stage.ComputeFunctionID != ""
	case LifecycleCreated:
		return stage.ComputeFunctionID != "" && stage.ComputeOnCreate
	case LifecycleLinkCreated:
		return stage.ComputeFunctionID != "" && stage.ComputeOnLinkCreate
	case LifecycleLinkDeleted:
		return stage.ComputeFunctionID != "" && stage.ComputeOnLinkDelete
	case LifecycleUpdated:
		return stage.ComputeFunctionID != "" && stage.ComputeOnUpdate
	}
	return false
}

// LifecycleTransition is one directed, named transition between two stages.
type LifecycleTransition struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	From string `json:"from"`
	To   string `json:"to"`
}

// RecordTransitionEvent identifies a committed lifecycle event and its bindings.
// It carries no record values, free-form notes or session credentials.
type RecordTransitionEvent struct {
	Automatic         bool              `json:"automatic,omitempty"`
	LinkID            string            `json:"linkId,omitempty"`
	EventType         string            `json:"eventType,omitempty"`
	ComputeInputs     map[string]string `json:"computeInputs,omitempty"`
	ComputeFunctionID string            `json:"computeFunctionId,omitempty"`
	RunID             string            `json:"runId"`
	TransitionID      string            `json:"transitionId"`
	FromStageID       string            `json:"fromStageId"`
	ToStageID         string            `json:"toStageId"`
	ActorID           string            `json:"actorId"`
}

// LifecycleRecordInputRequest identifies a committed lifecycle event and its original session.
type LifecycleRecordInputRequest struct {
	SchemaID           string `json:"schemaId"`
	RunID              string `json:"runId"`
	SessionFingerprint string `json:"sessionFingerprint"`
}

// LifecycleComputeDelivery is the private Data-to-Execution task admission message.
type LifecycleComputeDelivery struct {
	Event              RecordTransitionEvent `json:"event"`
	SchemaID           string                `json:"schemaId"`
	SessionFingerprint string                `json:"sessionFingerprint"`
	ExpiresAt          time.Time             `json:"expiresAt"`
	Retry              int                   `json:"retry,omitempty"`
}

type LifecycleComputeStatus struct {
	Status       string `json:"status"`
	InvocationID string `json:"invocationId,omitempty"`
	FailureCode  string `json:"failureCode,omitempty"`
	RetryAllowed bool   `json:"retryAllowed,omitempty"`
}

// RecordLifecycle is the authorized view of one managed record's current stage,
// the transitions the current account may run now, and its transition history.
type RecordLifecycle struct {
	Approvals    []StageApprovalTask   `json:"approvals,omitempty"`
	Stages       []LifecycleStage      `json:"stages"`
	Transitions  []LifecycleTransition `json:"transitions"`
	StageID      string                `json:"stageId,omitempty"`
	UpdatedAt    string                `json:"updatedAt,omitempty"`
	Persisted    bool                  `json:"persisted"`
	StageUnknown bool                  `json:"stageUnknown,omitempty"`
	Available    []string              `json:"available,omitempty"`
	History      []LifecycleRun        `json:"history"`
	Truncated    bool                  `json:"truncated,omitempty"`
}

type StageApprovalTask struct {
	DelegateID           string     `json:"delegateId,omitempty"`
	DelegateUntil        *time.Time `json:"delegateUntil,omitempty"`
	CanDelegate          bool       `json:"canDelegate,omitempty"`
	CanRevokeDelegation  bool       `json:"canRevokeDelegation,omitempty"`
	RequiresDecisionETag bool       `json:"requiresDecisionETag,omitempty"`
	ID                   string     `json:"id"`
	CanDecide            bool       `json:"canDecide"`
	ETag                 string     `json:"etag,omitempty"`
	CanTransfer          bool       `json:"canTransfer,omitempty"`
	Mode                 string     `json:"mode,omitempty"`
	Approved             int        `json:"approved,omitempty"`
	Pending              int        `json:"pending,omitempty"`
}

// LifecycleRun is one committed transition. Name and note are display text; the
// IDs remain authoritative even after the definition changes.
type LifecycleRun struct {
	Automatic                bool                    `json:"automatic,omitempty"`
	EventType                string                  `json:"eventType,omitempty"`
	Compute                  *LifecycleComputeStatus `json:"compute,omitempty"`
	ID                       string                  `json:"id"`
	TransitionID             string                  `json:"transitionId"`
	Name                     string                  `json:"name,omitempty"`
	From                     string                  `json:"from"`
	To                       string                  `json:"to"`
	Note                     string                  `json:"note,omitempty"`
	At                       string                  `json:"at"`
	NotificationFailed       bool                    `json:"notificationFailed,omitempty"`
	NotificationFailureCode  string                  `json:"notificationFailureCode,omitempty"`
	NotificationRetryAllowed bool                    `json:"notificationRetryAllowed,omitempty"`
}
