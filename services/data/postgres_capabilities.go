package data

import c "github.com/wuhy80/AgentForge-Ontology/contracts"

// limitPostgresCapabilities narrows the per-request map after platformPostgres
// has selected the PostgreSQL handler. Source drivers are independent.
func (h *handler) limitPostgresCapabilities(caps map[string]any) {
	caps["backend"] = h.cfg.Engine.Capabilities().Driver

	// Each mapping has one table. CSV chunks can still target different
	// mappings, subject to the existing session and per-schema checks.
	caps["maxMappedTables"] = 1
	caps["crossSourceProjection"] = false

	// Managed links retain navigation, filters, row joins and aggregates.
	caps["linkStorageModes"] = []string{"managed"}
	caps["mappedLinkOperations"] = []string{}
	caps["mappedRelationFilter"] = false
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

	// Both semantic endpoints require fields with a full-text index.
	caps["semanticSearch"] = false
	caps["knowledgeAnswers"] = false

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
	if !h.platformPostgres() {
		return validateLinkDefinition(d)
	}
	_, err := postgresManagedTable(d)
	return err
}
