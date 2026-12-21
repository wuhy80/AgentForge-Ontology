package data

import (
	"errors"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLDataWorkflow(t *testing.T) {
	engine := dataPostgresTestEngine(t)
	ctx := t.Context()
	tx, err := engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin workflow fixture: %T", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			t.Errorf("roll back workflow fixture: %T", err)
		}
	}()

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("workflow fixture statement failed: %T", err)
		}
	}
	check := func(query string, args ...any) {
		t.Helper()
		var ok bool
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&ok); err != nil || !ok {
			t.Fatalf("workflow invariant failed: %T", err)
		}
	}
	reject := func(state, query string, args ...any) {
		t.Helper()
		exec("SAVEPOINT workflow_constraint")
		_, err := tx.ExecContext(ctx, query, args...)
		var failure interface{ SQLState() string }
		if !errors.As(err, &failure) || failure.SQLState() != state {
			t.Fatalf("expected SQLSTATE %s, error type %T", state, err)
		}
		exec("ROLLBACK TO SAVEPOINT workflow_constraint")
		exec("RELEASE SAVEPOINT workflow_constraint")
	}

	// Exercise the byte limits with multibyte text and distinguish case in keys.
	tenant := c.NewID() + strings.Repeat("租", 30) + "ab"
	subject := strings.Repeat("人", 85)
	if len(tenant) != 128 || len(subject) != 255 {
		t.Fatal("byte-limit fixture has unexpected UTF-8 length")
	}
	schema, entity, comment := c.NewID(), c.NewID(), c.NewID()
	at := time.Now().UTC().Truncate(time.Microsecond)
	const addComment = `INSERT INTO public.af_data_record_comments
		(tenant_id,schema_id,entity_id,id,author,parent_id,body,created_at,etag)
		VALUES ($1,$2,$3,$4,$5,'','fixture',$6,$7)`
	exec(addComment, tenant, schema, entity, comment, subject, at, c.NewID())
	reject("23505", addComment, tenant, schema, entity, comment, subject, at, c.NewID())
	reject("23514", addComment, tenant+"x", schema, entity, comment, subject, at, c.NewID())
	reject("23514", addComment, tenant, schema, entity, c.NewID(), subject+"x", at, c.NewID())
	const readReply = `INSERT INTO public.af_data_comment_reply_reads
		(tenant_id,schema_id,entity_id,reply_id,subject_id) VALUES ($1,$2,$3,$4,$5)`
	exec(readReply, tenant, schema, entity, comment, subject)
	reject("23505", readReply, tenant, schema, entity, comment, subject)
	const follow = `INSERT INTO public.af_data_record_follows
		(tenant_id,schema_id,entity_id,subject_id) VALUES ($1,$2,$3,$4)`
	exec(follow, tenant, schema, entity, "Viewer")
	exec(follow, tenant, schema, entity, "viewer")
	reject("23505", follow, tenant, schema, entity, "viewer")
	reject("23514", follow, tenant, schema, entity, subject+"x")
	notice := c.NewID()
	check(`INSERT INTO public.af_data_record_notices
		(tenant_id,subject_id,id,schema_id,entity_id,created_at) VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING NOT is_read AND kind='record_updated' AND field_id='' AND failure_code='' AND created_at=$6`,
		tenant, subject, notice, schema, entity, at)

	stage := c.NewID()
	const setStage = `INSERT INTO public.af_data_record_lifecycles
		(tenant_id,schema_id,entity_id,stage_id,updated_at,updated_by) VALUES ($1,$2,$3,$4,$5,$6)`
	exec(setStage, tenant, schema, entity, stage, at, subject)
	reject("23505", setStage, tenant, schema, entity, c.NewID(), at, subject)
	check(`INSERT INTO public.af_data_record_lifecycle_runs
		(tenant_id,schema_id,entity_id,id,transition_id,from_stage_id,to_stage_id,actor,note,created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'',$9)
		RETURNING NOT notification_failed AND notification_failure_code=''
			AND notification_retry_at=TIMESTAMPTZ '2000-01-01 00:00:00+00'
			AND event_type='record.lifecycle.transitioned' AND NOT automatic`,
		tenant, schema, entity, c.NewID(), c.NewID(), stage, c.NewID(), subject, at)

	event := c.NewID()
	const computation = `INSERT INTO public.af_data_lifecycle_computations
		(id,fingerprint,expires_at,status) VALUES ($1,$2,$3,'queued')`
	hash := strings.Repeat("a", 64)
	until := at.Add(time.Hour)
	reject("23503", computation, event, hash, until)
	exec(`INSERT INTO public.af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload)
		VALUES ($1,$2,$3,$4,'record.lifecycle.transitioned','{}')`, event, tenant, schema, entity)
	check(computation+` RETURNING retry_at=statement_timestamp() AND invocation_id='' AND failure_code=''
		AND revision=0 AND retry_generation=0`, event, hash, until)
	exec("DELETE FROM public.af_data_outbox WHERE id=$1 AND tenant_id=$2", event, tenant)
	check("SELECT NOT EXISTS (SELECT 1 FROM public.af_data_lifecycle_computations WHERE id=$1)", event)

	approval := c.NewID()
	check(`INSERT INTO public.af_data_record_approvals
		(tenant_id,schema_id,entity_id,id,assignee,submitted_by,submitted_at,state,note)
		VALUES ($1,$2,$3,$4,$5,'submitter',$6,'pending','')
		RETURNING decided_at IS NULL AND lifecycle_binding IS NULL AND revision=0`,
		tenant, schema, entity, approval, subject, at)
	const bindStage = `UPDATE public.af_data_record_approvals SET lifecycle_binding=$5,revision=revision+1
		WHERE tenant_id=$1 AND schema_id=$2 AND entity_id=$3 AND id=$4`
	reject("22P02", bindStage, tenant, schema, entity, approval, "{")
	check(bindStage+` RETURNING revision=1 AND lifecycle_binding->>'stageId'=$6`,
		tenant, schema, entity, approval, `{"stageId":"`+stage+`"}`, stage)

	const job = `INSERT INTO public.af_data_approval_reminder_jobs
		(tenant_id,schema_id,entity_id,approval_id,request_key,state,next_at,ends_at,interval_minutes,max_sends)
		VALUES ($1,$2,$3,$4,$5,'scheduled',$6,$7,15,3)`
	reject("23503", job, strings.ToUpper(tenant), schema, entity, approval, c.NewID(), at, until)
	check(job+" RETURNING sent=0 AND revision=0 AND last_failure=''", tenant, schema, entity, approval, c.NewID(), at, until)
	reject("23505", job, tenant, schema, entity, approval, c.NewID(), at, until)
	exec(`INSERT INTO public.af_data_approval_transfers
		(tenant_id,schema_id,entity_id,approval_id,id,actor,from_assignee,to_assignee,note,request_hash,result_etag,created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$6,'recipient','',$7,$7,$8)`,
		tenant, schema, entity, approval, c.NewID(), subject, hash, at)
	exec(`INSERT INTO public.af_data_approval_reminders
		(tenant_id,schema_id,entity_id,approval_id,id,actor,assignee,notice_id,request_hash,created_at)
		VALUES ($1,$2,$3,$4,$5,'submitter',$6,$7,$8,$9)`,
		tenant, schema, entity, approval, c.NewID(), subject, notice, hash, at)
	exec(`INSERT INTO public.af_data_approval_delegations
		(tenant_id,schema_id,entity_id,approval_id,id,operation,actor,delegate_id,expires_at,note,request_hash,result_etag,created_at)
		VALUES ($1,$2,$3,$4,$5,'grant',$6,'delegate',$7,'',$8,$8,$9)`,
		tenant, schema, entity, approval, c.NewID(), subject, until, hash, at)
	exec(`DELETE FROM public.af_data_record_approvals
		WHERE tenant_id=$1 AND schema_id=$2 AND entity_id=$3 AND id=$4`, tenant, schema, entity, approval)
	for _, table := range []string{"approval_transfers", "approval_reminders", "approval_delegations", "approval_reminder_jobs"} {
		check("SELECT NOT EXISTS (SELECT 1 FROM public.af_data_"+table+" WHERE tenant_id=$1 AND approval_id=$2)", tenant, approval)
	}
}
