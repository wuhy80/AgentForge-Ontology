package data

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) csvRetryAtSQL() string {
	if h.platformPostgres() {
		return h.platformNow() + " + INTERVAL '10 seconds'"
	}
	return h.platformNow() + "+INTERVAL 10 SECOND"
}

// Hold the owner's row until the transaction commits so two submissions
// cannot both consume the last available import slot.
func (h *handler) lockCSVImportOwner(ctx context.Context, tx *sql.Tx, p c.Principal) error {
	const insert = "INSERT INTO af_data_csv_import_owners (tenant_id,subject_id) VALUES (?,?)"
	if !h.platformPostgres() {
		_, err := tx.ExecContext(ctx, insert+" ON DUPLICATE KEY UPDATE subject_id=subject_id", p.TenantID, p.Subject)
		return err
	}
	if _, err := tx.ExecContext(ctx, h.platformBind(insert+" ON CONFLICT (tenant_id,subject_id) DO NOTHING"), p.TenantID, p.Subject); err != nil {
		return err
	}
	var owner string
	return tx.QueryRowContext(ctx, "SELECT subject_id FROM af_data_csv_import_owners WHERE tenant_id=$1 AND subject_id=$2 FOR UPDATE", p.TenantID, p.Subject).Scan(&owner)
}

// The control table stores json, which can hold escaped NULs or numbers
// outside jsonb's range. Reject such plans before processing. Their cleanup
// must not block expiration of the rest of the queue.
const pgCSVInvalidTarget = "mapped_target IS NOT NULL AND NOT pg_input_is_valid(mapped_target::text,'jsonb')"

const pgCSVTargetContainsSchema = "(mapped_target::jsonb->'chunks') @> jsonb_build_array(jsonb_build_object('schemaId',?::text))"

// Remove link inputs while retaining the ordered model directory. SQL NULL
// and plans without a chunks array must stay unchanged.
func (h *handler) csvClearAllLinksSQL() string {
	if !h.platformPostgres() {
		return csvClearAllLinksSQL
	}
	return "CASE WHEN " + pgCSVInvalidTarget + ` THEN NULL
		WHEN json_typeof(mapped_target->'chunks')='array' THEN
		jsonb_set(mapped_target::jsonb,'{chunks}',(
			SELECT COALESCE(jsonb_agg(CASE WHEN jsonb_typeof(item)='object' THEN item - 'links'
				ELSE item END ORDER BY pos),'[]'::jsonb)
			FROM jsonb_array_elements(mapped_target::jsonb->'chunks') WITH ORDINALITY AS chunk(item,pos)
		))::json ELSE mapped_target END`
}

func (h *handler) csvClearCurrentLinksSQL() string {
	if !h.platformPostgres() {
		return csvClearCurrentLinksSQL
	}
	return `(mapped_target::jsonb #- ARRAY['chunks',next_chunk::text,'links'])::json`
}
