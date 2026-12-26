package data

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

	caps["schemaInheritance"] = false
	caps["schemaFamilyMigrations"] = false
	caps["schemaFamilyChanges"] = []string{}
	caps["subtypeQueries"] = false

	// Both semantic endpoints require fields with a full-text index.
	caps["semanticSearch"] = false
	caps["knowledgeAnswers"] = false

	// Write assertions work, but managed quality scans still use MySQL syntax.
	caps["dataQuality"] = false
}
