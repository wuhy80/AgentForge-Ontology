package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedCascadeReferences(t *testing.T) {
	f := newManagedRelationFixture(t, "postgresql", func(l *c.Link) {
		l.Cardinality, l.Composition, l.RequiredOwner, l.CascadeDeleteParts = "1:N", true, true, true
	})
	root, part := c.NewID(), c.NewID()
	f.add(t, f.left, root, "A", "D1", nil)
	f.add(t, f.right, part, "B", "D1", nil)
	edge := f.connect(t, c.LinkInstance{SourceID: root, TargetID: part})
	nodes := []c.CascadeDeleteNode{
		{SchemaID: f.left.ID, ID: root},
		{SchemaID: f.right.ID, ID: part, ParentSchemaID: f.left.ID, ParentID: root, LinkID: f.edge.ID, EdgeID: edge, Depth: 1},
	}

	// Also check an empty managed Link that is not part of the cascade.
	extra := pgDDLTestLink("N:M")
	extra.TenantID = f.left.TenantID
	extra.Link.SourceSchemaID, extra.Link.TargetSchemaID = f.left.ID, f.right.ID
	f.createLink(t, extra)
	check := func(name string, blocked bool, statements ...string) {
		t.Run(name, func(t *testing.T) {
			tx, err := f.engine.DB().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			// PostgreSQL rolls back the DDL together with the check.
			defer func() {
				if err := tx.Rollback(); err != nil {
					t.Errorf("rollback: %v", err)
				}
			}()
			for _, stmt := range statements {
				if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
					t.Fatalf("prepare FK drift: %T state %s", err, postgresErrorCode(err))
				}
			}
			err = cascadeReferences(t.Context(), tx, f.left.TenantID, nodes, true)
			if blocked {
				expectOwnerError(t, err, "cascade_blocked")
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}

	main, name := linkTableName(f.edge.ID), linkTableName(extra.ID)
	src := "public." + pgManagedIdent(tableName(f.left.ID))
	table := "public." + pgManagedIdent(name)
	alter := "ALTER TABLE " + table + " "
	key := pgManagedIdent(name + "_source_id_fk")
	drop := alter + "DROP CONSTRAINT " + key
	add := alter + "ADD CONSTRAINT " + key + " FOREIGN KEY "
	ref := add + "(tenant_id,source_id) REFERENCES " + src + " (tenant_id,id)"
	const restrict = " ON DELETE RESTRICT ON UPDATE RESTRICT"

	check("Valid", false)
	check("MissingTreeFK", true, "ALTER TABLE public."+pgManagedIdent(main)+" DROP CONSTRAINT "+pgManagedIdent(main+"_target_id_fk"))
	check("MissingUnrelatedFK", true, drop)
	check("CorruptGateAndMissingFKs", true, drop, alter+"DROP CONSTRAINT "+pgManagedIdent(name+"_target_id_fk"),
		"UPDATE public.af_data_gates SET definition='{' WHERE definition_id='"+extra.ID+"' AND tenant_id='"+f.left.TenantID+"'")
	check("ChangedGateDigest", true, "UPDATE public.af_data_gates SET digest='' WHERE definition_id='"+extra.ID+"' AND tenant_id='"+f.left.TenantID+"'")
	check("WrongColumn", true, drop, add+"(tenant_id,etag) REFERENCES "+src+" (tenant_id,id)"+restrict)
	check("WrongTarget", true, drop, add+"(tenant_id,source_id) REFERENCES public."+pgManagedIdent(tableName(f.right.ID))+" (tenant_id,id)"+restrict)
	check("ReversedColumns", true, drop, add+"(source_id,tenant_id) REFERENCES "+src+" (id,tenant_id)"+restrict)
	check("SingleColumn", true, drop, "CREATE UNIQUE INDEX ON "+src+" (id)",
		add+"(source_id) REFERENCES "+src+" (id)"+restrict)
	check("DeleteCascade", true, drop, ref+" ON DELETE CASCADE ON UPDATE RESTRICT")
	check("UpdateNoAction", true, drop, ref+" ON DELETE RESTRICT ON UPDATE NO ACTION")
	check("NotValidated", true, drop, ref+restrict+" NOT VALID")
	check("Deferrable", true, drop, ref+restrict+" DEFERRABLE")
	check("RowSecurity", true, alter+"ENABLE ROW LEVEL SECURITY")
	schema := pgManagedIdent("test_" + digest(c.NewID())[:16])
	check("CrossSchema", true, "CREATE SCHEMA "+schema, alter+"SET SCHEMA "+schema)
	unknownFK := func(unknown string) string {
		return "CREATE TABLE public." + pgManagedIdent(unknown) + " (LIKE " + table +
			", CONSTRAINT " + pgManagedIdent(unknown+"_source_id_fk") + " FOREIGN KEY (tenant_id,source_id) REFERENCES " + src + " (tenant_id,id)" + restrict + ")"
	}
	check("UnknownTable", true, unknownFK("unknown_"+digest(c.NewID())[:16]))
	check("UnregisteredManagedName", true, unknownFK(linkTableName(c.NewID())))
	check("IncomingEdgeFK", true, alter+"ADD FOREIGN KEY (tenant_id,etag) REFERENCES public."+pgManagedIdent(main)+" (tenant_id,id) ON DELETE CASCADE")
	check("Restored", false)

	// Matching endpoint IDs in another tenant must not count as extra edges.
	other := managedRelationFixture{managedReadFixture: f.managedReadFixture, left: f.left, right: f.right, edge: f.edge}
	other.left.TenantID = c.NewID()
	other.right.TenantID = other.left.TenantID
	other.add(t, other.left, root, "A", "D1", nil)
	other.add(t, other.right, part, "B", "D1", nil)
	other.connect(t, c.LinkInstance{SourceID: root, TargetID: part})
	check("TenantIsolation", false)

	// The part is neither endpoint. Its use solely as a context must still
	// block the cascade, including on a Link outside the caller's catalog.
	scoped := pgDDLTestLink("N:M")
	scoped.TenantID = f.left.TenantID
	scoped.Link.Topology, scoped.Link.ContextSchemaID = "dag", f.right.ID
	scoped.Link.SourceSchemaID, scoped.Link.TargetSchemaID = f.left.ID, f.left.ID
	f.createLink(t, scoped)
	a, b := c.NewID(), c.NewID()
	f.add(t, f.left, a, "C", "D1", nil)
	f.add(t, f.left, b, "D", "D1", nil)
	scope := managedRelationFixture{managedReadFixture: f.managedReadFixture, left: f.left, right: f.left, edge: scoped}
	scope.connect(t, c.LinkInstance{SourceID: a, TargetID: b, ContextID: part})
	check("ContextOnly", true)

	t.Run("PendingComputation", func(t *testing.T) {
		ctx := t.Context()
		tx, err := f.engine.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		run := c.NewID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO public.af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload)
			VALUES ($1,$2,$3,$4,'record.lifecycle.transitioned','{}')`, run, f.right.TenantID, f.right.ID, part); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO public.af_data_lifecycle_computations (id,fingerprint,expires_at,status)
			VALUES ($1,'',statement_timestamp(),'pending')`, run); err != nil {
			t.Fatal(err)
		}
		expectOwnerError(t, cascadeComputation(ctx, tx, f.right.TenantID, f.right, part, true), "cascade_blocked")
		if err := cascadeComputation(ctx, tx, other.right.TenantID, other.right, part, true); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE public.af_data_lifecycle_computations SET status='succeeded' WHERE id=$1", run); err != nil {
			t.Fatal(err)
		}
		if err := cascadeComputation(ctx, tx, f.right.TenantID, f.right, part, true); err != nil {
			t.Fatal(err)
		}
	})
}
