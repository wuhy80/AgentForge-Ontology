package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type cloudAttempt struct {
	driver.Connector
	count   int
	failure error
}

func (a *cloudAttempt) Connect(context.Context) (driver.Conn, error) {
	a.count++
	return nil, a.failure
}

func TestCloudWakeBounded(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{&pgconn.PgError{Code: "57P03"}, 2},
		{context.DeadlineExceeded, 2},
		{&pgconn.PgError{Code: "28P01"}, 1},
		{errors.New("certificate rejected"), 1},
	} {
		base := &cloudAttempt{failure: tc.err}
		_, err := (wakingConnector{base}).Connect(t.Context())
		if base.count != tc.want || err != tc.err {
			t.Fatal("incorrect retry policy", base.count)
		}
	}
}

func TestCloudDiagnosticUnavailable(t *testing.T) {
	db := sql.OpenDB(&sourceVersionFixtureConnector{connectErr: errors.New("private details")})
	defer db.Close()
	response := c.DataSourceTestResult{Success: true}
	addSourceGrants(t.Context(), db, "postgresql", &response)
	raw, err := json.Marshal(response)
	if err != nil || !response.Success || !response.GrantsUnavailable || response.Grants != nil || strings.Contains(string(raw), "private") {
		t.Fatal("diagnostic failure must not invalidate the connection or disclose driver errors")
	}
}
