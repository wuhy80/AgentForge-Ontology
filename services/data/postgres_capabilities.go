package data

import c "github.com/wuhy80/AgentForge-Ontology/contracts"

// Discovery and binding are metadata-only. Apply the platform shape checks
// without opening an external source or locking a business table.
func (h *handler) validateQuerySchema(d c.Definition) error {
	if !h.platformPostgres() {
		return validateSchema(d)
	}
	if d.Schema != nil && d.Schema.StorageBinding != nil {
		return validatePostgresMappedSchema(d)
	}
	_, err := postgresManagedTable(d)
	return err
}

func (h *handler) validateQueryLink(d c.Definition) error {
	if h.platformPostgres() && (len(d.TenantID) > 128 || d.Enum != nil || d.Action != nil || d.Function != nil || d.Schema != nil) {
		return problem(422, "invalid_link", "平台关系必须是单个有效的 Link 定义")
	}
	return validateLinkDefinition(d)
}
