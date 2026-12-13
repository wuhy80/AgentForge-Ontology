package contracts

type ApprovalAutoReminder struct {
	Status      string `json:"status"`
	Sent        int    `json:"sent"`
	Limit       int    `json:"limit"`
	NextAt      string `json:"nextAt,omitempty"`
	FailureCode string `json:"failureCode,omitempty"`
	CanStop     bool   `json:"canStop,omitempty"`
}

type ApprovalReminderRequest struct {
	IdempotencyKey string `json:"idempotencyKey"`
}

type ApprovalReminderResult struct {
	ID            string `json:"id"`
	ApprovalID    string `json:"approvalId"`
	At            string `json:"at"`
	NextAllowedAt string `json:"nextAllowedAt"`
}
