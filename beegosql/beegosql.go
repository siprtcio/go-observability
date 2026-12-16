// Package beegosql registers beego ORM databases opened through otelsql, so
// every query beego runs (QueryTable, Raw, Read, Insert, ...) becomes a client
// span.
//
// A query is traced under the span in the context it is given, so use the
// ORM's *WithCtx methods with the request's context:
//
//	o.QueryTable("tasks").Filter("sid", sid).OneWithCtx(ctx, &task)
//
// A query run without a span (plain One, All, ...) gets no parent; the
// otelsetup sampler drops such client spans rather than filling the backend
// with one-span traces.
//
// Raw SQL: beego's RawWithCtx ignores its context (beego v2.3.x runs every
// RawSeter method without one), so o.RawWithCtx(ctx, ...) is never traced
// under the request. For raw statements that should be, use the *sql.DB:
//
//	db, _ := orm.GetDB("default")
//	_, err := db.ExecContext(ctx, "UPDATE worker_channel SET ... WHERE sid = ?", sid)
//
// Spans carry the statement with its ? placeholders, never the argument
// values.
package beegosql

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/XSAM/otelsql"
	"github.com/beego/beego/v2/client/orm"
	"go.opentelemetry.io/otel"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
)

// Register is orm.RegisterDataBase with the *sql.DB opened through otelsql.
// It also reports the pool's db.sql.connection.* metrics. The DSN gets
// interpolateParams=true (see WithInterpolateParams) for driver "mysql".
func Register(alias, driverName, dsn string, params ...orm.DBOption) error {
	if driverName == "mysql" {
		dsn = WithInterpolateParams(dsn)
	}
	sqlDB, err := otelsql.Open(driverName, dsn,
		otelsql.WithAttributes(semconv.DBSystemMySQL),
		otelsql.WithSpanOptions(otelsql.SpanOptions{
			OmitConnResetSession: true, // pool housekeeping, not queries
			OmitConnectorConnect: true,
			OmitRows:             true, // one span per rows.Next is noise
		}),
	)
	if err != nil {
		return fmt.Errorf("beegosql: open %s: %w", alias, err)
	}
	if _, err := otelsql.RegisterDBStatsMetrics(sqlDB, otelsql.WithAttributes(semconv.DBSystemMySQL, semconv.DBName(alias))); err != nil {
		otel.Handle(err) // metrics are optional; queries still work
	}
	if err := orm.AddAliasWthDB(alias, driverName, sqlDB, params...); err != nil {
		_ = sqlDB.Close()
		return fmt.Errorf("beegosql: register %s: %w", alias, err)
	}
	return nil
}

// Ping checks the database registered as alias within 2s, for a readiness
// probe.
func Ping(ctx context.Context, alias string) error {
	sqlDB, err := orm.GetDB(alias)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return sqlDB.PingContext(ctx)
}

// WithInterpolateParams adds interpolateParams=true to a go-sql-driver/mysql
// DSN unless it already sets interpolateParams (either value is kept).
//
// Without it, every query with arguments costs a server-side prepare, an
// execute and a close: three round trips and three spans. With it, the driver
// escapes the arguments into the SQL text and sends one query. The driver does
// this only for charsets where that is safe and falls back to prepare for the
// others.
//
// The parameters start at the first '?' after the last '/', which is how the
// driver splits a DSN, so a password containing '?' or '&' is not touched.
func WithInterpolateParams(dsn string) string {
	slash := strings.LastIndex(dsn, "/")
	if slash < 0 {
		return dsn
	}
	tail := dsn[slash:]
	if strings.Contains(tail, "interpolateParams=") {
		return dsn
	}
	if strings.Contains(tail, "?") {
		return dsn + "&interpolateParams=true"
	}
	return dsn + "?interpolateParams=true"
}
