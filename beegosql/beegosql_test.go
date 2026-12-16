package beegosql

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/beego/beego/v2/client/orm"
	_ "github.com/go-sql-driver/mysql"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestWithInterpolateParams(t *testing.T) {
	for in, want := range map[string]string{
		"u:p@tcp(db:3306)/app":                         "u:p@tcp(db:3306)/app?interpolateParams=true",
		"u:p@tcp(db:3306)/app?charset=utf8mb4":         "u:p@tcp(db:3306)/app?charset=utf8mb4&interpolateParams=true",
		"u:p@tcp(db:3306)/app?interpolateParams=false": "u:p@tcp(db:3306)/app?interpolateParams=false",
		"u:p?w&x@tcp(db:3306)/app":                     "u:p?w&x@tcp(db:3306)/app?interpolateParams=true",
		"not a dsn":                                    "not a dsn",
	} {
		if got := WithInterpolateParams(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestRegisterUnknownDriverFails(t *testing.T) {
	if err := Register("bad", "nosuchdriver", "x"); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

var (
	regOnce sync.Once
	regErr  error
	rec     *tracetest.SpanRecorder
	tracer  trace.Tracer
)

// mysql registers the database named by OBS_TEST_MYSQL_DSN (for example
// root:pw@tcp(127.0.0.1:3306)/test), or skips.
func mysql(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("OBS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("OBS_TEST_MYSQL_DSN not set")
	}
	regOnce.Do(func() {
		rec = tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		otel.SetTracerProvider(tp)
		tracer = tp.Tracer("test")
		regErr = Register("default", "mysql", dsn)
	})
	if regErr != nil {
		t.Fatal(regErr)
	}
}

func sqlSpans(id trace.TraceID) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.SpanContext().TraceID() != id {
			continue
		}
		for _, a := range s.Attributes() {
			if a == attribute.String("db.system", "mysql") {
				out = append(out, s)
			}
		}
	}
	return out
}

// probe is a tiny model; obsmissing is registered but its table never made.
type probe struct {
	Id   int    `orm:"auto"`
	Name string `orm:"size(32)"`
}

type obsmissing struct {
	Id int `orm:"auto"`
}

var tablesOnce sync.Once

func tables(t *testing.T) {
	t.Helper()
	tablesOnce.Do(func() {
		orm.RegisterModel(new(probe), new(obsmissing))
		db, err := orm.GetDB("default")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE IF NOT EXISTS probe (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(32))"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestQueriesAreChildSpansWithoutArguments(t *testing.T) {
	mysql(t)
	tables(t)
	ctx, parent := tracer.Start(context.Background(), "handler")
	o := orm.NewOrm()
	id, err := o.InsertWithCtx(ctx, &probe{Name: "secret-arg-41"})
	if err != nil {
		t.Fatal(err)
	}
	n, err := o.QueryTable("probe").Filter("id", id).CountWithCtx(ctx)
	parent.End()
	if err != nil || n != 1 {
		t.Fatalf("count: %v %d", err, n)
	}
	spans := sqlSpans(parent.SpanContext().TraceID())
	if len(spans) != 2 {
		t.Fatalf("want 2 sql spans (insert, count: one each with interpolateParams), got %d", len(spans))
	}
	for _, s := range spans {
		if s.Parent().SpanID() != parent.SpanContext().SpanID() || s.SpanKind() != trace.SpanKindClient {
			t.Fatalf("sql span %q parent %s kind %v", s.Name(), s.Parent().SpanID(), s.SpanKind())
		}
		for _, a := range s.Attributes() {
			if strings.Contains(a.Value.Emit(), "secret-arg-41") {
				t.Errorf("argument value leaked into %s=%s", a.Key, a.Value.Emit())
			}
		}
	}
	if err := Ping(ctx, "default"); err != nil {
		t.Errorf("Ping: %v", err)
	}
}

func TestQueryErrorIsRecorded(t *testing.T) {
	mysql(t)
	tables(t)
	ctx, parent := tracer.Start(context.Background(), "handler")
	_, err := orm.NewOrm().QueryTable("obsmissing").CountWithCtx(ctx)
	parent.End()
	if err == nil {
		t.Fatal("query on a missing table succeeded")
	}
	spans := sqlSpans(parent.SpanContext().TraceID())
	if len(spans) == 0 || spans[len(spans)-1].Status().Code != codes.Error {
		t.Fatalf("error not on the sql span: %d spans", len(spans))
	}
}

func TestQueryWithoutContextIsNotTraced(t *testing.T) {
	mysql(t)
	tables(t)
	before := len(rec.Ended())
	if _, err := orm.NewOrm().QueryTable("probe").Count(); err != nil {
		t.Fatal(err)
	}
	// The recorder's provider samples everything; in production the
	// otelsetup sampler drops these parentless client spans.
	for _, s := range rec.Ended()[before:] {
		if s.Parent().IsValid() {
			t.Errorf("span %q got a parent without a context", s.Name())
		}
	}
}
