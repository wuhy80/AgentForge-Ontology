package data

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLDataRecords(t *testing.T) {
	run := dataMigrationCases(t)
	const (
		duplicate      = "23505"
		foreignKey     = "23503"
		checkViolation = "23514"
	)
	tenant := "Records-" + c.NewID()
	other := strings.ToLower(tenant)
	run("saved queries and shared snapshots", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		ctx := t.Context()
		const owner = `INSERT INTO public.af_data_saved_query_owners (tenant_id,user_id) VALUES ($1,$2)`
		user := strings.Repeat("人", 85)
		exec("", owner, tenant, user)
		exec(duplicate, owner, tenant, user)
		exec(checkViolation, owner, tenant, user+"x")

		const template = `INSERT INTO public.af_data_saved_queries
			(tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at)
			VALUES ($1,$2,$3,'查询',$4,'{}','etag',$5,$5)`
		key := bytes.Repeat([]byte{0, 0xff}, 256)
		id := c.NewID()
		at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
		exec("", template, tenant, user, id, key, at)
		exec(duplicate, template, tenant, user, c.NewID(), key, at)
		exec("", template, tenant, "another", id, key, at)
		exec("", template, other, user, id, key, at)
		exec(checkViolation, template, tenant, user, c.NewID(), append(bytes.Clone(key), 1), at)
		var gotKey []byte
		var created time.Time
		var private bool
		if err := tx.QueryRowContext(ctx, `SELECT name_key,created_at,share_group_id IS NULL
			FROM public.af_data_saved_queries WHERE tenant_id=$1 AND user_id=$2 AND id=$3`,
			tenant, user, id).Scan(&gotKey, &created, &private); err != nil || !bytes.Equal(gotKey, key) || !created.Equal(at) || !private {
			t.Fatal("saved query name, microseconds or private default did not round trip")
		}
		exec("", `UPDATE public.af_data_saved_queries SET share_group_id=$4 WHERE tenant_id=$1 AND user_id=$2 AND id=$3`, tenant, user, id, c.NewID())
		const snapshot = `INSERT INTO public.af_data_saved_query_snapshots
			(tenant_id,user_id,template_owner,template_id,template_etag,config_id,fingerprint,params,interval_minutes,payload,checked_at,expires_at)
			VALUES ($1,$2,$3,$4,'etag','config','fingerprint',$5,0,$6,statement_timestamp(),statement_timestamp()+INTERVAL '1 day')`
		params := bytes.Repeat([]byte{0, 0xff, 1}, 21845)
		payload := []byte{0, 0xff, 0x80, 0}
		exec(foreignKey, snapshot, tenant, "reader", "missing", id, params, payload)
		exec(checkViolation, snapshot, tenant, "reader", user, id, append(bytes.Clone(params), 1), payload)
		exec("", snapshot, tenant, "reader", user, id, params, payload)
		exec(checkViolation, `UPDATE public.af_data_saved_query_snapshots SET payload=convert_to(repeat('x',16777216),'UTF8')
			WHERE tenant_id=$1 AND user_id='reader' AND template_id=$2`, tenant, id)
		exec(duplicate, snapshot, tenant, "reader", "another", id, params, payload)
		exec("", snapshot, other, "reader", user, id, params, payload)
		var defaults bool
		var gotParams, gotPayload []byte
		if err := tx.QueryRowContext(ctx, `SELECT params,payload,result_revision=1 AND NOT failed AND due_at IS NULL AND lease_id IS NULL
			FROM public.af_data_saved_query_snapshots WHERE tenant_id=$1 AND user_id='reader' AND template_id=$2`,
			tenant, id).Scan(&gotParams, &gotPayload, &defaults); err != nil || !defaults || !bytes.Equal(gotParams, params) || !bytes.Equal(gotPayload, payload) {
			t.Fatal("snapshot binary data or initial state mismatch")
		}
		exec("", `DELETE FROM public.af_data_saved_queries WHERE tenant_id=$1 AND user_id=$2 AND id=$3`, tenant, user, id)
		var scoped bool
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE tenant_id=$1)=0 AND count(*) FILTER (WHERE tenant_id=$2)=1
			FROM public.af_data_saved_query_snapshots WHERE tenant_id IN ($1,$2) AND template_id=$3`, tenant, other, id).Scan(&scoped); err != nil || !scoped {
			t.Fatal("snapshot deletion did not follow the owning template within its tenant")
		}
	})

	run("CSV controls and chunks", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		ctx := t.Context()
		const owner = `INSERT INTO public.af_data_csv_import_owners (tenant_id,subject_id) VALUES ($1,$2)`
		subject := strings.Repeat("人", 85)
		exec("", owner, tenant, subject)
		exec(duplicate, owner, tenant, subject)
		exec(checkViolation, owner, tenant, subject+"x")
		const job = `INSERT INTO public.af_data_csv_imports
			(tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,total_chunks,expires_at)
			VALUES ($1,$2,$3,'model','etag','hash','',1,statement_timestamp()+INTERVAL '1 day')`
		id := c.NewID()
		var defaults bool
		if err := tx.QueryRowContext(ctx, job+` RETURNING status='queued' AND next_chunk=0 AND revision=0 AND control_revision=0
			AND retry_at=statement_timestamp() AND mapped_pending='' AND fingerprint='' AND chunk_data IS NULL
			AND skipped_rows IS NULL AND mapped_target IS NULL AND error_json IS NULL`, tenant, subject, id).Scan(&defaults); err != nil || !defaults {
			t.Fatal("CSV initial queue, revision or nullable fields mismatch")
		}
		exec(duplicate, job, tenant, subject, id)
		exec("", job, tenant, "another", id)
		chunk := []byte{0, 0x80, 0xff, 0}
		var data []byte
		var updated bool
		if err := tx.QueryRowContext(ctx, `UPDATE public.af_data_csv_imports SET chunk_data=$4,skipped_rows='[1]',
			mapped_target='{"chunks":[]}',error_json='{}',control_revision=2147483648
			WHERE tenant_id=$1 AND subject_id=$2 AND id=$3
			RETURNING chunk_data,control_revision=2147483648 AND json_array_length(skipped_rows)=1
				AND json_array_length(mapped_target->'chunks')=0 AND error_json IS NOT NULL`, tenant, subject, id, chunk).Scan(&data, &updated); err != nil || !updated || !bytes.Equal(data, chunk) {
			t.Fatal("CSV binary chunk, JSON fields or control revision mismatch")
		}
		exec(checkViolation, `UPDATE public.af_data_csv_imports SET chunk_data=convert_to(repeat('x',16777216),'UTF8')
			WHERE tenant_id=$1 AND subject_id=$2 AND id=$3`, tenant, subject, id)
	})

	run("unsigned history ordinal", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		const history = `INSERT INTO public.af_data_record_history
			(tenant_id,schema_id,entity_id,id,ordinal,operation,actor_id,schema_digest,created_at)
			VALUES ($1,'schema',$2,$3,$4::text::numeric,'create',$5,'digest',statement_timestamp())`
		const maxOrdinal = "18446744073709551615"
		actor := strings.Repeat("人", 85)
		exec("", history, tenant, "one", c.NewID(), "0", actor)
		exec("", history, tenant, "one", c.NewID(), maxOrdinal, actor)
		exec("", history, tenant, "two", c.NewID(), maxOrdinal, actor)
		exec(duplicate, history, tenant, "one", c.NewID(), maxOrdinal, actor)
		exec(checkViolation, history, tenant, "one", c.NewID(), "-1", actor)
		exec(checkViolation, history, tenant, "one", c.NewID(), "18446744073709551616", actor)
		exec(checkViolation, history, tenant, "one", c.NewID(), "1", actor+"x")
		var n uint64
		var empty bool
		if err := tx.QueryRowContext(t.Context(), `SELECT ordinal,before_json IS NULL AND after_json IS NULL AND restored_from IS NULL
			FROM public.af_data_record_history WHERE tenant_id=$1 AND schema_id='schema' AND entity_id='one'
			ORDER BY ordinal DESC LIMIT 1`, tenant).Scan(&n, &empty); err != nil || n != ^uint64(0) || !empty {
			t.Fatal("history ordinal or optional snapshots did not round trip")
		}
	})

	run("family operation ownership", func(t *testing.T, _ *sql.Tx, exec dataMigrationExec) {
		const family = `INSERT INTO public.af_data_schema_families
			(tenant_id,operation_id,root_id,manifest_digest,manifest_json,status)
			VALUES ($1,'family','root','digest','{}','preparing')`
		const member = `INSERT INTO public.af_data_schema_family_members
			(tenant_id,definition_id,family_operation_id,member_operation_id) VALUES ($1,$2,'family',$3)`
		exec("", family, tenant)
		exec(foreignKey, member, other, "model", "operation")
		exec("", member, tenant, "model", "operation")
		exec(duplicate, member, tenant, "model", "different")
		exec(duplicate, member, tenant, "different", "operation")
		exec("", family, other)
		exec("", member, other, "model", "operation")
		exec(foreignKey, `DELETE FROM public.af_data_schema_families WHERE tenant_id=$1 AND operation_id='family'`, tenant)
	})

	run("semantic vector identity", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		const vector = `INSERT INTO public.af_data_semantic_vectors
			(tenant_id,schema_id,entity_id,field_id,chunk_index,provider_key,content_hash,vector_json)
			VALUES ($1,'schema','object','field',$2,$3,'hash','[1]')`
		var current bool
		if err := tx.QueryRowContext(t.Context(), vector+" RETURNING updated_at=statement_timestamp()", tenant, 0, "provider").Scan(&current); err != nil || !current {
			t.Fatal("vector timestamp did not use the statement clock")
		}
		exec(duplicate, vector, tenant, 0, "provider")
		exec("", vector, tenant, 1, "provider")
		exec("", vector, tenant, 0, "Provider")
	})

	run("composition ownership", func(t *testing.T, _ *sql.Tx, exec dataMigrationExec) {
		const lock = `INSERT INTO public.af_data_composition_locks (tenant_id) VALUES ($1)`
		exec("", lock, tenant)
		exec(duplicate, lock, tenant)
		exec("", lock, other)
		limit := strings.Repeat("租", 42) + "ab"
		exec("", lock, limit)
		exec(checkViolation, lock, limit+"c")
		const owner = `INSERT INTO public.af_data_composition_owners
			(tenant_id,part_schema,part_id,whole_schema,whole_id,link_id,edge_id)
			VALUES ($1,'part',$2,'whole',$3,$4,$5)`
		exec("", owner, tenant, "one", "parent", "link", "edge")
		exec(duplicate, owner, tenant, "one", "other-parent", "other-link", "other-edge")
		exec(duplicate, owner, tenant, "two", "parent", "link", "edge")
		exec("", owner, tenant, "two", "parent", "other-link", "edge")
		exec("", owner, other, "one", "parent", "link", "edge")
	})
}
