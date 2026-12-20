package contracts

import (
	"encoding/json"
	"testing"
)

func TestTransactionOptionalExtensionsPreserveOriginalReceiptIntent(t *testing.T) {
	// Existing durable request hashes were computed from this exact encoding.
	// Adding optional Link plans must not invalidate recoverable old requests.
	original := `{"idempotencyKey":"old-intent","operations":[{"schemaId":"schema","operation":"create","clientKey":"item","values":{"field":"9007199254740993.123"}}]}`
	var request WriteTransactionRequest
	if err := json.Unmarshal([]byte(original), &request); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(request)
	if err != nil || string(encoded) != original {
		t.Fatal("optional transaction extensions changed old receipt hashes")
	}
	request.Links = []TransactionLinkCreate{}
	request.LinkDeletes = []TransactionLinkDelete{}
	encoded, err = json.Marshal(request)
	if err != nil || string(encoded) != original {
		t.Fatal("empty optional Link plan changed old receipt hashes")
	}
}

func TestTransactionLinkFieldsArePublicOnly(t *testing.T) {
	const old = `{"linkId":"relation","clientKey":"edge","source":{"clientKey":"parent"},"target":{"clientKey":"child"}}`
	var edge TransactionLinkCreate
	if err := json.Unmarshal([]byte(old), &edge); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(edge)
	if err != nil || string(data) != old {
		t.Fatal("old Link intent changed")
	}
	call := Callable{SideEffects: "dataWrite", DataWrite: []DataWriteCapability{{LinkID: edge.LinkID, Operations: []string{"create"}}}}
	if !call.AllowsLinkPlan([]TransactionLinkCreate{edge}, nil) {
		t.Fatal("plain edge denied")
	}
	edge.ContextRef = &TransactionResultReference{ClientKey: "scope"}
	if call.AllowsLinkPlan([]TransactionLinkCreate{edge}, nil) {
		t.Fatal("runner accepted context reference")
	}
	data, err = json.Marshal(edge)
	var decoded TransactionLinkCreate
	if err != nil || json.Unmarshal(data, &decoded) != nil || decoded.ContextRef == nil || decoded.ContextRef.ClientKey != "scope" {
		t.Fatal("context reference lost")
	}
	edge.ContextRef = nil
	edge.LinkETag = "current"
	if call.AllowsLinkPlan([]TransactionLinkCreate{edge}, nil) {
		t.Fatal("runner accepted Link definition marker")
	}
	edge.LinkETag = ""
	edge.Values = map[string]json.RawMessage{"property": json.RawMessage(`true`)}
	if call.AllowsLinkPlan([]TransactionLinkCreate{edge}, nil) {
		t.Fatal("runner accepted edge values")
	}
}
