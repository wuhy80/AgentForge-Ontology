package data

import c "github.com/wuhy80/AgentForge-Ontology/contracts"

// limitPostgresCapabilities narrows the per-request map after platformPostgres
// has selected the PostgreSQL handler. Source drivers are independent.
func (h *handler) limitPostgresCapabilities(caps map[string]any) {
	caps["backend"] = h.cfg.Engine.Capabilities().Driver

	// Same-source mappings run on the source driver. Federated relation
	// plans still require a separate platform-side execution path.
	caps["crossSourceRelationFilter"] = ""
	caps["maxCrossSourceRelationEdges"] = 0
	caps["crossSourceLinkNavigation"] = ""
	caps["crossSourceLinkDrivers"] = []string{}
	caps["crossSourceLinkKeyTypes"] = []string{}
	caps["maxCrossSourceLinkKeys"] = 0
	caps["crossSourceRowQueries"] = map[string]any{
		"joinTypes":                    []string{},
		"maxJoins":                     0,
		"aggregates":                   false,
		"maxEdgesPerJoin":              0,
		"maxIntermediateRows":          0,
		"maxAggregateIntermediateRows": 0,
		"maxInputBytes":                0,
	}
}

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
