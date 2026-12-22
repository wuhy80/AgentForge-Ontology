package data

import (
	"encoding/json"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func checkCSVRepairBudget(chunkBytes int, targetJSON []byte) error {
	// MySQL JSON and PostgreSQL jsonb operations can change whitespace and
	// HTML escaping. Use the same compact encoding as admission, preserving
	// both legacy source objects and chunk plans. SQL NULL costs zero bytes.
	if len(targetJSON) != 0 {
		encoded, err := json.Marshal(json.RawMessage(targetJSON))
		if err != nil {
			return err
		}
		chunkBytes += len(encoded)
	}
	if chunkBytes > c.MaxDataRequestBytes-1024 {
		return problem(413, "request_too_large", "导入数据超过任务预算")
	}
	return nil
}
