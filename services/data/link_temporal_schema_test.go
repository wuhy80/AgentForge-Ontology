package data

import (
	"context"
	"strings"
	"testing"
)

func TestMySQLTemporalLinkSchemaCertification(t *testing.T) {
	f := newTransactionFixture(t)
	link := temporalTestLink(t, f, "1:N")
	statement, err := linkDDL(link.Definition)
	if err != nil || !strings.Contains(statement, "`valid_from` datetime(6) NOT NULL") || strings.Contains(statement, "UNIQUE KEY `edge_target`") {
		t.Fatalf("temporal DDL: %s %v", statement, err)
	}
	if err = verifyLinkTable(context.Background(), f.engine.DB(), link.Definition); err != nil {
		t.Fatal(err)
	}
	if _, err = f.engine.DB().Exec("ALTER TABLE " + quote(linkTableName(link.Definition.ID)) + " MODIFY valid_from DATETIME(3) NOT NULL"); err != nil {
		t.Fatal(err)
	}
	if err = verifyLinkTable(context.Background(), f.engine.DB(), link.Definition); err == nil {
		t.Fatal("temporal precision drift accepted")
	}
}
