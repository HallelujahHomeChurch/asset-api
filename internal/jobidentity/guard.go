// Package jobidentity verifies the effective database job identity before work.
package jobidentity

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const query = `SELECT current_user::text, session_user::text, rolconnlimit,
 rolcanlogin, rolsuper, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls
 FROM pg_catalog.pg_roles WHERE rolname = current_user`

var errRejected = errors.New("database job identity or connection budget rejected")

type identity struct {
	current, session                                           string
	limit                                                      int
	login, super, createRole, createDB, replication, bypassRLS bool
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func CheckScan(ctx context.Context, db querier, app, job string) error {
	if app == "asset-scan-worker" && job == "" {
		return Check(ctx, db, "asset", -1)
	}
	return Check(ctx, db, "asset_jobs", 26)
}

// Check reads catalog metadata only. Errors deliberately omit DSNs and role names.
func Check(ctx context.Context, db querier, expected string, maximum int) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var role identity
	if err := db.QueryRowContext(ctx, query).Scan(&role.current, &role.session, &role.limit, &role.login, &role.super, &role.createRole, &role.createDB, &role.replication, &role.bypassRLS); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errRejected
	}
	return validate(role, expected, maximum)
}
func validate(role identity, expected string, maximum int) error {
	bounded := role.limit > 0 && role.limit <= maximum
	runtime := expected == "asset" && maximum == -1 && role.limit != 0
	if expected == "" || (!bounded && !runtime) || role.current != expected || role.session != expected || !role.login || role.super || role.createRole || role.createDB || role.replication || role.bypassRLS {
		return errRejected
	}
	return nil
}
