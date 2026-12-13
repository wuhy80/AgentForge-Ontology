package data

import (
	"context"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestTemporalQueryFreezeAndCursorBinding(t *testing.T) {
	h := &handler{cfg: Config{CursorSecret: strings.Repeat("s", 32)}}
	ctx := context.WithValue(context.Background(), temporalQueryContextKey{}, "2026-01-01T00:00:00.000001Z")
	ctx, q, err := h.freezeQueryTime(ctx, c.QuerySpec{})
	if err != nil || q.AsOf != "2026-01-01T00:00:00.000001Z" || temporalQueryTime(ctx) != q.AsOf {
		t.Fatalf("current query not frozen: %s %v", q.AsOf, err)
	}
	cursor := pageCursor{AsOf: q.AsOf, LastID: "a", Expires: time.Now().Add(time.Hour).Unix()}
	token, _ := signCursor(h.cfg.CursorSecret, cursor)
	_, next, err := h.freezeQueryTime(context.Background(), c.QuerySpec{Page: c.Page{Cursor: token}})
	if err != nil || next.AsOf != q.AsOf {
		t.Fatalf("continued time changed: %+v %v", next, err)
	}
	_, next, err = h.freezeQueryTime(context.Background(), c.QuerySpec{AsOf: "2026-01-01T08:00:00.000001+08:00", Page: c.Page{Cursor: token}})
	if err != nil || next.AsOf != q.AsOf {
		t.Fatalf("equivalent timezone rejected: %v", err)
	}
	if _, _, err = h.freezeQueryTime(context.Background(), c.QuerySpec{AsOf: "2026-01-01T00:00:01Z", Page: c.Page{Cursor: token}}); err == nil {
		t.Fatal("changed time reused cursor")
	}
	if _, _, err = h.freezeQueryTime(context.Background(), c.QuerySpec{AsOf: "2026-01-01T00:00:00.1234567Z"}); err == nil {
		t.Fatal("unsupported precision accepted")
	}
	cursor.AsOf = "bad-time"
	token, _ = signCursor(h.cfg.CursorSecret, cursor)
	if _, _, err = h.freezeQueryTime(context.Background(), c.QuerySpec{Page: c.Page{Cursor: token}}); err == nil {
		t.Fatal("invalid signed time accepted")
	}
}

func TestTemporalRowJoinConditionsBeforeNullExtension(t *testing.T) {
	for _, kind := range []string{"", "left"} {
		plan, q := testRowQuery()
		plan.edges[0].current.Definition.Link.Temporal = true
		plan.edges[0].join.Type = kind
		q.Rows.Joins[0].Type = kind
		q.AsOf = "2026-01-01T00:00:00Z"
		compiled, err := compileRowQuery(plan, c.Principal{TenantID: "tenant", Subject: "user"}, q, strings.Repeat("s", 32))
		if err != nil {
			t.Fatal(err)
		}
		condition := "`en1`.`valid_from`<=? AND (`en1`.`valid_to` IS NULL OR `en1`.`valid_to`>?)"
		if !strings.Contains(compiled.SQL, condition) {
			t.Fatalf("missing temporal join: %s", compiled.SQL)
		}
		if kind == "left" && strings.Index(compiled.SQL, condition) > strings.Index(compiled.SQL, " WHERE ") {
			t.Fatal("left interval filter applied after null extension")
		}
		var found int
		for _, arg := range compiled.Args {
			if timestamp, ok := arg.(time.Time); ok && timestamp.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
				found++
			}
		}
		if found != 2 {
			t.Fatalf("expected shared query instant twice, got %d", found)
		}
	}
}
