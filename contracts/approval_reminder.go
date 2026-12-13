package contracts

type ApprovalReminderRequest struct {
	IdempotencyKey string `json:"idempotencyKey"`
}

type ApprovalReminderResult struct {
	ID            string `json:"id"`
	ApprovalID    string `json:"approvalId"`
	At            string `json:"at"`
	NextAllowedAt string `json:"nextAllowedAt"`
}
