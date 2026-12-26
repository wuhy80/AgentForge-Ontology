package data

import "strings"

// Keep platform driver errors separate from failures returned by external
// sources. Handlers for the two platform stores expose the same conflicts.
func platformWriteError(err error) error {
	switch postgresErrorCode(err) {
	case "23505":
		return problem(409, "constraint_conflict", "写入与当前唯一约束冲突")
	case "40P01", "40001":
		return problem(409, "transaction_conflict", "并发操作冲突，请核对后重试")
	}
	return err
}

// Bind only generated platform SQL. The external source may use a different driver.
func (h *handler) platformBind(statement string) string {
	return sourceBind(h.cfg.Engine.Capabilities().Driver, statement)
}

// Use a single database clock value for all expressions in a statement.
func (h *handler) platformNow() string {
	return managedNow(h.platformPostgres())
}

func managedNow(postgres bool) string {
	if postgres {
		return "statement_timestamp()"
	}
	return "UTC_TIMESTAMP(6)"
}

func (h *handler) platformPostgres() bool {
	return h.cfg.Engine != nil && h.cfg.Engine.Capabilities().Driver == "postgresql"
}

// Only compiler-generated statements with simple internal identifiers can
// enter here. All values are bound separately, including LIKE patterns.
// Never use this conversion for external catalog names or user SQL.
func managedSQL(statement string, postgres bool) string {
	if !postgres {
		return statement
	}
	return sourceBind("postgresql", strings.ReplaceAll(statement, "`", `"`))
}

func (h *handler) managedSQL(statement string) string {
	return managedSQL(statement, h.platformPostgres())
}

func (s *platformMutationStore) postgres() bool {
	return s != nil && s.h != nil && s.h.platformPostgres()
}

// Mapped mutations can use a different driver than their control database.
func postgresMutation(store mutationStore) bool {
	s, ok := store.(interface{ postgres() bool })
	return ok && s.postgres()
}
