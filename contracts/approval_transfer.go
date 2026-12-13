package contracts

type ApprovalTransferRequest struct {
	Assignee       string `json:"assignee"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type ApprovalTransferResult struct {
	ApprovalID string `json:"approvalId"`
	Assignee   string `json:"assignee"`
	ETag       string `json:"etag"`
}

type ApprovalTransferEvent struct {
	ID           string `json:"id"`
	Actor        string `json:"actor"`
	FromAssignee string `json:"fromAssignee"`
	ToAssignee   string `json:"toAssignee"`
	Note         string `json:"note"`
	At           string `json:"at"`
}
