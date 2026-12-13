package data

import (
	"context"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type temporalQueryContextKey struct{}

// A query observes business-valid relations at one instant across all paths.
// This is independent from the current authorization and object value snapshot.
func temporalQueryTime(ctx context.Context) string {
	if at, ok := ctx.Value(temporalQueryContextKey{}).(string); ok && at != "" {
		return at
	}
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}

func normalizeQueryAsOf(q *c.QuerySpec) error {
	if q.AsOf == "" {
		return nil
	}
	at, err := c.NormalizeTemporalTime(q.AsOf)
	if err != nil {
		return problem(422, "invalid_as_of", err.Error())
	}
	q.AsOf = at
	return nil
}

func (h *handler) freezeQueryTime(ctx context.Context, q c.QuerySpec) (context.Context, c.QuerySpec, error) {
	if err := normalizeQueryAsOf(&q); err != nil {
		return ctx, q, err
	}
	at := q.AsOf
	if q.Page.Cursor != "" {
		previous, err := parseBoundCursor(h.cfg.CursorSecret, q.Page.Cursor, false)
		if err != nil {
			return ctx, q, err
		}
		if previous.AsOf != "" {
			valid, validErr := c.NormalizeTemporalTime(previous.AsOf)
			if validErr != nil || valid != previous.AsOf {
				return ctx, q, problem(422, "invalid_cursor", "游标查询时点不合法，请重新查询")
			}
			if at != "" && at != previous.AsOf {
				return ctx, q, problem(422, "invalid_cursor", "查询时点已改变，请重新查询")
			}
			at = previous.AsOf
		} else if at != "" {
			return ctx, q, problem(422, "invalid_cursor", "旧游标不包含指定查询时点，请重新查询")
		}
	}
	if at == "" {
		at = temporalQueryTime(ctx)
	}
	// Keep old non-temporal cursor fingerprints usable until they expire.
	if q.Page.Cursor == "" || q.AsOf != "" {
		q.AsOf = at
	} else {
		previous, _ := parseBoundCursor(h.cfg.CursorSecret, q.Page.Cursor, false)
		if previous.AsOf != "" {
			q.AsOf = at
		}
	}
	return context.WithValue(ctx, temporalQueryContextKey{}, at), q, nil
}

// Callers append the returned condition at the edge JOIN/WHERE boundary.
// In a LEFT JOIN it must be inside ON, before null extension.
func temporalLinkPredicate(link *c.Link, alias, asOf string) (string, []any) {
	if link == nil || !link.Temporal {
		return "", nil
	}
	if asOf == "" {
		asOf = time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	}
	at, _ := time.Parse(time.RFC3339Nano, asOf)
	prefix := ""
	if alias != "" {
		prefix = quote(alias) + "."
	}
	return prefix + "`valid_from`<=? AND (" + prefix + "`valid_to` IS NULL OR " + prefix + "`valid_to`>?)", []any{at.UTC(), at.UTC()}
}
