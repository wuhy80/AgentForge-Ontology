package contracts

type ApprovalDelegationRequest struct {
	Operation      string `json:"operation"`
	DelegateID     string `json:"delegateId,omitempty"`
	ExpiresAt      string `json:"expiresAt,omitempty"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type ApprovalDelegationResult struct {
	ApprovalID string `json:"approvalId"`
	ETag       string `json:"etag"`
}

type ApprovalDelegationEvent struct {
	ID         string `json:"id"`
	Operation  string `json:"operation"`
	Actor      string `json:"actor"`
	DelegateID string `json:"delegateId"`
	ExpiresAt  string `json:"expiresAt"`
	Note       string `json:"note"`
	At         string `json:"at"`
}
