package data

import c "github.com/wuhy80/AgentForge-Ontology/contracts"

func semanticStorageEligible(schema *c.Schema) bool {
	return schema != nil && schema.StorageBinding == nil && schema.Mode == "schema_2_db" && schema.StorageLayout == "single"
}

// Callers first restrict fields to readable, full-text indexed properties.
func semanticFieldEligible(field c.Property) bool {
	return !field.Deprecated && field.Calculation == nil && field.FileKind == ""
}
