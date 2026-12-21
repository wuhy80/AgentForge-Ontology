package data

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLDataCore(t *testing.T) {
	run := dataMigrationCases(t)
	tenant := "Core-" + contracts.NewID()
	other := strings.ToLower(tenant)
	const (
		uniqueViolation  = "23505"
		checkViolation   = "23514"
		notNullViolation = "23502"
	)
	run("gate composition and global operation", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		const insert = `INSERT INTO public.af_data_gates
			(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature)
			VALUES ($1,$2,'d','',$3,'active',$4,'s')`
		id, operation := contracts.NewID(), contracts.NewID()
		exec("", insert, tenant, id, operation, "{")
		exec(uniqueViolation, insert, other, id, operation, "{}")
		exec(uniqueViolation, insert, tenant, id, contracts.NewID(), "{}")
		exec("", insert, other, id, contracts.NewID(), "{}")
		checkPart := func(want string) {
			t.Helper()
			var part sql.NullString
			err := tx.QueryRowContext(t.Context(), `SELECT composition_part FROM public.af_data_gates
				WHERE tenant_id=$1 AND definition_id=$2`, tenant, id).Scan(&part)
			if err != nil || part.Valid != (want != "") || part.String != want {
				t.Fatal("unexpected gate composition projection")
			}
		}
		checkPart("")
		for _, tc := range []struct{ definition, want string }{
			{`{"link":{"composition":true,"targetSchemaId":"PartA"}}`, "PartA"},
			{`{"link":{"composition":false,"targetSchemaId":"PartA"}}`, ""},
			{`{"link":{"composition":"true","targetSchemaId":"PartA"}}`, ""},
			{`{"link":{"composition":true}}`, ""},
			{`{"link":{"composition":true,"targetSchemaId":"PartB"}}`, "PartB"},
			{`{"link":`, ""},
		} {
			exec("", `UPDATE public.af_data_gates SET definition=$1 WHERE tenant_id=$2 AND definition_id=$3`,
				tc.definition, tenant, id)
			checkPart(tc.want)
		}
	})

	run("receipt scopes and byte limits", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		const claim = `INSERT INTO public.af_data_idempotency
			(tenant_id,schema_id,subject_id,request_key,request_hash,entity_id,response)
			VALUES ($1,'schema',$2,$3,'hash','','')`
		maxTenant := strings.Repeat("租", 42) + "ab"
		maxSubject := strings.Repeat("人", 85)
		maxKey := strings.Repeat("键", 42) + "ab"
		exec("", claim, maxTenant, maxSubject, maxKey)
		exec(uniqueViolation, claim, maxTenant, maxSubject, maxKey)
		exec(checkViolation, claim, maxTenant+"x", maxSubject, maxKey)
		exec(checkViolation, claim, maxTenant, maxSubject+"x", maxKey)
		exec(checkViolation, claim, maxTenant, maxSubject, maxKey+"x")
		const write = `INSERT INTO public.af_data_write_receipts
			(tenant_id,schema_id,subject_id,operation,request_key,request_hash,response)
			VALUES ($1,'schema',$2,$3,$4,'hash','{}')`
		exec("", write, tenant, "User", "create", "key")
		exec("", write, tenant, "User", "patch", "key")
		exec("", write, tenant, "user", "create", "key")
		exec("", write, tenant, "User", "create", "Key")
		exec(uniqueViolation, write, tenant, "User", "create", "key")
		const receipt = `INSERT INTO public.af_data_transaction_receipts
			(tenant_id,subject_id,request_key,request_hash,response) VALUES ($1,'User','key','hash','{}')`
		var ok bool
		if err := tx.QueryRowContext(t.Context(), receipt+" RETURNING created_at=statement_timestamp()", tenant).Scan(&ok); err != nil || !ok {
			t.Fatal("transaction receipt timestamp default")
		}
		exec(uniqueViolation, receipt, tenant)
		exec("", receipt, other)
	})

	run("outbox and migration defaults", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		var ok bool
		err := tx.QueryRowContext(t.Context(), `INSERT INTO public.af_data_outbox
			(id,tenant_id,schema_id,entity_id,event_type,payload) VALUES ($1,$2,'schema','entity','event','{}')
			RETURNING created_at=statement_timestamp()`, contracts.NewID(), tenant).Scan(&ok)
		if err != nil || !ok {
			t.Fatal("outbox timestamp default")
		}
		const migration = `INSERT INTO public.af_data_schema_migrations
			(tenant_id,operation_id,definition_id,previous_definition,target_digest,status)
			VALUES ($1,'operation','schema','{}','digest','pending')`
		var backfilled bool
		if err := tx.QueryRowContext(t.Context(), migration+" RETURNING backfilled", tenant).Scan(&backfilled); err != nil || backfilled {
			t.Fatal("schema migration should start without backfill")
		}
		exec(uniqueViolation, migration, tenant)
		exec("", migration, other)
	})

	run("source keys and mapping ownership", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		const source = `INSERT INTO public.af_data_sources
			(tenant_id,id,name,name_key,config_json,secret_cipher,endpoint_key,tenant_isolation,etag)
			VALUES ($1,$2,'source',$3,'{}','',$4,'isolated','etag')`
		key := bytes.Repeat([]byte{0, 0xff}, 256)
		id, endpoint := contracts.NewID(), contracts.NewID()
		exec("", source, tenant, id, key, endpoint)
		exec(uniqueViolation, source, tenant, contracts.NewID(), key, endpoint)
		exec("", source, other, id, key, endpoint)
		exec(checkViolation, source, tenant, contracts.NewID(), append(bytes.Clone(key), 1), endpoint)
		var stored []byte
		if err := tx.QueryRowContext(t.Context(), "SELECT name_key FROM public.af_data_sources WHERE tenant_id=$1 AND id=$2", tenant, id).Scan(&stored); err != nil || !bytes.Equal(key, stored) {
			t.Fatal("source name key did not round-trip")
		}
		const guard = "INSERT INTO public.af_data_source_guards (endpoint_key) VALUES ($1)"
		exec("", guard, endpoint)
		exec(uniqueViolation, guard, endpoint)
		const step = `INSERT INTO public.af_data_mapped_steps (tenant_id,operation_id,table_key,definition_id,status)
			VALUES ($1,'op',$2,'schema','pending')`
		exec("", step, tenant, "table")
		exec("", step, tenant, "Table")
		exec(uniqueViolation, step, tenant, "table")
		const target = "INSERT INTO public.af_data_mapped_targets (target_key,tenant_id,definition_id) VALUES ($1,$2,'schema')"
		exec("", target, endpoint, tenant)
		exec(uniqueViolation, target, endpoint, other)
	})

	run("property file list and binary boundaries", func(t *testing.T, tx *sql.Tx, exec dataMigrationExec) {
		content := []byte{0, 0xff, 0x80, 0}
		var fileID string
		var stored []byte
		err := tx.QueryRowContext(t.Context(), `INSERT INTO public.af_data_property_files
			(tenant_id,schema_id,entity_id,field_id,content) VALUES ($1,'schema','entity','field',$2)
			RETURNING file_id,content`, tenant, content).Scan(&fileID, &stored)
		if err != nil || fileID != "" || !bytes.Equal(content, stored) {
			t.Fatal("single file default or binary round-trip failed")
		}
		const file = `INSERT INTO public.af_data_property_files
			(tenant_id,schema_id,entity_id,field_id,file_id,content) VALUES ($1,'schema','entity','field',$2,$3)`
		exec(uniqueViolation, file, tenant, "", content)
		exec("", file, tenant, "file", content)
		exec("", file, tenant, "File", content)
		exec(uniqueViolation, file, tenant, "file", content)
		exec(notNullViolation, file, tenant, "null", nil)
		// Exercise the storage limit independently of the smaller upload budget.
		const sized = `INSERT INTO public.af_data_property_files
			(tenant_id,schema_id,entity_id,field_id,file_id,content)
			VALUES ($1,'schema','entity','field',$2,repeat('x',$3)::bytea)`
		exec("", sized, tenant, "max", (1<<24)-1)
		exec(checkViolation, sized, tenant, "oversize", 1<<24)
	})
}
